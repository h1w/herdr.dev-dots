package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"herdr-pool/internal/hindroute"
	"herdr-pool/shared/commandcode"
)

type RouterSettings struct {
	EnableOpencodeGo  *bool    `json:"enable_opencode_go,omitempty"`
	EnableOpencodeZen *bool    `json:"enable_opencode_zen,omitempty"`
	EnableOpenRouter  *bool    `json:"enable_openrouter,omitempty"`
	ChatModels        []string `json:"chat_models,omitempty"`
	EmbeddingModels   []string `json:"embedding_models,omitempty"`
}

func boolDefaultTrue(b *bool) bool {
	if b == nil {
		return true
	}
	return *b
}

func (p Paths) RouterSettingsFile() string {
	return filepath.Join(p.ConfigDir, "opencode-router.json")
}

func loadRouterSettings(p Paths) (RouterSettings, error) {
	raw, err := os.ReadFile(p.RouterSettingsFile())
	if errors.Is(err, os.ErrNotExist) {
		return RouterSettings{}, nil
	}
	if err != nil {
		return RouterSettings{}, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return RouterSettings{}, nil
	}
	var rs RouterSettings
	if err := json.Unmarshal(trimmed, &rs); err != nil {
		return RouterSettings{}, fmt.Errorf("parse opencode-router.json: %w", err)
	}
	return rs, nil
}

func saveRouterSettings(p Paths, rs RouterSettings) error {
	b, err := json.MarshalIndent(rs, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := p.RouterSettingsFile()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, dst)
}

func parseDotEnvFile(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "export ") {
			t = strings.TrimSpace(strings.TrimPrefix(t, "export "))
		}
		eq := strings.IndexByte(t, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(t[:eq])
		if k != "" {
			out[k] = routerDotEnvValue(strings.TrimSpace(t[eq+1:]))
		}
	}
	return out
}

func routerDotEnvValue(raw string) string {
	if raw == "" {
		return ""
	}
	quote := raw[0]
	if quote == '\'' || quote == '"' {
		for i := 1; i < len(raw); i++ {
			if quote == '"' && raw[i] == '\\' {
				i++
				continue
			}
			if raw[i] == quote {
				if quote == '"' {
					if value, err := strconv.Unquote(raw[:i+1]); err == nil {
						return value
					}
				}
				return raw[1:i]
			}
		}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
			return strings.TrimSpace(raw[:i])
		}
	}
	return raw
}

func defaultHindsightEnvPath() string {
	var helpers []string
	if home, err := os.UserHomeDir(); err == nil {
		helpers = append(helpers, filepath.Join(home, ".local", "bin", "herdr-hindsight"))
	}
	if helper, err := exec.LookPath("herdr-hindsight"); err == nil {
		helpers = append(helpers, helper)
	}
	for _, helper := range helpers {
		if resolved, err := filepath.EvalSymlinks(helper); err == nil && filepath.Base(filepath.Dir(resolved)) == "scripts" {
			repoDir := filepath.Dir(filepath.Dir(resolved))
			return filepath.Join(repoDir, "compose", "hindsight", ".env")
		}
	}
	return ""
}

func detectEnvLLMConfig(envPath string) (configured bool, provider string, model string, detail string) {
	return detectEnvLLMConfigValues(routerRuntimeEnv(envPath))
}

func detectEnvLLMConfigValues(vals map[string]string) (configured bool, provider string, model string, detail string) {
	if len(vals) == 0 {
		return false, "", "", ""
	}
	prov := strings.TrimSpace(vals["HINDSIGHT_API_LLM_PROVIDER"])
	mod := strings.TrimSpace(vals["HINDSIGHT_API_LLM_MODEL"])
	key := strings.TrimSpace(vals["HINDSIGHT_API_LLM_API_KEY"])
	baseURL := strings.TrimSpace(vals["HINDSIGHT_API_LLM_BASE_URL"])

	isRouterURL := baseURL == "" || strings.Contains(baseURL, ":8787") || strings.Contains(baseURL, "opencode-router")
	isPlaceholderKey := key == "" || key == "herdr-opencode-router" || strings.HasPrefix(key, "sk-replace") || strings.HasPrefix(key, "AIza-replace")

	switch strings.ToLower(prov) {
	case "ollama", "lmstudio", "llama.cpp", "openai-codex", "claude-code", "antigravity":
		return true, prov, mod, fmt.Sprintf("%s (%s)", prov, mod)
	}
	if !isPlaceholderKey {
		if prov == "" {
			prov = "openai"
		}
		return true, prov, mod, fmt.Sprintf("%s · %s", prov, mod)
	}
	if !isRouterURL && baseURL != "" {
		if prov == "" {
			prov = "openai"
		}
		return true, prov, mod, fmt.Sprintf("%s · %s", prov, baseURL)
	}
	return false, "", "", ""
}

