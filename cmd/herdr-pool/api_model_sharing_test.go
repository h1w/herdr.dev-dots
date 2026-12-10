package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestAPIModelSharingAcrossGlobalAndSpaceModes(t *testing.T) {
	const a, b, common, extra = "google/gemini-a", "google/gemini-b", "google/gemini-common", "google/gemini-extra"
	const provider = "google-ai-studio"
	cfg := APIKeyConfig{
		Keys: []APIKeyEntry{
			{ID: "gai-1", APIKey: "fixture-1", AllowHerdr: true, EnabledModels: []string{a}},
			{ID: "gai-2", APIKey: "fixture-2", AllowHerdr: true, EnabledModels: []string{b}},
		},
	}
	reg := defaultRegistry()
	reg.setOpenCodeAPIAccounts(googleStudioKeys, cfg)
	reg.setOpenCodeAPIAccounts(openRouterKeys, APIKeyConfig{Keys: []APIKeyEntry{
		{ID: "or-1", APIKey: "fixture-3", AllowHerdr: true, EnabledModels: []string{"openrouter/vendor/model"}},
	}})
	space := canonicalPath(t.TempDir())
	sp := defaultSpacePolicy("test")
	resolve := func() ResolvedSpacePolicy {
		t.Helper()
		reg.Spaces[space] = sp
		return resolveSpacePolicyExact(reg, nil, space)
	}
	check := func(want1, want2 []string) ResolvedSpacePolicy {
		t.Helper()
		p := resolve()
		if !slices.Equal(p.EffectiveEnabledModels["gai-1"], want1) || !slices.Equal(p.EffectiveEnabledModels["gai-2"], want2) {
			t.Fatalf("unexpected model selections: %+v", p.EffectiveEnabledModels)
		}
		if !slices.Equal(p.EffectiveEnabledModels["or-1"], []string{"openrouter/vendor/model"}) {
			t.Fatalf("Google model settings changed OpenRouter models: %+v", p.EffectiveEnabledModels)
		}
		return p
	}
	setMode := func(state string) {
		t.Helper()
		if err := setSpaceAPIModelSharing(&sp, provider+"="+state); err != nil {
			t.Fatal(err)
		}
	}
	if p := check([]string{a, b}, []string{a, b}); !p.GlobalAPIModelSharing[provider] || !p.EffectiveAPIModelSharing[provider] {
		t.Fatal("new installations must share model selection by default")
	}
	sp.AccountModelOverrides["gai-1"] = AccountModelPolicy{DisabledModels: []string{b}, DisabledEfforts: map[string][]string{a: {"high"}}}
	sp.AccountModelOverrides["gai-2"] = AccountModelPolicy{EnabledModels: []string{b}}
	p := check([]string{a, b}, []string{a, b})
	for _, id := range []string{"gai-1", "gai-2"} {
		if !slices.Equal(p.EffectiveDisabledModels[id], []string{b}) {
			t.Fatal("an existing explicit Space exclusion was lost in shared mode")
		}
	}
	if len(p.EffectiveDisabledEfforts["gai-2"]) != 0 || !slices.Equal(p.EffectiveDisabledEfforts["gai-1"][a], []string{"high"}) {
		t.Fatal("model sharing should not share effort overrides")
	}

	cfg.SharedModels = &[]string{common}
	reg.setOpenCodeAPIAccounts(googleStudioKeys, cfg)
	sp.APIModelOverrides = map[string]AccountModelPolicy{provider: {EnabledModels: []string{extra}}}
	check([]string{common, extra}, []string{common, extra})
	setMode("separate")
	if p := check([]string{a}, []string{b}); p.EffectiveAPIModelSharing[provider] || !p.HasOverrides {
		t.Fatal("the explicit separate mode was not applied in this Space")
	}
	cfg.ShareModels = boolPtr(false)
	reg.setOpenCodeAPIAccounts(googleStudioKeys, cfg)
	setMode("shared")
	if p := check([]string{a, b, extra}, []string{a, b, extra}); p.GlobalAPIModelSharing[provider] || !p.EffectiveAPIModelSharing[provider] {
		t.Fatal("the Space could not force sharing while globally separate")
	}
	setMode("inherit")
	check([]string{a}, []string{b})
	if _, ok := sp.APIModelSharing[provider]; ok {
		t.Fatal("inherit should clear the explicit mode")
	}
	cfg.ShareModels = boolPtr(true)
	reg.setOpenCodeAPIAccounts(googleStudioKeys, cfg)
	check([]string{common, extra}, []string{common, extra})
}

