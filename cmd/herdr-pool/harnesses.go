package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

type SandboxMount struct {
	Src      string
	Dst      string
	ReadOnly bool
	Try      bool
}

type SyncFileSpec struct {
	SandboxPath         string // Host path inside session state dir
	TargetPath          string // Vault or profile file path on host
	Mode                os.FileMode
	IsOAuth             bool
	Harness             string
	OrigHash            string
	OrigModNano         int64
	TransformBeforeSync func(raw []byte) ([]byte, error)
}

type SandboxLayout struct {
	TmpfsDirs            []string
	Mounts               []SandboxMount
	ExtraEnv             []string
	SyncFiles            []SyncFileSpec
	LaunchBin            string // Path to binary inside sandbox
	StateDir             string
	IsOrchestrator       bool
	GPUAccess            bool
	PrivateEnvFD         bool
	ExternalBrowserBlock *externalBrowserBlock
}

type SandboxBuildCtx struct {
	OpencodeAPIProvider   apiKeyProvider
	OpencodeAPIModel      ModelInfoSnap
	CommandCode           *commandCodeRuntime
	Zcode                 *zcodeRuntime
	RealHome              string
	ProfileDir            string
	SystemPrompt          string
	VaultPath             string
	SessionDir            string
	OrchestratorStateRoot string
	ProfileStateRoot      string
	EditProfile           bool
	Autonomous            bool
	Model                 string
	Effort                string
	AllowedModels         []string
	BinPath               string
	TrustedPaths          []string
	HindsightBankID       string
	DisableHindsight      bool
	NetworkMode           string
}

// Workers retain their per-run state. Orchestrators and interactive profile tabs
// reuse their runtime directories, but never start with the previous launch's
// staged credentials or profile files (including when the new account has no vault file yet).
func (ctx SandboxBuildCtx) runtimeStateDir(name string, restage ...string) (string, error) {
	dir := filepath.Join(ctx.SessionDir, "state", name)
	if ctx.OrchestratorStateRoot != "" {
		dir = filepath.Join(ctx.OrchestratorStateRoot, name)
	} else if ctx.ProfileStateRoot != "" {
		dir = filepath.Join(ctx.ProfileStateRoot, name)
	}
	for _, rel := range restage {
		if err := os.Remove(filepath.Join(dir, rel)); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("clear previous launch's %s: %w", rel, err)
		}
	}
	return dir, nil
}

type LaunchOpts struct {
	BinPath        string
	NativeSession  string
	Resume         bool
	EditProfile    bool
	Autonomous     bool
	InteractiveTTY bool
	Model          string
	Effort         string
	SystemPrompt   string
	Task           string
	ExtraArgs      []string
	// OpencodeWarm starts a private OpenCode server, waits for the pinned
	// model, then points the interactive TUI at it. Scoped to registered
	// OpenAI-compatible providers whose catalog loads after the TUI starts.
	OpencodeWarm bool
}

type HarnessSpec struct {
	Meta                       HarnessMeta
	DefaultBin                 string
	RequireHTTPProxyBridge     bool
	APIDomains                 []string
	UsePlanTierForSorting      bool
	PlanTierRanks              map[string]int
	SupportsCrossAccountResume bool
	VaultAuthRelPath           string
	NormalizeOAuth             func(raw []byte) ([]byte, string, error)
	InitProfileDir             func(profileDir string) error
	ReadProfileModel           func(profileDir string) (model string, effort string)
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
	"promax":     65,
	"enterprise": 70,
}

var zcodePlanTierRanks = map[string]int{
	"free": 10,
	"lite": 20,
	"pro":  40,
	"max":  60,
}