func countAuthorizedOpencodeAccounts(p Paths, reg Registry) int {
	n := 0
	for _, a := range reg.Accounts {
		if !isRouterOpencodeAccount(a) {
			continue
		}
		authPath := filepath.Join(p.VaultPath(a.ID), ".local", "share", "opencode", "auth.json")
		if hasRouterOpencodeAuth(authPath) {
			n++
		}
	}
	return n
}

// The sidecar tries either OpenCode key for either endpoint when the
// endpoint-specific key is absent. Other BYOK providers cannot authorize it.
func hasRouterOpencodeAuth(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var auth map[string]any
	if err := json.Unmarshal(raw, &auth); err != nil {
		return false
	}
	for _, provider := range []string{"opencode-go", "opencode", "zen"} {
		switch value := auth[provider].(type) {
		case string:
			if strings.TrimSpace(value) != "" {
				return true
			}
		case map[string]any:
			for _, field := range []string{"key", "access", "access_token", "token", "apiKey", "api_key"} {
				if token, ok := value[field].(string); ok && strings.TrimSpace(token) != "" {
					return true
				}
			}
		}
	}
	return false
}

type RouterReadiness struct {
	CanStart          bool         `json:"can_start"`
	BlockReason       string       `json:"block_reason,omitempty"`
	EnableOpencodeGo  bool         `json:"enable_opencode_go"`
	EnableOpencodeZen bool         `json:"enable_opencode_zen"`
	EnableOpenRouter  bool         `json:"enable_openrouter"`
	EnvConfigured     bool         `json:"env_configured"`
	EnvDetail         string       `json:"env_detail,omitempty"`
	EnvPath           string       `json:"env_path,omitempty"`
	OpencodeGoCount   int          `json:"opencode_go_accounts"`
	OpencodeGoReady   bool         `json:"opencode_go_ready"`
	OpencodeZenReady  bool         `json:"opencode_zen_ready"`
	CommandCodeCount  int          `json:"commandcode_accounts"`
	CommandCodeReady  bool         `json:"commandcode_ready"`
	ZcodeCount        int          `json:"zcode_accounts"`
	ZcodeReady        bool         `json:"zcode_ready"`
	OpenRouterCount   int          `json:"openrouter_enabled_keys"`
	OpenRouterReady   bool         `json:"openrouter_ready"`
	OpenRouterKeys    []APIKeyView `json:"openrouter_keys"`
	OpenRouterSource  string       `json:"openrouter_source"`
}

