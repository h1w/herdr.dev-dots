package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type SandboxMount struct {
	Src      string
	Dst      string
	ReadOnly bool
	Try      bool
}

type SyncFileSpec struct {
	SandboxPath string // Host path inside session state dir
	TargetPath  string // Vault or profile file path on host
	Mode        os.FileMode
	IsOAuth     bool
	Harness     string
	OrigHash    string
	OrigModNano int64
}

type SandboxLayout struct {
	Mounts     []SandboxMount
	ExtraEnv   []string
	SyncFiles  []SyncFileSpec
	LaunchBin  string // Path to binary inside sandbox
	StateDir   string
}

type SandboxBuildCtx struct {
	RealHome    string
	ProfileDir  string
	VaultPath   string
	SessionDir  string
	EditProfile bool
	BinPath     string
}

type LaunchOpts struct {
	BinPath     string
	Resume      bool
	EditProfile bool
	Task        string
	ExtraArgs   []string
}

type HarnessSpec struct {
	Meta                       HarnessMeta
	DefaultBin                 string
	APIDomains                 []string
	UsePlanTierForSorting      bool
	PlanTierRanks              map[string]int
	SupportsCrossAccountResume bool
	VaultAuthRelPath           string
	NormalizeOAuth             func(raw []byte) ([]byte, string, error)
	InitProfileDir             func(profileDir string) error
	BuildSandboxLayout         func(ctx SandboxBuildCtx) (*SandboxLayout, error)
	BuildLaunchArgs            func(opts LaunchOpts) []string
	ExtractHandoffSummary      func(sessionStateDir string, maxChars int) (string, error)
}

var codexPlanTierRanks = map[string]int{
	"free":       10,
	"go":         20,
	"plus":       30,
	"edu":        40,
	"team":       50,
	"pro":        60,
	"enterprise": 70,
}

func planTierRank(harness, planType string) int {
	spec, _, ok := findHarnessSpec(harness)
	if !ok || !spec.UsePlanTierForSorting {
		return 0
	}
	key := strings.ToLower(strings.TrimSpace(planType))
	if key == "" {
		return 25
	}
	if rank, ok := spec.PlanTierRanks[key]; ok {
		return rank
	}
	return 25
}

var harnessSpecs = []HarnessSpec{
	{
		Meta:                       HarnessMeta{ID: "agy", Label: "AGY", Prefix: "AGY", InputKind: "code"},
		DefaultBin:                 "agy",
		APIDomains:                 []string{"googleapis.com", "google.com", "gstatic.com", "googleusercontent.com", "gvt1.com", "gvt2.com"},
		UsePlanTierForSorting:      false,
		SupportsCrossAccountResume: true,
		VaultAuthRelPath:           filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token"),
		NormalizeOAuth:             normalizeAgyOAuth,
		InitProfileDir:             initAgyProfileDir,
		BuildSandboxLayout:         buildAgySandboxLayout,
		BuildLaunchArgs:            buildAgyLaunchArgs,
		ExtractHandoffSummary:      extractAgyHandoffSummary,
	},
	{
		Meta:                       HarnessMeta{ID: "codex", Label: "CODEX", Prefix: "CODEX", InputKind: "callback_url"},
		DefaultBin:                 "codex",
		APIDomains:                 []string{"openai.com", "chatgpt.com", "oaistatic.com", "oaiusercontent.com", "auth0.com"},
		UsePlanTierForSorting:      true,
		PlanTierRanks:              codexPlanTierRanks,
		SupportsCrossAccountResume: true,
		VaultAuthRelPath:           filepath.Join(".codex", "auth.json"),
		NormalizeOAuth:             normalizeCodexOAuth,
		InitProfileDir:             initCodexProfileDir,
		BuildSandboxLayout:         buildCodexSandboxLayout,
		BuildLaunchArgs:            buildCodexLaunchArgs,
		ExtractHandoffSummary:      extractCodexHandoffSummary,
	},
}

func findHarnessSpec(id string) (HarnessSpec, int, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for i, s := range harnessSpecs {
		if s.Meta.ID == id {
			return s, i, true
		}
	}
	return HarnessSpec{}, 999, false
}

