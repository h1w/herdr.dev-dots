package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func runGit(t *testing.T, cwd string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", cwd}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func TestJevCatalogUsesSpacePolicyAcrossWorktrees(t *testing.T) {
	repo, tree := t.TempDir(), filepath.Join(t.TempDir(), "worker")
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "root", "--allow-empty")
	runGit(t, repo, "worktree", "add", "--detach", tree)
	space := filepath.Join(repo, "second-space")
	if err := os.Mkdir(space, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "1")
	t.Setenv("HERDR_POOL_SPACE", space)
	ws, err := resolveRoutingWorkspace(tree, "")
	if err != nil || ws.Cwd != tree || ws.MainRepo != repo || ws.SpaceKey != space || !ws.IsWorktree {
		t.Fatalf("the orchestrator Space must not follow the worker's cwd: %+v (%v)", ws, err)
	}
	other, err := resolveRoutingWorkspace(tree, repo)
	if err != nil || other.SpaceKey != repo {
		t.Fatalf("an explicit Space must override inherited context: %+v (%v)", other, err)
	}
	nested, err := resolveRoutingWorkspace(tree, filepath.Join(space, "empty-space"))
	if err != nil {
		t.Fatal(err)
	}

	reg := defaultRegistry()
	reg.Accounts = []Account{{ID: "codex-1", Harness: "codex", AllowHerdr: true, EnabledModels: []string{"global-model"}}}
	sp := defaultSpacePolicy("second-space")
	sp.AccountModelOverrides = map[string]AccountModelPolicy{"codex-1": {
		DisabledModels: []string{"global-model"}, EnabledModels: []string{"space-model"},
	}}
	reg.Spaces[space] = sp
	profiles := []ProfileInfo{{ID: "codex/developer", Harness: "codex", Name: "developer", Enabled: true}}
	status := PoolStatus{Profiles: profiles, Accounts: []AccountStatus{{ID: "codex-1", Harness: "codex"}}}
	snaps := map[string]AccountQuotaSnap{"codex-1": {
		Status: "ok",
		Models: []ModelInfoSnap{{ID: "global-model", IsFree: boolPtr(true)}, {ID: "space-model", IsFree: boolPtr(true)}},
	}}
	for workspace, want := range map[WorkspaceResolution]string{ws: "space-model", other: "global-model", nested: "global-model"} {
		policy := resolveWorkspacePolicy(reg, profiles, workspace)
		catalog := buildOrchestratorCatalog(reg, status, snaps, policy, "", "", nil, nil)
		models := catalog.ModelsByHarness["codex"]
		if len(models) != 1 || models[0].ID != want {
			t.Fatalf("Space %s exposes %v, want only %q", workspace.SpaceKey, models, want)
		}
		ranked, _, _ := rankCandidatesForModel(reg, status, snaps, policy, "codex", "", want, nil, nil)
		if len(ranked) != 1 || ranked[0].ResolvedModel != want {
			t.Fatalf("launch policy does not agree with the catalog: %+v", ranked)
		}
	}
}

func TestContinuationReadsWorkerMetadataAndRejectsAnotherWorktree(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	cwd, space := t.TempDir(), t.TempDir()
	meta := SessionMeta{RunID: "run-original", Harness: "codex", Profile: "codex/developer", Cwd: cwd, SpaceKey: space}
	dir := p.SessionDir(meta.RunID)
	if err := saveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	got, err := loadWorkerForContinuation(p, meta.RunID, cwd, space)
	if err != nil || got != meta {
		t.Fatalf("load worker from meta.json: %+v, %v", got, err)
	}
	for _, args := range [][3]string{{"../run-original", "", ""}, {meta.RunID, space, ""}, {meta.RunID, "", cwd}} {
		if _, err := loadWorkerForContinuation(p, args[0], args[1], args[2]); err == nil {
			t.Fatalf("accepted continuation outside original session: %v", args)
		}
	}
	lock, err := lockWorkerSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if second, err := lockWorkerSession(dir); err == nil {
		second.Close()
		t.Fatal("two writers can resume the same session")
	}
}

