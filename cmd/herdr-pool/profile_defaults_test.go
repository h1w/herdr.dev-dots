package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestProfileDefaults(t *testing.T) {
	tests := []struct {
		harness string
		files   []string
		dirs    []string
	}{
		{"agy", []string{"settings.json", "config/config.json", "config/mcp_config.json"}, []string{"config/skills"}},
		{"codex", []string{"config.toml"}, []string{"skills"}},
		{"kimi", []string{"config.toml", "mcp.json"}, []string{"skills"}},
		{"opencode", []string{"opencode.json"}, []string{"skills", "agents", "commands"}},
		{"zcode", []string{"config.json", "provider_config.json"}, []string{"skills"}},
	}
	for _, tt := range tests {
		t.Run(tt.harness, func(t *testing.T) {
			spec, _, ok := findHarnessSpec(tt.harness)
			if !ok {
				t.Fatal("harness not registered")
			}
			profile := filepath.Join(t.TempDir(), "profile")
			if err := spec.InitProfileDir(profile); err != nil {
				t.Fatal(err)
			}
			servers, err := readProfileMCPServers(tt.harness, profile)
			if err != nil {
				t.Fatal(err)
			}
			if len(servers) != 0 {
				t.Fatalf("new profile should not have MCP servers, found %d", len(servers))
			}
			for _, name := range tt.dirs {
				info, err := os.Stat(filepath.Join(profile, name))
				if err != nil {
					t.Fatal(err)
				}
				if !info.IsDir() {
					t.Fatalf("%s is not a directory", name)
				}
			}
			for _, name := range tt.files {
				dst := filepath.Join(profile, name)
				want, err := os.ReadFile(filepath.Join("..", "..", "harnesses-default-dots", tt.harness, name))
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(dst)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("%s does not match the repository default", name)
				}
				info, err := os.Stat(dst)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("%s mode = %o, want 600", name, info.Mode().Perm())
				}
			}

			// Reinitialization must preserve user edits while filling missing files.
			edited := filepath.Join(profile, tt.files[0])
			if err := os.WriteFile(edited, []byte("user settings"), 0o600); err != nil {
				t.Fatal(err)
			}
			if len(tt.files) > 1 {
				if err := os.Remove(filepath.Join(profile, tt.files[1])); err != nil {
					t.Fatal(err)
				}
			}
			if err := spec.InitProfileDir(profile); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(edited)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "user settings" {
				t.Fatal("reinitialization overwrote user settings")
			}
			if len(tt.files) > 1 {
				if _, err := os.Stat(filepath.Join(profile, tt.files[1])); err != nil {
					t.Fatalf("reinitialization did not restore missing config: %v", err)
				}
			}
		})
	}
}

func TestStageOpencodeConfigWebSearchDefault(t *testing.T) {
	dir := t.TempDir()
	profCfg := filepath.Join(dir, "prof.json")
	runCfg := filepath.Join(dir, "run.json")

	// Missing websearch gets default multi-provider random mode even without modelOverride.
	if err := os.WriteFile(profCfg, []byte(`{"autoupdate":false}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageOpencodeConfig(profCfg, runCfg, "", false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(runCfg)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	ws, ok := got["websearch"].(map[string]any)
	if !ok || ws["provider"] != "random" {
		t.Fatalf("staged websearch = %#v, want {provider: random}", got["websearch"])
	}

	// Explicit false is preserved.
	if err := os.WriteFile(profCfg, []byte(`{"autoupdate":false,"websearch":false}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageOpencodeConfig(profCfg, runCfg, "opencode-go/deepseek-v4.1-flash", false); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(runCfg)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if v, ok := got["websearch"].(bool); !ok || v {
		t.Fatalf("explicit websearch=false was overwritten: %#v", got["websearch"])
	}

	// Explicit pinned provider is preserved.
	if err := os.WriteFile(profCfg, []byte(`{"autoupdate":false,"websearch":{"provider":"exa"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stageOpencodeConfig(profCfg, runCfg, "", false); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(runCfg)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	ws, ok = got["websearch"].(map[string]any)
	if !ok || ws["provider"] != "exa" {
		t.Fatalf("explicit websearch provider was overwritten: %#v", got["websearch"])
	}
}
