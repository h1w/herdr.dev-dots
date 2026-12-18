package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTypesafeSystemOneURL    = "https://api.typesafe.ai/v1/systemone"
	defaultOpencodeZenSystemOneURL = "https://opencode.ai/inference/systemone/v1/systemone"
	defaultOpencodeGoSystemOneURL  = "https://opencode.ai/inference/go/systemone/v1/systemone"

	defaultTypesafeJevModel    = "jev-1.14.0"
	defaultOpencodeZenJevModel = "jev-1.13-free"
	defaultOpencodeGoJevModel  = "jev-1.14"
)

type JevResolvedBackend struct {
	Provider  string `json:"provider"` // "typesafe" | "opencode_zen" | "opencode_go"
	Endpoint  string `json:"endpoint"` // full POST URL
	Model     string `json:"model"`    // model ID sent to System One API
	Source    string `json:"source"`   // human-readable credential source (never raw secret)
	AccountID string `json:"account_id,omitempty"`
	ProxyID   string `json:"proxy_id,omitempty"`
	apiKey    string // unexported: never serialized
	proxyURL  string // unexported: never serialized
	fallbacks []JevResolvedBackend
}

type JevStatusReport struct {
	GlobalEnabled     bool         `json:"global_enabled"`
	ConfiguredMode    string       `json:"configured_provider"`
	ConfiguredModel   string       `json:"configured_model,omitempty"`
	ConfiguredAccount string       `json:"configured_account_id,omitempty"`
	ConfiguredProxy   string       `json:"configured_proxy_id,omitempty"`
	TypesafeSource    string       `json:"typesafe_source,omitempty"`
	TypesafeKeys      []APIKeyView `json:"typesafe_keys"`
	HasTypesafeKey    bool         `json:"has_typesafe_key"`
	TypesafeKeyMasked string       `json:"typesafe_key_masked,omitempty"`
	HasOpencodeKey    bool         `json:"has_opencode_key"`
	OpencodeKeyMasked string       `json:"opencode_key_masked,omitempty"`
	Ready             bool         `json:"ready"`
	EffectiveProvider string       `json:"effective_provider,omitempty"`
	EffectiveModel    string       `json:"effective_model,omitempty"`
	Source            string       `json:"source,omitempty"`
	Error             string       `json:"error,omitempty"`
}

type JevSystemOneQuestion struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions,omitempty"`
	Criteria     map[string]string `json:"criteria,omitempty"`
}

type JevSystemOneRequest struct {
	Model     string                          `json:"model"`
	State     string                          `json:"state"`
	Questions map[string]JevSystemOneQuestion `json:"questions"`
}

type JevSystemOneAnswer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice,omitempty"`
	Confidence    float64            `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Noul          float64            `json:"noul,omitempty"`
}

type JevSystemOneResponse struct {
	Model   string                        `json:"model"`
	Answers map[string]JevSystemOneAnswer `json:"answers"`
	source  string
	Error   *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type JevSelectionResult struct {
	Mode              string  `json:"mode"` // "jev"
	JevProvider       string  `json:"jev_provider"`
	JevModel          string  `json:"jev_model"`
	Profile           string  `json:"profile"`
	Harness           string  `json:"harness"`
	Model             string  `json:"model"`
	Free              bool    `json:"free"`
	Effort            string  `json:"effort,omitempty"`
	ProfileConfidence float64 `json:"profile_confidence"`
	ModelConfidence   float64 `json:"model_confidence"`
	EffortConfidence  float64 `json:"effort_confidence,omitempty"`
	Calls             int     `json:"calls"`
	LatencyMs         int64   `json:"latency_ms"`
}

func readOpencodeVaultKey(vaultPath string, preferGo bool) (string, bool) {
	authPath := filepath.Join(vaultPath, ".local", "share", "opencode", "auth.json")
	raw, err := os.ReadFile(authPath)
	if err != nil {
		return "", false
	}
	var parsed map[string]struct {
		Type   string `json:"type"`
		Key    string `json:"key"`
		Access string `json:"access"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return "", false
	}
	order := []string{"opencode", "opencode-go", "zen"}
	if preferGo {
		order = []string{"opencode-go", "opencode", "zen"}
	}
	for _, k := range order {
		if entry, ok := parsed[k]; ok {
			if tok := strings.TrimSpace(entry.Key); tok != "" {
				return tok, true
			}
			if tok := strings.TrimSpace(entry.Access); tok != "" {
				return tok, true
			}
		}
	}
	return "", false
}