var kimiPlanTierRanks = map[string]int{
	"free":         10,
	"basic":        20,
	"intermediate": 35,
	"advanced":     50,
	"pro":          60,
	"max":          75,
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
		ReadProfileModel:           readAgyProfileModel,
		BuildSandboxLayout:         buildAgySandboxLayout,
		BuildLaunchArgs:            buildAgyLaunchArgs,
		ExtractHandoffSummary:      extractAgyHandoffSummary,
	},
	{
		Meta:                       HarnessMeta{ID: "codex", Label: "CODEX", Prefix: "CODEX", InputKind: "callback_url"},
		DefaultBin:                 "codex",
		RequireHTTPProxyBridge:     true,
		APIDomains:                 []string{"openai.com", "chatgpt.com", "oaistatic.com", "oaiusercontent.com", "auth0.com"},
		UsePlanTierForSorting:      true,
		PlanTierRanks:              codexPlanTierRanks,
		SupportsCrossAccountResume: true,
		VaultAuthRelPath:           filepath.Join(".codex", "auth.json"),
		NormalizeOAuth:             normalizeCodexOAuth,
		InitProfileDir:             initCodexProfileDir,
		ReadProfileModel:           readCodexProfileModel,
		BuildSandboxLayout:         buildCodexSandboxLayout,
		BuildLaunchArgs:            buildCodexLaunchArgs,
		ExtractHandoffSummary:      extractCodexHandoffSummary,
	},
	{
		Meta:                       HarnessMeta{ID: "zcode", Label: "ZCODE", Prefix: "ZCODE", InputKind: "api_key"},
		DefaultBin:                 "zcode",
		RequireHTTPProxyBridge:     true,
		APIDomains:                 []string{"z.ai", "bigmodel.cn", "zhipuai.cn"},
		UsePlanTierForSorting:      true,
		PlanTierRanks:              zcodePlanTierRanks,
		SupportsCrossAccountResume: false,
		VaultAuthRelPath:           filepath.Join(".zcode", "cli", "config.json"),
		NormalizeOAuth:             normalizeZcodeOAuth,
		InitProfileDir:             initZcodeProfileDir,
		ReadProfileModel:           readZcodeProfileModel,
		BuildSandboxLayout:         buildZcodeSandboxLayout,
		BuildLaunchArgs:            buildZcodeLaunchArgs,
		ExtractHandoffSummary:      extractZcodeHandoffSummary,
	},
	{
		Meta:                   HarnessMeta{ID: "opencode", Label: "OPENCODE", Prefix: "OPENCODE", InputKind: "api_key"},
		DefaultBin:             "opencode",
		RequireHTTPProxyBridge: true,
		APIDomains:             []string{"opencode.ai", "anthropic.com", "openai.com", "googleapis.com", "openrouter.ai", "z.ai", "kimi.com", "moonshot.ai"},
		UsePlanTierForSorting:  false,
		// Newer OpenCode versions can keep auth in the same store as sessions.
		// Never reuse that store under a different account.
		SupportsCrossAccountResume: false,
		VaultAuthRelPath:           filepath.Join(".local", "share", "opencode", "auth.json"),
		NormalizeOAuth:             normalizeOpencodeOAuth,
		InitProfileDir:             initOpencodeProfileDir,
		ReadProfileModel:           readOpencodeProfileModel,
		BuildSandboxLayout:         buildOpencodeSandboxLayout,
		BuildLaunchArgs:            buildOpencodeLaunchArgs,
		ExtractHandoffSummary:      extractOpencodeHandoffSummary,
	},
	{
		Meta:                       HarnessMeta{ID: "kimi", Label: "KIMI", Prefix: "KIMI", InputKind: "device_code"},
		DefaultBin:                 "kimi",
		RequireHTTPProxyBridge:     true,
		APIDomains:                 []string{"kimi.com", "kimi.ai", "moonshot.ai", "moonshot.cn"},
		UsePlanTierForSorting:      true,
		PlanTierRanks:              kimiPlanTierRanks,
		SupportsCrossAccountResume: true,
		VaultAuthRelPath:           filepath.Join(".kimi-code", "credentials", "kimi-code.json"),
		NormalizeOAuth:             normalizeKimiOAuth,
		InitProfileDir:             initKimiProfileDir,
		ReadProfileModel:           readKimiProfileModel,
		BuildSandboxLayout:         buildKimiSandboxLayout,
		BuildLaunchArgs:            buildKimiLaunchArgs,
		ExtractHandoffSummary:      extractKimiHandoffSummary,
	},
}

