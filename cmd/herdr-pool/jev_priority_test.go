package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
	"herdr-pool/internal/modelcards"
)

func TestJevPriorityScopesAndCredentialGates(t *testing.T) {
	p := routerTestPaths(t)
	p.DataDir = t.TempDir()
	reg := defaultRegistry()
	reg.Defaults.JevConfig = JevConfig{Provider: JevProviderTypesafe, TypesafeKey: "test-typesafe-key", Model: "jev-pinned-test"}
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("opencode-%d", i)
		writeJevVaultAuth(t, p, id)
		reg.Accounts = append(reg.Accounts, Account{ID: id, Harness: "opencode", Number: i, AllowJev: boolPtr(i != 2)})
	}
	router, err := runJevPriority(p, reg, []string{"priority", "--scope=router"})
	if err != nil || router.Revision != 0 || len(router.Entries) != 1 || router.Entries[0].Model != "jev-pinned-test" {
		t.Fatalf("router legacy: %+v %v", router.Entries, err)
	}
	cards, err := runJevPriority(p, reg, []string{"priority", "--scope=cards"})
	if err != nil || len(cards.Entries) != 1 || cards.Entries[0].Model != defaultOpencodeZenJevModel {
		t.Fatalf("cards: %+v %v", cards.Entries, err)
	}
	entry := func(id, provider, model string, enabled bool) hindroute.Entry {
		return hindroute.Entry{ID: id, Provider: provider, Model: model, Enabled: enabled}
	}
	list := []hindroute.Entry{entry("oc", "opencode_go", "jev-1.14", true), entry("disabled", "opencode_zen", "jev-1.13-free", false), entry("ts", "typesafe", "jev-latest", true)}
	save := func(scope string, revision int, entries []hindroute.Entry) error {
		raw, _ := json.Marshal(entries)
		st, err := runJevPriority(p, reg, []string{"set-priority", "--scope=" + scope, fmt.Sprintf("--revision=%d", revision), "--entries-json=" + string(raw)})
		if err == nil && (int(st.Revision) != revision+1 || !slices.Equal(st.Entries, entries)) {
			t.Fatalf("save: %+v", st.Entries)
		}
		return err
	}
	if err := save("cards", 0, list); err != nil {
		t.Fatal(err)
	}
	if err := save("cards", 0, []hindroute.Entry{}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("stale edit: %v", err)
	}
	b, err := resolveJevRoute(p, reg, true)
	if err != nil || b.AccountID != "opencode-1" || len(b.fallbacks) != 1 || b.fallbacks[0].AccountID != "opencode-3" || len(b.alternatives) != 1 || b.alternatives[0].Provider != "typesafe" {
		t.Fatalf("wrong account order or disabled key used: %v", err)
	}
	if b, err = resolveJevRoute(p, reg, false); err != nil || b.Model != "jev-pinned-test" || len(b.alternatives) > 0 {
		t.Fatal("router was changed by editing cards")
	}
	if err := save("router", 0, []hindroute.Entry{list[2], list[0]}); err != nil {
		t.Fatal(err)
	}
	if b, err = resolveJevRoute(p, reg, false); err != nil || b.Model != "jev-latest" || len(b.alternatives) != 1 || b.alternatives[0].AccountID != "opencode-1" {
		t.Fatal("router order lost")
	}
	for i := range reg.Accounts {
		reg.Accounts[i].AllowJev = boolPtr(false)
	}
	if b, err = resolveJevRoute(p, reg, true); err != nil || b.Provider != "typesafe" || len(b.alternatives) > 0 {
		t.Fatal("did not skip disabled accounts")
	}
	if err := save("cards", 1, []hindroute.Entry{}); err != nil {
		t.Fatal(err)
	}
	if _, err = resolveJevRoute(p, reg, true); err == nil {
		t.Fatal("empty policy fell back to an unlisted model")
	}
	if b, err = resolveJevRoute(p, reg, false); err != nil || b.Model != "jev-latest" {
		t.Fatal("empty cards policy affected router")
	}
	for _, cards := range []bool{false, true} {
		name := filepath.Join(p.ConfigDir, jevPriorityFile(cards))
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("permissions: %v", err)
		}
		raw, err := os.ReadFile(name)
		if err != nil || strings.Contains(string(raw), "test-typesafe-key") || strings.Contains(string(raw), "fixture-key") {
			t.Fatal("priority file must contain only public preferences")
		}
	}
}