func findOpencodeAccountForJev(p Paths, reg Registry, wantedID string, preferGo bool) (Account, string, bool) {
	if wantedID != "" {
		for _, a := range reg.Accounts {
			if a.ID == wantedID && isRouterOpencodeAccount(a) {
				if key, ok := readOpencodeVaultKey(p.VaultPath(a.ID), preferGo); ok {
					return a, key, true
				}
			}
		}
		return Account{}, "", false
	}
	for _, a := range reg.Accounts {
		// Command Code accounts never supply OpenCode Go/Zen credentials.
		if !isRouterOpencodeAccount(a) {
			continue
		}
		if key, ok := readOpencodeVaultKey(p.VaultPath(a.ID), preferGo); ok {
			return a, key, true
		}
	}
	return Account{}, "", false
}

func resolveJevProxyURL(reg Registry, cfg JevConfig, accProxyID string) (string, string) {
	px := strings.TrimSpace(cfg.ProxyID)
	lower := strings.ToLower(px)
	switch {
	case lower == "direct" || lower == "none" || lower == "-":
		return "direct", ""
	case px == "" || lower == "auto" || lower == "default" || lower == "same_as_account":
		if accProxyID != "" {
			if pr, _, ok := findProxyByID(reg.Proxies, accProxyID); ok {
				return pr.ID, pr.URL
			}
		}
		return "direct", ""
	default:
		if pr, _, ok := findProxyByID(reg.Proxies, px); ok {
			return pr.ID, pr.URL
		}
		return "direct", ""
	}
}

func resolveJevBackend(p Paths, reg Registry) (JevResolvedBackend, error) {
	defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
	cfg := defs.JevConfig

	ocKeyDirect := strings.TrimSpace(cfg.OpencodeKey)

	buildTypesafe := func(keys []APIKeyEntry, source string) JevResolvedBackend {
		model := strings.TrimSpace(cfg.Model)
		if model == "" {
			model = defaultTypesafeJevModel
		}
		backends := make([]JevResolvedBackend, 0, len(keys))
		for _, k := range keys {
			pxID, pxURL := resolveJevProxyURL(reg, cfg, k.ProxyID)
			label := strings.TrimSpace(k.Label)
			if label == "" {
				label = strings.ToUpper(k.ID)
			}
			backends = append(backends, JevResolvedBackend{
				Provider: JevProviderTypesafe,
				Endpoint: defaultTypesafeSystemOneURL,
				Model:    model,
				Source:   label + " (" + source + ")",
				ProxyID:  pxID,
				apiKey:   strings.TrimSpace(k.APIKey),
				proxyURL: pxURL,
			})
		}
		first := backends[0]
		first.fallbacks = backends[1:]
		return first
	}

	buildOpencode := func(provider string) (JevResolvedBackend, error) {
		isGo := provider == JevProviderOpencodeGo
		endpoint := defaultOpencodeZenSystemOneURL
		defModel := defaultOpencodeZenJevModel
		if isGo {
			endpoint = defaultOpencodeGoSystemOneURL
			defModel = defaultOpencodeGoJevModel
		}
		model := strings.TrimSpace(cfg.Model)
		if model == "" {
			model = defModel
		}
		// Strip accidental opencode/ or opencode-go/ prefix if user entered full catalog ID
		model = strings.TrimPrefix(model, "opencode/")
		model = strings.TrimPrefix(model, "opencode-go/")

		if ocKeyDirect != "" {
			pxID, pxURL := resolveJevProxyURL(reg, cfg, "")
			return JevResolvedBackend{
				Provider: provider,
				Endpoint: endpoint,
				Model:    model,
				Source:   "OpenCode API key (Settings)",
				ProxyID:  pxID,
				apiKey:   ocKeyDirect,
				proxyURL: pxURL,
			}, nil
		}
		acc, key, ok := findOpencodeAccountForJev(p, reg, cfg.AccountID, isGo)
		if !ok {
			if cfg.AccountID != "" {
				return JevResolvedBackend{}, fmt.Errorf("OpenCode account %q has no signed-in API key for JEV", cfg.AccountID)
			}
			return JevResolvedBackend{}, errors.New("no signed-in OpenCode account or OpenCode API key found for JEV (sign in an OpenCode account or paste a Typesafe/OpenCode API key in Settings)")
		}
		pxID, pxURL := resolveJevProxyURL(reg, cfg, acc.ProxyID)
		return JevResolvedBackend{
			Provider:  provider,
			Endpoint:  endpoint,
			Model:     model,
			Source:    fmt.Sprintf("OpenCode account %s (%s)", acc.Label, acc.ID),
			AccountID: acc.ID,
			ProxyID:   pxID,
			apiKey:    key,
			proxyURL:  pxURL,
		}, nil
	}

	switch cfg.Provider {
	case JevProviderOpencodeZen:
		return buildOpencode(JevProviderOpencodeZen)
	case JevProviderOpencodeGo:
		return buildOpencode(JevProviderOpencodeGo)
	}

	keyCfg, err := loadAPIKeyConfig(p, typesafeKeys, cfg.TypesafeKey)
	if err != nil {
		return JevResolvedBackend{}, err
	}
	keys, source := keyCfg.effective(typesafeKeys)
	if len(keys) > 0 {
		return buildTypesafe(keys, source), nil
	}
	if cfg.Provider == JevProviderTypesafe {
		if keyCfg.OverrideEnabled {
			return JevResolvedBackend{}, errors.New("JEV TypeSafe override is on but has no enabled keys")
		}
		return JevResolvedBackend{}, errors.New("add a TypeSafe API key in Settings → Accounts → API Keys")
	}
	// Auto-prefer OpenCode Zen when no TypeSafe credential is available.
	if b, err := buildOpencode(JevProviderOpencodeZen); err == nil {
		return b, nil
	}
	return JevResolvedBackend{}, errors.New("JEV is not configured: add a TypeSafe API key in Accounts or connect an OpenCode account")
}

