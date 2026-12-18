package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"herdr-pool/internal/modelcards"
)

const cardModelID = "openrouter/vendor/model"

func cardFixture(t *testing.T) (Paths, PoolStatus, map[string]AccountQuotaSnap, ResolvedSpacePolicy) {
	t.Helper()
	p := Paths{DataDir: t.TempDir(), ConfigDir: t.TempDir()}
	profile := ProfileInfo{ID: "opencode/developer", Harness: "opencode", Name: "developer", Enabled: true}
	policy := ResolvedSpacePolicy{
		JevAutoSelect: true, AllowedProfiles: []string{profile.ID},
		AllowedAccounts:      []string{"one", "two", "separate"},
		EffectiveAPIKeyModes: map[string]string{"one": "pool", "two": "pool", "separate": "separate"},
		EffectiveDisabledEfforts: map[string]map[string][]string{
			"one": {cardModelID: {"high"}}, "two": {cardModelID: {"off"}},
		},
		EffectiveEnabledModels:  map[string][]string{"one": {cardModelID, "openrouter/vendor/disabled"}},
		EffectiveDisabledModels: map[string][]string{"one": {"openrouter/vendor/disabled"}},
		EffectiveModelNotes:     map[string]string{"opencode:" + cardModelID: "DO_NOT_SEND_THIS"},
	}
	st := PoolStatus{Profiles: []ProfileInfo{profile}, Spaces: map[string]ResolvedSpacePolicy{"test": policy}}
	snaps := map[string]AccountQuotaSnap{}
	for _, id := range []string{"one", "two", "separate", "outside"} {
		st.Accounts = append(st.Accounts, AccountStatus{ID: id, Harness: "opencode", Provider: openRouterProvider, AllowHerdr: true, Active: true})
		model := ModelInfoSnap{ID: cardModelID, ReasoningLevels: []string{"off", "low", "high"}, ContextWindow: 2048, MaxOutputTokens: 123, InputModalities: []string{"text", "image"}}
		if id == "two" {
			model.ContextWindow = 1024
			model.InputModalities = []string{"text"}
		}
		if id == "outside" || id == "separate" {
			model.ID = "openrouter/vendor/" + id
		}
		snap := AccountQuotaSnap{Harness: "opencode", Provider: openRouterProvider, AccountID: id, Status: "ok", APIKeyAccount: true, Models: []ModelInfoSnap{model}}
		if id == "one" {
			snap.Models = append(snap.Models, ModelInfoSnap{ID: "openrouter/vendor/disabled"}, ModelInfoSnap{ID: "openrouter/vendor/unnamed"})
		}
		snaps[id] = snap
	}
	return p, st, snaps, policy
}

func TestCardRefreshMembershipAndAvailability(t *testing.T) {
	p, st, snaps, policy := cardFixture(t)
	second := policy
	second.JevAutoSelect = false
	second.AllowedAccounts = []string{"outside"}
	second.EffectiveAPIKeyModes = map[string]string{"outside": "pool"}
	st.Spaces["manual"] = second
	s := snaps["two"]
	s.ModelCooldowns = map[string]ModelCooldown{cardModelID: {Reason: "busy"}}
	snaps["two"] = s
	want := []modelcards.Route{{Harness: "opencode", Model: cardModelID, Levels: []string{"high", "low", "off"}}}
	if got := enabledCardRoutes(st, snaps); !reflect.DeepEqual(got, want) {
		t.Fatalf("wrong membership: %+v", got)
	}
	// The catalog should retain an enabled model while the launch path skips it.
	view, err := inspectModelCard(p, Registry{}, st, snaps, policy, "opencode", cardModelID, "two", "space")
	if err != nil || !view.Enabled || view.Available || len(view.Options) != 2 {
		t.Fatalf("cooldown: %+v %v", view, err)
	}
	policy.EffectiveDisabledEfforts["two"][cardModelID] = []string{"low", "off", "high"}
	if got := enabledCardRoutes(st, snaps); len(got) != 1 || !slices.Equal(got[0].Levels, []string{"low", "off"}) {
		t.Fatalf("disabled effort: %+v", got)
	}
	second.JevAutoSelect = true
	st.Spaces["also-enabled"] = second
	if got := enabledCardRoutes(st, snaps); len(got) != 2 {
		t.Fatalf("union of Spaces: %+v", got)
	}
	delete(st.Spaces, "also-enabled")
	policy.AllowedProfiles = nil
	st.Spaces["test"] = policy
	if got := enabledCardRoutes(st, snaps); len(got) > 0 {
		t.Fatalf("no matching profiles: %+v", got)
	}
}

