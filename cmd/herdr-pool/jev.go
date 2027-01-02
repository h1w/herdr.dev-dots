package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/modelcards"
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
	Provider     string `json:"provider"` // "typesafe" | "opencode_zen" | "opencode_go"
	Endpoint     string `json:"endpoint"` // full POST URL
	Model        string `json:"model"`    // model ID sent to System One API
	Source       string `json:"source"`   // human-readable credential source (never raw secret)
	AccountID    string `json:"account_id,omitempty"`
	ProxyID      string `json:"proxy_id,omitempty"`
	apiKey       string // unexported: never serialized
	proxyURL     string // unexported: never serialized
	fallbacks    []JevResolvedBackend
	alternatives []JevResolvedBackend
}

type JevStatusReport struct {
	Cards             modelcards.Report `json:"cards"`
	GlobalEnabled     bool              `json:"global_enabled"`
	ConfiguredMode    string            `json:"configured_provider"`
	ConfiguredModel   string            `json:"configured_model,omitempty"`
	ConfiguredAccount string            `json:"configured_account_id,omitempty"`
	ConfiguredProxy   string            `json:"configured_proxy_id,omitempty"`
	TypesafeSource    string            `json:"typesafe_source,omitempty"`
	TypesafeKeys      []APIKeyView      `json:"typesafe_keys"`
	HasTypesafeKey    bool              `json:"has_typesafe_key"`
	TypesafeKeyMasked string            `json:"typesafe_key_masked,omitempty"`
	HasOpencodeKey    bool              `json:"has_opencode_key"`
	OpencodeKeyMasked string            `json:"opencode_key_masked,omitempty"`
	Ready             bool              `json:"ready"`
	EffectiveProvider string            `json:"effective_provider,omitempty"`
	EffectiveModel    string            `json:"effective_model,omitempty"`
	Source            string            `json:"source,omitempty"`
	Error             string            `json:"error,omitempty"`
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
			if a.ID == wantedID && a.canUseJev() {
				if key, ok := readOpencodeVaultKey(p.VaultPath(a.ID), preferGo); ok {
					return a, key, true
				}
			}
		}
		return Account{}, "", false
	}
	for _, a := range reg.Accounts {
		// Command Code and JEV-disabled accounts never supply OpenCode Go/Zen credentials.
		if !a.canUseJev() {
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
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Never include a provider error body. It may echo the task, credentials or other input.
		return JevSystemOneResponse{}, &jevHTTPError{text: fmt.Sprintf("JEV %s HTTP %d", backend.Provider, resp.StatusCode), status: resp.StatusCode}
	}
	var parsed JevSystemOneResponse
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Error != nil {
		return JevSystemOneResponse{}, fmt.Errorf("JEV %s returned an invalid answer", backend.Provider)
	}
	if parsed.Answers == nil {
		return JevSystemOneResponse{}, fmt.Errorf("JEV %s returned empty answers payload", backend.Provider)
	}
	parsed.source = backend.Source
	return parsed, nil
}

type jevProfileDefinition struct {
	id                   string
	prompt, skills, mcps string
	profiles             []string
}

func normalizedList(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

func profileDefinitions(catalog OrchestratorCatalog) []jevProfileDefinition {
	type key struct{ prompt, skills, mcps string }
	groups := map[key][]string{}
	for h, ps := range catalog.ProfilesByHarness {
		if len(catalog.ModelsByHarness[h]) == 0 {
			continue
		}
		for _, p := range ps {
			k := key{strings.Join(strings.Fields(p.SystemPrompt), " "), normalizedList(p.Skills), normalizedList(p.MCPServers)}
			groups[k] = append(groups[k], p.ID)
		}
	}
	keys := make([]key, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.prompt != b.prompt {
			return a.prompt < b.prompt
		}
		if a.skills != b.skills {
			return a.skills < b.skills
		}
		return a.mcps < b.mcps
	})
	out := make([]jevProfileDefinition, 0, len(keys))
	for i, k := range keys {
		ids := groups[k]
		sort.Strings(ids)
		out = append(out, jevProfileDefinition{fmt.Sprintf("role-%02d", i+1), k.prompt, k.skills, k.mcps, ids})
	}
	return out
}