func makeJevHTTPClient(proxyURL string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
	}
	if strings.TrimSpace(proxyURL) != "" {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			port, err := strconv.Atoi(portStr)
			if err != nil {
				return nil, err
			}
			return dialViaSocks5(proxyURL, host, port, 10*time.Second)
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

type jevHTTPError struct {
	text   string
	status int
}

func (e *jevHTTPError) Error() string { return e.text }

func canRetryJev(err error) bool {
	var status *jevHTTPError
	if errors.As(err, &status) {
		switch status.status {
		case 401, 402, 403, 429:
			return true
		}
		return status.status >= 500
	}
	var networkErr *url.Error
	return errors.As(err, &networkErr)
}

func callJevSystemOne(ctx context.Context, backend JevResolvedBackend, reqBody JevSystemOneRequest) (JevSystemOneResponse, error) {
	if len(backend.fallbacks) == 0 {
		return callJevWithCredential(ctx, backend, reqBody)
	}
	var err error
	for i, candidate := range append([]JevResolvedBackend{backend}, backend.fallbacks...) {
		if ctx.Err() != nil {
			return JevSystemOneResponse{}, ctx.Err()
		}
		attemptCtx := ctx
		cancel := func() {}
		remaining := len(backend.fallbacks) + 1 - i
		if deadline, ok := ctx.Deadline(); ok && remaining > 1 {
			attemptCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remaining))
		}
		var response JevSystemOneResponse
		response, err = callJevWithCredential(attemptCtx, candidate, reqBody)
		cancel()
		if err == nil || !canRetryJev(err) {
			return response, err
		}
	}
	return JevSystemOneResponse{}, err
}

func callJevWithCredential(ctx context.Context, backend JevResolvedBackend, reqBody JevSystemOneRequest) (JevSystemOneResponse, error) {
	if strings.TrimSpace(reqBody.Model) == "" {
		reqBody.Model = backend.Model
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return JevSystemOneResponse{}, fmt.Errorf("marshal JEV request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, backend.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return JevSystemOneResponse{}, fmt.Errorf("build JEV HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if backend.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+backend.apiKey)
	}

	client := makeJevHTTPClient(backend.proxyURL, 20*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return JevSystemOneResponse{}, fmt.Errorf("JEV request to %s failed: %w", backend.Provider, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return JevSystemOneResponse{}, fmt.Errorf("read JEV response: %w", err)
	}
	var parsed JevSystemOneResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if parsed.Error != nil && strings.TrimSpace(parsed.Error.Message) != "" {
			msg = parsed.Error.Message
		}
		if backend.apiKey != "" {
			msg = strings.ReplaceAll(msg, backend.apiKey, "[redacted]")
		}
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return JevSystemOneResponse{}, &jevHTTPError{text: fmt.Sprintf("JEV %s HTTP %d: %s", backend.Provider, resp.StatusCode, msg), status: resp.StatusCode}
	}
	if parsed.Answers == nil {
		return JevSystemOneResponse{}, fmt.Errorf("JEV %s returned empty answers payload", backend.Provider)
	}
	parsed.source = backend.Source
	return parsed, nil
}

