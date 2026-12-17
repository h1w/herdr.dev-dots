package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestAPIKeysBulkModeCommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_API_KEYS_BULK_HELPER") != "1" {
		return
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range os.Args {
		if arg == "--" {
			cmdAPIKeys(p, os.Args[i+1:])
			os.Exit(0)
		}
	}
	t.Fatal("missing API keys command")
}

func TestAPIKeysSetAllProviderModes(t *testing.T) {
	configDir, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HERDR_POOL_CONFIG_DIR", configDir)
	t.Setenv("HERDR_POOL_DATA_DIR", dataDir)
	t.Setenv("HERDR_POOL_TEST_API_KEYS_BULK_HELPER", "1")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("GOOGLE_GENERATIVE_AI_API_KEY", "")
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	reg := defaultRegistry()
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, hindroute.ProvidersFile), []byte(`{"providers":[{"id":"fixture-api","label":"Fixture API","base_url":"https://api.fixture.test/v1","models":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	providers := []apiKeyProvider{openRouterKeys, googleStudioKeys, {ID: "fixture-api", Label: "Fixture API", Prefix: "api-fixture-api", OpenCode: true}}
	const secret = "private-api-key-fixture-123456"
	for i, provider := range providers {
		cfg := APIKeyConfig{
			Keys: []APIKeyEntry{
				{ID: provider.Prefix + "-1", Label: "normal", Note: "leave note", QuotaProject: "alias-preserve", APIKey: secret, ProxyID: "keep-proxy", Enabled: true, CreatedAt: "2025-01-02T03:04:05Z", AllowHerdr: i != 0, ManualOnly: i == 0, EnabledModels: []string{"model-a"}, DisabledEfforts: map[string][]string{"model-a": {"high"}}},
				{ID: provider.Prefix + "-2", Label: "disabled", APIKey: "", Enabled: false, AllowHerdr: false, ManualOnly: true},
			},
			OverrideKeys:    []APIKeyEntry{{ID: provider.Prefix + "-override", APIKey: "override-secret-fixture", Enabled: true}},
			OverrideEnabled: true,
			ShareModels:     boolPtr(false),
			SharedModels:    func() *[]string { values := []string{"shared-model"}; return &values }(),
			NextID:          8,
			LegacyImported:  true,
		}
		if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
			t.Fatal(err)
		}
	}

	call := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysBulkModeCommandHelper$", "--"}, args...)...)
		return cmd.CombinedOutput()
	}
	for _, provider := range []string{"openrouter", "google-ai-studio", "fixture-api"} {
		for _, mode := range []string{"pool", "separate", "off"} {
			cfgBefore, err := loadAPIKeyConfig(p, apiKeyProvider{ID: provider}, "")
			if err != nil {
				t.Fatal(err)
			}
			raw, err := call(provider, "set-all", "--pool-mode="+mode)
			if err != nil {
				t.Fatalf("%s set-all %s: %v: %s", provider, mode, err, raw)
			}
			if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("override-secret-fixture")) {
				t.Fatalf("%s set-all disclosed a credential", provider)
			}
			var view APIKeyConfigView
			if err := json.Unmarshal(raw, &view); err != nil {
				t.Fatalf("decode response: %v: %s", err, raw)
			}
			if !view.SupportsBulkPoolModes || !view.SupportsPoolModes || len(view.Keys) != 2 || !view.OverrideEnabled || len(view.OverrideKeys) != 1 || view.ShareModels == nil || *view.ShareModels {
				t.Fatalf("unexpected Accounts config response: %+v", view)
			}
			wantAllow, wantManual := mode != "off", mode == "separate"
			for _, key := range view.Keys {
				if key.AllowHerdr != wantAllow || key.ManualOnly != wantManual {
					t.Fatalf("%s key %s did not receive %s: %+v", provider, key.ID, mode, key)
				}
			}
			after, err := loadAPIKeyConfig(p, apiKeyProvider{ID: provider}, "")
			if err != nil {
				t.Fatal(err)
			}
			if after.Keys[0].APIKey != cfgBefore.Keys[0].APIKey || after.Keys[0].Label != cfgBefore.Keys[0].Label || after.Keys[0].Note != cfgBefore.Keys[0].Note || after.Keys[0].QuotaProject != cfgBefore.Keys[0].QuotaProject || after.Keys[0].ProxyID != cfgBefore.Keys[0].ProxyID || after.Keys[0].Enabled != cfgBefore.Keys[0].Enabled || after.Keys[0].CreatedAt != cfgBefore.Keys[0].CreatedAt || !reflect.DeepEqual(after.Keys[0].EnabledModels, cfgBefore.Keys[0].EnabledModels) || !reflect.DeepEqual(after.Keys[0].DisabledEfforts, cfgBefore.Keys[0].DisabledEfforts) || after.Keys[1].APIKey != cfgBefore.Keys[1].APIKey || after.Keys[1].Enabled != cfgBefore.Keys[1].Enabled || after.OverrideEnabled != cfgBefore.OverrideEnabled || !reflect.DeepEqual(after.OverrideKeys, cfgBefore.OverrideKeys) || after.ShareModels == nil || *after.ShareModels || after.NextID != cfgBefore.NextID {
				t.Fatalf("%s set-all changed unrelated state: before=%+v after=%+v", provider, cfgBefore, after)
			}
			path := filepath.Join(configDir, provider+".json")
			beforeNoop, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := call(provider, "set-all", "--pool-mode="+mode); err != nil {
				t.Fatalf("%s noop set-all %s: %v", provider, mode, err)
			}
			afterNoop, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(beforeNoop, afterNoop) {
				t.Fatalf("%s noop set-all rewrote config: %v", provider, err)
			}
		}
	}

	ts := APIKeyConfig{Keys: []APIKeyEntry{{ID: "ts-1", APIKey: "typesafe-secret", Enabled: true}}}
	if err := saveAPIKeyConfig(p, typesafeKeys, ts); err != nil {
		t.Fatal(err)
	}
	openrouterPath := filepath.Join(configDir, "openrouter.json")
	openrouterBeforeErrors, err := os.ReadFile(openrouterPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"typesafe", "set-all", "--pool-mode=pool"},
		{"openrouter", "set-all"},
		{"openrouter", "set-all", "--pool-mode="},
		{"openrouter", "set-all", "--pool-mode=Pool"},
		{"openrouter", "set-all", "--pool-mode=typo"},
		{"openrouter", "set-all", "--pool-mode=pool", "--override"},
		{"openrouter", "set-all", "--pool-mode=pool", "extra"},
		{"openrouter", "set-all", "--pool-mode=pool", "--pool-mode=off"},
	} {
		if raw, err := call(args...); err == nil {
			t.Fatalf("accepted invalid bulk mode command %v: %s", args, raw)
		}
	}
	openrouterAfterErrors, err := os.ReadFile(openrouterPath)
	if err != nil || !bytes.Equal(openrouterBeforeErrors, openrouterAfterErrors) {
		t.Fatalf("invalid commands changed OpenRouter config: %v", err)
	}
	if got, err := loadAPIKeyConfig(p, typesafeKeys, ""); err != nil || !reflect.DeepEqual(got, ts) {
		t.Fatalf("unsupported provider was modified: %+v, %v", got, err)
	}
	if strings.Contains(string(mustCall(t, call, "openrouter", "set-all", "--pool-mode=off")), secret) {
		t.Fatal("response disclosed the raw key")
	}
}

func mustCall(t *testing.T, call func(...string) ([]byte, error), args ...string) []byte {
	t.Helper()
	raw, err := call(args...)
	if err != nil {
		t.Fatalf("command %v: %v: %s", args, err, raw)
	}
	return raw
}
