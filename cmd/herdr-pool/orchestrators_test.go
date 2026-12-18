package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testOrchestratorPaths(t *testing.T) (Paths, string) {
	t.Helper()
	root := t.TempDir()
	cfgDir := filepath.Join(root, "cfg")
	dataDir := filepath.Join(root, "data")
	repoSkillDir := filepath.Join(root, "repo-skill")
	if err := os.MkdirAll(repoSkillDir, 0o755); err != nil {
		t.Fatalf("mkdir repo-skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoSkillDir, "SKILL.md"), []byte("---\nname: herdr-pool-orchestrator\n---\n# Test\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	p := Paths{
		ConfigDir:            cfgDir,
		RegistryFile:         filepath.Join(cfgDir, "accounts.json"),
		LockFile:             filepath.Join(cfgDir, ".lock"),
		HarnessesDir:         filepath.Join(cfgDir, "harnesses"),
		OrchestratorsDir:     filepath.Join(cfgDir, "orchestrators"),
		OrchestratorSkillDir: filepath.Join(cfgDir, "orchestrator-skill"),
		SharedSkillsDir:      filepath.Join(cfgDir, "shared-skills"),
		DataDir:              dataDir,
		VaultsDir:            filepath.Join(dataDir, "vaults"),
		MCPDir:               filepath.Join(dataDir, "mcp"),
		LeasesDir:            filepath.Join(dataDir, "leases"),
		SessionsDir:          filepath.Join(dataDir, "sessions"),
	}
	for _, d := range []string{p.ConfigDir, p.HarnessesDir, p.OrchestratorsDir, p.SharedSkillsDir, p.VaultsDir, p.MCPDir, p.LeasesDir, p.SessionsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.Symlink(repoSkillDir, p.OrchestratorSkillDir); err != nil {
		t.Fatalf("symlink orchestrator-skill: %v", err)
	}
	return p, repoSkillDir
}

func TestOrchestratorLaunchPromptKeepsSubtaskChatPolicyWithExistingProfiles(t *testing.T) {
	const profilePrompt = "Custom or previously seeded team lead prompt"
	for _, profile := range []string{"", defaultOrchestratorSystemPrompt, profilePrompt} {
		prompt := orchestratorLaunchPrompt(profile)
		policy, _, _ := strings.Cut(prompt, "\n\n")
		for _, want := range []string{
			"hc run --bg --no-notify --name <worker>",
			"env -u HC_TERMINAL_ID hc send <worker>",
			"Keep HC_TERMINAL_ID for all other commands",
			"hc wait --children any",
			"one wait per tool call",
			"hc read to inspect every newly completed turn",
			"before waiting again",
			"Do not wait in launch order",
			"one cohesive subtask per worker chat, not one message or phase",
			"use hc send to steer that subtask",
			"A finished turn or blocker report is not grounds to close or replace the worker",
			"Start a fresh Pool worker for a genuinely separate subtask (including independent review)",
			"steer the same worker toward work it can still do within its subtask",
			"Do not respawn workers to repeat the same blocked attempt",
			"On a confirmed quota failure",
			"sandbox:/mnt/data/folder/name.ext",
			"each short link its own line",
			orchestratorWorktreeInstructions,
		} {
			if !strings.Contains(policy, want) {
				t.Errorf("launch policy for profile %q is missing %q", profile, want)
			}
		}
		if profile == profilePrompt && !strings.HasSuffix(prompt, "\n\n"+profilePrompt) {
			t.Errorf("launch prompt did not preserve the profile prompt: %q", prompt)
		}
	}
}

func TestOrchestratorSkillParallelWaitPolicy(t *testing.T) {
	rawSkill, err := os.ReadFile(filepath.Join("..", "..", "skills", orchestratorSkillName, "SKILL.md"))
	if err != nil {
		t.Fatalf("read orchestrator skill: %v", err)
	}
	skill := string(rawSkill)
	if strings.Contains(skill, "hc wait --children all") {
		t.Error("orchestrator skill recommends waiting for all workers")
	}
	for _, want := range []string{
		"hc wait --children any",
		"one wait per tool call",
		"every newly completed turn",
		"before waiting again",
		"terminal and turn",
	} {
		if !strings.Contains(skill, want) {
			t.Errorf("orchestrator skill is missing %q", want)
		}
	}
}

func TestOrchestratorWorktreePolicyIsNotDuplicated(t *testing.T) {
	for _, profile := range []string{defaultOrchestratorSystemPrompt, "Custom team lead\n\n" + orchestratorWorktreeInstructions} {
		prompt := orchestratorLaunchPrompt(profile)
		if n := strings.Count(prompt, orchestratorWorktreeInstructions); n != 1 {
			t.Errorf("launch prompt contains the worktree policy %d times", n)
		}
		custom, _, _ := strings.Cut(profile, "\n")
		if !strings.Contains(prompt, custom) {
			t.Errorf("launch prompt lost profile text %q", custom)
		}
	}
}

func TestOrchestratorsIsolatedFromWorkerProfilesAndPolicy(t *testing.T) {
	p, _ := testOrchestratorPaths(t)

	orchs := listOrchestrators(p)
	if len(orchs) != len(harnessSpecs) {
		t.Fatalf("expected %d system orchestrators, got %d", len(harnessSpecs), len(orchs))
	}

	// Worker profile discovery must never see orchestrators
	if workerProfiles := listProfiles(p); len(workerProfiles) != 0 {
		t.Fatalf("expected 0 worker profiles, got %d (%+v)", len(workerProfiles), workerProfiles)
	}

	reg := defaultRegistry()
	policy := resolveSpacePolicy(reg, listProfiles(p), "/tmp/some-space")
	if len(policy.AllowedProfiles) != 0 {
		t.Fatalf("expected 0 allowed worker profiles in space policy, got %v", policy.AllowedProfiles)
	}

	for _, o := range orchs {
		if !o.System || !o.Orchestrator || !o.Enabled {
			t.Fatalf("orchestrator %s missing system/orchestrator/enabled flags: %+v", o.ID, o)
		}
		if o.ID != "orchestrator/"+o.Harness {
			t.Fatalf("unexpected orchestrator ID %q", o.ID)
		}
		if !strings.Contains(o.SystemPrompt, "herdr-pool-orchestrator") {
			t.Fatalf("orchestrator %s default prompt should mention herdr-pool-orchestrator skill", o.ID)
		}
		if !strings.Contains(o.SystemPrompt, orchestratorWorktreeInstructions) {
			t.Errorf("orchestrator %s default prompt is missing worktree cleanup", o.ID)
		}
		skillLink := filepath.Join(profileSkillsDir(o.Harness, o.Path), orchestratorSkillName)
		if _, err := os.Stat(filepath.Join(skillLink, "SKILL.md")); err != nil {
			t.Fatalf("orchestrator %s missing linked SKILL.md at %s: %v", o.ID, skillLink, err)
		}
	}

	// Updating orchestrator preserves Name and Enabled=true
	updated, err := updateOrchestrator(p, &reg, "codex", ProfileUpdateOpts{
		SystemPromptSet: true,
		SystemPrompt:    "Custom Team Lead prompt",
		SandboxProxy:    SandboxProxyDirect,
	})
	if err != nil {
		t.Fatalf("updateOrchestrator failed: %v", err)
	}
	if updated.SystemPrompt != "Custom Team Lead prompt" || updated.SandboxProxy != SandboxProxyDirect || !updated.Enabled || !updated.Orchestrator || updated.Name != orchestratorProfileName {
		t.Fatalf("unexpected updated orchestrator: %+v", updated)
	}
}

func TestOrchestratorBwrapArgsExposePoolAndHCWhileIsolatingHome(t *testing.T) {
	p, repoSkillDir := testOrchestratorPaths(t)
	home := filepath.Join(t.TempDir(), "home")
	runtimeDir := filepath.Join(t.TempDir(), "run-1000")
	hcDir := filepath.Join(runtimeDir, "herdr-core")
	hcSock := filepath.Join(hcDir, "default.sock")
	poolBinDir := filepath.Join(home, ".local", "bin")
	poolBin := filepath.Join(poolBinDir, "herdr-pool")
	spaceDir := filepath.Join(home, "proj")
	for _, d := range []string{hcDir, poolBinDir, spaceDir, filepath.Join(home, ".config", "herdr-core"), filepath.Join(home, ".config", "herdr-app")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(poolBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake herdr-pool: %v", err)
	}

	envMap := map[string]string{
		"XDG_RUNTIME_DIR":    runtimeDir,
		"HC_TERMINAL_SOCKET": hcSock,
		"HC_TERMINAL_ID":     "t9",
		"HC_SCOPE":           "scope-123",
	}
	getenv := func(k string) string { return envMap[k] }
	orchSpec := collectOrchestratorSandboxSpec(home, p, getenv)

	ws := WorkspaceResolution{Cwd: spaceDir, MainRepo: spaceDir, SpaceKey: spaceDir}

	// Worker sandbox MUST mask herdr-pool binary with /dev/null
	workerArgs := buildBwrapArgs(home, p, ws, NetModeHost, &SandboxLayout{IsOrchestrator: false}, nil, nil, []string{"HOME=" + home}, []string{"codex"})
	joinedWorker := strings.Join(workerArgs, " ")
	if !strings.Contains(joinedWorker, "--ro-bind /dev/null "+poolBin) {
		t.Fatalf("expected worker sandbox to mask herdr-pool binary, got: %s", joinedWorker)
	}

	// Orchestrator sandbox MUST NOT mask herdr-pool, MUST hide real $HOME behind tmpfs,
	// MUST mount herdr-core runtime dir AFTER XDG_RUNTIME_DIR tmpfs, and MUST expose config/data/skill/env.
	layout := &SandboxLayout{
		IsOrchestrator: true,
		TmpfsDirs:      orchSpec.TmpfsDirs,
		Mounts:         orchSpec.Mounts,
	}
	orchArgs := buildBwrapArgs(home, p, ws, NetModeHost, layout, nil, nil, append([]string{"HOME=" + home}, orchSpec.Env...), []string{"codex"})
	joinedOrch := strings.Join(orchArgs, " ")

	if strings.Contains(joinedOrch, "--ro-bind /dev/null "+poolBin) {
		t.Fatalf("orchestrator sandbox must NOT mask herdr-pool binary")
	}
	if !strings.Contains(joinedOrch, "--tmpfs "+home) {
		t.Fatalf("orchestrator sandbox must still isolate host $HOME behind tmpfs")
	}
	if !strings.Contains(joinedOrch, "--bind "+p.ConfigDir+" "+p.ConfigDir) {
		t.Fatalf("orchestrator sandbox missing herdr-pool ConfigDir bind")
	}
	if !strings.Contains(joinedOrch, "--bind "+p.DataDir+" "+p.DataDir) {
		t.Fatalf("orchestrator sandbox missing herdr-pool DataDir bind")
	}
	if !strings.Contains(joinedOrch, "--ro-bind-try "+repoSkillDir+" "+repoSkillDir) {
		t.Fatalf("orchestrator sandbox missing resolved orchestrator skill bind")
	}
	if strings.Contains(joinedOrch, p.OrchestratorSkillDir) {
		t.Fatalf("orchestrator sandbox must NOT mount directly onto symlink destination %s", p.OrchestratorSkillDir)
	}
	tmpfsIdx := strings.Index(joinedOrch, "--perms 0700 --tmpfs "+runtimeDir)
	hcIdx := strings.Index(joinedOrch, "--bind "+hcDir+" "+hcDir)
	if tmpfsIdx < 0 || hcIdx < 0 || tmpfsIdx >= hcIdx {
		t.Fatalf("expected XDG_RUNTIME_DIR tmpfs before herdr-core socket bind (tmpfsIdx=%d hcIdx=%d)", tmpfsIdx, hcIdx)
	}
	for _, wantEnv := range []string{"--setenv HERDR_POOL_ORCHESTRATOR 1", "--setenv HC_TERMINAL_SOCKET " + hcSock, "--setenv HC_TERMINAL_ID t9", "--setenv HC_SCOPE scope-123"} {
		if !strings.Contains(joinedOrch, wantEnv) {
			t.Fatalf("orchestrator sandbox missing env %q", wantEnv)
		}
	}
}

func TestOrchestratorStateBySpaceAndHarness(t *testing.T) {
	p := Paths{DataDir: t.TempDir()}
	for _, spec := range harnessSpecs {
		t.Run(spec.Meta.ID, func(t *testing.T) {
			harness := spec.Meta.ID
			shared := orchestratorStateRoot(p, "space-one", "/repo", harness)
			moved := orchestratorStateRoot(p, "space-one", "/different-cwd", harness)
			other := orchestratorStateRoot(p, "space-two", "/repo", harness)
			fallback := orchestratorStateRoot(p, "", "/repo", harness)
			if shared != moved || shared == other || shared == fallback || filepath.Base(shared) != harness {
				t.Fatal("orchestrator state must follow the Space ID and remain separate per harness")
			}

			base := t.TempDir()
			ctx := SandboxBuildCtx{
				RealHome:              filepath.Join(base, "home"),
				ProfileDir:            filepath.Join(base, "profile"),
				VaultPath:             filepath.Join(base, "vault-a"),
				BinPath:               "/usr/bin/true",
				OrchestratorStateRoot: shared,
			}
			build := func(run, root string) *SandboxLayout {
				t.Helper()
				ctx.SessionDir = filepath.Join(base, run)
				ctx.OrchestratorStateRoot = root
				layout, err := spec.BuildSandboxLayout(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return layout
			}
			first := build("first", shared)
			// The harness can write transcripts, indexes, SQLite sidecars, and
			// unknown future runtime files into this writable directory.
			marker := filepath.Join(first.StateDir, "test-history")
			if err := os.WriteFile(marker, []byte("history"), 0o600); err != nil {
				t.Fatal(err)
			}
			authPath := map[string]string{
				"agy":      "antigravity-oauth-token",
				"codex":    "auth.json",
				"zcode":    "v2/credentials.json",
				"opencode": "auth.json",
				"kimi":     "credentials/kimi-code.json",
			}[harness]
			if err := os.WriteFile(filepath.Join(first.StateDir, authPath), []byte("old account"), 0o600); err != nil {
				t.Fatal(err)
			}

			ctx.VaultPath = filepath.Join(base, "vault-b")
			second := build("reopened", moved)
			if second.StateDir != first.StateDir {
				t.Fatalf("reopened state is %s, expected %s", second.StateDir, first.StateDir)
			}
			if got, err := os.ReadFile(filepath.Join(second.StateDir, "test-history")); err != nil || string(got) != "history" {
				t.Fatalf("history did not survive reopening: %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(second.StateDir, authPath)); !os.IsNotExist(err) {
				t.Fatalf("previous account credentials carried over: %v", err)
			}
			isolated := []*SandboxLayout{build("other-space", other), build("worker", ""), build("worker2", "")}
			for _, layout := range isolated {
				if _, err := os.Stat(filepath.Join(layout.StateDir, "test-history")); !os.IsNotExist(err) {
					t.Fatalf("shared history leaked into %s: %v", layout.StateDir, err)
				}
			}
			if isolated[1].StateDir == isolated[2].StateDir {
				t.Fatal("worker state is not per-run")
			}
			if harness == "agy" {
				for _, layout := range []*SandboxLayout{first, second} {
					found := false
					for _, m := range layout.Mounts {
						found = found || (m.Src == filepath.Join(shared, "agy-projects") &&
							m.Dst == filepath.Join(ctx.RealHome, ".gemini", "config", "projects") && !m.ReadOnly)
					}
					if !found {
						t.Fatal("AGY projects are not mounted persistently")
					}
				}
			}
		})
	}
}

func TestOrchestratorStateLock(t *testing.T) {
	root := t.TempDir()
	first, err := lockOrchestratorState(root)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate, err := lockOrchestratorState(root); err == nil {
		duplicate.Close()
		first.Close()
		t.Fatal("second launch acquired the same state while the first was running")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := lockOrchestratorState(root)
	if err != nil {
		t.Fatalf("could not reopen state after exit: %v", err)
	}
	reopened.Close()
}