func formatSanitizedCatalogForJev(task string, definitions []jevProfileDefinition, criteria map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Task request\n%s\n\n", strings.TrimSpace(task))
	b.WriteString("Options use harness::model@effort. No suffix means no override. @off explicitly disables reasoning.\n")
	fmt.Fprintf(&b, "pool = limits from eligible accounts at this effort. Tier can be free|paid|?. ctx or in = context/input tokens, out = max output tokens, image = image input (1=yes, 0=no, ?=unknown). reserve=low = every eligible metered route for this effort is known to have under %d%% quota left. A missing marker gives no guarantee about quota.\n", jevLowReservePercent)
	b.WriteString("ref = Models.dev reference declarations for tools and json structured output (1=yes, 0=no, ?=unknown). They do not guarantee this endpoint.\n")
	b.WriteString("base = BenchLM scores 0-100, shared by all efforts of the verified model release. code=coding, agent=agentic, reason=reasoning, follow=instruction following. Higher is better.\n")
	b.WriteString("mode = effort-specific scores 0-100. aa5=Artificial Analysis Intelligence Index v5. fc2=FrontierCode 2.0 as a percent on Codex. Higher is better.\n")
	b.WriteString("? = unknown or not measured, never zero or unlimited. A shown 0 is a real score. ~ = estimated from weaker evidence. * = sensitive to configuration.\n")
	for _, card := range criteria {
		if strings.Contains(card, " | manual(") {
			b.WriteString("manual(...) = the named fields are user-entered and unverified because no published value was available. Treat them as real evidence, less certain than published scores.\n")
			break
		}
	}
	for _, d := range definitions {
		p := d.prompt
		if runes := []rune(p); len(runes) > 360 {
			p = string(runes[:359]) + "…"
		}
		fmt.Fprintf(&b, "\n%s profiles=[%s] skills=[%s] mcps=[%s] prompt=%s\n", d.id, strings.Join(d.profiles, ", "), d.skills, d.mcps, p)
	}
	if len(criteria) == 1 {
		for key, card := range criteria {
			fmt.Fprintf(&b, "\nOnly model %s | %s\n", key, card)
		}
	}
	return b.String()
}

func buildProfileCriteria(definitions []jevProfileDefinition) map[string]string {
	out := map[string]string{}
	for _, d := range definitions {
		for _, id := range d.profiles {
			out[id] = "harness=" + profileHarnessFromID(id) + " | description=" + d.id
		}
	}
	return out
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
			if p < 0 || p > 1 {
				return 0
			}
			return p
		}
	}
	if ans.Choice == key {
		if ans.Confidence > 0 && ans.Confidence <= 1 {
			return ans.Confidence
		}
		return 1.0
	}
	return 0
}

// A malformed choice can still carry usable probabilities. Consider only
// scores attached to keys in this particular question, breaking ties by ID.
func jevGroupWinner(answer JevSystemOneAnswer, criteria map[string]string) string {
	if key := strings.TrimSpace(answer.Choice); key != "" {
		if _, ok := criteria[key]; ok {
			return key
		}
	}
	var best string
	var score float64
	for _, k := range slices.Sorted(maps.Keys(criteria)) {
		if p := answerProb(answer, k); p > score {
			best, score = k, p
		}
	}
	return best
}

type jevChoiceOption struct {
	harness string
	model   OrchestratorModel
	effort  string
}

func (m OrchestratorModel) effortTier(level string) string {
	if tier := m.localFacts[level].tier; tier != "" {
		return tier
	}
	if len(m.localFacts) == 0 && m.Free {
		return "free"
	}
	return "?"
}

// Rank only the free choices still present after account and Space filters.
// One unfamiliar level makes the maximum for that model ambiguous.
func highestFreeEffortRank(m OrchestratorModel) (int, bool) {
	maxRank := -1
	for _, level := range m.ReasoningLevels {
		if level == "" || m.effortTier(level) != "free" {
			continue
		}
		rank, ok := reasoningEffortRank(level)
		if !ok {
			return 0, false
		}
		maxRank = max(maxRank, rank)
	}
	return maxRank, maxRank >= 0
}