func TestGlobalCardEnrollmentSurvivesSpaceOnlyOptOut(t *testing.T) {
	_, st, snaps, global := cardFixture(t)
	global.JevAutoSelect = true
	global.AllowedProfiles = []string{"opencode/developer"}
	global.AllowedAccounts = []string{"one"}
	global.EffectiveAPIKeyModes = map[string]string{"one": "pool"}
	global.EffectiveEnabledModels = map[string][]string{"one": {cardModelID}}
	global.EffectiveDisabledModels = nil
	global.EffectiveDisabledEfforts = nil
	space := global
	space.JevAutoSelect = false
	space.EffectiveEnabledModels = map[string][]string{"one": {}}
	st.Spaces = map[string]ResolvedSpacePolicy{"only-space": space}
	got := refreshCardRoutes(st, snaps, global)
	want := []modelcards.Route{{Harness: "opencode", Model: cardModelID, Levels: []string{"high", "low", "off"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("global route omitted because saved Space opts out: got %+v want %+v", got, want)
	}
}

func TestGlobalCardEnrollmentHonorsGlobalExclusionsAndUnionsSpaces(t *testing.T) {
	_, st, snaps, global := cardFixture(t)
	global.JevAutoSelect = true
	global.AllowedProfiles = []string{"opencode/developer"}
	global.AllowedAccounts = []string{"one"}
	global.EffectiveAPIKeyModes = map[string]string{"one": "pool"}
	global.EffectiveEnabledModels = map[string][]string{"one": {cardModelID}}
	global.EffectiveDisabledModels = map[string][]string{"one": {cardModelID}}
	st.Spaces = map[string]ResolvedSpacePolicy{"space-only": {JevAutoSelect: true}}
	if got := refreshCardRoutes(st, snaps, global); len(got) != 0 {
		t.Fatalf("globally disabled model enrolled via global policy: %+v", got)
	}
	global.EffectiveDisabledModels = nil
	global.AllowedAccounts = nil
	if got := refreshCardRoutes(st, snaps, global); len(got) != 0 {
		t.Fatalf("globally disallowed account enrolled: %+v", got)
	}
	global.AllowedAccounts = []string{"one"}
	global.EffectiveDisabledEfforts = map[string]map[string][]string{"one": {cardModelID: {"low", "high", "off"}}}
	if got := refreshCardRoutes(st, snaps, global); len(got) != 0 {
		t.Fatalf("globally disabled efforts enrolled: %+v", got)
	}
	global.EffectiveDisabledEfforts = nil
	st.Spaces["also-global"] = global
	want := []modelcards.Route{{Harness: "opencode", Model: cardModelID, Levels: []string{"high", "low", "off"}}}
	if got := refreshCardRoutes(st, snaps, global); !reflect.DeepEqual(got, want) {
		t.Fatalf("global/Space overlap should deduplicate: got %+v want %+v", got, want)
	}
	global.JevAutoSelect = false
	st.Spaces = map[string]ResolvedSpacePolicy{"space-only": {JevAutoSelect: true, AllowedProfiles: []string{"opencode/developer"}, AllowedAccounts: []string{"one"}, EffectiveAPIKeyModes: map[string]string{"one": "pool"}, EffectiveEnabledModels: map[string][]string{"one": {cardModelID}}}}
	if got := refreshCardRoutes(st, snaps, global); len(got) != 1 {
		t.Fatalf("Space-only enrollment should remain when global JEV is off: %+v", got)
	}
}

func TestZcodeCardEnrollmentMatchesLowercaseEnabledID(t *testing.T) {
	profile := ProfileInfo{ID: "zcode/developer", Harness: "zcode", Name: "developer", Enabled: true}
	const account = "zcode-1"
	st := PoolStatus{Profiles: []ProfileInfo{profile}, Accounts: []AccountStatus{{ID: account, Harness: "zcode", AllowHerdr: true, Active: true}}}
	policy := ResolvedSpacePolicy{JevAutoSelect: true, AllowedProfiles: []string{profile.ID}, AllowedAccounts: []string{account},
		EffectiveEnabledModels: map[string][]string{account: {"glm-5.3-flash"}}}
	st.Spaces = map[string]ResolvedSpacePolicy{"global": policy}
	snaps := map[string]AccountQuotaSnap{account: {AccountID: account, Harness: "zcode", Status: "ok", Models: []ModelInfoSnap{{ID: "GLM-5.3-Flash", ReasoningLevels: []string{"low", "high"}}}}}
	got := enabledCardRoutes(st, snaps)
	if len(got) != 1 || got[0].Harness != "zcode" || got[0].Model != "GLM-5.3-Flash" {
		t.Fatalf("uppercase catalog ID should match lowercased enabled ID: %+v", got)
	}
}

func TestWithdrawnFreeModelLeavesPaidTwinUnselected(t *testing.T) {
	_, st, snaps, policy := cardFixture(t)
	paidID := "openrouter/vendor/model"
	freeID := paidID + ":free"
	st.Accounts = st.Accounts[:1]
	policy.AllowedAccounts = []string{"one"}
	policy.EffectiveEnabledModels = map[string][]string{"one": {freeID}}
	st.Spaces["test"] = policy
	snap := snaps["one"]
	snap.Models = []ModelInfoSnap{{ID: paidID, IsFree: boolPtr(false)}, {ID: freeID, IsFree: boolPtr(true)}}
	snaps["one"] = snap
	reg := defaultRegistry()
	catalog := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	_, options := buildJevModelOptions(catalog)
	if got := enabledCardRoutes(st, snaps); len(got) != 1 || got[0].Model != freeID {
		t.Fatalf("expected only the selected free route initially, got %+v", got)
	}
	if _, ok := options["opencode::"+freeID]; !ok {
		t.Fatal("free model should initially appear in JEV options")
	}
	snap.Models = []ModelInfoSnap{{ID: paidID, IsFree: boolPtr(false)}}
	snaps["one"] = snap
	catalog = buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	_, options = buildJevModelOptions(catalog)
	if got := enabledCardRoutes(st, snaps); len(got) != 0 {
		t.Fatalf("withdrawn selection or paid twin remains enabled: %+v", got)
	}
	if _, ok := options["opencode::"+freeID]; ok {
		t.Fatal("withdrawn free model remains in JEV options")
	}
	if _, ok := options["opencode::"+paidID]; ok {
		t.Fatal("paid twin became selected in JEV options")
	}
}

func TestCardAliasCLIReadOnly(t *testing.T) {
	p, st, snaps, policy := cardFixture(t)
	store := cardStore(p)
	routes := enabledCardRoutes(st, snaps)
	// A previously editable route must never pick up a manual override.
	now := time.Now().UTC()
	seed, err := json.Marshal(map[string]any{
		"version": 1, "active": routes,
		"references": map[string]any{
			cardModelID:      map[string]any{"checked": now, "hash": "old", "tools": false, "json": false, "canonical": "vendor/model", "release": "2026-01-01"},
			"vendor/model-2": map[string]any{"checked": now, "hash": "new", "tools": true, "json": true, "canonical": "vendor/model-2", "release": "2026-02-01"},
		},
		"benchlm": map[string]any{}, "aa": map[string]any{}, "sources": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(store.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Dir, "cards.json"), seed, 0600); err != nil {
		t.Fatal(err)
	}
	const from = "opencode::" + cardModelID
	find := func(report cardAliasReport) modelcards.Alias {
		t.Helper()
		for _, row := range report.Aliases {
			if row.Source == "modelsdev" && row.From == from {
				return row
			}
		}
		t.Fatalf("no alias for %s", from)
		return modelcards.Alias{}
	}
	check := func(tools string) {
		t.Helper()
		reg := defaultRegistry()
		v, err := inspectModelCard(p, reg, st, snaps, policy, "opencode", cardModelID, "one", "space")
		if err != nil || !v.Available || v.Model != cardModelID || v.Ref.Tools != tools {
			t.Fatalf("card %+v, error %v", v, err)
		}
		catalog := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
		attachModelCards(p, catalog)
		req, _, _, err := buildJevSelectionRequest("AAAABBBB", catalog)
		if err != nil {
			t.Fatal(err)
		}
		for _, opt := range v.Options {
			criterion := req.Questions["model"].Criteria[opt.Key]
			if !strings.HasPrefix(opt.Key, from+"@") || criterion != opt.Criterion || !strings.Contains(criterion, "tools="+tools) {
				t.Fatalf("changed identity or mismatched facts for %s: %s", opt.Key, criterion)
			}
		}
		raw, _ := json.Marshal(req)
		if strings.Contains(string(raw), "vendor/model-2") || strings.Contains(string(raw), "DO_NOT_SEND_THIS") {
			t.Fatal("wire contains alias metadata or a note")
		}
	}
	check("0")
	initial, err := handleCardAliases(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	original := find(initial)
	if original.Origin != "auto" || original.To != cardModelID || original.Version == "" {
		t.Fatal(original)
	}
	for _, action := range []string{"set", "reset", "disable", "delete"} {
		if _, err := handleCardAliases(p, []string{action, "--source=modelsdev", "--from=" + from, "--to=vendor/model-2"}); err == nil {
			t.Fatalf("accepted obsolete alias mutation %s", action)
		}
	}
	path := filepath.Join(p.ConfigDir, "model-card-aliases.json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("view or rejected edit changed preferences")
	}
	if err := os.WriteFile(path, []byte(`[{"source":"modelsdev","from":"opencode::openrouter/vendor/model","to":"vendor/model-2"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	check("0")
}
func TestCardPopupExactlyMatchesJev(t *testing.T) {
	p, st, snaps, policy := cardFixture(t)
	reg := defaultRegistry()
	reg.Defaults.JevConfig.ModelPrompt = "Prefer the highest available free effort."
	catalog := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
	attachModelCards(p, catalog)
	request, _, _, err := buildJevSelectionRequest("AAAABBBB", catalog)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(request)
	if !strings.HasSuffix(request.Questions["model"].Instructions, reg.Defaults.JevConfig.ModelPrompt) {
		t.Fatal("configured guidance did not reach the model question")
	}
	if data, err := json.Marshal(catalog); err != nil || strings.Contains(string(data), reg.Defaults.JevConfig.ModelPrompt) {
		t.Fatal("router prompt must stay private to the selection request")
	}
	if strings.Contains(string(raw), "DO_NOT_SEND_THIS") || !strings.Contains(string(raw), "AAAABBBB") {
		t.Fatalf("unexpected request %s", raw)
	}
	for _, account := range []string{"one", "two"} {
		v, err := inspectModelCard(p, reg, st, snaps, policy, "opencode", cardModelID, account, "space")
		if err != nil || !v.Available || !v.Enabled || v.Scope != "space" || len(v.Options) != 2 || len(v.Sources) != 3 {
			t.Fatalf("missing view for %s: %+v %v", account, v, err)
		}
		data, _ := json.Marshal(v)
		if strings.Contains(string(data), "DO_NOT_SEND_THIS") {
			t.Fatal("note leaked to popup")
		}
		for _, opt := range v.Options {
			if got := request.Questions["model"].Criteria[opt.Key]; got != opt.Criterion || got == "" {
				t.Fatalf("mismatch for %s: %q vs %q", opt.Key, got, opt.Criterion)
			}
			if opt.Output != 123 || opt.AA != nil || v.Base["reason"] != "?" {
				t.Fatalf("wrong facts %+v", opt)
			}
			switch opt.Effort {
			case "low":
				if opt.Context != 0 || opt.Image != "?" || !strings.Contains(opt.Criterion, "ctx=?") {
					t.Fatalf("merged inconsistent facts: %+v", opt)
				}
			case "off":
				if account != "one" || opt.Context != 2048 || opt.Image != "1" {
					t.Fatalf("wrong off facts: %+v", opt)
				}
			case "high":
				if account != "two" || opt.Context != 1024 || opt.Image != "0" {
					t.Fatalf("wrong high facts: %+v", opt)
				}
			default:
				t.Fatal("unexpected effort")
			}
		}
	}
	v, err := inspectModelCard(p, reg, st, snaps, policy, "opencode", "openrouter/vendor/disabled", "one", "global")
	if err != nil || v.Enabled || v.Available || v.Scope != "global" {
		t.Fatalf("wrong disabled preview %+v, %v", v, err)
	}
	if _, err := inspectModelCard(p, reg, st, snaps, policy, "opencode", cardModelID, "missing", "global"); err == nil {
		t.Fatal("unknown account accepted")
	}
}

func TestCardCustomProviderLabelKeepsRoutingID(t *testing.T) {
	p, st, snaps, policy := cardFixture(t)
	const provider = "custom-first-label-12345"
	const id = provider + "/deepseek/deepseek-v4.1-flash-1214"
	reg := defaultRegistry()
	reg.APIKeyProviders = map[string]apiKeyProvider{provider: {ID: provider, OpenCode: true, Label: "Sandbase.ai"}}
	st.Accounts[0].Provider = provider
	snap := snaps["one"]
	snap.Provider = provider
	snap.Models[0].ID = id
	snaps["one"] = snap
	policy.EffectiveEnabledModels["one"] = []string{id}
	v, err := inspectModelCard(p, reg, st, snaps, policy, "opencode", id, "one", "global")
	if err != nil || v.ProviderLabel != "Sandbase.ai" || v.Provider != provider || v.Model != id || len(v.Options) == 0 {
		t.Fatalf("custom card %+v, %v", v, err)
	}
	for _, option := range v.Options {
		if !strings.HasPrefix(option.Key, "opencode::"+id) || strings.Contains(option.Criterion, v.ProviderLabel) {
			t.Errorf("display name affected routing %+v", option)
		}
	}
}

func TestCardKeyFileAndRefreshTriggers(t *testing.T) {
	file := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(file, []byte(" key-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if key, err := readCardKey(file, false); err != nil || key != "key-secret" {
		t.Fatal("file not read")
	}
	if _, err := readCardKey(file, true); err == nil {
		t.Fatal("ambiguous input")
	}
	for _, args := range []string{"run --auto", "select", "available", "status", "jev cards show", "space get", "api-keys openrouter list", "sync-api-keys export", "space model-note"} {
		if cardInputsChanged(strings.Fields(args)) {
			t.Errorf("unexpected refresh for %s", args)
		}
	}
	for _, args := range []string{"space set", "config set", "api-keys openrouter set", "api-keys openrouter rm", "api-keys openrouter models", "api-keys google-ai-studio models gai-1", "api-keys custom-abc models", "profiles add", "profiles rm", "sync-api-keys import", "set"} {
		if !cardInputsChanged(strings.Fields(args)) {
			t.Errorf("missing refresh for %s", args)
		}
	}
}