func allHarnessMetas() []HarnessMeta {
	out := make([]HarnessMeta, 0, len(harnessSpecs))
	for _, s := range harnessSpecs {
		out = append(out, s.Meta)
	}
	return out
}

func normalizeAgyOAuth(raw []byte) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("OAuth content is empty")
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, "", errors.New("OAuth content must be a valid JSON object")
	}
	email := ""
	if v, ok := obj["id_token_email"].(string); ok {
		email = strings.TrimSpace(v)
	} else if v, ok := obj["email"].(string); ok {
		email = strings.TrimSpace(v)
	}
	if tok, ok := obj["token"]; ok && tok != nil {
		switch tv := tok.(type) {
		case map[string]any:
			if len(tv) == 0 {
				return nil, "", errors.New("AGY OAuth JSON has an empty \"token\" object")
			}
		case string:
			if strings.TrimSpace(tv) == "" {
				return nil, "", errors.New("AGY OAuth JSON has an empty \"token\" string")
			}
		default:
			return nil, "", errors.New("AGY OAuth JSON has an invalid \"token\" field")
		}
		return append(trimmed, '\n'), email, nil
	}
	_, hasAccess := obj["access_token"]
	_, hasRefresh := obj["refresh_token"]
	if hasAccess || hasRefresh {
		wrapped := map[string]any{
			"token":       obj,
			"auth_method": "oauth",
		}
		if email != "" {
			wrapped["id_token_email"] = email
		}
		out, err := json.MarshalIndent(wrapped, "", "  ")
		if err != nil {
			return nil, "", err
		}
		return append(out, '\n'), email, nil
	}
	return nil, "", errors.New("invalid AGY OAuth JSON: expected antigravity-oauth-token format (with \"token\" or \"access_token\"/\"refresh_token\")")
}

func normalizeCodexOAuth(raw []byte) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("OAuth content is empty")
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, "", errors.New("OAuth content must be a valid JSON object")
	}
	email := ""
	if v, ok := obj["email"].(string); ok {
		email = strings.TrimSpace(v)
	}
	if toks, ok := obj["tokens"].(map[string]any); ok && len(toks) > 0 {
		if email == "" {
			if idt, ok := toks["id_token"].(string); ok {
				email = extractEmailFromJWT(idt)
			}
		}
		return append(trimmed, '\n'), email, nil
	}
	if apiKey, ok := obj["OPENAI_API_KEY"].(string); ok && strings.TrimSpace(apiKey) != "" {
		return append(trimmed, '\n'), email, nil
	}
	_, hasAccess := obj["access_token"]
	_, hasRefresh := obj["refresh_token"]
	_, hasID := obj["id_token"]
	if hasAccess || hasRefresh || hasID {
		if email == "" {
			if idt, ok := obj["id_token"].(string); ok {
				email = extractEmailFromJWT(idt)
			}
		}
		wrapped := map[string]any{
			"auth_mode":      "chatgpt",
			"OPENAI_API_KEY": nil,
			"tokens":         obj,
		}
		out, err := json.MarshalIndent(wrapped, "", "  ")
		if err != nil {
			return nil, "", err
		}
		return append(out, '\n'), email, nil
	}
	return nil, "", errors.New("invalid Codex OAuth JSON: expected auth.json format (with \"tokens\" or \"OPENAI_API_KEY\")")
}

func writeIfMissing(path string, content []byte, mode os.FileMode) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, content, mode)
}

func initAgyProfileDir(profileDir string) error {
	cfgDir := filepath.Join(profileDir, "config")
	if err := os.MkdirAll(filepath.Join(cfgDir, "skills"), 0o700); err != nil {
		return err
	}
	if err := writeIfMissing(filepath.Join(cfgDir, "config.json"), []byte("{}\n"), 0o600); err != nil {
		return err
	}
	if err := writeIfMissing(filepath.Join(cfgDir, "mcp_config.json"), []byte("{\n  \"mcpServers\": {}\n}\n"), 0o600); err != nil {
		return err
	}
	if err := writeIfMissing(filepath.Join(profileDir, "settings.json"), []byte("{}\n"), 0o600); err != nil {
		return err
	}
	return nil
}

