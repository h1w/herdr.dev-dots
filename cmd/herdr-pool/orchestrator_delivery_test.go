package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestOrchestratorSystemPromptDeliveryAllHarnesses(t *testing.T) {
	markers := []string{
		"Fresh marker α-1: 雪 🚀 $(printf pwn) `id` \"q\" 's' & | ; < > \\ #c",
		"Repeat marker β-2: 火 🔥 $HOME `pwd` \"x\" 'y' && echo >/dev/null; <tag>",
	}
	for _, tc := range []struct {
		harness, mountRel, file, suffix string
	}{
		{"agy", filepath.Join(".gemini", "GEMINI.md"), "", ""},
		{"codex", "", "", ""},
		{"zcode", ".zcode", "AGENTS.md", ""},
		{"opencode", filepath.Join(".config", "opencode"), "AGENTS.md", ""},
		{"kimi", ".kimi-code", "SYSTEM.md", "\n\n${base_prompt}"},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			p, _ := testOrchestratorPaths(t)
			spec, _, _ := findHarnessSpec(tc.harness)
			if _, err := ensureOrchestratorDir(p, tc.harness); err != nil {
				t.Fatal(err)
			}
			profileDir := p.OrchestratorDir(tc.harness)
			base := t.TempDir()
			realHome := filepath.Join(base, "home")
			sharedRoot := orchestratorStateRoot(p, "space-delivery", "/workspace", tc.harness)
			reg := defaultRegistry()

			for i, launch := range []string{"fresh", "repeat"} {
				t.Run(launch, func(t *testing.T) {
					marker := markers[i]
					info, err := updateOrchestrator(p, &reg, tc.harness, ProfileUpdateOpts{SystemPromptSet: true, SystemPrompt: marker})
					if err != nil {
						t.Fatal(err)
					}
					if info.SystemPrompt != marker {
						t.Fatalf("profile prompt = %q, want %q", info.SystemPrompt, marker)
					}
					expected := orchestratorLaunchPrompt(info.SystemPrompt)
					if strings.Count(expected, marker) != 1 || !strings.HasSuffix(expected, marker) {
						t.Fatalf("custom text must appear once at the end of orchestratorLaunchPrompt: %q", expected)
					}
					profileFile := filepath.Join(profileDir, "profile.json")
					beforeHash, _, beforeOK := fileSHA256AndMod(profileFile)
					if !beforeOK {
						t.Fatalf("missing saved prompt %s", profileFile)
					}
					// The first launch has no local guidance. The second
					// must retain the user's file and replace the old block.
					const guidance = "Existing user guidance\n"
					userFile := filepath.Join(profileDir, tc.file)
					if tc.file != "" && i > 0 {
						if err := os.WriteFile(userFile, []byte(guidance), 0o600); err != nil {
							t.Fatal(err)
						}
					}

					ctx := SandboxBuildCtx{
						RealHome:              realHome,
						ProfileDir:            profileDir,
						SystemPrompt:          expected,
						VaultPath:             filepath.Join(base, "vault-"+launch),
						SessionDir:            filepath.Join(base, "session-"+launch),
						OrchestratorStateRoot: sharedRoot,
						Autonomous:            true,
						BinPath:               "/bin/true",
					}
					layout, err := spec.BuildSandboxLayout(ctx)
					if err != nil {
						t.Fatal(err)
					}

					if tc.harness == "codex" {
						args := spec.BuildLaunchArgs(LaunchOpts{BinPath: layout.LaunchBin, SystemPrompt: expected})
						if got := deliveryCodexInstructions(t, args); got != expected {
							t.Fatalf("parsed Codex developer_instructions = %q, want %q", got, expected)
						}
					} else {
						mountDst := filepath.Join(realHome, tc.mountRel)
						var mount SandboxMount
						for _, m := range layout.Mounts {
							if m.Dst == mountDst {
								mount = m
							}
						}
						if mount.Src == "" {
							t.Fatalf("no sandbox mount at %s", mountDst)
						}
						runtimePath := mount.Src
						want := expected + tc.suffix + "\n"
						if tc.file != "" {
							runtimePath = filepath.Join(mount.Src, tc.file)
							want = buildInjectedPromptBlock(expected+tc.suffix) + "\n"
							if i > 0 {
								want = buildInjectedPromptBlock(expected) + "\n\n" + guidance
								if raw, err := os.ReadFile(userFile); err != nil || string(raw) != guidance {
									t.Fatalf("profile guidance changed in %s", userFile)
								}
							} else if _, err := os.Stat(userFile); !os.IsNotExist(err) {
								t.Fatalf("unexpected profile guidance file %s", userFile)
							}
						} else if !mount.ReadOnly {
							t.Fatalf("prompt mount %s is not read-only", mount.Dst)
						}
						raw, err := os.ReadFile(runtimePath)
						if err != nil {
							t.Fatal(err)
						}
						if string(raw) != want {
							t.Fatalf("%s runtime prompt mismatch\n got: %q\nwant: %q", tc.harness, string(raw), want)
						}
					}

					if afterHash, _, afterOK := fileSHA256AndMod(profileFile); afterHash != beforeHash || afterOK != beforeOK {
						t.Fatalf("profile prompt file %s changed", profileFile)
					}
				})
			}
		})
	}
}

func deliveryCodexInstructions(t *testing.T, args []string) string {
	t.Helper()
	var parsed struct {
		DeveloperInstructions string `toml:"developer_instructions"`
	}
	found := 0
	for i := 1; i < len(args); i++ {
		if args[i-1] == "-c" && strings.HasPrefix(args[i], "developer_instructions=") {
			if err := toml.Unmarshal([]byte(args[i]), &parsed); err != nil {
				t.Fatal(err)
			}
			found++
		}
	}
	if found != 1 {
		t.Fatalf("found %d Codex developer_instructions arguments, want 1", found)
	}
	return parsed.DeveloperInstructions
}