func formatSanitizedCatalogForJev(task string, catalog OrchestratorCatalog) string {
	var b strings.Builder
	b.WriteString("Task Request:\n")
	b.WriteString(strings.TrimSpace(task))

	hasModelNotes := false
	for _, models := range catalog.ModelsByHarness {
		for _, m := range models {
			if strings.TrimSpace(m.Note) != "" {
				hasModelNotes = true
				break
			}
		}
		if hasModelNotes {
			break
		}
	}
	if hasModelNotes {
		b.WriteString("\n\nPRIORITY ROUTING DIRECTIVE: Some models below carry a [PRIORITY USER NOTE]. Treat every user note as the HIGHEST-PRIORITY routing rule over generic model heuristics: match tasks to models whose note targets that task type, and DO NOT pick a model whose note restricts it to a different task class unless no other eligible model can handle the task.")
	}
	b.WriteString("\n\nAvailable Harnesses, Models (ID + paid/free + priority user notes), and Profiles (system_prompt, skills, mcp_servers):\n")

	harnesses := make([]string, 0, len(catalog.ModelsByHarness))
	for h := range catalog.ModelsByHarness {
		if len(catalog.ProfilesByHarness[h]) > 0 {
			harnesses = append(harnesses, h)
		}
	}
	sort.Slice(harnesses, func(i, j int) bool {
		return harnessRank(harnesses[i]) < harnessRank(harnesses[j])
	})

	for _, h := range harnesses {
		fmt.Fprintf(&b, "\n[Harness: %s]\nModels:\n", h)
		for _, m := range catalog.ModelsByHarness[h] {
			tier := "paid"
			if m.Free {
				tier = "free"
			}
			noteSuffix := ""
			if note := strings.TrimSpace(m.Note); note != "" {
				noteSuffix = fmt.Sprintf(" | PRIORITY USER NOTE: %s", strings.Join(strings.Fields(note), " "))
			}
			if len(m.ReasoningLevels) > 0 {
				fmt.Fprintf(&b, "  - %s (%s, reasoning=[%s])%s\n", m.ID, tier, strings.Join(m.ReasoningLevels, ", "), noteSuffix)
			} else {
				fmt.Fprintf(&b, "  - %s (%s)%s\n", m.ID, tier, noteSuffix)
			}
		}
		b.WriteString("Profiles:\n")
		for _, pr := range catalog.ProfilesByHarness[h] {
			skills := "none"
			if len(pr.Skills) > 0 {
				skills = strings.Join(pr.Skills, ", ")
			}
			mcps := "none"
			if len(pr.MCPServers) > 0 {
				mcps = strings.Join(pr.MCPServers, ", ")
			}
			prompt := strings.Join(strings.Fields(pr.SystemPrompt), " ")
			if len([]rune(prompt)) > 360 {
				prompt = string([]rune(prompt)[:359]) + "…"
			}
			fmt.Fprintf(&b, "  - %s | skills=[%s] | mcps=[%s] | prompt=%s\n", pr.ID, skills, mcps, prompt)
		}
	}
	return b.String()
}

func buildProfileCriteria(catalog OrchestratorCatalog, onlyHarness string) map[string]string {
	criteria := make(map[string]string)
	for h, profs := range catalog.ProfilesByHarness {
		if onlyHarness != "" && h != onlyHarness {
			continue
		}
		if len(catalog.ModelsByHarness[h]) == 0 {
			continue
		}
		for _, pr := range profs {
			skills := "none"
			if len(pr.Skills) > 0 {
				skills = strings.Join(pr.Skills, ", ")
			}
			mcps := "none"
			if len(pr.MCPServers) > 0 {
				mcps = strings.Join(pr.MCPServers, ", ")
			}
			prompt := strings.Join(strings.Fields(pr.SystemPrompt), " ")
			if len([]rune(prompt)) > 280 {
				prompt = string([]rune(prompt)[:279]) + "…"
			}
			criteria[pr.ID] = fmt.Sprintf("harness=%s | skills=[%s] | mcps=[%s] | system_prompt=%s", h, skills, mcps, prompt)
		}
	}
	return criteria
}

func buildModelCriteria(catalog OrchestratorCatalog, onlyHarness string) (map[string]string, map[string]struct {
	Harness string
	Model   OrchestratorModel
}) {
	criteria := make(map[string]string)
	lookup := make(map[string]struct {
		Harness string
		Model   OrchestratorModel
	})
	for h, models := range catalog.ModelsByHarness {
		if onlyHarness != "" && h != onlyHarness {
			continue
		}
		if len(catalog.ProfilesByHarness[h]) == 0 {
			continue
		}
		for _, m := range models {
			key := h + "::" + m.ID
			tier := "paid"
			if m.Free {
				tier = "free"
			}
			notePrefix := ""
			if note := strings.TrimSpace(m.Note); note != "" {
				notePrefix = fmt.Sprintf("PRIORITY USER RULE: %s | ", strings.Join(strings.Fields(note), " "))
			}
			if len(m.ReasoningLevels) > 0 {
				criteria[key] = fmt.Sprintf("%sharness=%s | model=%s | pricing=%s | reasoning_levels=[%s]", notePrefix, h, m.ID, tier, strings.Join(m.ReasoningLevels, ", "))
			} else {
				criteria[key] = fmt.Sprintf("%sharness=%s | model=%s | pricing=%s", notePrefix, h, m.ID, tier)
			}
			lookup[key] = struct {
				Harness string
				Model   OrchestratorModel
			}{Harness: h, Model: m}
		}
	}
	return criteria, lookup
}

func profileHarnessFromID(pid string) string {
	if slash := strings.IndexByte(pid, '/'); slash > 0 {
		return pid[:slash]
	}
	return ""
}