func initCodexProfileDir(profileDir string) error {
	if err := os.MkdirAll(filepath.Join(profileDir, "skills"), 0o700); err != nil {
		return err
	}
	if err := writeIfMissing(filepath.Join(profileDir, "config.toml"), []byte("# Codex profile configuration\n"), 0o600); err != nil {
		return err
	}
	return nil
}

func copyFileWithMode(src, dst string, mode os.FileMode) (string, int64, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return "", 0, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", 0, err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, raw, mode); err != nil {
		return "", 0, err
	}
	_ = os.Chmod(tmp, mode)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", 0, err
	}
	info, err := os.Stat(dst)
	var modNano int64
	if err == nil {
		modNano = info.ModTime().UnixNano()
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), modNano, nil
}

func fileSHA256AndMod(path string) (string, int64, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", 0, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", 0, false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), info.ModTime().UnixNano(), true
}

func buildAgySandboxLayout(ctx SandboxBuildCtx) (*SandboxLayout, error) {
	if err := initAgyProfileDir(ctx.ProfileDir); err != nil {
		return nil, err
	}
	stateDir := filepath.Join(ctx.SessionDir, "state", "agy-cli")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}

	layout := &SandboxLayout{
		LaunchBin: ctx.BinPath,
		StateDir:  stateDir,
	}

	// Copy settings.json into writable stateDir (avoid EBUSY on atomic rename)
	profSettings := filepath.Join(ctx.ProfileDir, "settings.json")
	runSettings := filepath.Join(stateDir, "settings.json")
	if hash, modNano, err := copyFileWithMode(profSettings, runSettings, 0o600); err == nil && ctx.EditProfile {
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runSettings,
			TargetPath:  profSettings,
			Mode:        0o600,
			OrigHash:    hash,
			OrigModNano: modNano,
		})
	}

	// Copy single account OAuth token into writable stateDir & register vault sync-back
	vaultAuth := filepath.Join(ctx.VaultPath, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	runAuth := filepath.Join(stateDir, "antigravity-oauth-token")
	if _, err := os.Stat(vaultAuth); err == nil {
		hash, modNano, err := copyFileWithMode(vaultAuth, runAuth, 0o600)
		if err != nil {
			return nil, fmt.Errorf("stage agy oauth: %w", err)
		}
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAuth,
			TargetPath:  vaultAuth,
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "agy",
			OrigHash:    hash,
			OrigModNano: modNano,
		})
	} else {
		// Still watch for new auth if user logs in interactively inside --edit-profile
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAuth,
			TargetPath:  vaultAuth,
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "agy",
		})
	}

	// Mount isolated runtime state at $HOME/.gemini/antigravity-cli
	layout.Mounts = append(layout.Mounts, SandboxMount{
		Src:      stateDir,
		Dst:      filepath.Join(ctx.RealHome, ".gemini", "antigravity-cli"),
		ReadOnly: false,
	})

	// Mount profile config dir ($HOME/.gemini/config): RO in agent mode, RW in --edit-profile
	layout.Mounts = append(layout.Mounts, SandboxMount{
		Src:      filepath.Join(ctx.ProfileDir, "config"),
		Dst:      filepath.Join(ctx.RealHome, ".gemini", "config"),
		ReadOnly: !ctx.EditProfile,
	})

	// Ensure host agy binary is mounted RO at its path
	if ctx.BinPath != "" {
		layout.Mounts = append(layout.Mounts, SandboxMount{
			Src:      ctx.BinPath,
			Dst:      ctx.BinPath,
			ReadOnly: true,
		})
	}

	return layout, nil
}

func buildAgyLaunchArgs(opts LaunchOpts) []string {
	args := []string{opts.BinPath}
	if opts.Resume {
		args = append(args, "--continue")
	}
	if strings.TrimSpace(opts.Task) != "" {
		args = append(args, "-i", opts.Task)
	}
	args = append(args, opts.ExtraArgs...)
	return args
}

