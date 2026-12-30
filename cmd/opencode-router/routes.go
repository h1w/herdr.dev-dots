package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
	"herdr-pool/shared/zcodecatalog"
)

type routeProvider struct {
	baseURL         string
	reasoningFormat string
	credentials     []providerCredential
	sharedAPIKeys   bool
}

type configuredRoute struct {
	target   ModelTarget
	provider routeProvider
}

type routePlan struct {
	revision     int64
	routes       []configuredRoute
	retryCooling bool
}

func enabled(flag *bool) bool {
	return flag == nil || *flag
}

func hasModelSpecs(specs []string) bool {
	for _, raw := range specs {
		for _, spec := range strings.Split(raw, ",") {
			if strings.TrimSpace(spec) != "" {
				return true
			}
		}
	}
	return false
}

func (src sourceSnapshot) legacyTargets(specs []string) []ModelTarget {
	return modelTargets(hindroute.LegacyEntries(specs,
		enabled(src.legacy.EnableOpencodeGo),
		enabled(src.legacy.EnableOpencodeZen),
		enabled(src.legacy.EnableOpenRouter),
	))
}

func modelTargets(entries []hindroute.Entry) []ModelTarget {
	targets := make([]ModelTarget, 0, len(entries))
	for _, e := range entries {
		targets = append(targets, ModelTarget{
			ID: e.ID, Endpoint: e.Provider, Model: e.Model, Effort: e.Effort, Enabled: e.Enabled,
		})
	}
	return targets
}

func apiCredentials(accounts []apiKeyAccount) []providerCredential {
	creds := make([]providerCredential, 0, len(accounts))
	for _, a := range accounts {
		creds = append(creds, providerCredential{AccountID: a.ID, APIKey: a.APIKey, ProxyURL: a.ProxyURL, QuotaProject: a.QuotaProject})
	}
	return creds
}

func googleQuotaKey(cred providerCredential) geminiquota.Key {
	return geminiquota.Key{ID: cred.AccountID, Project: cred.QuotaProject}
}

// sameGoogleScope reports whether two keys share a quota scope: the project
// when both name one, otherwise the individual account.
func sameGoogleScope(a, b geminiquota.Key) bool {
	if a.Project != "" || b.Project != "" {
		return a.Project != "" && a.Project == b.Project
	}
	return a.ID == b.ID
}

func (r *Router) zcodeProviderBaseURL() string {
	if override := strings.TrimRight(strings.TrimSpace(r.zcodeBaseURL), "/"); override != "" {
		return override
	}
	if override := strings.TrimRight(strings.TrimSpace(os.Getenv("ZCODE_BASE_URL")), "/"); override != "" {
		return override
	}
	return hindroute.DefaultZcodeChatBaseURL
}

func (r *Router) zcodeCredentialBaseURL(accountBaseURL string) string {
	if override := strings.TrimRight(strings.TrimSpace(r.zcodeBaseURL), "/"); override != "" {
		return override
	}
	if override := strings.TrimRight(strings.TrimSpace(os.Getenv("ZCODE_BASE_URL")), "/"); override != "" {
		return override
	}
	if base := strings.TrimRight(strings.TrimSpace(accountBaseURL), "/"); base != "" {
		return base
	}
	return hindroute.DefaultZcodeChatBaseURL
}

