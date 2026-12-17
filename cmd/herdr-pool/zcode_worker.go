package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const zcodeLogTailLimit = 16 << 20

var zcodeSessionIDPattern = regexp.MustCompile(`^sess_[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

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
			// An older torn record must not invalidate a later complete turn.
			// Never fall back to a stale match across a damaged final line.
			foundMainTurn = false
			continue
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
