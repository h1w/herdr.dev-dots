package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type OpenRouterKeyEntry struct {
	ID        string `json:"id"`
	Label     string `json:"label,omitempty"`
	APIKey    string `json:"api_key"`
	ProxyID   string `json:"proxy_id,omitempty"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at,omitempty"`
}

type OpenRouterConfig struct {
	Keys []OpenRouterKeyEntry `json:"keys"`
}

type OpenRouterKeyView struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	KeyMasked string `json:"key_masked"`
	ProxyID   string `json:"proxy_id,omitempty"`
	ProxyHost string `json:"proxy_host,omitempty"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at,omitempty"`
}

func (p Paths) OpenRouterConfigFile() string {
	return filepath.Join(p.ConfigDir, "openrouter.json")
}

func maskSecretKey(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= 8 {
		if len(s) <= 2 {
			return "••••"
		}
		return s[:2] + "••••"
	}
	pref := s[:6]
	if strings.HasPrefix(s, "sk-or-v1-") && len(s) > 13 {
		pref = "sk-or-v1-"
	}
	return pref + "••••" + s[len(s)-4:]
}

func loadOpenRouterConfig(p Paths) (OpenRouterConfig, error) {
	raw, err := os.ReadFile(p.OpenRouterConfigFile())
	if errors.Is(err, os.ErrNotExist) {
		return OpenRouterConfig{Keys: []OpenRouterKeyEntry{}}, nil
	}
	if err != nil {
		return OpenRouterConfig{}, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return OpenRouterConfig{Keys: []OpenRouterKeyEntry{}}, nil
	}
	var cfg OpenRouterConfig
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		return OpenRouterConfig{}, fmt.Errorf("parse openrouter.json: %w", err)
	}
	if cfg.Keys == nil {
		cfg.Keys = []OpenRouterKeyEntry{}
	}
	return cfg, nil
}