func answerProb(ans JevSystemOneAnswer, key string) float64 {
	if ans.Probabilities != nil {
		if p, ok := ans.Probabilities[key]; ok {
			return p
		}
	}
	if ans.Choice == key {
		if ans.Confidence > 0 {
			return ans.Confidence
		}
		return 1.0
	}
	return 0
}

func buildEffortCriteria(levels []string) map[string]string {
	desc := map[string]string{
		"off":     "Disable reasoning for trivial edits and lookups",
		"none":    "No reasoning overhead; instant direct answers for trivial edits or lookups",
		"minimal": "Minimal fast reasoning for very simple, mechanical changes",
		"low":     "Light, fast reasoning for straightforward edits, quick fixes, and simple tests",
		"medium":  "Balanced reasoning depth and speed for everyday engineering tasks",
		"high":    "Deep reasoning for complex debugging, multi-file architecture, code review, and subtle bugs",
		"xhigh":   "Extra-high reasoning depth for very hard architectural, concurrency, or reverse-engineering problems",
		"max":     "Maximum reasoning depth for the most difficult systems/security/RE tasks",
		"ultra":   "Maximum reasoning depth with automatic deep planning for extreme multi-step problems",
	}
	out := make(map[string]string, len(levels))
	for _, lv := range levels {
		k := strings.ToLower(strings.TrimSpace(lv))
		if k == "" {
			continue
		}
		if d, ok := desc[k]; ok {
			out[k] = d
		} else {
			out[k] = "Reasoning effort level: " + k
		}
	}
	return out
}

func chooseEffortWithJev(ctx context.Context, backend JevResolvedBackend, task string, harness, modelID, modelNote string, levels []string) (effort string, conf float64, called bool) {
	if len(levels) == 0 {
		return "", 0, false
	}
	if len(levels) == 1 {
		return levels[0], 1.0, false
	}
	crit := buildEffortCriteria(levels)
	if len(crit) <= 1 {
		for k := range crit {
			return k, 1.0, false
		}
		return "", 0, false
	}
	noteBlock := ""
	if n := strings.TrimSpace(modelNote); n != "" {
		noteBlock = fmt.Sprintf("Model Priority User Note: %s\n", strings.Join(strings.Fields(n), " "))
	}
	state := fmt.Sprintf("Task Request:\n%s\n\nSelected Harness: %s\nSelected Model: %s\n%sAvailable Reasoning Effort Levels: [%s]\n",
		strings.TrimSpace(task), harness, modelID, noteBlock, strings.Join(levels, ", "))
	resp, err := callJevSystemOne(ctx, backend, JevSystemOneRequest{
		Model: backend.Model,
		State: state,
		Questions: map[string]JevSystemOneQuestion{
			"effort": {
				Type:         "choice",
				Instructions: "Select the optimal reasoning effort level for this task and model. Use lower/faster levels (off/none/minimal/low) for trivial or mechanical tasks, medium for standard coding, and high/xhigh/max/ultra for complex architecture, deep debugging, reverse engineering, or critical code review.",
				Criteria:     crit,
			},
		},
	})
	if err != nil {
		return "", 0, true
	}
	ans, ok := resp.Answers["effort"]
	if !ok {
		return "", 0, true
	}
	ch := strings.ToLower(strings.TrimSpace(ans.Choice))
	if crit[ch] == "" {
		return "", 0, true
	}
	return ch, answerProb(ans, ch), true
}

