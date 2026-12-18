package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"herdr-pool/internal/modelcards"
)

const testRollingGLM = "openrouter/~z-ai/glm-latest:free"
const testConcreteGLM = "openrouter/z-ai/glm-5.3:free"

func TestCardRefreshOnlyChecksEnabledRollingProvider(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir(), DataDir: t.TempDir()}
	now := time.Now()
	if err := os.WriteFile(openRouterCatalogPath(p), []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	rolling := modelcards.Route{Harness: "opencode", Model: testRollingGLM, Redirect: testConcreteGLM, RedirectUntil: openRouterRedirectExpiry(p)}
	fixed := modelcards.Route{Harness: "opencode", Model: testConcreteGLM}
	active := []modelcards.Route{fixed, {Harness: "opencode", Model: "custom-local/~z-ai/glm-latest:free"}}
	reads, updates := 0, 0
	discover := func(Paths) ([]modelcards.Route, error) { reads++; return slices.Clone(active), nil }
	update := func(context.Context, Paths) error { updates++; return errors.New("offline") }
	check := func(force bool) []modelcards.Route {
		t.Helper()
		rows, err := cardRefreshDiscovery(context.Background(), p, force, discover, update)()
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	check(true)
	if updates != 0 {
		t.Fatal("checked disabled or private routes")
	}
	active = []modelcards.Route{rolling, fixed}
	if got := check(false); updates != 0 || got[0].Redirect != testConcreteGLM {
		t.Fatal("unnecessary check", got)
	}
	prev := now.Add(-redirectCheckInterval - time.Minute)
	if err := os.Chtimes(openRouterCatalogPath(p), prev, prev); err != nil {
		t.Fatal(err)
	}
	if got := check(false); updates != 1 || len(got) != 2 || got[0].Redirect != "" || !got[0].RedirectUntil.IsZero() || got[1].Model != fixed.Model {
		t.Fatal("failed check corrupted membership", got)
	}
	if got := check(false); updates != 1 || got[0].Redirect != "" {
		t.Fatal("settings changes bypassed retry interval", got)
	}
	previousFailure := time.Now().Add(-redirectGrace - time.Minute)
	if err := os.Chtimes(filepath.Join(cardStore(p).Dir, ".openrouter-check-failed"), previousFailure, previousFailure); err != nil {
		t.Fatal(err)
	}
	// A new catalog can withdraw the alias and retain only the fixed route.
	update = func(context.Context, Paths) error { updates++; active = []modelcards.Route{fixed}; return nil }
	reads = 0
	if got := check(false); updates != 2 || reads != 2 || len(got) != 1 || got[0].Model != fixed.Model {
		t.Fatal("withdrawal not reflected", got)
	}
}

func TestCardRedirectPreservesLaunchIDAndScope(t *testing.T) {
	p, st, snaps, policy := cardFixture(t)
	if err := os.WriteFile(openRouterCatalogPath(p), []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	policy.EffectiveEnabledModels = map[string][]string{"one": {testRollingGLM}, "two": {testRollingGLM}}
	st.Spaces["test"] = policy
	free := true
	for _, name := range []string{"one", "two"} {
		snap := snaps[name]
		snap.Models = []ModelInfoSnap{{ID: testRollingGLM, Name: "GLM (latest)", AliasTarget: testConcreteGLM, IsFree: &free, ContextWindow: 2048, ReasoningLevels: []string{"low", "high"}}, {ID: testConcreteGLM}}
		snaps[name] = snap
	}
	routes := enabledCardRoutes(st, snaps)
	if len(routes) != 1 || routes[0].Redirect != testConcreteGLM || routes[0].Current {
		t.Fatalf("invalid evidence %+v", routes)
	}
	routes[0].RedirectUntil = openRouterRedirectExpiry(p)
	now := time.Now().UTC()
	const identity = "zhipuai/glm-5.3@2026-08-14"
	const launch = "opencode::" + testRollingGLM
	seed, err := json.Marshal(map[string]any{
		"version": 1, "active": routes,
		"links":      map[string]any{launch: map[string]any{"to": testConcreteGLM, "redirect": testConcreteGLM, "identity": identity, "checked": now, "next": now.Add(time.Hour)}},
		"references": map[string]any{testConcreteGLM: map[string]any{"hash": "ok", "canonical": "zhipuai/glm-5.3", "release": "2026-08-14", "tools": true, "json": true, "checked": now}},
		"benchlm":    map[string]any{identity: map[string]any{"checked": now, "base": map[string]any{"code": map[string]float64{"value": 63.1}}}},
		"aa":         map[string]any{identity: map[string]any{"checked": now, "levels": []string{"low", "high"}, "diagnostic": map[string]any{"reason": "release_mismatch", "source_release": "2026-08-18"}}}, "sources": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := cardStore(p)
	if err = os.MkdirAll(store.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(store.Dir, "cards.json"), seed, 0600); err != nil {
		t.Fatal(err)
	}
	inspect := func() cardView {
		t.Helper()
		v, err := inspectModelCard(p, defaultRegistry(), st, snaps, policy, "opencode", testRollingGLM, "one", "space")
		if err != nil || len(v.Options) != 2 {
			t.Fatalf("unexpected view %+v, %v", v, err)
		}
		return v
	}
	v := inspect()
	if v.Model != testRollingGLM || v.Canonical != "zhipuai/glm-5.3" || v.Base["code"] != "63.1" || v.Sources[2].Reason != "release_mismatch" || v.Sources[2].SourceRelease != "2026-08-18" {
		t.Fatalf("bad facts %+v", v)
	}
	for _, opt := range v.Options {
		if !strings.HasPrefix(opt.Key, launch+"@") || opt.Tier != "free" || opt.Context != 2048 || !strings.Contains(opt.Criterion, "code=63.1") || strings.Contains(opt.Criterion, testConcreteGLM) {
			t.Fatal(opt)
		}
	}
	// Old target, including manual data, cannot be used after a catalog replacement.
	if err := applyCardFill(store, v, "low", v.FillVersion, `{"follow":71.5}`); err != nil {
		t.Fatal(err)
	}
	if inspect().Base["follow"] != "71.5" {
		t.Fatal("manual fallback missing")
	}
	if err := os.Chtimes(openRouterCatalogPath(p), now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if v := inspect(); v.Base["code"] != "?" || v.Base["follow"] != "?" || v.FillVersion != "" || v.Sources[0].Reason != "rolling_id" {
		t.Fatalf("stale alias leaked %+v", v)
	}
	snaps["two"].Models[0].AliasTarget = "openrouter/z-ai/glm-5.4:free"
	if rows := enabledCardRoutes(st, snaps); len(rows) != 1 || rows[0].Redirect != "" {
		t.Fatal("conflicting accounts incorrectly resolved", rows)
	}
}
