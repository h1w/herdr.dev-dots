package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"herdr-pool/shared/commandcode"
)

func TestCommandCodeQuotaAndSelection(t *testing.T) {
	const account = "commandcode-3"
	const id = "commandcode/vendor/GLM-Test:free"
	plain := ModelInfoSnap{ID: "commandcode/plain", SupportedEndpoints: []string{commandcode.Chat}}
	reasoning := ModelInfoSnap{ID: id, ReasoningLevels: []string{"off", "low", "max"}, IsDefault: true,
		SupportedEndpoints: []string{commandcode.Chat, commandcode.Messages}}
	snap := AccountQuotaSnap{AccountID: account, Harness: "opencode", Provider: "commandcode",
		Status: "ok", Models: []ModelInfoSnap{plain, reasoning}}
	policy := ResolvedSpacePolicy{
		AllowedAccounts: []string{account}, MinQuotaPct: 2,
		EffectiveEnabledModels:   map[string][]string{account: {strings.ToLower(id), plain.ID}},
		EffectiveDisabledEfforts: map[string]map[string][]string{account: {id: {"off", "max"}}},
	}
	st := PoolStatus{Accounts: []AccountStatus{{ID: account, Harness: "opencode", AuthProvider: "commandcode", AllowHerdr: true}}}
	available := func(model, effort string) bool {
		snaps := map[string]AccountQuotaSnap{account: snap}
		ranked, _, _ := rankCandidatesForModelWithEffort(Registry{}, st, snaps, policy, "opencode", "", model, effort, nil, nil)
		return len(ranked) == 1
	}
	if !available("", "") || !available(id, "low") || available(id, "off") || available(id, "high") || available(plain.ID, "low") {
		t.Fatal("credit-only selection ignored model or effort constraints")
	}
	catalog := commandCodeModels(account, snap, policy, false)
	if len(catalog) != 2 || !slices.Equal(catalog["vendor/GLM-Test:free"].ReasoningLevels, []string{"low"}) {
		t.Fatalf("unexpected staged models: %+v", catalog)
	}
	selected, level, err := resolveWorkerLaunchModel(ProfileInfo{Harness: "opencode"}, account, snap, nil, policy, "", "")
	if err != nil || selected != id || level != "low" {
		t.Fatalf("provider default and only allowed effort: %q, %q, %v", selected, level, err)
	}
	snap.Limits.Primary = &QuotaGroupSnap{FiveHour: &QuotaBucketSnap{RemainingPercent: 90}, Weekly: &QuotaBucketSnap{RemainingPercent: 0}}
	if available("", "") || available(id, "low") || len(commandCodeModels(account, snap, policy, false)) != 0 {
		t.Fatal("a real exhausted usage window must override the credit-only path")
	}
	snap.Limits.Primary = nil
	snap.RemainingCredits = new(float64)
	if available("", "") || available(id, "low") {
		t.Fatal("account with zero credits was selected for a paid model")
	}
	policy.KeepFreeModelAccounts = true
	snap.Models[0].IsFree = boolPtr(true)
	if !available(plain.ID, "") || available(id, "low") {
		t.Fatal("only free models should remain eligible with zero credits")
	}
	snap.Models = nil
	if available("", "") || available(id, "low") {
		t.Fatal("missing Command Code catalog accepted an unverified model")
	}
}

func TestCommandCodeCredentialRechecksPolicy(t *testing.T) {
	const id = "commandcode-1"
	m := ModelInfoSnap{ID: "commandcode/example", ReasoningLevels: []string{"off", "low", "max"}}
	p := commandCodePaths(t.TempDir(), t.TempDir())
	ws := WorkspaceResolution{SpaceKey: t.TempDir(), SpaceID: "command-code-test", explicitSpace: true}
	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: id, Number: 1, Harness: "opencode", AuthProvider: commandcode.Provider,
		AllowHerdr: true, ShowUsage: true, EnabledModels: []string{m.ID}}}
	if err := writeTextFileAtomic(filepath.Join(p.VaultPath(id), commandcode.AuthPath), "fixture-key", 0600); err != nil {
		t.Fatal(err)
	}
	check := func(effort string, want bool) {
		t.Helper()
		if err := saveRegistry(p, reg); err != nil {
			t.Fatal(err)
		}
		cred, err := commandCodeCredential(p, ws, id, m, effort)
		if (err == nil) != want || (cred.secret == "fixture-key") != want {
			t.Fatalf("effort %q, want access %v, error %v", effort, want, err)
		}
	}
	a := &reg.Accounts[0]
	check("max", true)
	a.DisabledEfforts = map[string][]string{m.ID: {"max"}}
	check("max", false)
	check("low", true)
	a.ProxyID = "missing"
	check("low", false)
	a.ProxyID = ""
	a.EnabledModels = []string{}
	check("low", false)
	a.EnabledModels = []string{m.ID}
	a.AllowHerdr = false
	check("low", false)
	a.AllowHerdr = true
	reg.Defaults.NetworkMode = NetModeOffline
	check("low", false)
}

