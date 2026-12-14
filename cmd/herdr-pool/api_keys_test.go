package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAPIKeysCommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_API_KEYS_HELPER") != "1" {
		return
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range os.Args {
		if arg == "--" {
			args := os.Args[i+1:]
			switch args[0] {
			case "sync-account":
				cmdSyncAccount(p, args[1:])
			case "space":
				cmdSpace(p, args[1:])
			case "account-set":
				cmdSet(p, args[1:])
			default:
				cmdAPIKeys(p, args)
			}
			os.Exit(0)
		}
	}
	t.Fatal("missing API keys command")
}

func TestAPIKeyCLIMigrationAndKeyScopes(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	const legacyTS = "ts-legacy-secret123456"
	const sharedOR = "sk-or-v1-existing-secret123456"
	const newOR = "sk-or-v1-second-secret123456"
	const overrideOR = "sk-or-v1-override-secret123456"
	const overrideTS = "ts-override-secret123456"
	const googleSecret = "gemini-secret-fixture123456"
	const googlePendingSecret = "gemini-pending-fixture654321"
	reg := defaultRegistry()
	reg.Defaults.JevConfig.TypesafeKey = legacyTS
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	legacyOR := fmt.Sprintf(`{"keys":[{"id":"or-3","label":"Original","api_key":%q,"enabled":true}]}`, sharedOR)
	if err := os.WriteFile(filepath.Join(p.ConfigDir, "openrouter.json"), []byte(legacyOR), 0o600); err != nil {
		t.Fatal(err)
	}

	call := func(stdin string, args ...string) ([]byte, error) {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	run := func(stdin string, args ...string) (APIKeyConfigView, error) {
		t.Helper()
		raw, err := call(stdin, args...)
		for _, secret := range []string{legacyTS, sharedOR, newOR, overrideOR, overrideTS, googleSecret, googlePendingSecret} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("CLI disclosed a raw credential")
			}
		}
		if err != nil {
			return APIKeyConfigView{}, fmt.Errorf("%w: %s", err, raw)
		}
		var view APIKeyConfigView
		if err := json.Unmarshal(raw, &view); err != nil {
			t.Fatalf("invalid CLI output: %v: %s", err, raw)
		}
		return view, nil
	}
	must := func(stdin string, args ...string) APIKeyConfigView {
		t.Helper()
		resp, err := run(stdin, args...)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	reveal := func(want string, args ...string) {
		t.Helper()
		raw, err := call("", args...)
		var got map[string]string
		if err != nil || json.Unmarshal(raw, &got) != nil || len(got) != 1 || got["api_key"] != want {
			t.Fatal("explicit reveal did not return exactly the selected credential")
		}
	}

	// JEV can still use the legacy credential before the first Accounts read.
	if backend, err := resolveJevBackend(p, reg); err != nil || backend.apiKey != legacyTS {
		t.Fatalf("JEV lost its legacy credential: %v", err)
	}
	ts := must("", "typesafe", "list")
	if len(ts.Keys) != 1 || ts.OverrideEnabled || ts.Keys[0].KeyMasked != maskSecretKey(legacyTS) {
		t.Fatalf("legacy TypeSafe key did not become a shared key: %+v", ts)
	}
	reveal(legacyTS, "typesafe", "reveal", ts.Keys[0].ID)
	reg, err = loadRegistry(p)
	if err != nil || reg.Defaults.JevConfig.TypesafeKey != "" {
		t.Fatal("legacy TypeSafe key was not removed from the registry")
	}
	or := must("", "openrouter", "list")
	if len(or.Keys) != 1 || or.Keys[0].ID != "or-3" || or.Keys[0].Label != "Original" || or.OverrideEnabled {
		t.Fatalf("legacy OpenRouter list changed: %+v", or)
	}
	must(newOR, "openrouter", "add", "--stdin")
	if _, err := run(newOR, "openrouter", "add", "--stdin"); err == nil {
		t.Fatal("accepted duplicate in shared set")
	}
	overrideFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(overrideFile, []byte(overrideOR), 0o600); err != nil {
		t.Fatal(err)
	}
	or = must("", "openrouter", "add", "--file", overrideFile, "--override")
	if !or.OverrideEnabled || len(or.Keys) != 2 || len(or.OverrideKeys) != 1 {
		t.Fatalf("override mixed with shared keys: %+v", or)
	}
	overrideID := or.OverrideKeys[0].ID
	const personalNote = "Личный · owner@example.test / +1 555 0100"
	sharedID := or.Keys[0].ID
	or = must("", "openrouter", "set", sharedID, "--note= "+personalNote+" ")
	if !or.OverrideEnabled || or.Keys[0].Note != personalNote || or.Keys[1].Note != "" || or.OverrideKeys[0].Note != "" {
		t.Fatalf("shared note did not stay on the selected key: %+v", or)
	}
	or = must("", "openrouter", "set", overrideID, "--override", "--note=Override only")
	if or.OverrideKeys[0].Note != "Override only" || or.Keys[0].Note != personalNote || !or.OverrideKeys[0].Enabled {
		t.Fatalf("override note changed key settings: %+v", or)
	}
	or = must("", "openrouter", "set", sharedID, "--note=")
	if or.Keys[0].Note != "" || or.OverrideKeys[0].Note != "Override only" {
		t.Fatal("clearing a note modified another key")
	}
	g := must(googleSecret, "google-ai-studio", "add", "--stdin")
	if !g.SupportsPoolModes || !or.SupportsPoolModes || ts.SupportsPoolModes || g.Added == nil || !g.Added.AllowHerdr || g.Added.ManualOnly || !g.Added.Enabled || !or.Keys[1].AllowHerdr || or.Keys[0].AllowHerdr || or.OverrideKeys[0].AllowHerdr {
		t.Fatal("only new shared OpenCode keys should join the pool by default")
	}
	googleID := g.Added.ID
	g = must("", "google-ai-studio", "set", googleID, "--quota-project= team.project-1 ")
	must("", "google-ai-studio", "set", googleID, "--note="+personalNote)
	g = must("", "google-ai-studio", "list")
	if len(g.Keys) != 1 || g.Keys[0].Note != personalNote || !g.Keys[0].Enabled ||
		g.Keys[0].KeyMasked != maskSecretKey(googleSecret) || g.Keys[0].QuotaProject != "team.project-1" {
		t.Fatalf("Google AI Studio note was not persisted correctly: %+v", g)
	}
	if raw, err := call("", "google-ai-studio", "set", g.Keys[0].ID, "--quota-project=UpperSecret"); err == nil || bytes.Contains(raw, []byte("UpperSecret")) {
		t.Fatal("invalid project alias was accepted or echoed")
	}
	if _, err := run("", "openrouter", "set", sharedID, "--quota-project=project"); err == nil {
		t.Fatal("accepted quota project on non-Google provider")
	}
	g = must("", "google-ai-studio", "set", g.Keys[0].ID, "--enabled=false")
	if g.Keys[0].QuotaProject != "team.project-1" || g.Keys[0].Enabled {
		t.Fatal("unrelated update changed quota project")
	}
	for _, args := range [][]string{
		{"openrouter", "set", overrideID, "--override", "--pool-mode=pool"},
		{"openrouter", "add", "--override", "--file", overrideFile, "--pool-mode=off"},
		{"typesafe", "set", ts.Keys[0].ID, "--pool-mode=pool"},
		{"openrouter", "set", sharedID, "--pool-mode=typo"},
		{"google-ai-studio", "set", googleID, "--pool-mode="},
		{"google-ai-studio", "set", googleID, "--pool-mode=typo", "--enabled=true"},
	} {
		if _, err := run("", args...); err == nil {
			t.Fatalf("invalid mode accepted: %v", args)
		}
	}
	for _, mode := range []string{"separate", "off", "pool"} {
		updated := must("", "openrouter", "set", or.Keys[1].ID, "--pool-mode="+mode)
		if k := updated.Keys[1]; !updated.SupportsPoolModes || k.AllowHerdr != (mode != "off") || k.ManualOnly != (mode == "separate") || !k.Enabled {
			t.Fatalf("OpenRouter mode %s changed unrelated permissions", mode)
		}
		must("", "google-ai-studio", "set", googleID, "--pool-mode="+mode)
		key := must("", "google-ai-studio", "list").Keys[0]
		if key.AllowHerdr != (mode != "off") || key.ManualOnly != (mode == "separate") ||
			key.Enabled || key.QuotaProject != "team.project-1" || key.Note != personalNote {
			t.Fatalf("wrong Herdr mode or unrelated changes after %s", mode)
		}
	}
	g = must("", "google-ai-studio", "set", g.Keys[0].ID, "--quota-project=")
	if g.Keys[0].QuotaProject != "" {
		t.Fatal("empty quota project did not clear setting")
	}
	g = must("", "google-ai-studio", "set", g.Keys[0].ID, "--quota-project=team.project-1")
	stored, err := loadAPIKeyConfig(p, googleStudioKeys, "")
	if err != nil {
		t.Fatal(err)
	}
	stored.Keys = append(stored.Keys, APIKeyEntry{ID: "gai-99", Label: "Google pending", Enabled: true})
	if err := saveAPIKeyConfig(p, googleStudioKeys, stored); err != nil {
		t.Fatal(err)
	}
	g = must(googlePendingSecret, "google-ai-studio", "add", "--stdin", "--pending-id=gai-99", "--quota-project=pending-project")
	if g.Added == nil || g.Added.QuotaProject != "pending-project" || g.Added.AllowHerdr {
		t.Fatal("filling a pending Google key must keep its Herdr access and accept the project")
	}
	stored, err = loadAPIKeyConfig(p, googleStudioKeys, "")
	if err != nil || stored.Keys[len(stored.Keys)-1].QuotaProject != "pending-project" {
		t.Fatal("pending Google quota project was not persisted")
	}
	for _, mode := range []string{"separate", "off"} {
		cfg := must("google-add-fixture-"+mode, "google-ai-studio", "add", "--stdin", "--pool-mode="+mode, "--quota-project=new")
		key := cfg.Added
		if key == nil || !key.Enabled || key.QuotaProject != "new" || key.AllowHerdr != (mode == "separate") || key.ManualOnly != (mode == "separate") {
			t.Fatalf("new key did not start in %q mode", mode)
		}
		if mode == "separate" {
			// A legacy permission toggle must never silently promote a manual key.
			for _, enabled := range []string{"false", "true"} {
				if _, err := call("", "account-set", key.ID, "--allow-herdr="+enabled); err != nil {
					t.Fatal(err)
				}
				stored, err := loadAPIKeyConfig(p, googleStudioKeys, "")
				if err != nil || len(stored.Keys) == 0 {
					t.Fatal("cannot read Google keys after legacy edit")
				}
				got := stored.Keys[len(stored.Keys)-1]
				if got.ID != key.ID || got.AllowHerdr != (enabled == "true") || !got.ManualOnly || !got.Enabled {
					t.Fatal("legacy access edit cleared manual selection or changed Hindsight")
				}
			}
		}
	}
	routingView, err := json.Marshal(apiKeyViews(stored.Keys, nil))
	if err != nil || bytes.Contains(routingView, []byte(personalNote)) || bytes.Contains(routingView, []byte("quota_project")) {
		t.Fatal("Accounts-only fields leaked to the routing status view")
	}
	reveal(sharedOR, "openrouter", "reveal", or.Keys[0].ID)
	reveal(overrideOR, "openrouter", "reveal", overrideID, "--override")
	if _, err := run("", "openrouter", "reveal", overrideID); err == nil {
		t.Fatal("revealed an override key in the shared set")
	}
	if _, err := run("", "openrouter", "set", overrideID, "--enabled=false"); err == nil {
		t.Fatal("shared edit modified an override key")
	}
	ts = must(overrideTS, "typesafe", "add", "--stdin", "--override")
	ts = must("", "typesafe", "set", ts.Keys[0].ID, "--note=Shared account")
	ts = must("", "typesafe", "set", ts.OverrideKeys[0].ID, "--override", "--note=JEV override account")
	if !ts.OverrideEnabled || ts.Keys[0].Note != "Shared account" || ts.OverrideKeys[0].Note != "JEV override account" {
		t.Fatalf("TypeSafe notes did not stay in their own key scopes: %+v", ts)
	}
	if b, err := resolveJevBackend(p, reg); err != nil || b.apiKey != overrideTS || len(b.fallbacks) != 0 {
		t.Fatalf("JEV override not exclusive: %v", err)
	}
	must("", "typesafe", "override", "--enabled=false")
	if b, err := resolveJevBackend(p, reg); err != nil || b.apiKey != legacyTS {
		t.Fatalf("disabling JEV override did not restore the shared key: %v", err)
	}
	ts = must("", "typesafe", "set", ts.Keys[0].ID, "--note=")
	if ts.Keys[0].Note != "" || ts.OverrideKeys[0].Note != "JEV override account" || ts.OverrideEnabled {
		t.Fatalf("clearing a TypeSafe note changed another key or the override state: %+v", ts)
	}
	must("", "typesafe", "remove", ts.Keys[0].ID)
	if _, err := run("", "typesafe", "reveal", ts.Keys[0].ID); err == nil {
		t.Fatal("revealed a deleted key")
	}
	if ts = must("", "typesafe", "list"); len(ts.Keys) != 0 || len(ts.OverrideKeys) != 1 {
		t.Fatalf("deleted legacy key returned or override was lost: %+v", ts)
	}
	or = must("", "openrouter", "set", overrideID, "--override", "--enabled=false")
	if !or.OverrideEnabled || or.OverrideKeys[0].Enabled {
		t.Fatalf("disabling override key silently switched scope: %+v", or)
	}
	or = must("", "openrouter", "override", "--enabled=false")
	if or.OverrideEnabled || len(or.Keys) != 2 || len(or.OverrideKeys) != 1 {
		t.Fatalf("disabling OpenRouter override did not retain both sets: %+v", or)
	}
	for _, name := range []string{"typesafe.json", "openrouter.json", "google-ai-studio.json"} {
		info, err := os.Stat(filepath.Join(p.ConfigDir, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("credential file %s was not private: %v", name, err)
		}
	}
}

func TestOpenRouterReadinessUsesEffectiveKeys(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	p := Paths{ConfigDir: t.TempDir()}
	envFile := filepath.Join(p.ConfigDir, ".env")
	if err := os.WriteFile(envFile, []byte("OPENROUTER_API_KEY=env-fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	cfg := APIKeyConfig{
		Keys:         []APIKeyEntry{{ID: "shared", APIKey: "shared-fixture", Enabled: true}},
		OverrideKeys: []APIKeyEntry{{ID: "override", APIKey: "override-fixture", Enabled: true}},
	}
	for _, tc := range []struct {
		name, source, id string
		enabled          bool
	}{
		{"shared", "shared", "shared", true},
		{"override", "override", "override", true},
		{"empty override", "override", "", false},
		{"env fallback", "env", "or-env", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.OverrideEnabled = tc.source == "override"
			cfg.Keys[0].Enabled = tc.source != "env"
			cfg.OverrideKeys[0].Enabled = tc.name != "empty override"
			if err := saveAPIKeyConfig(p, openRouterKeys, cfg); err != nil {
				t.Fatal(err)
			}
			rd, err := computeRouterReadiness(p, reg, envFile)
			if err != nil {
				t.Fatal(err)
			}
			if rd.OpenRouterSource != tc.source || rd.CanStart != tc.enabled ||
				rd.OpenRouterReady != tc.enabled || rd.OpenRouterCount != len(rd.OpenRouterKeys) {
				t.Fatalf("unexpected readiness: %+v", rd)
			}
			if tc.enabled && (len(rd.OpenRouterKeys) != 1 || rd.OpenRouterKeys[0].ID != tc.id) {
				t.Fatalf("wrong effective keys: %+v", rd.OpenRouterKeys)
			}
		})
	}
}

func TestJevRetriesSameModelWithNextTypeSafeKey(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "env-fixture")
	p := Paths{ConfigDir: t.TempDir()}
	cfg := APIKeyConfig{
		Keys: []APIKeyEntry{
			{ID: "ts-1", APIKey: "shared-limited", Enabled: true},
			{ID: "ts-2", APIKey: "shared-ready", Enabled: true},
			{ID: "ts-3", APIKey: "disabled"},
		},
		OverrideKeys: []APIKeyEntry{{ID: "ts-4", APIKey: "override-only", Enabled: true}},
	}
	type hit struct{ key, model string }
	seen := make(chan hit, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JevSystemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		seen <- hit{key, req.Model}
		switch key {
		case "shared-limited":
			http.Error(w, "limited", http.StatusTooManyRequests)
		case "shared-ready":
			_, _ = w.Write([]byte(`{"answers":{}}`))
		case "override-only":
			http.Error(w, "invalid "+key, http.StatusUnauthorized)
		default:
			t.Errorf("unexpected credential: %q", key)
			http.Error(w, "invalid", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	reg := defaultRegistry()
	reg.Defaults.JevConfig.Provider = JevProviderTypesafe
	call := func(override bool) error {
		t.Helper()
		cfg.OverrideEnabled = override
		if err := saveAPIKeyConfig(p, typesafeKeys, cfg); err != nil {
			t.Fatal(err)
		}
		b, err := resolveJevBackend(p, reg)
		if err != nil {
			t.Fatal(err)
		}
		b.Endpoint = server.URL
		for i := range b.fallbacks {
			b.fallbacks[i].Endpoint = server.URL
		}
		response, err := callJevSystemOne(context.Background(), b, JevSystemOneRequest{})
		if err == nil && response.source != "TS-2 (shared)" {
			t.Fatalf("wrong winning key source: %s", response.source)
		}
		return err
	}
	if err := call(false); err != nil {
		t.Fatal(err)
	}
	if err := call(true); err == nil || strings.Contains(err.Error(), "override-only") {
		t.Fatalf("expected redacted override failure, not shared fallback: %v", err)
	}
	close(seen)
	var got []hit
	for h := range seen {
		got = append(got, h)
	}
	want := []hit{
		{"shared-limited", defaultTypesafeJevModel}, {"shared-ready", defaultTypesafeJevModel},
		{"override-only", defaultTypesafeJevModel},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("attempts got %+v, want %+v", got, want)
	}
}