func (r *Router) builtinProviders(src sourceSnapshot, chat bool) map[string]routeProvider {
	opencodeCredentials := func(endpoint string) []providerCredential {
		creds := make([]providerCredential, 0, len(src.accounts))
		for _, a := range src.accounts {
			if key := a.KeyFor(endpoint); key != "" {
				creds = append(creds, providerCredential{AccountID: a.ID, APIKey: key, ProxyURL: a.ProxyURL})
			}
		}
		return creds
	}
	providers := map[string]routeProvider{
		"go":         {baseURL: r.goBaseURL, reasoningFormat: "openai", credentials: opencodeCredentials("go")},
		"zen":        {baseURL: r.zenBaseURL, reasoningFormat: "openai", credentials: opencodeCredentials("zen")},
		"openrouter": {baseURL: r.openRouterBaseURL, reasoningFormat: "openrouter", credentials: apiCredentials(src.orAccounts), sharedAPIKeys: chat && src.openRouterSource == "shared"},
	}
	// Command Code and ZCode are chat-only. Embeddings keep their Go defaults
	// and never inherit a vault credential from either provider.
	if chat {
		creds := make([]providerCredential, 0, len(src.commandCodeAccounts))
		for _, a := range src.commandCodeAccounts {
			if a.APIKey != "" {
				creds = append(creds, providerCredential{AccountID: a.ID, APIKey: a.APIKey, ProxyURL: a.ProxyURL})
			}
		}
		providers[commandCodeProviderID] = routeProvider{baseURL: r.commandCodeBaseURL, reasoningFormat: "commandcode", credentials: creds}

		zcodeCreds := make([]providerCredential, 0, len(src.zcodeAccounts))
		for _, a := range src.zcodeAccounts {
			if a.APIKey != "" {
				zcodeCreds = append(zcodeCreds, providerCredential{
					AccountID: a.ID, APIKey: a.APIKey, ProxyURL: a.ProxyURL,
					BaseURL: r.zcodeCredentialBaseURL(a.BaseURL),
				})
			}
		}
		providers[hindroute.ZcodeProvider] = routeProvider{
			baseURL: r.zcodeProviderBaseURL(), reasoningFormat: "zcode", credentials: zcodeCreds,
		}
	}
	return providers
}

func (r *Router) chatRoutes(src sourceSnapshot, rotate bool) (routePlan, error) {
	policy, present, err := hindroute.ReadPriority(r.configDir)
	if err != nil {
		// A broken policy must not reactivate the legacy free pool or ack a revision.
		return routePlan{}, errors.New("could not read Hindsight model priority")
	}
	providers := r.builtinProviders(src, true)
	if !present {
		specs := src.legacy.ChatModels
		if !hasModelSpecs(specs) {
			specs = []string{os.Getenv("OPENCODE_ROUTER_MODELS")}
		}
		targets := src.legacyTargets(specs)
		if !hasModelSpecs(specs) {
			tiers := map[string]int{"go": 1, "zen": 2, "openrouter": 3}
			for i := range targets {
				targets[i].Tier = tiers[targets[i].Endpoint]
			}
		}
		return routePlan{routes: r.planRoutes(targets, providers, rotate), retryCooling: true}, nil
	}

	// Built-ins are still returned when the optional manifest is invalid.
	apiProviders, _ := hindroute.ChatAPIProviders(r.configDir)
	referenced := make(map[string]bool)
	for _, e := range policy.Entries {
		referenced[e.Provider] = true
	}
	for _, p := range apiProviders {
		if referenced[p.ID] && p.ID != commandCodeProviderID && p.ID != hindroute.ZcodeProvider {
			keys, _ := r.loadAPIKeys(p.ID, src.proxies)
			providers[p.ID] = routeProvider{baseURL: p.BaseURL, reasoningFormat: p.ReasoningFormat, credentials: apiCredentials(keys), sharedAPIKeys: p.ID != hindroute.GoogleAIStudioID}
		}
	}
	return routePlan{revision: policy.Revision, routes: r.planRoutes(modelTargets(policy.Entries), providers, rotate)}, nil
}

func (r *Router) sharedAPIBlock(route configuredRoute, cred providerCredential) (apipool.Block, bool) {
	if r.dataDir == "" || !route.provider.sharedAPIKeys {
		return apipool.Block{}, false
	}
	snapshot, err := (apipool.Store{DataDir: r.dataDir}).Load()
	if err != nil {
		return apipool.Block{}, true
	}
	return snapshot.Blocked(route.target.Endpoint, cred.AccountID, route.target.Model, time.Now()), false
}

