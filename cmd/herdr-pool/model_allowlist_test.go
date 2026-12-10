package main

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestAccountModelAllowlistDefaultsAndProviderUpdates(t *testing.T) {
	p := Paths{RegistryFile: filepath.Join(t.TempDir(), "registry.json")}
	reg := defaultRegistry()
	reg.Accounts = []Account{
		{ID: "codex-1", Harness: "codex", AllowHerdr: true},
		{ID: "codex-2", Harness: "codex", AllowHerdr: true, EnabledModels: []string{" current-model "}},
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	policy := resolveSpacePolicy(reg, nil, "")
	snap := AccountQuotaSnap{
		Status: "ok",
		Models: []ModelInfoSnap{{ID: "current-model", IsFree: boolPtr(true)}, {ID: "new-provider-model", IsFree: boolPtr(true)}},
	}
	if got := extractUsableModelsForAccount("codex", "codex-1", snap, policy, false); len(got) != 0 {
		t.Fatalf("new account has enabled models: %v", got)
	}
	if got := extractUsableModelsForAccount("codex", "codex-2", snap, policy, false); !reflect.DeepEqual(got, []string{"current-model"}) {
		t.Fatalf("expected only the explicitly enabled model after a catalog update, got %v", got)
	}

	policy.EffectiveDisabledModels = map[string][]string{"codex-2": {"current-model"}}
	if got := extractUsableModelsForAccount("codex", "codex-2", snap, policy, false); len(got) != 0 {
		t.Fatalf("Space restriction failed to disable globally enabled model: %v", got)
	}
}

func TestModelAllowlistUsesCanonicalProviderID(t *testing.T) {
	policy := ResolvedSpacePolicy{EffectiveEnabledModels: map[string][]string{"opencode-1": {"opencode/shared"}}}
	if isModelIDDisabledOnAccount(policy, "opencode-1", "opencode", "opencode/shared", "shared") {
		t.Fatal("enabled model was rejected")
	}
	if !isModelIDDisabledOnAccount(policy, "opencode-1", "opencode", "opencode-go/shared", "shared") {
		t.Fatal("model from a different provider inherited the allowlist entry")
	}
}