func buildCodexSandboxLayout(ctx SandboxBuildCtx) (*SandboxLayout, error) {
	if err := initCodexProfileDir(ctx.ProfileDir); err != nil {
		return nil, err
	}
	stateDir := filepath.Join(ctx.SessionDir, "state", "codex")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	codexHome := filepath.Join(ctx.RealHome, ".codex")

	layout := &SandboxLayout{
		LaunchBin: ctx.BinPath,
		StateDir:  stateDir,
		ExtraEnv:  []string{"CODEX_HOME=" + codexHome},
	}

	// Copy config.toml into writable stateDir (avoid EBUSY on atomic rename)
	profCfg := filepath.Join(ctx.ProfileDir, "config.toml")
	runCfg := filepath.Join(stateDir, "config.toml")
	if hash, modNano, err := copyFileWithMode(profCfg, runCfg, 0o600); err == nil && ctx.EditProfile {
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runCfg,
			TargetPath:  profCfg,
			Mode:        0o600,
			OrigHash:    hash,
			OrigModNano: modNano,
		})
	}

	// Optional AGENTS.md
	profAgents := filepath.Join(ctx.ProfileDir, "AGENTS.md")
	runAgents := filepath.Join(stateDir, "AGENTS.md")
	if _, err := os.Stat(profAgents); err == nil {
		if hash, modNano, err := copyFileWithMode(profAgents, runAgents, 0o600); err == nil && ctx.EditProfile {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runAgents,
				TargetPath:  profAgents,
				Mode:        0o600,
				OrigHash:    hash,
				OrigModNano: modNano,
			})
		}
	} else if ctx.EditProfile {
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAgents,
			TargetPath:  profAgents,
			Mode:        0o600,
		})
	}

	// Copy single account OAuth auth.json into writable stateDir & register vault sync-back
	vaultAuth := filepath.Join(ctx.VaultPath, ".codex", "auth.json")
	runAuth := filepath.Join(stateDir, "auth.json")
	if _, err := os.Stat(vaultAuth); err == nil {
		hash, modNano, err := copyFileWithMode(vaultAuth, runAuth, 0o600)
		if err != nil {
			return nil, fmt.Errorf("stage codex oauth: %w", err)
		}
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAuth,
			TargetPath:  vaultAuth,
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "codex",
			OrigHash:    hash,
			OrigModNano: modNano,
		})
	} else {
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAuth,
			TargetPath:  vaultAuth,
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "codex",
		})
	}

	// Mount isolated runtime state at $HOME/.codex
	layout.Mounts = append(layout.Mounts, SandboxMount{
		Src:      stateDir,
		Dst:      codexHome,
		ReadOnly: false,
	})

	// Mount profile skills dir at $HOME/.codex/skills
	layout.Mounts = append(layout.Mounts, SandboxMount{
		Src:      filepath.Join(ctx.ProfileDir, "skills"),
		Dst:      filepath.Join(codexHome, "skills"),
		ReadOnly: !ctx.EditProfile,
	})

	if ctx.BinPath != "" {
		layout.Mounts = append(layout.Mounts, SandboxMount{
			Src:      ctx.BinPath,
			Dst:      ctx.BinPath,
			ReadOnly: true,
		})
	}

	return layout, nil
}

func buildCodexLaunchArgs(opts LaunchOpts) []string {
	args := []string{
		opts.BinPath,
		"--no-daemon",
		"-c", `cli_auth_credentials_store="file"`,
	}
	if opts.Resume {
		args = append(args, "resume", "--last")
		args = append(args, opts.ExtraArgs...)
		if strings.TrimSpace(opts.Task) != "" {
			args = append(args, opts.Task)
		}
		return args
	}
	args = append(args, opts.ExtraArgs...)
	if strings.TrimSpace(opts.Task) != "" {
		args = append(args, opts.Task)
	}
	return args
}