// selectWithJev uses TypeSafe JEV System One API to choose a coherent (profile, model) pair
// strictly from the sanitized Punkt-2 OrchestratorCatalog.
func selectWithJev(ctx context.Context, backend JevResolvedBackend, task string, catalog OrchestratorCatalog) (JevSelectionResult, error) {
	task = strings.TrimSpace(task)
	if task == "" {
		return JevSelectionResult{}, errors.New("task description is required for JEV selection (--task)")
	}

	profileCriteria := buildProfileCriteria(catalog, "")
	modelCriteria, modelLookup := buildModelCriteria(catalog, "")
	if len(profileCriteria) == 0 || len(modelCriteria) == 0 {
		if catalog.EarliestResetTime != "" {
			return JevSelectionResult{}, fmt.Errorf("no eligible harnesses/models/profiles available for this Space (earliest reset: %s)", catalog.EarliestResetTime)
		}
		return JevSelectionResult{}, errors.New("no eligible harnesses/models/profiles available for this Space")
	}

	start := time.Now()
	// Fast path: if only 1 profile and 1 model exist total, return directly without wasting a round-trip.
	if len(profileCriteria) == 1 && len(modelCriteria) == 1 {
		var onlyProf string
		for k := range profileCriteria {
			onlyProf = k
		}
		var onlyModelKey string
		for k := range modelLookup {
			onlyModelKey = k
		}
		mEntry := modelLookup[onlyModelKey]
		eff, effConf, effCalled := chooseEffortWithJev(ctx, backend, task, mEntry.Harness, mEntry.Model.ID, mEntry.Model.Note, mEntry.Model.ReasoningLevels)
		calls := 0
		if effCalled {
			calls = 1
		}
		return JevSelectionResult{
			Mode:              "jev",
			JevProvider:       backend.Provider,
			JevModel:          backend.Model,
			Profile:           onlyProf,
			Harness:           mEntry.Harness,
			Model:             mEntry.Model.ID,
			Free:              mEntry.Model.Free,
			Effort:            eff,
			ProfileConfidence: 1,
			ModelConfidence:   1,
			EffortConfidence:  effConf,
			Calls:             calls,
			LatencyMs:         time.Since(start).Milliseconds(),
		}, nil
	}

	state := formatSanitizedCatalogForJev(task, catalog)
	questions := map[string]JevSystemOneQuestion{}
	if len(profileCriteria) > 1 {
		questions["profile"] = JevSystemOneQuestion{
			Type: "choice",
			Instructions: "Select the single best agent profile for this task based on each profile's system_prompt, skills, mcp_servers, and available harness models (including any PRIORITY USER NOTE rules on models). " +
				"Choose reviewer for code review, security audits, diff inspection, or PR review tasks; choose developer for implementation, architecture, debugging, testing, frontend/backend coding, or reverse engineering; match any other specialized profile when present. " +
				"When a model on a specific harness has a PRIORITY USER NOTE explicitly targeting this task class, prefer a matching profile on that harness.",
			Criteria: profileCriteria,
		}
	}
	if len(modelCriteria) > 1 {
		questions["model"] = JevSystemOneQuestion{
			Type: "choice",
			Instructions: "Select the single best model (harness::model_id) for this task. " +
				"HIGHEST PRIORITY: If any model has a PRIORITY USER RULE / PRIORITY USER NOTE, obey that user rule strictly over generic heuristics — prefer a model whose user rule targets this task class (e.g. small simple tasks, code review only, or complex long tasks), and AVOID selecting a model whose user rule restricts it to a different task class unless no other eligible model fits. " +
				"Otherwise, choose stronger frontier paid models for complex architecture, deep debugging, reverse engineering, or thorough code review, and fast or free models for simple, trivial, or smoke-test tasks.",
			Criteria: modelCriteria,
		}
	}

	calls := 1
	resp1, err := callJevSystemOne(ctx, backend, JevSystemOneRequest{
		Model:     backend.Model,
		State:     state,
		Questions: questions,
	})
	if err != nil {
		return JevSelectionResult{}, err
	}

	var profAns, modAns JevSystemOneAnswer
	if len(profileCriteria) == 1 {
		for k := range profileCriteria {
			profAns = JevSystemOneAnswer{Type: "choice", Choice: k, Confidence: 1, Probabilities: map[string]float64{k: 1}}
		}
	} else {
		profAns = resp1.Answers["profile"]
	}
	if len(modelCriteria) == 1 {
		for k := range modelCriteria {
			modAns = JevSystemOneAnswer{Type: "choice", Choice: k, Confidence: 1, Probabilities: map[string]float64{k: 1}}
		}
	} else {
		modAns = resp1.Answers["model"]
	}

	chosenProf := strings.TrimSpace(profAns.Choice)
	chosenModKey := strings.TrimSpace(modAns.Choice)
	profConf := answerProb(profAns, chosenProf)
	modConf := answerProb(modAns, chosenModKey)

	// Validate same-harness coherence.
	profOK := profileCriteria[chosenProf] != ""
	modEntry, modOK := modelLookup[chosenModKey]
	if !profOK || !modOK || profileHarnessFromID(chosenProf) != modEntry.Harness {
		// Find the best valid same-harness (profile, model) pair maximizing joint probability P(p) * P(m).
		// Use small floor epsilon so a specialized profile (P=0.99) isn't zeroed out if model mass went elsewhere.
		const eps = 1e-4
		bestScore := -1.0
		bestProf := ""
		bestModKey := ""

		profKeys := make([]string, 0, len(profileCriteria))
		for k := range profileCriteria {
			profKeys = append(profKeys, k)
		}
		sort.Strings(profKeys)
		modKeys := make([]string, 0, len(modelLookup))
		for k := range modelLookup {
			modKeys = append(modKeys, k)
		}
		sort.Strings(modKeys)

		for _, pk := range profKeys {
			ph := profileHarnessFromID(pk)
			pp := answerProb(profAns, pk)
			for _, mk := range modKeys {
				me := modelLookup[mk]
				if me.Harness != ph {
					continue
				}
				mp := answerProb(modAns, mk)
				score := (pp + eps) * (mp + eps)
				if score > bestScore {
					bestScore = score
					bestProf = pk
					bestModKey = mk
				}
			}
		}

		if bestProf == "" || bestModKey == "" {
			return JevSelectionResult{}, errors.New("JEV could not find a coherent (profile, model) pair within any single harness")
		}
		winHarness := profileHarnessFromID(bestProf)

		// Compute probability mass within the winning harness; if either dimension had low mass (< 0.25)
		// and multiple choices exist on that harness, run a fast constrained refinement call (~80ms).
		var profMass, modMass float64
		for _, pk := range profKeys {
			if profileHarnessFromID(pk) == winHarness {
				profMass += answerProb(profAns, pk)
			}
		}
		for _, mk := range modKeys {
			if modelLookup[mk].Harness == winHarness {
				modMass += answerProb(modAns, mk)
			}
		}

		subProfCrit := buildProfileCriteria(catalog, winHarness)
		subModCrit, _ := buildModelCriteria(catalog, winHarness)
		q2 := map[string]JevSystemOneQuestion{}
		if profMass < 0.25 && len(subProfCrit) > 1 {
			q2["profile"] = JevSystemOneQuestion{
				Type:         "choice",
				Instructions: fmt.Sprintf("Choose the best %s profile for this task.", winHarness),
				Criteria:     subProfCrit,
			}
		}
		if modMass < 0.25 && len(subModCrit) > 1 {
			q2["model"] = JevSystemOneQuestion{
				Type:         "choice",
				Instructions: fmt.Sprintf("Choose the best %s model for this task. HIGHEST PRIORITY: strictly obey any PRIORITY USER RULE attached to a model over generic heuristics.", winHarness),
				Criteria:     subModCrit,
			}
		}
		if len(q2) > 0 {
			calls++
			if resp2, err2 := callJevSystemOne(ctx, backend, JevSystemOneRequest{
				Model:     backend.Model,
				State:     state,
				Questions: q2,
			}); err2 == nil {
				if a, ok := resp2.Answers["profile"]; ok && subProfCrit[strings.TrimSpace(a.Choice)] != "" {
					bestProf = strings.TrimSpace(a.Choice)
					profAns = a
				}
				if a, ok := resp2.Answers["model"]; ok {
					if _, exists := modelLookup[strings.TrimSpace(a.Choice)]; exists {
						bestModKey = strings.TrimSpace(a.Choice)
						modAns = a
					}
				}
			}
		}

		chosenProf = bestProf
		chosenModKey = bestModKey
		modEntry = modelLookup[chosenModKey]
		profConf = answerProb(profAns, chosenProf)
		modConf = answerProb(modAns, chosenModKey)
	}

	eff, effConf, effCalled := chooseEffortWithJev(ctx, backend, task, modEntry.Harness, modEntry.Model.ID, modEntry.Model.Note, modEntry.Model.ReasoningLevels)
	if effCalled {
		calls++
	}

	return JevSelectionResult{
		Mode:              "jev",
		JevProvider:       backend.Provider,
		JevModel:          backend.Model,
		Profile:           chosenProf,
		Harness:           modEntry.Harness,
		Model:             modEntry.Model.ID,
		Free:              modEntry.Model.Free,
		Effort:            eff,
		ProfileConfidence: profConf,
		ModelConfidence:   modConf,
		EffortConfidence:  effConf,
		Calls:             calls,
		LatencyMs:         time.Since(start).Milliseconds(),
	}, nil
}