func supportedHarnessIDs() string {
	ids := make([]string, 0, len(harnessSpecs))
	for _, s := range harnessSpecs {
		ids = append(ids, s.Meta.ID)
	}
	return strings.Join(ids, ", ")
}

func supportedHarnessPipe() string {
	ids := make([]string, 0, len(harnessSpecs))
	for _, s := range harnessSpecs {
		ids = append(ids, s.Meta.ID)
	}
	return strings.Join(ids, "|")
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

func readAgyProfileModel(profileDir string) (string, string) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "settings.json"))
	if err != nil {
		return "", ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return "", ""
	}
	model, _ := obj["model"].(string)
	effort, _ := obj["effort"].(string)
	if effort == "" {
		effort, _ = obj["reasoningEffort"].(string)
	}
	return strings.TrimSpace(model), strings.TrimSpace(effort)
}

func readCodexProfileModel(profileDir string) (string, string) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "config.toml"))
	if err != nil {
		return "", ""
	}
	var model, effort string
	inSection := false
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "[") {
			inSection = true
			continue
		}
		if inSection {
			continue
		}
		eq := strings.IndexByte(t, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(t[:eq])
		val := strings.TrimSpace(t[eq+1:])
		if idx := strings.Index(val, " #"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		val = strings.Trim(val, `"'`)
		switch key {
		case "model":
			model = val
		case "model_reasoning_effort":
			effort = val
		}
	}
	return model, effort
}

func injectAgyTrustedWorkspaces(settingsPath string, paths []string) {
	cleaned := cleanPathList(paths)
	if len(cleaned) == 0 {
		return
	}
	obj := map[string]any{}
	if raw, err := os.ReadFile(settingsPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &obj)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	seen := map[string]bool{}
	var merged []string
	if arr, ok := obj["trustedWorkspaces"].([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				c := filepath.Clean(s)
				if !seen[c] {
					seen[c] = true
					merged = append(merged, c)
				}
			}
		}
	}
	for _, p := range cleaned {
		if !seen[p] {
			seen[p] = true
			merged = append(merged, p)
		}
	}
	obj["trustedWorkspaces"] = merged
	if b, err := json.MarshalIndent(obj, "", "  "); err == nil {
		_ = os.WriteFile(settingsPath, append(b, '\n'), 0o600)
	}
}

// Update the same parsed TOML that will receive the project MCP URL.
// Comparing table names as text would duplicate single-quoted or inline projects.
func injectCodexTrustedProjects(config map[string]any, paths []string) bool {
	changed := false
	if _, ok := config["tui"]; !ok {
		config["tui"] = map[string]any{"screen_reader_detection_done": true}
		changed = true
	}
	projects, _ := config["projects"].(map[string]any)
	for _, path := range cleanPathList(paths) {
		if _, ok := projects[path]; ok {
			continue
		}
		if projects == nil {
			projects = map[string]any{}
			config["projects"] = projects
		}
		projects[path] = map[string]any{"trust_level": "trusted"}
		changed = true
	}
	return changed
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

const (
	injectedPromptStartMarker = "<!-- herdr-pool:profile-system-prompt:start -->"
	injectedPromptEndMarker   = "<!-- herdr-pool:profile-system-prompt:end -->"
)

func buildInjectedPromptBlock(prompt string) string {
	p := strings.TrimSpace(prompt)
	if p == "" {
		return ""
	}
	return injectedPromptStartMarker + "\n" + p + "\n" + injectedPromptEndMarker
}

func stripInjectedProfilePrompt(raw []byte) ([]byte, error) {
	s := string(raw)
	for {
		start := strings.Index(s, injectedPromptStartMarker)
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], injectedPromptEndMarker)
		if end < 0 {
			s = s[:start]
			break
		}
		endIdx := start + end + len(injectedPromptEndMarker)
		s = strings.TrimSpace(s[:start]) + "\n\n" + strings.TrimSpace(s[endIdx:])
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return []byte{}, nil
	}
	return []byte(s + "\n"), nil
}

