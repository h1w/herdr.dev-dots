package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const (
	zcodeOutputLimit   = 4 << 20
	zcodeLogTailLimit  = 16 << 20
	zcodeTaskLimit     = 64 << 10
	zcodeResponseLimit = 64 << 10
	zcodeExcerptLimit  = 4 << 10
)

var zcodeSessionIDPattern = regexp.MustCompile(`^sess_[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var (
	zcodeBilling1113Code = regexp.MustCompile(`(?i)['"]?\bcode\b['"]?\s*[:=]\s*['"]?1113(?:['"]|\b)`)
	zcodeBilling1113Tag  = regexp.MustCompile(`(?i)(?:\b(?:error|billing|failed|rejected)\b[^\r\n]{0,80}\[\s*1113\s*\]|\[\s*1113\s*\][^\r\n]{0,80}\b(?:error|billing|failed|rejected)\b)`)
	zcodeHTTP429Status   = regexp.MustCompile(`(?i)(?:HTTP/\d(?:\.\d)?\s+429\b|\bHTTP\s+429\b|\bstatus\s+code\s*[:=]?\s*429\b|['"]?\bstatus(?:Code|_code)?\b['"]?\s*[:=]\s*['"]?429\b)`)
)

type zcodeTurnResult struct {
	SessionID string `json:"sessionId"`
	TurnID    string `json:"turnId"`
	Response  string `json:"response"`
}

type zcodeModelIORecord struct {
	Type        string `json:"type"`
	QuerySource string `json:"querySource"`
	SessionID   string `json:"sessionId"`
	TurnID      string `json:"turnId"`
	Model       struct {
		ProviderID string `json:"providerId"`
		ModelID    string `json:"modelId"`
	} `json:"model"`
	Request struct {
		Body struct {
			OutputConfig struct {
				Effort string `json:"effort"`
			} `json:"output_config"`
		} `json:"body"`
	} `json:"request"`
}

func parseZcodeJSONTurn(raw []byte) (zcodeTurnResult, error) {
	if len(raw) == 0 || len(raw) > zcodeOutputLimit {
		return zcodeTurnResult{}, errors.New("ZCode JSON output is empty or too large")
	}
	var decoded struct {
		SessionID string  `json:"sessionId"`
		TurnID    string  `json:"turnId"`
		Response  *string `json:"response"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return zcodeTurnResult{}, fmt.Errorf("decode ZCode JSON output: %w", err)
	}
	if decoded.Response == nil {
		return zcodeTurnResult{}, errors.New("ZCode JSON output has no response")
	}
	result := zcodeTurnResult{SessionID: decoded.SessionID, TurnID: decoded.TurnID, Response: *decoded.Response}
	if !zcodeSessionIDPattern.MatchString(result.SessionID) || strings.TrimSpace(result.TurnID) == "" || len(result.TurnID) > 256 {
		return zcodeTurnResult{}, errors.New("ZCode output has no verifiable session and turn identity")
	}
	if len(result.Response) > zcodeResponseLimit {
		return zcodeTurnResult{}, errors.New("ZCode response exceeds the output limit")
	}
	return result, nil
}

func verifyZcodeModelIO(stateDir, sessionID, turnID, model, effort string) error {
	if !zcodeSessionIDPattern.MatchString(sessionID) || strings.TrimSpace(model) == "" || strings.TrimSpace(effort) == "" {
		return errors.New("ZCode turn identity, model, or effort is unavailable")
	}
	root := filepath.Join(stateDir, "zcode", "cli", "rollout")
	if err := requireNoSymlinkDirs(stateDir, root); err != nil {
		return err
	}
	path := filepath.Join(root, "model-io-"+sessionID+".jsonl")
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect ZCode model I/O record: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return errors.New("ZCode model I/O record is not a regular file")
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open ZCode model I/O record safely: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat ZCode model I/O record: %w", err)
	}
	if !openedInfo.Mode().IsRegular() || openedInfo.Size() < 0 {
		return errors.New("opened ZCode model I/O record is not regular")
	}
	start := openedInfo.Size() - zcodeLogTailLimit
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return fmt.Errorf("seek ZCode model I/O tail: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, zcodeLogTailLimit))
	if err != nil {
		return fmt.Errorf("read ZCode model I/O tail: %w", err)
	}
	if start > 0 {
		if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
			data = data[newline+1:]
		} else {
			data = nil
		}
	}
	if newline := bytes.LastIndexByte(data, '\n'); newline >= 0 {
		data = data[:newline+1]
	} else {
		data = nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), zcodeLogTailLimit)
	var latest zcodeModelIORecord
	foundMainTurn := false
	for scanner.Scan() {
		var record zcodeModelIORecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return errors.New("ZCode model I/O tail contains an invalid complete record")
		}
		if record.Type == "model_io" && record.QuerySource == "main_turn" {
			latest = record
			foundMainTurn = true
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan ZCode model I/O record: %w", err)
	}
	if !foundMainTurn || latest.SessionID != sessionID || (turnID != "" && latest.TurnID != turnID) ||
		(latest.Model.ProviderID != "zai-api" && latest.Model.ProviderID != "bigmodel-api") || latest.Model.ModelID != model ||
		latest.Request.Body.OutputConfig.Effort != effort {
		return errors.New("latest ZCode main turn could not be verified against its saved model I/O record")
	}
	return nil
}

func validateZcodeResumeIdentity(source SessionMeta, selectedAccount, selectedModel, selectedEffort string) error {
	if !source.NativeSessionVerified || !zcodeSessionIDPattern.MatchString(source.NativeSessionID) {
		return errors.New("ZCode session identity is unverified; use handoff")
	}
	if source.AccountID == "" || selectedAccount != source.AccountID {
		return errors.New("ZCode resume requires the saved account; use handoff")
	}
	if source.Model == "" || source.Effort == "" || selectedModel != source.Model || selectedEffort != source.Effort {
		return errors.New("ZCode resume requires the saved model and effort; use handoff")
	}
	return nil
}

func requireNoSymlinkDirs(root, target string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("ZCode model I/O path escapes the worker state directory")
	}
	for current := root; ; {
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect ZCode state directory: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("ZCode model I/O path contains a non-directory or symlink")
		}
		if current == target {
			break
		}
		rest, err := filepath.Rel(current, target)
		if err != nil || rest == "." {
			break
		}
		part := strings.SplitN(rest, string(filepath.Separator), 2)[0]
		current = filepath.Join(current, part)
	}
	return nil
}

func sanitizeZcodeResponse(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	var out strings.Builder
	for i := 0; i < len(s) && out.Len() < maxBytes; {
		if s[i] == 0x1b {
			if i+1 < len(s) && s[i+1] == ']' {
				j := i + 2
				for j < len(s) && s[j] != 0x07 && !(s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\') {
					j++
				}
				if j < len(s) {
					if s[j] == 0x1b {
						i = j + 2
					} else {
						i = j + 1
					}
					continue
				}
				i = len(s)
				continue
			}
			if i+1 < len(s) && s[i+1] == '[' {
				j := i + 2
				for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
					j++
				}
				if j < len(s) {
					i = j + 1
					continue
				}
				i = len(s)
				continue
			}
			i += 2
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == '\n' || r == '\t' || !unicode.IsControl(r)) && out.Len()+size <= maxBytes {
			out.WriteString(s[i : i+size])
		}
		i += size
	}
	return out.String()
}

func saveZcodeExcerpt(stateDir, response string) error {
	path := filepath.Join(stateDir, "zcode-worker-excerpt.txt")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("saved ZCode excerpt is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect saved ZCode excerpt: %w", err)
	}
	f, err := os.CreateTemp(stateDir, ".zcode-excerpt-*")
	if err != nil {
		return fmt.Errorf("create temporary ZCode excerpt: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.WriteString("ZCode: " + sanitizeZcodeResponse(response, zcodeExcerptLimit-len("ZCode: "))); err != nil {
		_ = f.Close()
		return fmt.Errorf("write saved ZCode excerpt: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync saved ZCode excerpt: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close saved ZCode excerpt: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("save ZCode excerpt: %w", err)
	}
	return nil
}

func readZcodeExcerpt(stateDir string) string {
	path := filepath.Join(stateDir, "zcode-worker-excerpt.txt")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > zcodeExcerptLimit {
		return ""
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, zcodeExcerptLimit+1))
	if err != nil || len(raw) > zcodeExcerptLimit {
		return ""
	}
	return sanitizeZcodeResponse(string(raw), zcodeExcerptLimit)
}

type zcodeLimitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (b *zcodeLimitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
			b.exceeded = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.exceeded = true
	}
	return len(p), nil
}

func runZcodeJSONCommand(cmd *exec.Cmd) ([]byte, error) {
	stdout := &zcodeLimitedBuffer{limit: zcodeOutputLimit}
	stderr := &zcodeErrorBuffer{headLimit: 32 << 10, tailLimit: 32 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return nil, classifyZcodeCLIError(stderr.bytes())
	}
	if stdout.exceeded {
		return nil, errors.New("ZCode JSON output exceeded the limit")
	}
	return stdout.buf.Bytes(), nil
}

type zcodeErrorBuffer struct {
	head      []byte
	tail      []byte
	headLimit int
	tailLimit int
}

func (b *zcodeErrorBuffer) Write(p []byte) (int, error) {
	if remaining := b.headLimit - len(b.head); remaining > 0 {
		n := min(remaining, len(p))
		b.head = append(b.head, p[:n]...)
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > b.tailLimit {
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-b.tailLimit:]...)
	}
	return len(p), nil
}

func (b *zcodeErrorBuffer) bytes() []byte {
	result := append([]byte(nil), b.head...)
	result = append(result, '\n')
	return append(result, b.tail...)
}

func withZcodeBracketedPaste(dst io.Writer, run func(io.Writer) error) (err error) {
	_, startErr := io.WriteString(dst, "\x1b[?2004h")
	defer func() {
		_, stopErr := io.WriteString(dst, "\x1b[?2004l")
		if err == nil {
			err = stopErr
		}
	}()
	if startErr != nil {
		return startErr
	}
	return run(dst)
}

func classifyZcodeCLIError(stderr []byte) error {
	if zcodeBilling1113Code.Match(stderr) || zcodeBilling1113Tag.Match(stderr) {
		return errors.New("ZCode billing/key type error (1113): check that this key belongs to a Personal Coding Plan, not a Standard plan; this is not normal quota exhaustion")
	}
	if zcodeHTTP429Status.Match(stderr) {
		return errors.New("ZCode request rate limited (HTTP 429); retry after the provider's limit resets")
	}
	return errors.New("ZCode request failed")
}

func buildZcodeJSONTurnArgs(bin, task, sessionID string) []string {
	args := []string{bin, "--mode", "yolo"}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	args = append(args, "--prompt", task, "--json")
	return args
}

// runZcodeInteractiveLoop keeps the CLI calls one-turn and non-interactive while
// presenting a plain PTY prompt to hc. Bracketed paste is one task submission.
func runZcodeInteractiveLoop(initialTask, nativeSession, savedExcerpt string, stateDir, model, effort string,
	input io.Reader, output, errorOutput io.Writer,
	call func(task, sessionID string) ([]byte, error), saveSession func(string) error) error {
	fmt.Fprintf(output, "ZCode  ·  %s  ·  %s\n", sanitizeZcodeResponse(model, 160), sanitizeZcodeResponse(effort, 40))
	if nativeSession != "" {
		if !zcodeSessionIDPattern.MatchString(nativeSession) {
			return errors.New("saved ZCode session ID is invalid; use handoff")
		}
		if err := verifyZcodeModelIO(stateDir, nativeSession, "", model, effort); err != nil {
			return fmt.Errorf("saved ZCode session could not be verified; use handoff: %w", err)
		}
		fmt.Fprintf(output, "Reopened ZCode session %s\n", nativeSession)
		if savedExcerpt != "" {
			fmt.Fprintln(output, sanitizeZcodeResponse(savedExcerpt, 4000))
		}
	} else if strings.TrimSpace(initialTask) == "" {
		return errors.New("a ZCode worker requires an initial task")
	}
	if len(initialTask) > zcodeTaskLimit {
		return errors.New("ZCode initial task exceeds the input limit")
	}
	if initialTask != "" {
		writeZcodeOSC(output, "working")
		var err error
		nativeSession, err = runZcodeTurn(initialTask, nativeSession, stateDir, model, effort, output, errorOutput, call, saveSession)
		if err != nil {
			writeZcodeOSC(output, "error")
			return err
		}
		writeZcodeOSC(output, "idle")
	} else {
		writeZcodeOSC(output, "idle")
	}

	reader := bufio.NewReader(input)
	for {
		fmt.Fprint(output, "\n> ")
		task, exit, err := readZcodeTask(reader, output)
		if err != nil {
			writeZcodeOSC(output, "error")
			return err
		}
		if exit {
			fmt.Fprintln(output)
			writeZcodeOSC(output, "done")
			return nil
		}
		if strings.TrimSpace(task) == "" {
			continue
		}
		writeZcodeOSC(output, "working")
		nativeSession, err = runZcodeTurn(task, nativeSession, stateDir, model, effort, output, errorOutput, call, saveSession)
		if err != nil {
			writeZcodeOSC(output, "error")
			return err
		}
		writeZcodeOSC(output, "idle")
	}
}

func runZcodeInteractivePTY(initialTask, nativeSession, savedExcerpt string, stateDir, model, effort string,
	call func(task, sessionID string) ([]byte, error), saveSession func(string) error) error {
	restore, err := setRawTerminalMode(os.Stdin.Fd(), true)
	if err != nil {
		return fmt.Errorf("prepare ZCode worker prompt: %w", err)
	}
	defer restore()
	return withZcodeBracketedPaste(os.Stdout, func(output io.Writer) error {
		return runZcodeInteractiveLoop(initialTask, nativeSession, savedExcerpt, stateDir, model, effort,
			os.Stdin, output, os.Stderr, call, saveSession)
	})
}

func runZcodeTurn(task, previousSession, stateDir, model, effort string, output, errorOutput io.Writer,
	call func(task, sessionID string) ([]byte, error), saveSession func(string) error) (string, error) {
	fmt.Fprintf(output, "\nTask  %s\n\nWorking…\n", sanitizeZcodeResponse(task, 1400))
	raw, err := call(task, previousSession)
	if err != nil {
		fmt.Fprintf(errorOutput, "ZCode: %s\n", sanitizeZcodeResponse(err.Error(), 4096))
		return previousSession, err
	}
	result, err := parseZcodeJSONTurn(raw)
	if err != nil {
		fmt.Fprintf(errorOutput, "ZCode: %s\n", err)
		return previousSession, err
	}
	if previousSession != "" && result.SessionID != previousSession {
		return previousSession, errors.New("ZCode resumed a different session; use handoff")
	}
	if err := verifyZcodeModelIO(stateDir, result.SessionID, result.TurnID, model, effort); err != nil {
		fmt.Fprintf(errorOutput, "ZCode session could not be verified: %s\n", err)
		return previousSession, err
	}
	if err := saveSession(result.SessionID); err != nil {
		return previousSession, fmt.Errorf("save verified ZCode session: %w", err)
	}
	if err := saveZcodeExcerpt(stateDir, result.Response); err != nil {
		return previousSession, fmt.Errorf("save ZCode excerpt: %w", err)
	}
	fmt.Fprintln(output, sanitizeZcodeResponse(result.Response, zcodeResponseLimit))
	return result.SessionID, nil
}

func writeZcodeOSC(w io.Writer, state string) {
	fmt.Fprintf(w, "\x1b]7501;state=%s:app=zcode\x07", state)
}

func readZcodeTask(reader *bufio.Reader, output io.Writer) (task string, exit bool, err error) {
	var b strings.Builder
	pasting := false
	lastCR := false
	for {
		c, readErr := reader.ReadByte()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return "", true, nil
			}
			return "", false, readErr
		}
		if c == 0x1b {
			seq := []byte{c}
			if next, seqErr := reader.ReadByte(); seqErr != nil {
				return "", false, seqErr
			} else {
				seq = append(seq, next)
			}
			if len(seq) == 2 && seq[1] == '[' {
				for i := 0; i < 5; i++ {
					next, seqErr := reader.ReadByte()
					if seqErr != nil {
						return "", false, seqErr
					}
					seq = append(seq, next)
					if next >= 0x40 && next <= 0x7e {
						break
					}
				}
			}
			switch string(seq) {
			case "\x1b[200~":
				pasting = true
			case "\x1b[201~":
				if pasting {
					pasting = false
				}
			default:
				// Ignore terminal key sequences; they must never become task text.
			}
			continue
		}
		if c == 0x04 {
			return "", true, nil
		}
		if pasting {
			if c == '\r' {
				b.WriteByte('\n')
				lastCR = true
			} else if c == '\n' {
				if !lastCR {
					b.WriteByte('\n')
				}
				lastCR = false
			} else if c >= 0x20 || c == '\n' || c == '\t' {
				b.WriteByte(c)
				lastCR = false
			}
			if b.Len() > zcodeTaskLimit {
				return "", false, errors.New("ZCode task exceeds the input limit")
			}
			continue
		}
		if c == '\r' || c == '\n' {
			if c == '\n' && lastCR {
				lastCR = false
				continue
			}
			lastCR = c == '\r'
			fmt.Fprintln(output)
			return b.String(), false, nil
		}
		lastCR = false
		if c == 0x7f || c == 0x08 {
			if b.Len() > 0 {
				text := b.String()
				_, size := utf8.DecodeLastRuneInString(text)
				b.Reset()
				b.WriteString(text[:len(text)-size])
				fmt.Fprint(output, "\b \b")
			}
			continue
		}
		if c < 0x20 && c != '\t' {
			continue
		}
		b.WriteByte(c)
		if b.Len() > zcodeTaskLimit {
			return "", false, errors.New("ZCode task exceeds the input limit")
		}
		_, _ = output.Write([]byte{c})
	}
}