func (r *Router) embeddingRoutes(src sourceSnapshot, rotate bool) routePlan {
	var targets []ModelTarget
	if hasModelSpecs(src.legacy.EmbeddingModels) {
		targets = src.legacyTargets(src.legacy.EmbeddingModels)
	} else {
		targets = append([]ModelTarget(nil), defaultEmbeddingPool...)
		for i := range targets {
			targets[i].ID = targets[i].Key()
			targets[i].Enabled = enabled(src.legacy.EnableOpencodeGo)
		}
	}
	providers := r.builtinProviders(src, false)
	return routePlan{routes: r.planRoutes(targets, providers, rotate), retryCooling: true}
}

// All routes and provider credentials (including their proxy and order) are
// fixed before any upstream call. Only shared cooldowns stay live during retry.
func (r *Router) planRoutes(targets []ModelTarget, providers map[string]routeProvider, rotate bool) []configuredRoute {
	if rotate {
		r.mu.Lock()
		rotated := make(map[string]bool)
		for _, target := range targets {
			id := target.Endpoint
			p := providers[id]
			if !target.Enabled || len(p.credentials) == 0 || rotated[id] {
				continue
			}
			n := len(p.credentials)
			offset := int(r.nextCredential[id] % uint64(n))
			r.nextCredential[id]++
			if offset != 0 {
				ordered := make([]providerCredential, 0, n)
				ordered = append(ordered, p.credentials[offset:]...)
				p.credentials = append(ordered, p.credentials[:offset]...)
				providers[id] = p
			}
			rotated[id] = true
		}
		r.mu.Unlock()
	}
	pool := make([]configuredRoute, 0, len(targets))
	for _, target := range targets {
		pool = append(pool, configuredRoute{target: target, provider: providers[target.Endpoint]})
	}
	return pool
}

func applyReasoning(body map[string]any, format, effort string) {
	effort = strings.TrimSpace(effort)
	if effort == "" || strings.EqualFold(effort, "default") {
		if format == "zcode" {
			delete(body, "reasoning")
			delete(body, "output_config")
			delete(body, "thinking")
			delete(body, "reasoning_effort")
		}
		return
	}
	switch format {
	case "openai":
		body["reasoning_effort"] = effort
	case "commandcode":
		// Command Code's chat endpoint reads reasoning_effort. Drop the
		// caller's protocol-specific overrides so an explicit policy effort
		// (including "off") is the only value sent.
		delete(body, "reasoning")
		delete(body, "thinking")
		delete(body, "output_config")
		body["reasoning_effort"] = effort
	case "zcode":
		// ZCode's Coding Plan endpoint reads thinking plus reasoning_effort.
		// Drop conflicting caller overrides and map "off" to disabled
		// thinking without sending a reasoning_effort value.
		delete(body, "reasoning")
		delete(body, "output_config")
		switch zcodecatalog.NormalizeEffort(effort) {
		case "disabled":
			body["thinking"] = map[string]any{"type": "disabled"}
			delete(body, "reasoning_effort")
		default:
			body["thinking"] = map[string]any{"type": "enabled"}
			body["reasoning_effort"] = effort
		}
	case "openrouter":
		// The outer request copy is shallow. Preserve unrelated settings without
		// writing into the original nested object used by other fallback routes.
		old, _ := body["reasoning"].(map[string]any)
		reasoning := make(map[string]any, len(old)+1)
		for key, value := range old {
			reasoning[key] = value
		}
		reasoning["effort"] = effort
		body["reasoning"] = reasoning
	}
}

func redactUpstreamKey(body []byte, key string) []byte {
	// Upstream errors can echo the Authorization value, possibly JSON escaped.
	quoted, _ := json.Marshal(key)
	if escaped := quoted[1 : len(quoted)-1]; string(escaped) != key {
		body = bytes.ReplaceAll(body, escaped, []byte("[redacted]"))
	}
	return bytes.ReplaceAll(body, []byte(key), []byte("[redacted]"))
}