func stageAgentsPromptFile(profAgents, runAgents, systemPrompt string, editProfile bool) (*SyncFileSpec, error) {
	prompt := strings.TrimSpace(systemPrompt)
	origRaw, origErr := os.ReadFile(profAgents)
	if origErr != nil && !os.IsNotExist(origErr) {
		return nil, origErr
	}
	hasProf := origErr == nil

	if prompt == "" {
		if hasProf {
			hash, modNano, err := copyFileWithMode(profAgents, runAgents, 0o600)
			if err != nil {
				return nil, err
			}
			if editProfile {
				return &SyncFileSpec{
					SandboxPath: runAgents,
					TargetPath:  profAgents,
					Mode:        0o600,
					OrigHash:    hash,
					OrigModNano: modNano,
				}, nil
			}
		} else if editProfile {
			return &SyncFileSpec{
				SandboxPath: runAgents,
				TargetPath:  profAgents,
				Mode:        0o600,
			}, nil
		}
		return nil, nil
	}

	var existingBody string
	if hasProf {
		if cleaned, err := stripInjectedProfilePrompt(origRaw); err == nil {
			existingBody = strings.TrimSpace(string(cleaned))
		}
	}
	block := buildInjectedPromptBlock(prompt)
	var content string
	if existingBody != "" {
		content = block + "\n\n" + existingBody + "\n"
	} else {
		content = block + "\n"
	}
	if err := os.MkdirAll(filepath.Dir(runAgents), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(runAgents, []byte(content), 0o600); err != nil {
		return nil, err
	}
	if editProfile {
		hash, modNano, _ := fileSHA256AndMod(runAgents)
		return &SyncFileSpec{
			SandboxPath:         runAgents,
			TargetPath:          profAgents,
			Mode:                0o600,
			OrigHash:            hash,
			OrigModNano:         modNano,
			TransformBeforeSync: stripInjectedProfilePrompt,
		}, nil
	}
	return nil, nil
}

func encodeTOMLBasicString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

func buildAgySandboxLayout(ctx SandboxBuildCtx) (*SandboxLayout, error) {
	if err := initAgyProfileDir(ctx.ProfileDir); err != nil {
		return nil, err
	}
	previousConfig := readOrchestratorConfig(ctx.OrchestratorStateRoot, "agy")
	stateDir, err := ctx.runtimeStateDir("agy-cli", "antigravity-oauth-token", "antigravity-oauth-token-unified", "antigravity-oauth-token-unified-session")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}

	layout := &SandboxLayout{
		LaunchBin: ctx.BinPath,
		StateDir:  stateDir,
	}

	// Pre-seed AGY onboarding cache for fresh sandbox sessions so workers never block on the color-scheme wizard
	onboardingPath := filepath.Join(stateDir, "cache", "onboarding.json")
	_ = writeIfMissing(onboardingPath, []byte("{\n  \"consumerOnboardingComplete\": true,\n  \"enterpriseOnboardingComplete\": false,\n  \"onboardingComplete\": true\n}\n"), 0o600)

	// Copy settings.json into writable stateDir (avoid EBUSY on atomic rename)
	profSettings := filepath.Join(ctx.ProfileDir, "settings.json")
	runSettings := filepath.Join(stateDir, "settings.json")
	if _, _, err := stageModelConfig(profSettings, runSettings, "agy", previousConfig); err != nil {
		return nil, fmt.Errorf("stage agy settings: %w", err)
	} else {
		// Pre-trust the active Space / worktree so AGY never blocks on workspace trust prompts
		injectAgyTrustedWorkspaces(runSettings, ctx.TrustedPaths)
		if ctx.EditProfile {
			if hash, modNano, ok := fileSHA256AndMod(runSettings); ok {
				layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
					SandboxPath: runSettings,
					TargetPath:  profSettings,
					Mode:        0o600,
					OrigHash:    hash,
					OrigModNano: modNano,
				})
			}
		}
	}

	// Copy single account OAuth token(s) into writable stateDir & register vault sync-back.
	// AGY 1.5.30+ stores OAuth in antigravity-oauth-token-unified (+ empty
	// antigravity-oauth-token-unified-session marker); older versions use antigravity-oauth-token.
	vaultAgyDir := filepath.Join(ctx.VaultPath, ".gemini", "antigravity-cli")
	vaultUnified := filepath.Join(vaultAgyDir, "antigravity-oauth-token-unified")
	runUnified := filepath.Join(stateDir, "antigravity-oauth-token-unified")
	vaultUnifiedSess := filepath.Join(vaultAgyDir, "antigravity-oauth-token-unified-session")
	runUnifiedSess := filepath.Join(stateDir, "antigravity-oauth-token-unified-session")
	vaultAuth := filepath.Join(vaultAgyDir, "antigravity-oauth-token")
	runAuth := filepath.Join(stateDir, "antigravity-oauth-token")

	stagedAny := false
	if _, err := os.Stat(vaultUnified); err == nil {
		hash, modNano, err := copyFileWithMode(vaultUnified, runUnified, 0o600)
		if err != nil {
			return nil, fmt.Errorf("stage agy unified oauth: %w", err)
		}
		stagedAny = true
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runUnified,
			TargetPath:  vaultUnified,
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "agy",
			OrigHash:    hash,
			OrigModNano: modNano,
		})
		if _, serr := os.Stat(vaultUnifiedSess); serr == nil {
			_, _, _ = copyFileWithMode(vaultUnifiedSess, runUnifiedSess, 0o600)
		} else {
			_ = os.WriteFile(runUnifiedSess, nil, 0o600)
		}
	}
	if _, err := os.Stat(vaultAuth); err == nil {
		hash, modNano, err := copyFileWithMode(vaultAuth, runAuth, 0o600)
		if err != nil {
			return nil, fmt.Errorf("stage agy oauth: %w", err)
		}
		stagedAny = true
		layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
			SandboxPath: runAuth,
			TargetPath:  vaultAuth,
			Mode:        0o600,
			IsOAuth:     true,
			Harness:     "agy",
			OrigHash:    hash,
			OrigModNano: modNano,
		})
	}
	if !stagedAny {
		// Still watch for new auth if user logs in interactively inside --edit-profile
		layout.SyncFiles = append(layout.SyncFiles,
			SyncFileSpec{
				SandboxPath: runUnified,
				TargetPath:  vaultUnified,
				Mode:        0o600,
				IsOAuth:     true,
				Harness:     "agy",
			},
			SyncFileSpec{
				SandboxPath: runAuth,
				TargetPath:  vaultAuth,
				Mode:        0o600,
				IsOAuth:     true,
				Harness:     "agy",
			},
		)
	}

	// Mount isolated runtime state at $HOME/.gemini/antigravity-cli
	layout.Mounts = append(layout.Mounts, SandboxMount{
		Src:      stateDir,
		Dst:      filepath.Join(ctx.RealHome, ".gemini", "antigravity-cli"),
		ReadOnly: false,
	})

	// Stage writable $HOME/.gemini/config so AGY CLI 1.5+ can create runtime projects/
	// without hitting EROFS, while keeping profile skills RO (or RW in --edit-profile).
	profConfigDir := filepath.Join(ctx.ProfileDir, "config")
	agyConfigDst := filepath.Join(ctx.RealHome, ".gemini", "config")
	if ctx.EditProfile {
		layout.Mounts = append(layout.Mounts, SandboxMount{
			Src:      profConfigDir,
			Dst:      agyConfigDst,
			ReadOnly: false,
		})
	} else {
		cfgStateDir := filepath.Join(ctx.SessionDir, "state", "agy-config")
		if err := os.MkdirAll(filepath.Join(cfgStateDir, "projects"), 0o700); err != nil {
			return nil, fmt.Errorf("create agy config state dir: %w", err)
		}
		var childMounts []SandboxMount
		if entries, rerr := os.ReadDir(profConfigDir); rerr == nil {
			for _, ent := range entries {
				name := ent.Name()
				srcPath := filepath.Join(profConfigDir, name)
				if ent.IsDir() {
					if name == "projects" {
						continue
					}
					childMounts = append(childMounts, SandboxMount{
						Src:      srcPath,
						Dst:      filepath.Join(agyConfigDst, name),
						ReadOnly: true,
					})
					continue
				}
				if _, _, err := copyFileWithMode(srcPath, filepath.Join(cfgStateDir, name), 0o600); err != nil && name == "mcp_config.json" {
					return nil, fmt.Errorf("stage agy MCP config: %w", err)
				}
			}
		}
		if err := ctx.stageMCPConfig("agy", filepath.Join(cfgStateDir, "mcp_config.json")); err != nil {
			return nil, err
		}
		layout.Mounts = append(layout.Mounts, SandboxMount{
			Src:      cfgStateDir,
			Dst:      agyConfigDst,
			ReadOnly: false,
		})
		layout.Mounts = append(layout.Mounts, childMounts...)
	}

	if ctx.OrchestratorStateRoot != "" {
		projects := filepath.Join(ctx.OrchestratorStateRoot, "agy-projects")
		if err := os.MkdirAll(projects, 0o700); err != nil {
			return nil, err
		}
		layout.Mounts = append(layout.Mounts, SandboxMount{
			Src: projects, Dst: filepath.Join(agyConfigDst, "projects"),
		})
	}

	// Inject profile system prompt as standalone always-on global rule ($HOME/.gemini/GEMINI.md)
	if prompt := strings.TrimSpace(ctx.SystemPrompt); prompt != "" {
		promptPath := filepath.Join(ctx.SessionDir, "state", "agy-profile-prompt.md")
		if err := os.WriteFile(promptPath, []byte(prompt+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("stage agy system prompt: %w", err)
		}
		layout.Mounts = append(layout.Mounts, SandboxMount{
			Src:      promptPath,
			Dst:      filepath.Join(ctx.RealHome, ".gemini", "GEMINI.md"),
			ReadOnly: true,
		})
	}

	layout.Mounts = mountBinaryAndResolvedTarget(layout.Mounts, ctx.BinPath, ctx.RealHome)

	return layout, nil
}