func buildJevModelOptions(catalog OrchestratorCatalog) (map[string]string, map[string]jevChoiceOption) {
	type modelOption struct {
		key, card string
		option    jevChoiceOption
	}
	entries := make([]modelOption, 0)
	promptNonBlank := strings.TrimSpace(catalog.jevModelPrompt) != ""
	for h, ms := range catalog.ModelsByHarness {
		if len(catalog.ProfilesByHarness[h]) == 0 {
			continue
		}
		for _, m := range ms {
			highestRank, rankable := 0, false
			if promptNonBlank {
				highestRank, rankable = highestFreeEffortRank(m)
			}
			levels := m.ReasoningLevels
			if len(levels) == 0 {
				levels = []string{""}
			}
			for _, eff := range levels {
				suffix := ""
				if eff != "" {
					suffix = "@" + eff
				}
				key := h + "::" + m.ID + suffix
				card := m.CardCriteria[eff]
				if card == "" {
					card = fmt.Sprintf("pool(%s ctx=? out=? image=?) | ref(?) | base(?) | mode(?)", m.effortTier(eff))
				}
				if rankable && eff != "" && m.effortTier(eff) == "free" {
					if rank, _ := reasoningEffortRank(eff); rank == highestRank {
						card += " | highest=1"
					} else {
						card += " | highest=0"
					}
				}
				entries = append(entries, modelOption{key, card, jevChoiceOption{h, m, eff}})
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].key == entries[j].key {
			if entries[i].option.model.ID == entries[j].option.model.ID {
				return entries[i].option.effort < entries[j].option.effort
			}
			return entries[i].option.model.ID < entries[j].option.model.ID
		}
		return entries[i].key < entries[j].key
	})
	opts := map[string]jevChoiceOption{}
	criteria := map[string]string{}
	counts := map[string]int{}
	for _, e := range entries {
		counts[e.key]++
	}
	for i, e := range entries {
		key := e.key
		if counts[key] > 1 {
			key = fmt.Sprintf("option-%03d", i+1)
		}
		opts[key] = e.option
		if counts[e.key] > 1 {
			e.card = fmt.Sprintf("harness=%s model=%s effort=%s | %s", e.option.harness, e.option.model.ID, e.option.effort, e.card)
		}
		criteria[key] = e.card
	}
	return criteria, opts
}

const jevModelInstructionStem = `Choose one model and effort on the profile harness.
1. Apply explicit user requirements first. Check provider, capabilities and input/output limits. Reject image=0 for screenshots. A truly massive input must fit. Once the input fits, ignore unused capacity. Extra context has no quality value.
2. Compare relevant scores for suitable candidates. Higher wins within the same metric. For coding compare code first, then agent and fc2. For debugging and review use code and reason. For complex tool use compare agent. For analysis compare reason and aa5. For precise instructions compare follow. Compare base scores across releases. Use aa5 and fc2 only for the measured effort. Count manual scores. Prefer published evidence on the same field. Never sum different metrics or borrow scores. Unknown quality cannot beat strong evidence by context size.
3. Start with the best paid route that has quota. Choose paid if better or closely matched. Choose the strongest fitting free model when clearly better, when requested, or when all fitting paid routes are absent or reserve=low. Preserve hard requirements before saving quota.
4. Choose effort within that model. Effort labels never measure skill across models.`
const jevLeastSufficientFallback = "Prefer the least sufficient effort."
const jevHighestEffortNote = "For ranked free efforts, highest=1 means the best effort within that model. Never compare models using highest. Free defaults and unranked efforts may omit the marker."

// Give System One a comparison for each measured skill. In particular,
// multiple efforts of one model must not give it extra weight. Only JEV
// decides which skills and hard requirements matter for the task.
func jevModelComparison(opts map[string]jevChoiceOption) string {
	best := make(map[string]map[string]float64)
	low := false
	for _, opt := range opts {
		facts := opt.model.localFacts[opt.effort]
		if facts.lowReserve {
			low = true
			continue
		}
		tier := opt.model.effortTier(opt.effort)
		if best[tier] == nil {
			best[tier] = make(map[string]float64)
		}
		for metric, score := range facts.scores {
			best[tier][metric] = max(best[tier][metric], score)
		}
	}
	if best["free"] == nil {
		return ""
	}
	if low && len(best) == 1 {
		return "QUOTA ALERT. Enforce hard requirements FIRST. Screenshots require image=1. All paid options are running out of quota. Pick a compatible free model even if its scores are lower. If no free option qualifies, use paid.\n"
	}
	var b strings.Builder
	const nearTie = 3
	for _, metric := range []string{"code", "agent", "reason", "follow", "aa5", "fc2"} {
		paid, hasPaid := best["paid"][metric]
		free, hasFree := best["free"][metric]
		if !hasPaid || !hasFree {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("Best scores per skill among eligible options without a low reserve marker, if compatible with the task.\n")
		}
		fmt.Fprintf(&b, "%s paid=%g free=%g ", metric, paid, free)
		switch unknown := best["?"][metric]; {
		case unknown > max(paid, free):
			fmt.Fprintf(&b, "(highest score %g has unknown pricing). ", unknown)
		case free > paid+nearTie:
			b.WriteString("(free leads). ")
		case paid > free+nearTie:
			b.WriteString("(paid leads). ")
		default:
			b.WriteString("(near tie, prefer paid). ")
		}
	}
	if b.Len() != 0 {
		b.WriteByte('\n')
	}
	return b.String()
}