func extractAgyHandoffSummary(sessionStateDir string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = 4000
	}
	brainRoot := filepath.Join(sessionStateDir, "agy-cli", "brain")
	entries, err := os.ReadDir(brainRoot)
	if err != nil || len(entries) == 0 {
		return "", nil
	}

	type dirItem struct {
		path string
		mod  int64
	}
	var convDirs []dirItem
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		convDirs = append(convDirs, dirItem{
			path: filepath.Join(brainRoot, e.Name()),
			mod:  info.ModTime().UnixNano(),
		})
	}
	if len(convDirs) == 0 {
		return "", nil
	}
	sort.Slice(convDirs, func(i, j int) bool { return convDirs[i].mod > convDirs[j].mod })
	latest := convDirs[0].path

	var parts []string

	// Collect markdown artifacts (plans/notes) if present
	if files, err := os.ReadDir(latest); err == nil {
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".md") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(latest, f.Name()))
			if err != nil || len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			snippet := strings.TrimSpace(string(raw))
			if len(snippet) > 1200 {
				snippet = snippet[:1200] + "\n..."
			}
			parts = append(parts, fmt.Sprintf("### Artifact: %s\n%s", f.Name(), snippet))
		}
	}

	// Extract recent turns from transcript.jsonl
	transcriptPath := filepath.Join(latest, ".system_generated", "logs", "transcript.jsonl")
	if tail := readJSONLTailSummary(transcriptPath, 16, maxChars/2); tail != "" {
		parts = append(parts, "### Recent AGY transcript\n"+tail)
	}

	joined := strings.Join(parts, "\n\n")
	if len(joined) > maxChars {
		joined = joined[len(joined)-maxChars:]
	}
	return joined, nil
}

func extractCodexHandoffSummary(sessionStateDir string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = 4000
	}
	codexRoot := filepath.Join(sessionStateDir, "codex")
	var newestPath string
	var newestMod int64

	_ = filepath.Walk(codexRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(info.Name()), ".jsonl") {
			if info.ModTime().UnixNano() > newestMod {
				newestMod = info.ModTime().UnixNano()
				newestPath = path
			}
		}
		return nil
	})
	if newestPath == "" {
		return "", nil
	}
	tail := readJSONLTailSummary(newestPath, 20, maxChars)
	if tail == "" {
		return "", nil
	}
	return "### Recent Codex rollout\n" + tail, nil
}

func readJSONLTailSummary(path string, maxEntries int, maxChars int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			continue
		}
		entry := summarizeTranscriptObj(obj)
		if entry != "" {
			lines = append(lines, entry)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxEntries {
		lines = lines[len(lines)-maxEntries:]
	}
	out := strings.Join(lines, "\n")
	if maxChars > 0 && len(out) > maxChars {
		out = out[len(out)-maxChars:]
	}
	return out
}

func summarizeTranscriptObj(obj map[string]any) string {
	role, _ := obj["role"].(string)
	typ, _ := obj["type"].(string)
	label := role
	if label == "" {
		label = typ
	}

	var text string
	for _, key := range []string{"text", "content", "message", "summary"} {
		if s, ok := obj[key].(string); ok && strings.TrimSpace(s) != "" {
			text = strings.TrimSpace(s)
			break
		}
	}
	if text == "" {
		if payload, ok := obj["payload"].(map[string]any); ok {
			if pRole, ok := payload["role"].(string); ok && pRole != "" {
				label = pRole
			}
			if s, ok := payload["message"].(string); ok && strings.TrimSpace(s) != "" {
				text = strings.TrimSpace(s)
			} else if content, ok := payload["content"].([]any); ok {
				var chunks []string
				for _, item := range content {
					if m, ok := item.(map[string]any); ok {
						if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
							chunks = append(chunks, strings.TrimSpace(t))
						}
					}
				}
				text = strings.Join(chunks, " ")
			}
		}
	}
	if text == "" {
		return ""
	}
	text = strings.ReplaceAll(text, "\n", " ")
	if len(text) > 280 {
		text = text[:280] + "..."
	}
	if label == "" {
		return "- " + text
	}
	return fmt.Sprintf("- [%s] %s", label, text)
}

func copyReaderLimited(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}