func TestOrchestratorContextRecoversSpaceIDFromMatchingRunMetadata(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	space, activeFolder, savedFolder := t.TempDir(), t.TempDir(), t.TempDir()
	const runID = "run-parent-1"
	if err := saveSessionMeta(p.SessionDir(runID), SessionMeta{
		RunID: runID, Orchestrator: true, SpaceID: "space-stable-1", SpaceKey: space,
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "1")
	t.Setenv("HERDR_POOL_RUN_ID", runID)
	t.Setenv("HERDR_POOL_SPACE", space)
	t.Setenv("HERDR_POOL_SPACE_ID", "")

	id, inheritedSpace, keep := spaceCommandContext(p, "", "")
	if id != "space-stable-1" || canonicalPath(inheritedSpace) != canonicalPath(space) || !keep {
		t.Fatalf("legacy parent context = (%q, %q, %v), want matching stable ID and Space folder", id, inheritedSpace, keep)
	}

	reg := defaultRegistry()
	ws, err := resolveSpaceWorkspace(p, reg, activeFolder, "", "", true)
	if err != nil || ws.Cwd != activeFolder || ws.SpaceKey != canonicalPath(space) || ws.SpaceID != "space-stable-1" {
		t.Fatalf("without a saved folder preserve active cwd and separate Space identity: %+v (%v)", ws, err)
	}
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "")
	t.Setenv("HERDR_POOL_RUN_ID", "")
	t.Setenv("HERDR_POOL_SPACE", "")
	reg.Spaces[spaceIDPolicyKey("space-stable-1")] = SpacePolicy{Folder: savedFolder}
	ws, err = resolveSpaceWorkspace(p, reg, activeFolder, space, "space-stable-1", true)
	if err != nil || ws.Cwd != canonicalPath(savedFolder) || ws.SpaceKey != canonicalPath(savedFolder) {
		t.Fatalf("saved folder should apply only at orchestrator startup: %+v (%v)", ws, err)
	}

	// An explicit ID is not replaced when it disagrees with recovered metadata.
	id, inheritedSpace, keep = spaceCommandContext(p, "", "different-space")
	if id != "different-space" || inheritedSpace != "" || keep {
		t.Fatalf("explicit ID mismatch should remain explicit and leave inherited context: (%q, %q, %v)", id, inheritedSpace, keep)
	}
}

func TestExplicitSpacePreservesActiveWorkerFolderWhileOverrideIsPending(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	activeFolder, pendingFolder, siblingPending := t.TempDir(), t.TempDir(), t.TempDir()
	reg := defaultRegistry()
	reg.Spaces[spaceIDPolicyKey("space-a")] = SpacePolicy{Folder: pendingFolder, UseDefaultProfiles: false, AllowedProfiles: []string{"codex/developer"}}
	reg.Spaces[spaceIDPolicyKey("space-b")] = SpacePolicy{Folder: siblingPending, UseDefaultProfiles: false, AllowedProfiles: []string{"codex/reviewer"}}
	for _, key := range []string{"HERDR_POOL_ORCHESTRATOR", "HERDR_POOL_RUN_ID", "HERDR_POOL_SPACE", "HERDR_POOL_SPACE_ID"} {
		t.Setenv(key, "")
	}

	// hc run starts a child with a clean environment. Its explicit --space is
	// the parent's still-active folder, while --space-id selects policy.
	child, err := resolveSpaceWorkspace(p, reg, activeFolder, activeFolder, "space-a", false)
	if err != nil || child.Cwd != activeFolder || child.SpaceKey != canonicalPath(activeFolder) || child.SpaceID != "space-a" {
		t.Fatalf("explicit child Space should remain active while the override is pending: %+v (%v)", child, err)
	}
	profiles := []ProfileInfo{{ID: "codex/developer", Harness: "codex", Enabled: true}, {ID: "codex/reviewer", Harness: "codex", Enabled: true}}
	policy := resolveWorkspacePolicy(reg, profiles, child)
	if policy.SpaceKey != canonicalPath(activeFolder) || policy.Folder != canonicalPath(pendingFolder) ||
		!slices.Equal(policy.AllowedProfiles, []string{"codex/developer"}) {
		t.Fatalf("policy must use ID but report pending folder separately: %+v", policy)
	}

	sibling, err := resolveSpaceWorkspace(p, reg, activeFolder, activeFolder, "space-b", false)
	if err != nil || sibling.SpaceKey != canonicalPath(activeFolder) || sibling.SpaceID != "space-b" {
		t.Fatalf("sibling ID inherited another folder override: %+v (%v)", sibling, err)
	}
	siblingPolicy := resolveWorkspacePolicy(reg, profiles, sibling)
	if !slices.Equal(siblingPolicy.AllowedProfiles, []string{"codex/reviewer"}) || siblingPolicy.SpaceKey != canonicalPath(activeFolder) {
		t.Fatalf("sibling ID policy/path mismatch: %+v", siblingPolicy)
	}

	freshWorker, err := resolveSpaceWorkspace(p, reg, activeFolder, "", "space-a", false)
	if err != nil || freshWorker.Cwd != activeFolder || freshWorker.SpaceKey != canonicalPath(pendingFolder) {
		t.Fatalf("without explicit Space, external worker should use the saved folder but retain cwd: %+v (%v)", freshWorker, err)
	}
	freshOrchestrator, err := resolveSpaceWorkspace(p, reg, activeFolder, activeFolder, "space-a", true)
	if err != nil || freshOrchestrator.Cwd != canonicalPath(pendingFolder) || freshOrchestrator.SpaceKey != canonicalPath(pendingFolder) {
		t.Fatalf("fresh orchestrator should activate its saved folder for cwd and Space: %+v (%v)", freshOrchestrator, err)
	}
}