func buildJevSelectionRequest(task string, catalog OrchestratorCatalog) (JevSystemOneRequest, map[string]string, map[string]jevChoiceOption, error) {
	definitions := profileDefinitions(catalog)
	profiles := buildProfileCriteria(definitions)
	criteria, opts := buildJevModelOptions(catalog)
	if len(opts) == 0 || len(profiles) == 0 {
		return JevSystemOneRequest{}, nil, nil, errors.New("no eligible harnesses/models/profiles available for this Space")
	}
	state := formatSanitizedCatalogForJev(task, definitions, criteria)
	questions := map[string]JevSystemOneQuestion{}
	if len(profiles) > 1 {
		instructions := "Choose a listed profile for the task on the same harness as the model. Use shared role descriptions. Do not invent missing task details."
		if prompt := strings.TrimSpace(catalog.jevProfilePrompt); prompt != "" {
			instructions += "\n\n" + prompt
		}
		questions["profile"] = JevSystemOneQuestion{Type: "choice", Instructions: instructions, Criteria: profiles}
	}
	if len(opts) > 1 {
		stem := jevModelComparison(opts) + jevModelInstructionStem
		instructions := stem + " " + jevLeastSufficientFallback
		if prompt := strings.TrimSpace(catalog.jevModelPrompt); prompt != "" {
			instructions = stem + " Use the least sufficient effort only as a fallback where no user preference applies."
			for _, card := range criteria {
				if strings.HasSuffix(card, " | highest=1") {
					instructions += "\n\n" + jevHighestEffortNote
					break
				}
			}
			instructions += "\n\n" + prompt
		}
		questions["model"] = JevSystemOneQuestion{Type: "choice", Instructions: instructions, Criteria: criteria}
	}
	return JevSystemOneRequest{State: state, Questions: questions}, profiles, opts, nil
}

// System One caps ChoiceQuestion.criteria at 255 entries. This can happen
// even with a modest model catalog once we expand the allowed efforts.
// Compare candidates within each harness first so that no harness loses
// all of its candidates before the joint decision. Scores from separate
// questions are never compared with each other.
const jevChoiceLimit = 255

