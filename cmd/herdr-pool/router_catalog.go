package main

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"herdr-pool/internal/hindroute"
	"herdr-pool/shared/commandcode"
	"herdr-pool/shared/zcodecatalog"
)

// Only ask the existing loopback Accounts usage servers for cached snapshots.
// An absent usage server must not prevent reading or editing model priority.
func routerCatalog(p Paths, reg Registry, env map[string]string, priority hindroute.Priority) ([]routerModelProvider, error) {
	_, byAccount := computePlans(p, reg, "")
	var st PoolStatus
	ports := map[int]bool{}
	for _, a := range reg.Accounts {
		if !isRouterOpencodeAccount(a) && !isRouterCommandCodeAccount(a) && !isRouterZcodeAccount(a) {
			continue
		}
		if plan, ok := byAccount[a.ID]; ok && !ports[plan.Port] {
			ports[plan.Port] = true
			st.Containers = append(st.Containers, ContainerStatus{BaseURL: fmt.Sprintf("http://127.0.0.1:%d", plan.Port)})
		}
	}
	client := &http.Client{
		Timeout:       500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return buildRouterCatalog(p, reg, env, priority, fetchQuotaSnapshots(st, client))
}

func isRouterOpencodeAccount(a Account) bool {
	// Auth-provider accounts (Command Code) keep their own vault credential
	// and must not be treated as OpenCode Go/Zen sources.
	return strings.EqualFold(strings.TrimSpace(a.Harness), "opencode") && a.Provider == "" && a.AuthProvider == ""
}

func isRouterCommandCodeAccount(a Account) bool {
	return !a.Pending && a.Harness == "opencode" && a.Provider == "" && a.AuthProvider == commandcode.Provider
}

func isRouterZcodeAccount(a Account) bool {
	return !a.Pending && a.Harness == "zcode" && a.Provider == "" && a.AuthProvider == ""
}

// Hindsight has its own explicit model priority. Worker permissions and the
// worker model allowlist do not select routes for the memory server.
func routerCommandCodeAccounts(p Paths, reg Registry) map[string]bool {
	authorized := make(map[string]bool)
	for _, a := range reg.Accounts {
		if !isRouterCommandCodeAccount(a) {
			continue
		}
		proxy, _, _ := findProxyByID(reg.Proxies, a.ProxyID)
		if hindroute.CommandCodeKey(p.VaultsDir, a.ID, a.ProxyID, proxy.URL) != "" {
			authorized[a.ID] = true
		}
	}
	return authorized
}

func routerZcodeAccounts(p Paths, reg Registry) map[string]bool {
	authorized := make(map[string]bool)
	for _, a := range reg.Accounts {
		if !isRouterZcodeAccount(a) {
			continue
		}
		proxy, _, _ := findProxyByID(reg.Proxies, a.ProxyID)
		if key, _ := hindroute.ZcodeCredentials(p.VaultsDir, a.ID, a.ProxyID, proxy.URL); key != "" {
			authorized[a.ID] = true
		}
	}
	return authorized
}

func buildRouterCatalog(p Paths, reg Registry, env map[string]string, priority hindroute.Priority, snaps map[string]AccountQuotaSnap) ([]routerModelProvider, error) {
	cfg, err := loadAPIKeyConfig(p, openRouterKeys, "")
	if err != nil {
		return nil, err
	}
	keys, _ := effectiveRouterOpenRouterKeys(cfg, env)
	hasOpencode := countAuthorizedOpencodeAccounts(p, reg) > 0
	commandAccounts := routerCommandCodeAccounts(p, reg)
	zcodeAccounts := routerZcodeAccounts(p, reg)
	providers := []routerModelProvider{
		{ID: "go", Label: "OpenCode Go", Available: hasOpencode},
		{ID: "zen", Label: "OpenCode Zen", Available: hasOpencode},
		{ID: "openrouter", Label: "OpenRouter", Available: len(keys) > 0},
		{ID: commandcode.Provider, Label: "Command Code", Available: len(commandAccounts) > 0},
		{ID: hindroute.ZcodeProvider, Label: "ZCode (Z.AI GLM)", Available: len(zcodeAccounts) > 0},
	}
	apiProviders, _ := hindroute.ChatAPIProviders(p.ConfigDir)
	for _, api := range apiProviders {
		providers = append(providers, routerModelProvider{ID: api.ID, Label: api.Label, Available: routerAPIProviderAvailable(p, api.ID)})
	}

	catalogs := make(map[string]map[string]hindroute.Model, len(providers))
	for i := range providers {
		providers[i].listed = map[string]hindroute.Model{}
		catalogs[providers[i].ID] = providers[i].listed
	}
	add := func(provider, model, name string, effort []string) {
		catalog, ok := catalogs[provider]
		if !ok || model == "" {
			return
		}
		known := catalog[model]
		if name = strings.TrimSpace(name); name == "" || (name == model && known.Name != "") {
			name = known.Name
		}
		if name == "" {
			name = model
		}
		catalog[model] = hindroute.Model{ID: model, Name: name, ReasoningLevels: mergeReasoningLevels(known.ReasoningLevels, effort)}
	}

	for _, account := range reg.Accounts {
		if zcodeAccounts[account.ID] {
			snap := snaps[account.ID]
			if snap.Status != "ok" || (snap.AccountID != "" && snap.AccountID != account.ID) {
				continue
			}
			for _, m := range snap.Models {
				if !isRouterChatModel(m) {
					continue
				}
				id, levels, _ := zcodecatalog.Apply(m.ID, m.Name, m.ReasoningLevels, m.ReasoningDefault)
				if !zcodecatalog.IsCodingPlanModel(id) {
					continue
				}
				add(hindroute.ZcodeProvider, id, m.Name, levels)
			}
			continue
		}
		if commandAccounts[account.ID] {
			snap := snaps[account.ID]
			if snap.Status != "ok" || snap.Provider != commandcode.Provider ||
				(snap.AccountID != "" && snap.AccountID != account.ID) {
				continue
			}
			// Only the monitor's plan-specific catalog establishes endpoint
			// support. The router speaks Chat Completions, not Messages.
			for _, m := range snap.Models {
				id, ok := commandcode.RawID(m.ID)
				if !ok || !slices.Contains(m.SupportedEndpoints, commandcode.Chat) || !isRouterChatModel(m) {
					continue
				}
				var levels []string
				for _, level := range m.ReasoningLevels {
					if commandcode.ValidEffort(level) {
						levels = append(levels, level)
					}
				}
				add(commandcode.Provider, id, m.Name, levels)
			}
			continue
		}
		if !isRouterOpencodeAccount(account) {
			continue
		}
		for _, model := range account.EnabledModels {
			provider, id := routerOpencodeModelSource(ModelInfoSnap{ID: model})
			if isRouterChatModel(ModelInfoSnap{ID: id}) {
				add(provider, id, "", nil)
			}
		}
		for _, model := range snaps[account.ID].Models {
			provider, id := routerOpencodeModelSource(model)
			if isRouterChatModel(model) {
				add(provider, id, model.Name, model.ReasoningLevels)
			}
		}
	}
	for _, model := range loadWorkerAPICatalog(p, openRouterKeys) {
		if id := routerOpenRouterModelID(model.ID); strings.HasPrefix(model.ID, "openrouter/") && isRouterChatModel(model) {
			add("openrouter", id, model.Name, model.ReasoningLevels)
		}
	}
	// Seed the bundled Coding Plan catalog so ZCode models remain selectable
	// before the monitor daemon has cached a usage snapshot for any account.
	for _, model := range zcodecatalog.CodingPlanModels() {
		id, levels, _ := zcodecatalog.Apply(model, "", nil, "")
		if zcodecatalog.IsCodingPlanModel(id) {
			add(hindroute.ZcodeProvider, id, "", levels)
		}
	}
	for _, keySet := range [][]APIKeyEntry{cfg.Keys, cfg.OverrideKeys} {
		for _, key := range keySet {
			for _, model := range key.EnabledModels {
				if isRouterChatModel(ModelInfoSnap{ID: model}) {
					add("openrouter", routerOpenRouterModelID(model), "", nil)
				}
			}
		}
	}
	for _, model := range loadWorkerAPICatalog(p, googleStudioKeys) {
		add(googleStudioKeys.ID, googleStudioModelID(model.ID), model.Name, nil)
	}
	for _, api := range apiProviders {
		for _, model := range api.Models {
			add(api.ID, model.ID, model.Name, model.ReasoningLevels)
		}
		if api.ID != hindroute.GoogleAIStudioID {
			registered := registeredAPIKeyProviderFrom(api)
			for _, model := range loadRegisteredProviderCatalog(p, registered) {
				if raw, ok := strings.CutPrefix(model.ID, api.ID+"/"); ok && isRouterChatModel(model) {
					add(api.ID, raw, model.Name, model.ReasoningLevels)
				}
			}
		}
	}
	for _, entry := range hindroute.LegacyEntries(nil, true, true, true) {
		add(entry.Provider, entry.Model, "", nil)
	}
	for _, provider := range []string{"go", "zen", "openrouter", hindroute.GoogleAIStudioID} {
		for _, model := range loadManualAPIModels(p, provider) {
			add(provider, model.ID, model.Name, model.ReasoningLevels)
		}
	}
	if legacy, err := legacyRouterEntries(p, env); err == nil {
		for _, entry := range legacy {
			add(entry.Provider, entry.Model, "", nil)
		}
	}
	for i := range providers {
		fillRouterModelOptions(&providers[i], priority.Entries)
	}
	return providers, nil
}

func fillRouterModelOptions(p *routerModelProvider, current []hindroute.Entry) {
	p.Models = make([]hindroute.Model, 0, len(p.listed))
	for _, model := range p.listed {
		p.Models = append(p.Models, model)
	}
	// Keep retired models visible on existing rows, but do not use those rows
	// as capability evidence when validating a new selection.
	for _, entry := range current {
		if entry.Provider == p.ID && p.listed[entry.Model].ID == "" &&
			!slices.ContainsFunc(p.Models, func(m hindroute.Model) bool { return m.ID == entry.Model }) {
			p.Models = append(p.Models, hindroute.Model{ID: entry.Model, Name: entry.Model})
		}
	}
	sort.Slice(p.Models, func(i, j int) bool { return p.Models[i].ID < p.Models[j].ID })
}

func routerAPIProviderAvailable(p Paths, id string) bool {
	provider := apiKeyProvider{ID: id}
	cfg, err := loadAPIKeyConfig(p, provider, "")
	if err != nil {
		return false
	}
	// Generic adapters share the Accounts keys. Only OpenRouter has a
	// Hindsight-specific override set or environment fallback.
	for _, key := range cfg.Keys {
		if key.Enabled && strings.TrimSpace(key.APIKey) != "" {
			return true
		}
	}
	return false
}

func routerOpencodeModelSource(model ModelInfoSnap) (string, string) {
	id := strings.TrimSpace(model.ID)
	if prefix, modelID, ok := strings.Cut(id, "/"); ok {
		switch strings.ToLower(prefix) {
		case "opencode-go":
			return "go", modelID
		case "opencode", "opencode-zen", "zen":
			return "zen", modelID
		}
		return "", ""
	}
	switch strings.ToLower(strings.TrimSpace(model.Group)) {
	case "opencode go", "opencode go · free":
		return "go", id
	case "opencode zen", "opencode zen · free", "opencode zen · paid":
		return "zen", id
	}
	return "", ""
}

func routerOpenRouterModelID(raw string) string {
	id := strings.TrimPrefix(strings.TrimSpace(raw), "openrouter/")
	vendor, model, ok := strings.Cut(id, "/")
	if !ok || vendor == "" || model == "" || strings.Contains(model, "/") {
		return ""
	}
	return id
}

func isRouterChatModel(m ModelInfoSnap) bool {
	if isDecisionOnlyModel(m) {
		return false
	}
	id := strings.ToLower(m.ID)
	if strings.Contains(id, "embedding") || strings.Contains(id, "rerank") ||
		strings.HasPrefix(id, "whisper") || strings.Contains(id, "/whisper") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(m.Type)) {
	case "embedding", "embeddings", "rerank", "reranker", "image", "image_generation",
		"audio", "video", "speech", "transcription", "tts", "asr", "moderation":
		return false
	}
	return true
}