func TestLegacyWorkerCanBeAdoptedWithoutRelaxingPathChecks(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	cwd, space := t.TempDir(), t.TempDir()
	meta := SessionMeta{RunID: "run-legacy-worker", Harness: "codex", Cwd: cwd, SpaceKey: space}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	got, err := loadWorkerForContinuation(p, meta.RunID, cwd, space, "adopted-space")
	if err != nil || got.SpaceID != "" {
		t.Fatalf("adopt a no-ID worker only in its original paths: %+v (%v)", got, err)
	}
	for _, args := range [][3]string{{cwd, t.TempDir(), "adopted-space"}, {t.TempDir(), space, "adopted-space"}} {
		if _, err := loadWorkerForContinuation(p, meta.RunID, args[0], args[1], args[2]); err == nil {
			t.Fatalf("accepted legacy worker outside exact saved paths: %v", args)
		}
	}
	meta.SpaceID = "another-space"
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWorkerForContinuation(p, meta.RunID, cwd, space, "adopted-space"); err == nil {
		t.Fatal("accepted a worker assigned to a different Space ID")
	}
}

func TestIDContinuationAllowsFolderChangeButKeepsCwdAndIDChecks(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	cwd, oldFolder, newFolder := t.TempDir(), t.TempDir(), t.TempDir()
	meta := SessionMeta{RunID: "run-id-worker", Harness: "codex", Cwd: cwd, SpaceKey: oldFolder, SpaceID: "space-a"}
	if err := saveSessionMeta(p.SessionDir(meta.RunID), meta); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWorkerForContinuation(p, meta.RunID, cwd, newFolder, "space-a"); err != nil {
		t.Fatalf("same-ID continuation should survive a folder change: %v", err)
	}
	if _, err := loadWorkerForContinuation(p, meta.RunID, t.TempDir(), newFolder, "space-a"); err == nil {
		t.Fatal("same-ID continuation must still require the original worker cwd")
	}
	if _, err := loadWorkerForContinuation(p, meta.RunID, cwd, newFolder, "space-b"); err == nil {
		t.Fatal("continuation must reject a sibling Space ID")
	}
	prev := meta
	prev.SpaceKey = newFolder
	if !sameWorkerSpace(meta, prev) {
		t.Fatal("handoff ancestry should follow stable Space ID across folder changes")
	}
	prev.SpaceID = "space-b"
	if sameWorkerSpace(meta, prev) {
		t.Fatal("handoff ancestry crossed sibling Space IDs")
	}
}