func TestAPIModelSharingCommands(t *testing.T) {
	t.Setenv("HERDR_POOL_CONFIG_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_DATA_DIR", t.TempDir())
	t.Setenv("HERDR_POOL_TEST_API_KEYS_HELPER", "1")
	const provider, model = "openrouter", "openrouter/vendor/model"
	run := func(stdin string, dst any, args ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestAPIKeysCommandHelper$", "--"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		raw, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, raw)
		}
		if dst != nil && json.Unmarshal(raw, dst) != nil {
			t.Fatalf("%v returned invalid JSON: %s", args, raw)
		}
	}
	for _, key := range []string{"fixture-first", "fixture-second"} {
		var added APIKeyConfigView
		run(key, &added, provider, "add", "--stdin")
		if added.ShareModels == nil || !*added.ShareModels {
			t.Fatal("provider API must report default sharing")
		}
	}
	readSpace := func(args ...string) ResolvedSpacePolicy {
		t.Helper()
		var out struct{ Policy ResolvedSpacePolicy }
		run("", &out, append([]string{"space"}, args...)...)
		return out.Policy
	}
	dir := t.TempDir()
	run("", nil, "account-set", "or-1", "--enable-model="+model)
	p := readSpace("get", dir)
	if !slices.Equal(p.EffectiveEnabledModels["or-2"], []string{model}) {
		t.Fatal("a globally shared edit did not reach both keys")
	}
	p = readSpace("set", dir, "--account-model=or-2:"+model+"=disabled")
	if !slices.Equal(p.EffectiveDisabledModels["or-1"], []string{model}) || !slices.Equal(p.EffectiveDisabledModels["or-2"], []string{model}) {
		t.Fatal("editing one shared key in a Space did not affect both keys")
	}
	p = readSpace("set", dir, "--api-model-sharing=openrouter=separate", "--account-model=or-2:"+model+"=enabled")
	if len(p.EffectiveEnabledModels["or-1"]) != 0 || !slices.Equal(p.EffectiveEnabledModels["or-2"], []string{model}) {
		t.Fatal("separate Space edits should not affect the other key")
	}
	p = readSpace("set", dir, "--api-model-sharing=openrouter=inherit")
	if !slices.Equal(p.EffectiveDisabledModels["or-1"], []string{model}) {
		t.Fatal("returning to shared mode lost the saved Space override")
	}
	p = readSpace("set", dir, "--reset-account-models=or-1")
	if len(p.EffectiveDisabledModels["or-2"]) != 0 {
		t.Fatal("resetting the shared models did not restore the global selection")
	}
	var separated APIKeyConfigView
	run("", &separated, provider, "share-models", "--enabled=false")
	if separated.ShareModels == nil || *separated.ShareModels {
		t.Fatal("global checkbox change was not saved")
	}
	p = readSpace("get", dir)
	if p.EffectiveAPIModelSharing[provider] || len(p.EffectiveEnabledModels["or-1"]) != 0 ||
		!slices.Equal(p.EffectiveEnabledModels["or-2"], []string{model}) {
		t.Fatal("inheriting global separate mode lost the per-key Space edit")
	}
	run("", nil, provider, "share-models", "--enabled=true")
	if p = readSpace("get", dir); !slices.Equal(p.EffectiveEnabledModels["or-2"], []string{model}) {
		t.Fatal("reenabling global sharing lost the shared model list")
	}
}