func buildJevStatusReport(p Paths, reg Registry) JevStatusReport {
	defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
	pub := sanitizeGlobalDefaultsForPublic(defs)
	rep := JevStatusReport{
		GlobalEnabled:     defs.JevAutoSelect == nil || *defs.JevAutoSelect,
		ConfiguredMode:    pub.JevConfig.Provider,
		ConfiguredModel:   pub.JevConfig.Model,
		ConfiguredAccount: pub.JevConfig.AccountID,
		ConfiguredProxy:   pub.JevConfig.ProxyID,
		HasOpencodeKey:    pub.JevConfig.HasOpencodeKey,
		OpencodeKeyMasked: pub.JevConfig.OpencodeKeyMasked,
	}
	if cfg, err := loadAPIKeyConfig(p, typesafeKeys, defs.JevConfig.TypesafeKey); err == nil {
		keys, source := cfg.effective(typesafeKeys)
		rep.TypesafeSource = source
		rep.TypesafeKeys = apiKeyViews(keys, reg.Proxies)
		if len(keys) > 0 {
			rep.HasTypesafeKey = true
			rep.TypesafeKeyMasked = maskSecretKey(keys[0].APIKey)
		}
	}
	backend, err := resolveJevBackend(p, reg)
	if err != nil {
		rep.Ready = false
		rep.Error = err.Error()
		return rep
	}
	rep.Ready = true
	rep.EffectiveProvider = backend.Provider
	rep.EffectiveModel = backend.Model
	rep.Source = backend.Source
	return rep
}