func buildAgyLaunchArgs(opts LaunchOpts) []string {
	args := []string{opts.BinPath}
	if opts.Autonomous {
		args = append(args, "--dangerously-skip-permissions")
	}
	if strings.TrimSpace(opts.Model) != "" {
		args = append(args, "--model", strings.TrimSpace(opts.Model))
	}
	if effort := strings.TrimSpace(opts.Effort); effort != "" {
		args = append(args, "--effort", effort)
	}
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
	previousConfig := readOrchestratorConfig(ctx.OrchestratorStateRoot, "codex")
	stateDir, err := ctx.runtimeStateDir("codex", "AGENTS.md", "auth.json")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	if err := sanitizeCodexCrossAccountState(stateDir); err != nil {
		return nil, fmt.Errorf("sanitize codex cross-account state: %w", err)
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
	if hash, modNano, err := stageModelConfig(profCfg, runCfg, "codex", previousConfig); err != nil {
		return nil, fmt.Errorf("stage codex config: %w", err)
	} else {
		if ctx.EditProfile {
			layout.SyncFiles = append(layout.SyncFiles, SyncFileSpec{
				SandboxPath: runCfg,
				TargetPath:  profCfg,
				Mode:        0o600,
				OrigHash:    hash,
				OrigModNano: modNano,
			})
		} else if err := ctx.stageMCPConfig("codex", runCfg); err != nil {
			return nil, err
		}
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

	layout.Mounts = mountBinaryAndResolvedTarget(layout.Mounts, ctx.BinPath, ctx.RealHome)

	return layout, nil
}

func isRegularNonSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func isSQLiteFile(path string) bool {
	if !isRegularNonSymlink(path) {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [16]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	return string(hdr[:]) == "SQLite format 3\x00"
}

func runSQLite(ctx context.Context, dbPath, query string) (string, error) {
	if sqlite, err := exec.LookPath("sqlite3"); err == nil {
		cmd := exec.CommandContext(ctx, sqlite, "-batch", "-cmd", ".timeout 5000", dbPath, query)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("sqlite3: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return string(out), nil
	}
	py := opencodePython
	if _, err := exec.LookPath(py); err != nil {
		py, err = exec.LookPath("python3")
		if err != nil {
			return "", fmt.Errorf("neither sqlite3 nor python3 found to update %s", dbPath)
		}
	}
	const pyScript = `import sqlite3, sys
conn = sqlite3.connect(sys.argv[1], timeout=5)
try:
    cur = conn.execute(sys.argv[2])
    if cur.description is not None:
        for row in cur.fetchall():
            print("|".join("" if v is None else str(v) for v in row))
    else:
        conn.commit()
finally:
    conn.close()`
	cmd := exec.CommandContext(ctx, py, "-I", "-c", pyScript, dbPath, query)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("python3 sqlite3: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// sanitizeCodexCrossAccountState clears account scoping from both Codex 0.179+
// rollout JSONL headers (canonical source for /resume) and state_5.sqlite threads
// so a different Codex account can list and resume sessions in the same state dir.
func sanitizeCodexCrossAccountState(stateDir string) error {
	sessionsDir := filepath.Join(stateDir, "sessions")
	if info, err := os.Lstat(sessionsDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		err := filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			// Never follow symlinks (files or directories).
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
				return nil
			}
			return sanitizeCodexRolloutFile(path)
		})
		if err != nil {
			return fmt.Errorf("sanitize codex rollout sessions: %w", err)
		}
	}

	dbPath := filepath.Join(stateDir, "state_5.sqlite")
	if isSQLiteFile(dbPath) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := runSQLite(ctx, dbPath, "PRAGMA table_info(threads);")
		if err != nil {
			return fmt.Errorf("inspect codex state_5.sqlite threads schema: %w", err)
		}
		cols := map[string]bool{}
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			parts := strings.Split(line, "|")
			if len(parts) >= 2 {
				cols[strings.TrimSpace(parts[1])] = true
			}
		}
		var sets, conds []string
		for _, col := range []string{"creator_account_id", "creator_user_id"} {
			if cols[col] {
				sets = append(sets, col+" = NULL")
				conds = append(conds, col+" IS NOT NULL")
			}
		}
		if len(sets) > 0 {
			q := fmt.Sprintf("UPDATE threads SET %s WHERE %s;", strings.Join(sets, ", "), strings.Join(conds, " OR "))
			if _, err := runSQLite(ctx, dbPath, q); err != nil {
				return fmt.Errorf("clear codex threads creator columns: %w", err)
			}
		}
	}
	return nil
}

func sanitizeCodexRolloutFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return nil
		}
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	firstLine, readErr := reader.ReadBytes('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return readErr
	}
	if len(firstLine) == 0 {
		return nil
	}
	// Fast path: avoid JSON parsing and rewrites when line 1 has no scoping keys.
	if !bytes.Contains(firstLine, []byte("creator_")) && !bytes.Contains(firstLine, []byte("account_scoped")) {
		return nil
	}

	var obj map[string]any
	if err := json.Unmarshal(bytes.TrimRight(firstLine, "\r\n"), &obj); err != nil || obj == nil {
		return nil
	}
	if typ, _ := obj["type"].(string); typ != "session_meta" {
		return nil
	}
	payload, ok := obj["payload"].(map[string]any)
	if !ok || payload == nil {
		return nil
	}
	_, hasCreatorUser := payload["creator_user_id"]
	_, hasCreatorAccount := payload["creator_account_id"]
	acctScoped, hasAcctScoped := payload["account_scoped"]
	needsAcctScopedUpdate := hasAcctScoped && acctScoped != false
	if !hasCreatorUser && !hasCreatorAccount && !needsAcctScopedUpdate {
		return nil
	}

	payload["account_scoped"] = false
	delete(payload, "creator_user_id")
	delete(payload, "creator_account_id")

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".rollout-sanitize-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		cleanup()
		return err
	}
	if readErr == nil {
		if _, err := io.Copy(tmp, reader); err != nil {
			cleanup()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = f.Close()
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func buildCodexLaunchArgs(opts LaunchOpts) []string {
	args := []string{
		opts.BinPath,
		"--no-daemon",
		"-c", `cli_auth_credentials_store="file"`,
	}
	if prompt := strings.TrimSpace(opts.SystemPrompt); prompt != "" {
		args = append(args, "-c", "developer_instructions="+encodeTOMLBasicString(prompt))
	}
	if opts.Autonomous {
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	}
	if strings.TrimSpace(opts.Model) != "" {
		args = append(args, "-m", strings.TrimSpace(opts.Model))
	}
	if eff := strings.TrimSpace(opts.Effort); eff != "" {
		args = append(args, "-c", "model_reasoning_effort="+encodeTOMLBasicString(eff))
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
	newestPath := findNewestMatchingFile(filepath.Join(sessionStateDir, "codex", "sessions"), ".jsonl")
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
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, more, err := reader.ReadLine()
		if err != nil {
			break
		}
		if more {
			// Skip oversized records (usually tool output) without losing
			// the following events or allocating their payloads.
			for more && err == nil {
				_, more, err = reader.ReadLine()
			}
			continue
		}
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		entry := summarizeTranscriptObj(obj)
		if entry != "" {
			if len(lines) == maxEntries {
				copy(lines, lines[1:])
				lines = lines[:len(lines)-1]
			}
			lines = append(lines, entry)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	out := strings.Join(lines, "\n")
	if maxChars > 0 && len(out) > maxChars {
		if i := strings.IndexByte(out[len(out)-maxChars:], '\n'); i >= 0 {
			out = out[len(out)-maxChars+i+1:]
		} else {
			out = truncateRunes(out, maxChars)
		}
	}
	return out
}

func summarizeTranscriptObj(obj map[string]any) string {
	role, _ := obj["role"].(string)
	typ, _ := obj["type"].(string)
	if typ == "response_item" || typ == "event_msg" {
		payload, _ := obj["payload"].(map[string]any)
		kind, _ := payload["type"].(string)
		switch kind {
		case "message":
			if payload["role"] != "assistant" {
				return ""
			}
		case "plan_update":
			return summarizeSavedPlan(payload)
		case "function_call":
			if payload["name"] != "update_plan" {
				return ""
			}
			args, _ := payload["arguments"].(string)
			var plan map[string]any
			if json.Unmarshal([]byte(args), &plan) != nil {
				return ""
			}
			return summarizeSavedPlan(plan)
		case "agent_message", "error":
		default:
			return ""
		}
	}
	if role == "system" || role == "developer" || role == "tool" || typ == "reasoning" {
		return ""
	}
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
	text = truncateRunes(text, 600)
	if label == "" {
		return "- " + text
	}
	return fmt.Sprintf("- [%s] %s", label, text)
}

func summarizeSavedPlan(plan map[string]any) string {
	items, _ := plan["plan"].([]any)
	var steps []string
	for _, item := range items {
		step, ok := item.(map[string]any)
		if !ok {
			continue
		}
		text, _ := step["step"].(string)
		if text = strings.Join(strings.Fields(text), " "); text == "" {
			continue
		}
		status, _ := step["status"].(string)
		if status == "pending" || status == "in_progress" || status == "completed" {
			text = status + ": " + text
		}
		steps = append(steps, truncateRunes(text, 160))
	}
	if len(steps) == 0 {
		return ""
	}
	return "- [saved plan] " + truncateRunes(strings.Join(steps, " | "), 900)
}

func truncateRunes(text string, limit int) string {
	for i := range text {
		if limit == 0 {
			return text[:i] + "..."
		}
		limit--
	}
	return text
}

func copyReaderLimited(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}