func computeRouterReadiness(p Paths, reg Registry, envPath string) (RouterReadiness, error) {
	priority, explicit, err := hindroute.ReadPriority(p.ConfigDir)
	if err != nil {
		return RouterReadiness{}, err
	}
	sources := map[string]bool{}
	if explicit {
		for _, entry := range priority.Entries {
			if entry.Enabled {
				sources[entry.Provider] = true
			}
		}
	} else {
		rs, err := loadRouterSettings(p)
		if err != nil {
			return RouterReadiness{}, err
		}
		sources["go"] = boolDefaultTrue(rs.EnableOpencodeGo)
		sources["zen"] = boolDefaultTrue(rs.EnableOpencodeZen)
		sources["openrouter"] = boolDefaultTrue(rs.EnableOpenRouter)
	}

	orCfg, err := loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil {
		return RouterReadiness{}, err
	}
	if strings.TrimSpace(envPath) == "" {
		envPath = defaultHindsightEnvPath()
	}
	env := parseDotEnvFile(envPath)
	if key := os.Getenv(openRouterKeys.Env); key != "" {
		env[openRouterKeys.Env] = key
	}
	envOK, _, _, envDetail := detectEnvLLMConfigValues(env)
	goCount := countAuthorizedOpencodeAccounts(p, reg)
	commandCount := len(routerCommandCodeAccounts(p, reg))
	zcodeCount := len(routerZcodeAccounts(p, reg))
	orKeys, orSource := effectiveRouterOpenRouterKeys(orCfg, env)
	enGo, enZen, enOR := sources["go"], sources["zen"], sources["openrouter"]
	orEnabledCount := len(orKeys)
	goReady := enGo && goCount > 0
	zenReady := enZen && goCount > 0
	orReady := enOR && orEnabledCount > 0
	commandReady := sources[commandcode.Provider] && commandCount > 0
	zcodeReady := sources[hindroute.ZcodeProvider] && zcodeCount > 0
	canStart := envOK || goReady || zenReady || orReady || commandReady || zcodeReady
	if explicit && !canStart && len(sources) > 0 {
		canStart = routerRegisteredAPIReady(p, sources)
	}

	reason := ""
	if !canStart {
		reason = "Hindsight requires at least one LLM source: configure compose/hindsight/.env, enable an authorized OpenCode Go/Zen account, or enable an OpenRouter free API key."
		if explicit {
			reason = "Hindsight requires an enabled model with available provider credentials, or an external LLM configured in compose/hindsight/.env."
		}
	}

	return RouterReadiness{
		CanStart:          canStart,
		BlockReason:       reason,
		EnableOpencodeGo:  enGo,
		EnableOpencodeZen: enZen,
		EnableOpenRouter:  enOR,
		EnvConfigured:     envOK,
		EnvDetail:         envDetail,
		EnvPath:           envPath,
		OpencodeGoCount:   goCount,
		OpencodeGoReady:   goReady,
		OpencodeZenReady:  zenReady,
		CommandCodeCount:  commandCount,
		CommandCodeReady:  commandReady,
		ZcodeCount:        zcodeCount,
		ZcodeReady:        zcodeReady,
		OpenRouterCount:   orEnabledCount,
		OpenRouterReady:   orReady,
		OpenRouterKeys:    apiKeyViews(orKeys, reg.Proxies),
		OpenRouterSource:  orSource,
	}, nil
}

func routerRegisteredAPIReady(p Paths, enabled map[string]bool) bool {
	providers, _ := hindroute.ChatAPIProviders(p.ConfigDir)
	for _, provider := range providers {
		if enabled[provider.ID] && routerAPIProviderAvailable(p, provider.ID) {
			return true
		}
	}
	return false
}

const routerUsage = "usage: herdr-pool router <status|set|models|set-models|openrouter> ..."

func cmdRouter(p Paths, args []string) {
	if len(args) < 1 {
		fatal("%s", routerUsage)
	}
	switch args[0] {
	case "models", "set-models":
		status, err := runRouterModelsCommand(p, args)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(status)
	case "status":
		fs := flag.NewFlagSet("router status", flag.ExitOnError)
		envFile := fs.String("env-file", "", "optional path to compose/hindsight/.env")
		_ = fs.Parse(args[1:])
		reg, err := loadRegistry(p)
		if err != nil {
			fatal("%v", err)
		}
		rd, err := computeRouterReadiness(p, reg, *envFile)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(rd)
		return
	case "set":
		fs := flag.NewFlagSet("router set", flag.ExitOnError)
		goFlag := fs.String("opencode-go", "", "enable or disable OpenCode Go free models (true|false)")
		zenFlag := fs.String("opencode-zen", "", "enable or disable OpenCode Zen free models (true|false)")
		orFlag := fs.String("openrouter", "", "enable or disable OpenRouter free models (true|false)")
		envFile := fs.String("env-file", "", "optional path to compose/hindsight/.env")
		_ = fs.Parse(args[1:])

		var rd RouterReadiness
		err := p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			rs, err := loadRouterSettings(p)
			if err != nil {
				return err
			}
			if *goFlag != "" {
				v, err := strconv.ParseBool(*goFlag)
				if err != nil {
					return fmt.Errorf("invalid --opencode-go: %w", err)
				}
				rs.EnableOpencodeGo = &v
			}
			if *zenFlag != "" {
				v, err := strconv.ParseBool(*zenFlag)
				if err != nil {
					return fmt.Errorf("invalid --opencode-zen: %w", err)
				}
				rs.EnableOpencodeZen = &v
			}
			if *orFlag != "" {
				v, err := strconv.ParseBool(*orFlag)
				if err != nil {
					return fmt.Errorf("invalid --openrouter: %w", err)
				}
				rs.EnableOpenRouter = &v
			}
			if err := saveRouterSettings(p, rs); err != nil {
				return err
			}
			rd, err = computeRouterReadiness(p, reg, *envFile)
			return err
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(rd)
		return
	case "openrouter":
		// Compatibility alias for scripts using the original shared OpenRouter store.
		cmdAPIKeys(p, args)
	default:
		fatal("%s", routerUsage)
	}
}