func TestJevPriorityRejectsInvalidAndUnknownModels(t *testing.T) {
	p := routerTestPaths(t)
	p.DataDir = t.TempDir()
	reg := defaultRegistry()
	for _, args := range [][]string{{"priority"}, {"priority", "--scope=unknown"}, {"set-priority", "--scope=cards", "--entries-json=[]"}} {
		if _, err := runJevPriority(p, reg, args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, raw := range []string{
		"null", `[{"id":"a","provider":"typesafe","model":"jev-preview","effort":"high"}]`,
		`[{"id":"a","provider":"opencode_zen","model":"unknown-chat-model"}]`,
		`[{"id":"a","provider":"custom","model":"jev-latest"}]`,
		`[{"id":"a","provider":"typesafe","model":"jev-preview"},{"id":"b","provider":"typesafe","model":"jev-preview"}]`,
		`[{"id":"a","provider":"typesafe","model":"jev-preview"},{"id":"a","provider":"typesafe","model":"jev-latest"}]`,
	} {
		_, err := runJevPriority(p, reg, []string{"set-priority", "--scope=cards", "--revision=0", "--entries-json=" + raw})
		if err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	path := filepath.Join(p.ConfigDir, jevPriorityFile(true))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("invalid edits changed configuration")
	}
	routerTestFile(t, path, `{"revision":1,"entries":null}`)
	if _, err := jevPriorityFor(p, reg, true); err == nil {
		t.Fatal("corrupt policy silently enabled defaults")
	}
}

func TestJevOrderedFallbackInBothTasks(t *testing.T) {
	const prompt = "Use only the best supported settings."
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		seen = append(seen, req.Model)
		if q, ok := req.Questions["model"]; ok {
			if !strings.HasSuffix(q.Instructions, prompt) {
				t.Errorf("router attempt %q lost the custom prompt", req.Model)
			}
		} else if data, _ := json.Marshal(req); strings.Contains(string(data), prompt) {
			t.Error("router prompt leaked into model matching")
		}
		switch req.Model {
		case "limited":
			http.Error(w, "sensitive echoed body", 429)
		case "invalid":
			fmt.Fprint(w, `{"answers":{"model":{"type":"choice","choice":"wrong"},"q0":{"type":"choice","choice":"missing"}}}`)
		case "ok":
			if _, ok := req.Questions["q0"]; ok {
				fmt.Fprint(w, `{"answers":{"q0":{"type":"choice","choice":"none","confidence":0.93}}}`)
				return
			}
			for key := range req.Questions["model"].Criteria {
				_ = json.NewEncoder(w).Encode(JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{"model": {Type: "choice", Choice: key, Confidence: 1}}})
				return
			}
			t.Error("missing selection question")
		default:
			t.Errorf("continued after valid answer to %q", req.Model)
		}
	}))
	defer server.Close()
	b := JevResolvedBackend{Endpoint: server.URL, Provider: "opencode_zen", Model: "limited"}
	for _, m := range []string{"invalid", "ok", "unused"} {
		b.alternatives = append(b.alternatives, JevResolvedBackend{Endpoint: server.URL, Provider: "typesafe", Model: m})
	}
	want := []string{"limited", "invalid", "ok"}
	catalog := OrchestratorCatalog{
		jevModelPrompt:    prompt,
		ModelsByHarness:   map[string][]OrchestratorModel{"codex": {{ID: "one"}, {ID: "two"}}},
		ProfilesByHarness: map[string][]OrchestratorProfile{"codex": {{ID: "codex/dev"}}},
	}
	got, err := selectWithJev(context.Background(), b, "work", catalog)
	if err != nil || got.JevModel != "ok" || got.JevProvider != "typesafe" || !slices.Equal(seen, want) {
		t.Fatalf("router attempts %v, %v", seen, err)
	}
	seen = nil
	qs := []modelcards.LinkQuestion{{Hint: "public/model", Candidates: []modelcards.LinkCandidate{{Key: "catalog/model", Canonical: "public/model", Release: "2026-02-01"}}}}
	result, err := matchCardLinks(context.Background(), b, qs)
	if err != nil || !slices.Equal(result, []int{-1}) || !slices.Equal(seen, want) {
		t.Fatalf("card attempts %v, %v", seen, err)
	}
}

func TestJevDisabledTypeSafeKeyCannotReappearViaEnvironment(t *testing.T) {
	p := routerTestPaths(t)
	p.DataDir = t.TempDir()
	t.Setenv(typesafeKeys.Env, "fixture-key")
	reg := defaultRegistry()
	reg.Defaults.JevConfig = JevConfig{Provider: JevProviderTypesafe, OpencodeKey: "fixture-zen"}
	if b, err := resolveJevRoute(p, reg, false); err != nil || b.apiKey != "fixture-key" {
		t.Fatal("environment-only legacy setup did not work")
	}
	if err := saveAPIKeyConfig(p, typesafeKeys, APIKeyConfig{Keys: []APIKeyEntry{{ID: "ts-1", APIKey: "fixture-key", Enabled: false}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveJevRoute(p, reg, false); err == nil {
		t.Fatal("disabled TypeSafe key was selected")
	}
	if rep := buildJevStatusReport(p, reg); rep.HasTypesafeKey || rep.Ready {
		t.Fatal("unavailable TypeSafe key reported as active")
	}
	entries := []hindroute.Entry{{ID: "ts", Provider: JevProviderTypesafe, Model: "jev-latest", Enabled: true}, {ID: "zen", Provider: JevProviderOpencodeZen, Model: "jev-1.13-free", Enabled: true}}
	if err := saveModelJSON(p.ConfigDir, jevPriorityFile(true), hindroute.Priority{Revision: 1, Entries: entries}); err != nil {
		t.Fatal(err)
	}
	if b, err := resolveJevRoute(p, reg, true); err != nil || b.Model != "jev-1.13-free" || len(b.alternatives) != 0 {
		t.Fatal("expected only the explicitly listed fallback")
	}
}