func cmdSelect(p Paths, args []string) {
	fs := flag.NewFlagSet("select", flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID; use its ID-scoped policy")
	taskFlag := fs.String("task", "", "task description for agent selection")
	harnessFlag := fs.String("harness", "", "optional harness filter ("+supportedHarnessIDs()+")")
	roleFlag := fs.String("role", "", "optional role filter")
	excludeFlag := fs.String("exclude-account", "", "comma-separated account IDs to exclude")
	_ = fs.Parse(args)

	task := strings.TrimSpace(*taskFlag)
	if task == "" && fs.NArg() > 0 {
		task = strings.TrimSpace(strings.Join(fs.Args(), " "))
	}

	harnessFilter := strings.ToLower(strings.TrimSpace(*harnessFlag))
	if harnessFilter != "" {
		if _, _, ok := findHarnessSpec(harnessFilter); !ok {
			fatal("unsupported harness %q", harnessFilter)
		}
	}

	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	ws, err := resolveSpaceWorkspace(p, reg, *cwdFlag, *spaceFlag, *spaceIDFlag, false)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	policy := resolveWorkspacePolicy(reg, st.Profiles, ws)
	if policy.JevAutoSelect && (harnessFilter != "" || strings.TrimSpace(*roleFlag) != "") {
		fatal("JEV auto-selection is ENFORCED for Space %s: do not constrain JEV with --harness or --role; pass only --task \"...\"", ws.SpaceKey)
	}
	snaps := fetchAllQuotaSnapshots(st)
	leases := pruneAndListLeases(p)
	leaseCounts := countLeasesByAccount(leases)

	exclude := map[string]bool{}
	for _, id := range splitCSV(*excludeFlag) {
		exclude[id] = true
	}

	catalog := buildOrchestratorCatalog(reg, st, snaps, policy, harnessFilter, strings.TrimSpace(*roleFlag), exclude, leaseCounts)
	if !policy.JevAutoSelect {
		out := map[string]any{
			"mode":                "manual",
			"message":             "JEV auto-selection is disabled for this Space; select profile and model directly from models_by_harness and profiles_by_harness.",
			"models_by_harness":   catalog.ModelsByHarness,
			"profiles_by_harness": catalog.ProfilesByHarness,
		}
		if catalog.EarliestResetTime != "" {
			out["earliest_reset_time"] = catalog.EarliestResetTime
		}
		printJSON(out)
		return
	}

	if task == "" {
		fatal("usage: herdr-pool select --task \"<task description>\" [--cwd <path>] [--exclude-account id1,id2]")
	}
	backend, err := resolveJevBackend(p, reg)
	if err != nil {
		fatal("JEV backend unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	res, err := selectWithJev(ctx, backend, task, catalog)
	if err != nil {
		fatal("JEV selection failed: %v", err)
	}
	printJSON(res)
}

func cmdJev(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool jev <status|test|models>")
	}
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	switch args[0] {
	case "status":
		printJSON(buildJevStatusReport(p, reg))
	case "models":
		refreshJevCatalog(p, reg)
	case "test":
		rep := buildJevStatusReport(p, reg)
		backend, err := resolveJevBackend(p, reg)
		if err != nil {
			printJSON(map[string]any{
				"ok":     false,
				"error":  err.Error(),
				"status": rep,
			})
			return
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		resp, err := callJevSystemOne(ctx, backend, JevSystemOneRequest{
			Model: backend.Model,
			State: "Task: Review a git diff for race conditions, input validation bugs, and security issues without modifying code.",
			Questions: map[string]JevSystemOneQuestion{
				"profile": {
					Type:         "choice",
					Instructions: "Select the best agent profile for this task.",
					Criteria: map[string]string{
						"developer": "Full-stack implementation, architecture, debugging, testing, and reverse engineering",
						"reviewer":  "Read-only code review, diff inspection, and security auditing",
					},
				},
			},
		})
		latency := time.Since(start).Milliseconds()
		if err != nil {
			printJSON(map[string]any{
				"ok":         false,
				"provider":   backend.Provider,
				"model":      backend.Model,
				"source":     backend.Source,
				"latency_ms": latency,
				"error":      err.Error(),
				"status":     rep,
			})
			return
		}
		ans := resp.Answers["profile"]
		printJSON(map[string]any{
			"ok":         true,
			"provider":   backend.Provider,
			"model":      resp.Model,
			"source":     resp.source,
			"choice":     ans.Choice,
			"confidence": ans.Confidence,
			"latency_ms": latency,
			"status":     rep,
		})
	default:
		fatal("unknown jev subcommand %q (expected: status, test, models)", args[0])
	}
}