func shortlistJevOptions(ctx context.Context, backend JevResolvedBackend, req JevSystemOneRequest, opts map[string]jevChoiceOption, profiles map[string]string) (int, error) {
	calls := 0
	for {
		batch := JevSystemOneRequest{Model: backend.Model, State: req.State, Questions: map[string]JevSystemOneQuestion{}}
		parents := map[string]string{}
		finalists := map[string]map[string]string{}
		for _, name := range []string{"profile", "model"} {
			q := req.Questions[name]
			if len(q.Criteria) <= jevChoiceLimit {
				continue
			}
			finalists[name] = map[string]string{}
			byHarness := map[string][]string{}
			for _, key := range slices.Sorted(maps.Keys(q.Criteria)) {
				h := profileHarnessFromID(key)
				if name == "model" {
					h = opts[key].harness
				}
				byHarness[h] = append(byHarness[h], key)
			}
			for _, h := range slices.Sorted(maps.Keys(byHarness)) {
				keys := byHarness[h]
				if len(keys) == 1 {
					finalists[name][keys[0]] = q.Criteria[keys[0]]
					continue
				}
				count := (len(keys) + jevChoiceLimit - 1) / jevChoiceLimit
				for group := range slices.Chunk(keys, (len(keys)+count-1)/count) {
					id := fmt.Sprintf("%s_%03d", name, len(parents)+1)
					criteria := map[string]string{}
					for _, k := range group {
						criteria[k] = q.Criteria[k]
					}
					parents[id] = name
					batch.Questions[id] = JevSystemOneQuestion{Type: "choice", Criteria: criteria,
						Instructions: "Pick the strongest candidate for this task in this group. " + q.Instructions}
				}
			}
		}
		if len(finalists) == 0 {
			return calls, nil
		}
		if len(batch.Questions) == 0 {
			return calls, errors.New("too many distinct harnesses for a JEV decision")
		}
		response, err := callJevSystemOne(ctx, backend, batch)
		if err != nil {
			return calls, err
		}
		calls++
		for id, parent := range parents {
			k := jevGroupWinner(response.Answers[id], batch.Questions[id].Criteria)
			card, ok := batch.Questions[id].Criteria[k]
			if !ok {
				return calls, fmt.Errorf("JEV returned an invalid choice for group %s", id)
			}
			finalists[parent][k] = card
		}
		for name, selected := range finalists {
			// The profile criteria are also the caller's validated profile set.
			clear(req.Questions[name].Criteria)
			maps.Copy(req.Questions[name].Criteria, selected)
			switch name {
			case "model":
				maps.DeleteFunc(opts, func(k string, _ jevChoiceOption) bool {
					_, ok := selected[k]
					return !ok
				})
			case "profile":
				maps.DeleteFunc(profiles, func(k string, _ string) bool {
					_, ok := selected[k]
					return !ok
				})
			}
		}
	}
}

// A failed shortlist or an invalid final choice must be retried on the next
// listed model with a fresh catalog. Never mix scores from different engines.
func selectWithJev(ctx context.Context, backend JevResolvedBackend, task string, catalog OrchestratorCatalog) (JevSelectionResult, error) {
	start := time.Now()
	var result JevSelectionResult
	err := tryJevBackends(ctx, backend, func(ctx context.Context, b JevResolvedBackend) error {
		var err error
		result, err = selectWithJevAttempt(ctx, b, task, catalog)
		return err
	})
	if err == nil {
		result.LatencyMs = time.Since(start).Milliseconds()
	}
	return result, err
}

// Ask only for dimensions with a choice. If the harnesses disagree,
// repair from the same response using only positively scored alternatives.
func selectWithJevAttempt(ctx context.Context, backend JevResolvedBackend, task string, catalog OrchestratorCatalog) (JevSelectionResult, error) {
	task = strings.TrimSpace(task)
	if task == "" {
		return JevSelectionResult{}, errors.New("task description is required for JEV selection (--task)")
	}
	request, profiles, opts, err := buildJevSelectionRequest(task, catalog)
	if err != nil {
		return JevSelectionResult{}, err
	}
	request.Model = backend.Model
	calls, err := shortlistJevOptions(ctx, backend, request, opts, profiles)
	if err != nil {
		return JevSelectionResult{}, err
	}
	var response JevSystemOneResponse
	if len(profiles) > 1 || len(opts) > 1 {
		resp, err := callJevSystemOne(ctx, backend, request)
		if err != nil {
			return JevSelectionResult{}, err
		}
		response = resp
		calls++
	}
	pAns, mAns := response.Answers["profile"], response.Answers["model"]
	pKeys := slices.Sorted(maps.Keys(profiles))
	mKeys := slices.Sorted(maps.Keys(opts))
	if len(profiles) == 1 {
		pAns = JevSystemOneAnswer{Choice: pKeys[0], Confidence: 1}
	}
	if len(opts) == 1 {
		mAns = JevSystemOneAnswer{Choice: mKeys[0], Confidence: 1}
	}
	chosenP := strings.TrimSpace(pAns.Choice)
	chosenM := strings.TrimSpace(mAns.Choice)
	pValid := profiles[chosenP] != ""
	_, mValid := opts[chosenM]
	// Invalid hallucinations are usable only when the response scored valid alternatives.
	validPScore := false
	for _, k := range pKeys {
		if answerProb(pAns, k) > 0 {
			validPScore = true
		}
	}
	validMScore := false
	for _, k := range mKeys {
		if answerProb(mAns, k) > 0 {
			validMScore = true
		}
	}
	if !pValid && !validPScore {
		return JevSelectionResult{}, errors.New("JEV returned an invalid profile choice without valid scored alternatives")
	}
	if !mValid && !validMScore {
		return JevSelectionResult{}, errors.New("JEV returned an invalid model choice without valid scored alternatives")
	}
	if !pValid {
		chosenP = ""
	}
	if !mValid {
		chosenM = ""
	}
	coherent := func(pk, mk string) bool { return pk != "" && mk != "" && profileHarnessFromID(pk) == opts[mk].harness }
	if !coherent(chosenP, chosenM) {
		best := -1.0
		bp, bm := "", ""
		for _, pk := range pKeys {
			for _, mk := range mKeys {
				if profileHarnessFromID(pk) != opts[mk].harness {
					continue
				}
				pp, mp := answerProb(pAns, pk), answerProb(mAns, mk)
				if pp <= 0 || mp <= 0 {
					continue
				}
				score := pp * mp
				if score > best {
					best, bp, bm = score, pk, mk
				}
			}
		}
		if bp == "" || bm == "" {
			return JevSelectionResult{}, errors.New("JEV could not find a coherent scored (profile, model) pair within any single harness")
		}
		chosenP, chosenM = bp, bm
	}
	selected := opts[chosenM]
	result := JevSelectionResult{
		Mode:              "jev",
		JevProvider:       backend.Provider,
		JevModel:          backend.Model,
		Profile:           chosenP,
		Harness:           selected.harness,
		Model:             selected.model.ID,
		Free:              selected.model.Free,
		Effort:            selected.effort,
		ProfileConfidence: answerProb(pAns, chosenP),
		ModelConfidence:   answerProb(mAns, chosenM),
		Calls:             calls,
	}
	if selected.effort != "" {
		result.EffortConfidence = answerProb(mAns, chosenM)
	}
	return result, nil
}

