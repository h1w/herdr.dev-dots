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