func TestCommandCodeLayoutIsolation(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	vault := filepath.Join(root, "vault")
	if err := initOpencodeProfileDir(profile); err != nil {
		t.Fatal(err)
	}
	source := []byte(`{"model":"opencode/other","provider":{"commandcode":{"api":"https://unused.invalid"}},"providers":{"other":{},"commandcode":{"settings":{"apiKey":"stale"}}},"mcp":{"servers":{}}}`)
	path := filepath.Join(profile, "opencode.json")
	if err := os.WriteFile(path, source, 0600); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(vault, commandcode.AuthPath)
	if err := os.MkdirAll(filepath.Dir(keyFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte(`{"apiKey":"vault-fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := SandboxBuildCtx{RealHome: filepath.Join(root, "home"), ProfileDir: profile, SessionDir: filepath.Join(root, "session"),
		VaultPath: vault, BinPath: "/usr/bin/test", Model: "commandcode/vendor/Model", Effort: "low",
		CommandCode: &commandCodeRuntime{baseURL: "http://127.0.0.1:1234/v1", models: map[string]ModelInfoSnap{
			"vendor/Model": {ID: "commandcode/vendor/Model", ReasoningLevels: []string{"low"}, SupportedEndpoints: []string{commandcode.Chat}},
		}},
	}
	layout, err := buildOpencodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(ctx.SessionDir, "state/opencode-cfg/opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	staged := string(raw)
	for _, s := range []string{"stale", "unused.invalid", "vault-fixture", "opencode/other"} {
		if strings.Contains(staged, s) || strings.Contains(strings.Join(layout.ExtraEnv, "\n"), s) {
			t.Fatalf("unexpected value %q in staged configuration", s)
		}
	}
	if !strings.Contains(staged, "{env:"+commandCodeTokenEnv+"}") || !strings.Contains(staged, "reasoning_effort") {
		t.Fatal("missing private environment reference or effort")
	}
	for _, s := range layout.SyncFiles {
		if strings.HasPrefix(s.TargetPath, vault) || s.IsOAuth {
			t.Fatal("unexpected credential sync")
		}
	}
	if data, _ := os.ReadFile(path); string(data) != string(source) {
		t.Fatal("profile mutated")
	}
	ctx.EditProfile = true
	ctx.CommandCode = &commandCodeRuntime{}
	ctx.SessionDir = filepath.Join(root, "editing")
	layout, err = buildOpencodeSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range layout.SyncFiles {
		if strings.HasPrefix(spec.TargetPath, vault) || spec.IsOAuth {
			t.Fatal("editing the profile must never create a Go/Zen credential")
		}
	}
	if !slices.ContainsFunc(layout.SyncFiles, func(s SyncFileSpec) bool { return s.TargetPath == path }) {
		t.Fatal("profile editing no longer syncs the profile")
	}
}

func TestCommandCodeGateway(t *testing.T) {
	const token = "local-token"
	const secret = "vault-key"
	const session = "ses_test"
	var received []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("X-Api-Key") != "" || r.Header.Get("CommandCode-Session-Id") != session {
			t.Error("wrong credential or session at the provider")
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		received = append(received, r.URL.Path)
		if payload["model"] == "error" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(secret))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: reply\n\n"))
	}))
	defer upstream.Close()
	g := &commandCodeGateway{token: token, session: session, baseURL: upstream.URL + "/provider/v1", client: upstream.Client(),
		models: map[string]ModelInfoSnap{
			"vendor/Test": {SupportedEndpoints: []string{commandcode.Chat}, ReasoningLevels: []string{"high"}},
			"claude":      {SupportedEndpoints: []string{commandcode.Messages}, ReasoningLevels: []string{"xhigh"}},
			"error":       {SupportedEndpoints: []string{commandcode.Chat}},
		}, credential: func(m ModelInfoSnap, effort string) (apiCredential, error) { return apiCredential{secret: secret}, nil },
	}
	for _, tt := range []struct {
		path, body, token string
		want              int
	}{
		{commandcode.Chat, `{"model":"vendor/Test","reasoning_effort":"high"}`, token, 200},
		{commandcode.Messages, `{"model":"claude","output_config":{"effort":"xhigh"}}`, token, 200},
		{commandcode.Chat, `{"model":"error"}`, token, 401},
		{commandcode.Chat, `{"model":"vendor/Test"}`, "other", 401},
		{commandcode.Chat, `{"model":"vendor/Test"}`, token, 403},
		{commandcode.Chat, `{"model":"vendor/Test","reasoning_effort":"high","reasoning":{"effort":"max"}}`, token, 403},
		{commandcode.Chat, `{"model":"error","reasoning_effort":"high"}`, token, 403},
		{commandcode.Chat, `{"model":"vendor/Test","reasoning_effort":"max"}`, token, 403},
		{commandcode.Chat, `{"model":"claude"}`, token, 403},
		{commandcode.Chat, `{"model":"other"}`, token, 403},
		{commandcode.Chat, `{"model":"vendor/Test","model":"vendor/Test"}`, token, 400},
		{commandcode.Messages, `{"model":"claude","output_config":{"effort":"low"}}`, token, 403},
		{commandcode.Messages, `{"model":"claude","thinking":{"type":"disabled"},"output_config":{"effort":"xhigh"}}`, token, 403},
		{"/models", `{}`, token, 400},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1"+tt.path, strings.NewReader(tt.body))
		if tt.path == commandcode.Messages {
			req.Header.Set("X-Api-Key", tt.token)
			req.Header.Set("X-Session-Id", session)
		} else {
			req.Header.Set("Authorization", "Bearer "+tt.token)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != tt.want || strings.Contains(w.Body.String(), secret) ||
			(w.Code == 200 && (w.Body.String() != "data: reply\n\n" || !w.Flushed)) {
			t.Errorf("%s %s: got %d expected %d or response mismatch", tt.path, tt.body, w.Code, tt.want)
		}
	}
	if !slices.Equal(received, []string{"/provider/v1/chat/completions", "/provider/v1/messages", "/provider/v1/chat/completions"}) {
		t.Errorf("unexpected upstream requests: %s", received)
	}
}