func buildJevStatusReport(p Paths, reg Registry) JevStatusReport {
	defs := normalizeGlobalDefaults(reg.Defaults, reg.Proxies)
	pub := sanitizeGlobalDefaultsForPublic(defs)
	rep := JevStatusReport{
		Cards:             cardStore(p).Status(),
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
	backend, err := resolveJevRoute(p, reg, false)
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
	attachModelCards(p, catalog)
	backend, err := resolveJevRoute(p, reg, false)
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
		fatal("usage: herdr-pool jev <status|test|models|priority|set-priority|cards>")
	}
	if args[0] == "cards" {
		cmdJevCards(p, args[1:])
		return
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
	case "priority", "set-priority":
		status, err := runJevPriority(p, reg, args)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(status)
	case "test":
		cards := len(args) == 2 && args[1] == "--cards"
		if !cards && len(args) != 1 {
			fatal("usage: herdr-pool jev test [--cards]")
		}
		rep := buildJevStatusReport(p, reg)
		backend, err := resolveJevRoute(p, reg, cards)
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
		var resp JevSystemOneResponse
		err = tryJevBackends(ctx, backend, func(ctx context.Context, b JevResolvedBackend) error {
			backend = b
			var err error
			req := JevSystemOneRequest{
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
			}
			if cards {
				req = cardLinkRequest(b.Model, []modelcards.LinkQuestion{{
					Hint:       "deepseek/deepseek-v4.1-flash-1214",
					Candidates: []modelcards.LinkCandidate{{Key: "openrouter/deepseek/deepseek-v4.1-flash-1214", Canonical: "deepseek/deepseek-v4.1-flash-1214", Release: "2026-12-14"}},
				}})
			}
			resp, err = callJevSystemOne(ctx, b, req)
			if err != nil {
				return err
			}
			if cards {
				ans := resp.Answers["q0"]
				if ans.Type != "choice" {
					return errors.New("JEV returned an invalid match response")
				}
				_, err := cardLinkAnswer(ans, req.Questions["q0"].Criteria)
				return err
			}
			if choice := resp.Answers["profile"].Choice; choice != "developer" && choice != "reviewer" {
				return errors.New("JEV returned an invalid test choice")
			}
			return nil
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
		if cards {
			ans = resp.Answers["q0"]
		}
		printJSON(map[string]any{
			"ok":         true,
			"provider":   backend.Provider,
			"model":      backend.Model,
			"source":     resp.source,
			"choice":     ans.Choice,
			"confidence": ans.Confidence,
			"latency_ms": latency,
			"status":     rep,
		})
	default:
		fatal("unknown jev subcommand %q (expected: status, test, models, priority, set-priority, cards)", args[0])
	}
}