func TestSpaceIDPolicyRoutesJEVPickerModelsAndGPUWithoutPathFallback(t *testing.T) {
	reg, status, _, snaps := googlePickerFixture()
	folder := canonicalPath(t.TempDir())
	profiles := status.Profiles
	pathPolicy := defaultSpacePolicy("legacy path")
	pathPolicy.UseDefaultAccounts = false
	pathPolicy.AllowedAccounts = []string{"agy-1"}
	pathPolicy.GPUAccess = boolPtr(false)
	reg.Spaces[folder] = pathPolicy

	idPolicy := defaultSpacePolicy("stable ID")
	idPolicy.GPUAccess = boolPtr(true)
	idPolicy.JevAutoSelect = "true"
	idPolicy.UseDefaultProfiles = false
	idPolicy.AllowedProfiles = []string{"opencode/developer"}
	idPolicy.UseDefaultAccounts = false
	idPolicy.AllowedAccounts = []string{"gai-1", "gai-2"}
	idPolicy.ModelNotes = map[string]string{normalizeModelNoteKey("opencode", googlePro): "Prefer the stable ID Space note"}
	reg.Spaces[spaceIDPolicyKey("space-stable")] = idPolicy

	ws := WorkspaceResolution{SpaceKey: folder, SpaceID: "space-stable", explicitSpace: true}
	policy := resolveWorkspacePolicy(reg, profiles, ws)
	if policy.SpaceKey != folder || policy.SpaceID != "space-stable" || !policy.GPUAccess || !policy.JevAutoSelect ||
		!slices.Contains(policy.AllowedProfiles, "opencode/developer") || !slices.Equal(policy.AllowedAccounts, []string{"gai-1", "gai-2"}) ||
		policy.EffectiveModelNotes[normalizeModelNoteKey("opencode", googlePro)] != "Prefer the stable ID Space note" || policy.InheritedFrom != "" {
		t.Fatalf("ID policy must resolve as an exact route independent of same-path legacy policy: %+v", policy)
	}

	// Available/JEV catalog construction and picker ranking both consume the
	// same resolved policy, so an ID restriction must agree in both paths.
	catalog := buildOrchestratorCatalog(reg, status, snaps, policy, "", "", nil, nil)
	if _, ok := catalog.ModelsByHarness["agy"]; ok {
		t.Fatalf("JEV catalog leaked the path policy's account: %+v", catalog.ModelsByHarness)
	}
	models := catalog.ModelsByHarness["opencode"]
	if len(models) == 0 {
		t.Fatalf("ID-allowed OpenCode profile/models missing from catalog: %+v", catalog)
	}
	ranked, exhausted, reset := rankCandidatesForModelWithEffort(reg, status, snaps, policy, "opencode", "", googleFlash, "medium", nil, map[string]int{"gai-1": 1})
	if len(ranked) != 2 || ranked[0].AccountID == "agy-1" || ranked[1].AccountID == "agy-1" {
		t.Fatalf("picker model routing escaped ID account restriction: ranked=%+v exhausted=%+v reset=%q allowed=%v", ranked, exhausted, reset, policy.AllowedAccounts)
	}
	activeByAccount := map[string]int{}
	for _, candidate := range ranked {
		activeByAccount[candidate.AccountID] = candidate.ActiveLeases
	}
	if activeByAccount["gai-1"] != 1 || activeByAccount["gai-2"] != 0 {
		t.Fatalf("ID-scoped selection lost global lease counts: %+v", activeByAccount)
	}
}

func TestWorkerContinuationIDs(t *testing.T) {
	source := SessionMeta{RunID: "previous", ParentRunID: "first", NativeSessionID: "ses_previous"}
	for _, tt := range []struct {
		name           string
		source         SessionMeta
		resume         bool
		parent, native string
	}{
		{"new", SessionMeta{}, false, "", ""},
		{"handoff", source, false, "previous", ""},
		{"resume", source, true, "first", "ses_previous"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent, native := workerContinuationIDs(tt.source, tt.resume)
			if parent != tt.parent || native != tt.native {
				t.Fatalf("got parent %q, native session %q, want %q and %q", parent, native, tt.parent, tt.native)
			}
		})
	}
}

