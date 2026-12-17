package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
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
			Model        string `json:"model"`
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
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open ZCode model I/O record safely: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat ZCode model I/O record: %w", err)
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) || openedInfo.Size() < 0 {
		return errors.New("opened ZCode model I/O record is not regular")
	}
	start := openedInfo.Size() - zcodeLogTailLimit
	if start < 0 {
		start = 0
	}
	data := make([]byte, openedInfo.Size()-start)
	if _, err := f.ReadAt(data, start); err != nil {
		return fmt.Errorf("read ZCode model I/O tail: %w", err)
	}
	if start > 0 {
		if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
			data = data[newline+1:]
		} else {
			data = nil
		}
	}
	// Scan from the end. A title request may follow the main turn. Never
	// reach past a newer damaged complete record to accept a stale match.
	var latest zcodeModelIORecord
	for end := bytes.LastIndexByte(data, '\n'); end > 0; {
		prev := bytes.LastIndexByte(data[:end], '\n')
		line := data[prev+1 : end]
		end = prev
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var record zcodeModelIORecord
		if err := json.Unmarshal(line, &record); err != nil {
			return errors.New("invalid latest ZCode model I/O record")
		}
		if record.Type == "model_io" && record.QuerySource == "main_turn" {
			latest = record
			break
		}
	}
	if latest.SessionID != sessionID || latest.TurnID == "" || (turnID != "" && latest.TurnID != turnID) ||
		(latest.Model.ProviderID != "zai-api" && latest.Model.ProviderID != "bigmodel-api") || latest.Model.ModelID != model ||
		(latest.Request.Body.Model != "" && latest.Request.Body.Model != model) ||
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

// The native /resume command prefers the selection stored in SQLite over
// provider_config.json. A picker change made after the last turn can make
// those disagree. Check the exact session inside the sandbox before input.
const zcodeSessionSelectionProbe = `import json, pathlib, sqlite3, sys
db = pathlib.Path.home()/".zcode"/"cli"/"db"/"db.sqlite"
conn = sqlite3.connect(db.as_uri() + "?mode=ro", uri=True, timeout=2)
conn.execute("pragma trusted_schema=off")
rows = conn.execute("""select substr(data,1,8192) from session_entry
    where session_id=? and type='runtime/model_selection' limit 2""", (sys.argv[1],)).fetchall()
if len(rows) != 1:
    sys.exit(1)
selection = json.loads(rows[0][0])["modelSelection"]
print(json.dumps([selection["providerId"], selection["modelId"], selection["options"]["reasoningLevel"]]))`

func verifyZcodeSavedSelection(run func(context.Context, ...string) ([]byte, error), session, provider, model, effort string) error {
	if !zcodeSessionIDPattern.MatchString(session) || provider == "" || model == "" || effort == "" {
		return errors.New("incomplete ZCode session selection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := run(ctx, "/usr/bin/python3", "-I", "-S", "-c", zcodeSessionSelectionProbe, session)
	var saved []string
	if err != nil || json.Unmarshal(raw, &saved) != nil || len(saved) != 3 {
		return errors.New("cannot verify the saved ZCode selection with Python 3 and SQLite")
	}
	if saved[0] != provider || saved[1] != model || saved[2] != effort {
		return errors.New("the ZCode session's saved provider, model or effort has changed since its last verified turn")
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