func saveOpenRouterConfig(p Paths, cfg OpenRouterConfig) error {
	if cfg.Keys == nil {
		cfg.Keys = []OpenRouterKeyEntry{}
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := p.OpenRouterConfigFile()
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

func openRouterKeyViews(cfg OpenRouterConfig, proxies []ProxyEntry) []OpenRouterKeyView {
	proxyHost := map[string]string{}
	for _, pr := range proxies {
		proxyHost[pr.ID] = fmt.Sprintf("%s:%d", pr.Host, pr.Port)
	}
	out := make([]OpenRouterKeyView, 0, len(cfg.Keys))
	for _, k := range cfg.Keys {
		label := strings.TrimSpace(k.Label)
		if label == "" {
			label = strings.ToUpper(k.ID)
		}
		out = append(out, OpenRouterKeyView{
			ID:        k.ID,
			Label:     label,
			KeyMasked: maskSecretKey(k.APIKey),
			ProxyID:   k.ProxyID,
			ProxyHost: proxyHost[k.ProxyID],
			Enabled:   k.Enabled,
			CreatedAt: k.CreatedAt,
		})
	}
	return out
}

func nextOpenRouterKeyID(keys []OpenRouterKeyEntry) (string, int) {
	used := map[int]bool{}
	for _, k := range keys {
		if strings.HasPrefix(k.ID, "or-") {
			if n, err := strconv.Atoi(strings.TrimPrefix(k.ID, "or-")); err == nil && n > 0 {
				used[n] = true
			}
		}
	}
	for i := 1; ; i++ {
		if !used[i] {
			return fmt.Sprintf("or-%d", i), i
		}
	}
}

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
	CanStart          bool                `json:"can_start"`
	BlockReason       string              `json:"block_reason,omitempty"`
	EnableOpencodeGo  bool                `json:"enable_opencode_go"`
	EnableOpencodeZen bool                `json:"enable_opencode_zen"`
	EnableOpenRouter  bool                `json:"enable_openrouter"`
	EnvConfigured     bool                `json:"env_configured"`
	EnvDetail         string              `json:"env_detail,omitempty"`
	EnvPath           string              `json:"env_path,omitempty"`
	OpencodeGoCount   int                 `json:"opencode_go_accounts"`
	OpencodeGoReady   bool                `json:"opencode_go_ready"`
	OpencodeZenReady  bool                `json:"opencode_zen_ready"`
	OpenRouterCount   int                 `json:"openrouter_enabled_keys"`
	OpenRouterReady   bool                `json:"openrouter_ready"`
	OpenRouterKeys    []OpenRouterKeyView `json:"openrouter_keys"`
}

func computeRouterReadiness(p Paths, reg Registry, envPath string) (RouterReadiness, error) {
	rs, err := loadRouterSettings(p)
	if err != nil {
		return RouterReadiness{}, err
	}
	orCfg, err := loadOpenRouterConfig(p)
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
	orEnabledCount := 0
	for _, k := range orCfg.Keys {
		if k.Enabled && strings.TrimSpace(k.APIKey) != "" {
			orEnabledCount++
		}
	}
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
		OpenRouterKeys:    openRouterKeyViews(orCfg, reg.Proxies),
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
		if len(args) < 2 {
			fatal("usage: herdr-pool router openrouter <list|add|set|remove> ...")
		}
	default:
		fatal("usage: herdr-pool router <status|set|openrouter> ...")
	}
	sub := args[1]
	rest := args[2:]
	switch sub {
	case "list", "ls":
		reg, err := loadRegistry(p)
		if err != nil {
			fatal("%v", err)
		}
		cfg, err := loadOpenRouterConfig(p)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"keys": openRouterKeyViews(cfg, reg.Proxies),
			"path": p.OpenRouterConfigFile(),
		})
	case "add":
		var pos []string
		var flagArgs []string
		for _, a := range rest {
			if len(flagArgs) > 0 || strings.HasPrefix(a, "-") {
				flagArgs = append(flagArgs, a)
			} else {
				pos = append(pos, a)
			}
		}
		fs := flag.NewFlagSet("router openrouter add", flag.ExitOnError)
		labelFlag := fs.String("label", "", "optional display label")
		proxyFlag := fs.String("proxy", "", "proxy ID from pool or 'none'")
		stdinFlag := fs.Bool("stdin", false, "read API key from stdin")
		_ = fs.Parse(flagArgs)
		pos = append(pos, fs.Args()...)

		var rawKey string
		if *stdinFlag {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				fatal("read stdin: %v", err)
			}
			rawKey = strings.TrimSpace(string(b))
		} else if len(pos) > 0 {
			rawKey = strings.TrimSpace(pos[0])
		}
		if rawKey == "" || strings.ContainsAny(rawKey, "\r\n ") {
			fatal("valid OpenRouter API key is required (e.g. sk-or-v1-...)")
		}

		var views []OpenRouterKeyView
		var added OpenRouterKeyView
		err := p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			proxyID := strings.TrimSpace(*proxyFlag)
			if proxyID == "none" || proxyID == "direct" || proxyID == "-" {
				proxyID = ""
			}
			if proxyID != "" {
				if _, _, ok := findProxyByID(reg.Proxies, proxyID); !ok {
					return fmt.Errorf("proxy %q not found in pool", proxyID)
				}
			}
			cfg, err := loadOpenRouterConfig(p)
			if err != nil {
				return err
			}
			for _, existing := range cfg.Keys {
				if existing.APIKey == rawKey {
					return fmt.Errorf("this OpenRouter API key is already added as %s", existing.ID)
				}
			}
			id, num := nextOpenRouterKeyID(cfg.Keys)
			label := strings.TrimSpace(*labelFlag)
			if label == "" {
				label = fmt.Sprintf("OpenRouter %d", num)
			}
			cfg.Keys = append(cfg.Keys, OpenRouterKeyEntry{
				ID:        id,
				Label:     label,
				APIKey:    rawKey,
				ProxyID:   proxyID,
				Enabled:   true,
				CreatedAt: time.Now().UTC().Format(time.RFC3339),
			})
			sort.Slice(cfg.Keys, func(i, j int) bool { return cfg.Keys[i].ID < cfg.Keys[j].ID })
			if err := saveOpenRouterConfig(p, cfg); err != nil {
				return err
			}
			views = openRouterKeyViews(cfg, reg.Proxies)
			for _, v := range views {
				if v.ID == id {
					added = v
					break
				}
			}
			return nil
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"added": added,
			"keys":  views,
		})
	case "set":
		if len(rest) < 1 {
			fatal("usage: herdr-pool router openrouter set <key-id> [--label=...] [--proxy=<proxy-id|none>] [--enabled=true|false]")
		}
		keyID := strings.TrimSpace(rest[0])
		fs := flag.NewFlagSet("router openrouter set", flag.ExitOnError)
		labelFlag := fs.String("label", "", "new label")
		proxyFlag := fs.String("proxy", "", "proxy ID or 'none'")
		enabledStr := fs.String("enabled", "", "true or false")
		_ = fs.Parse(rest[1:])

		var views []OpenRouterKeyView
		err := p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			cfg, err := loadOpenRouterConfig(p)
			if err != nil {
				return err
			}
			idx := -1
			for i := range cfg.Keys {
				if cfg.Keys[i].ID == keyID {
					idx = i
					break
				}
			}
			if idx < 0 {
				return fmt.Errorf("OpenRouter key %q not found", keyID)
			}
			if strings.TrimSpace(*labelFlag) != "" {
				cfg.Keys[idx].Label = strings.TrimSpace(*labelFlag)
			}
			if *proxyFlag != "" {
				pv := strings.TrimSpace(*proxyFlag)
				if pv == "none" || pv == "direct" || pv == "-" {
					cfg.Keys[idx].ProxyID = ""
				} else {
					if _, _, ok := findProxyByID(reg.Proxies, pv); !ok {
						return fmt.Errorf("proxy %q not found in pool", pv)
					}
					cfg.Keys[idx].ProxyID = pv
				}
			}
			if *enabledStr != "" {
				v, err := strconv.ParseBool(*enabledStr)
				if err != nil {
					return fmt.Errorf("invalid --enabled: %w", err)
				}
				cfg.Keys[idx].Enabled = v
			}
			if err := saveOpenRouterConfig(p, cfg); err != nil {
				return err
			}
			views = openRouterKeyViews(cfg, reg.Proxies)
			return nil
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{"keys": views})
	case "remove", "rm", "delete":
		if len(rest) < 1 {
			fatal("usage: herdr-pool router openrouter remove <key-id>")
		}
		keyID := strings.TrimSpace(rest[0])
		var views []OpenRouterKeyView
		err := p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			cfg, err := loadOpenRouterConfig(p)
			if err != nil {
				return err
			}
			filtered := make([]OpenRouterKeyEntry, 0, len(cfg.Keys))
			found := false
			for _, k := range cfg.Keys {
				if k.ID == keyID {
					found = true
					continue
				}
				filtered = append(filtered, k)
			}
			if !found {
				return fmt.Errorf("OpenRouter key %q not found", keyID)
			}
			cfg.Keys = filtered
			if err := saveOpenRouterConfig(p, cfg); err != nil {
				return err
			}
			views = openRouterKeyViews(cfg, reg.Proxies)
			return nil
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{"removed": keyID, "keys": views})
	default:
		fatal("unknown router openrouter subcommand %q (expected: list, add, set, remove)", sub)
	}
}