func TestHandoffRetainsSavedFindingsWithoutWorkspaceChanges(t *testing.T) {
	p, _ := testOrchestratorPaths(t)
	cwd := t.TempDir()
	runGit(t, cwd, "init", "-q")
	original := SessionMeta{RunID: "run-original", Harness: "codex", Cwd: cwd, SpaceKey: cwd, Task: "Find the cause"}
	parentDir := p.SessionDir(original.RunID)
	rolloutDir := filepath.Join(parentDir, "state", "codex", "sessions", "2026")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveSessionMeta(parentDir, original); err != nil {
		t.Fatal(err)
	}
	rollout := `{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"text":"private developer prompt"}]}}` + "\n" +
		strings.Repeat("x", 256*1024) + "\n" +
		`{"type":"response_item","payload":{"type":"function_call","name":"update_plan","arguments":"{\"plan\":[{\"step\":\"Reproduce reconnect\",\"status\":\"completed\"}]}"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"text":"Found that the workspace ID disappears after reconnect."}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout.jsonl"), []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}
	replacement := SessionMeta{RunID: "run-replacement", ParentRunID: original.RunID, Harness: "opencode", Cwd: cwd, SpaceKey: cwd, Task: original.Task}
	pkt := buildHandoffPacket(p.SessionDir(replacement.RunID), replacement, 8000)
	if pkt.GitStatus != "" || pkt.GitDiffStat != "" || !strings.Contains(pkt.Markdown, original.Task) ||
		!strings.Contains(pkt.TranscriptSummary, "workspace ID disappears") || !strings.Contains(pkt.TranscriptSummary, "completed: Reproduce reconnect") ||
		strings.Contains(pkt.TranscriptSummary, "private developer prompt") {
		t.Fatalf("packet must retain work from the previous transcript without a diff: %+v", pkt)
	}
}

func TestOpenCodeHandoffReadsOnlyAssistantText(t *testing.T) {
	root := t.TempDir()
	schema := `
	 CREATE TABLE session_v2(id, parent_id, time_updated);
	 CREATE TABLE session_message(id, type, seq);
	 CREATE TABLE session_part(message_id, session_id, ordinal, type, data);
	 INSERT INTO session_v2 VALUES ('root', NULL, 1), ('child', 'root', 2);
	 INSERT INTO session_message VALUES ('a', 'assistant', 1), ('u', 'user', 2);
	 INSERT INTO session_part VALUES
	  ('a', 'root', 1, 'text', '{"text":"Previous result"}'),
	  ('a', 'root', 2, 'tool', '{"text":"tool output"}'),
	  ('u', 'root', 1, 'text', '{"text":"user input"}'),
	  ('a', 'child', 1, 'text', '{"text":"child result"}');`
	const createDB = `import sqlite3, sys
sqlite3.connect(sys.argv[1]).executescript(sys.argv[2])`
	if out, err := exec.Command(opencodePython, "-I", "-c", createDB, filepath.Join(root, "opencode.db"), schema).CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v: %s", err, out)
	}
	if _, err := exec.LookPath("sqlite3"); err == nil {
		if got := readOpencodeSQLiteSummary(root, 8000); got != "- [assistant] Previous result" {
			t.Fatalf("unexpected sqlite3 transcript: %q", got)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if got := readOpencodeSQLiteSummary(root, 8000); got != "- [assistant] Previous result" {
		t.Fatalf("unexpected transcript without sqlite3 CLI: %q", got)
	}
}

func TestPoolLaunchPolicyPrecedesCustomOrchestratorPrompt(t *testing.T) {
	got := orchestratorLaunchPrompt("Custom team guidance")
	if !strings.HasPrefix(got, orchestratorRoutingInstructions) ||
		!strings.Contains(got, `--space "$HERDR_POOL_SPACE" --space-id "$HERDR_POOL_SPACE_ID"`) ||
		!strings.Contains(got, "herdr-pool history") || !strings.Contains(got, "--no-prompt") ||
		!strings.HasSuffix(got, "Custom team guidance") {
		t.Fatalf("custom prompts must not replace the Pool routing policy: %s", got)
	}
}
