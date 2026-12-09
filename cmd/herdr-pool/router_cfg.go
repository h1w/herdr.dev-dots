package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
		v := strings.TrimSpace(t[eq+1:])
		v = strings.Trim(v, `"'`)
		if k != "" {
			out[k] = v
		}
	}
	return out
}

func defaultHindsightEnvPath() string {
	home, _ := os.UserHomeDir()
	if home == "" {
		return ""
	}
	helper := filepath.Join(home, ".local", "bin", "herdr-hindsight")
	if resolved, err := filepath.EvalSymlinks(helper); err == nil && resolved != "" {
		repoDir := filepath.Dir(filepath.Dir(resolved))
		return filepath.Join(repoDir, "compose", "hindsight", ".env")
	}
	return ""
}

func detectEnvLLMConfig(envPath string) (configured bool, provider string, model string, detail string) {
	if strings.TrimSpace(envPath) == "" {
		envPath = defaultHindsightEnvPath()
	}
	if envPath == "" {
		return false, "", "", ""
	}
	vals := parseDotEnvFile(envPath)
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
		if strings.ToLower(strings.TrimSpace(a.Harness)) != "opencode" {
			continue
		}
		authPath := filepath.Join(p.VaultPath(a.ID), ".local", "share", "opencode", "auth.json")
		goKey, zenKey := extractOpencodeKeysFromFile(authPath)
		if goKey != "" || zenKey != "" {
			n++
		}
	}
	return n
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
	OpenRouterCount   int          `json:"openrouter_enabled_keys"`
	OpenRouterReady   bool         `json:"openrouter_ready"`
	OpenRouterKeys    []APIKeyView `json:"openrouter_keys"`
	OpenRouterSource  string       `json:"openrouter_source"`
}

func computeRouterReadiness(p Paths, reg Registry, envPath string) (RouterReadiness, error) {
	rs, err := loadRouterSettings(p)
	if err != nil {
		return RouterReadiness{}, err
	}
	orCfg, err := loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil {
		return RouterReadiness{}, err
	}
	enGo := boolDefaultTrue(rs.EnableOpencodeGo)
	enZen := boolDefaultTrue(rs.EnableOpencodeZen)
	enOR := boolDefaultTrue(rs.EnableOpenRouter)

	if strings.TrimSpace(envPath) == "" {
		envPath = defaultHindsightEnvPath()
	}
	envOK, _, _, envDetail := detectEnvLLMConfig(envPath)
	goCount := countAuthorizedOpencodeAccounts(p, reg)
	orKeys, orSource := orCfg.effective(openRouterKeys)
	if len(orKeys) == 0 && orSource == "shared" {
		if key := strings.TrimSpace(parseDotEnvFile(envPath)[openRouterKeys.Env]); key != "" {
			orKeys = []APIKeyEntry{{ID: "or-env", Label: openRouterKeys.Env, APIKey: key, Enabled: true}}
			orSource = "env"
		}
	}
	orEnabledCount := len(orKeys)
	goReady := enGo && goCount > 0
	zenReady := enZen && goCount > 0
	orReady := enOR && orEnabledCount > 0
	canStart := envOK || goReady || zenReady || orReady

	reason := ""
	if !canStart {
		reason = "Hindsight requires at least one LLM source: configure compose/hindsight/.env, enable an authorized OpenCode Go/Zen account, or enable an OpenRouter free API key."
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
		OpenRouterCount:   orEnabledCount,
		OpenRouterReady:   orReady,
		OpenRouterKeys:    apiKeyViews(orKeys, reg.Proxies),
		OpenRouterSource:  orSource,
	}, nil
}

func cmdRouter(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool router <status|set|openrouter> ...")
	}
	switch args[0] {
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
		fatal("usage: herdr-pool router <status|set|openrouter> ...")
	}
}
