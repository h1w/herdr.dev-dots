package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPoolVerificationScratchDisablesHindsight(t *testing.T) {
	root := filepath.Join(t.TempDir(), "overridden-home", "herdr-pool")
	tests := []struct {
		path string
		want bool
	}{
		{filepath.Join(root, ".verify-cache.gGoQwX9c", "tmp123", "space"), true},
		{filepath.Join(root, ".zcode-qa.7PhGqSfc", "fixture", "work"), true},
		{filepath.Join(root, ".verify-cache", "space"), false},
		{filepath.Join(t.TempDir(), ".verify-cache.gGoQwX9c", "tmp123", "space"), false},
		{filepath.Join(root, "project", ".verify-cache.gGoQwX9c", "space"), false},
		{filepath.Join(t.TempDir(), "space", "work"), false},
		{filepath.Join(root, "space"), false},
		{filepath.Join(root, "work"), false},
		{filepath.Join(t.TempDir(), "herdr-pool", "space"), false},
		{filepath.Join(t.TempDir(), "herdr-pool", "work"), false},
		{filepath.Join(t.TempDir(), "herdr-poolish", ".verify-cache.x", "space"), false},
	}
	for _, tt := range tests {
		if got := isPoolVerificationScratchPath(tt.path); got != tt.want {
			t.Errorf("isPoolVerificationScratchPath(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestRewriteHindsightServersSkipsDisabledEntries(t *testing.T) {
	servers := []map[string]any{{
		"hindsight":      map[string]any{"url": "http://memory.test/mcp/", "enabled": false},
		"disabled-alias": map[string]any{"url": "http://127.0.0.1:8888/mcp/", "disabled": true},
	}}
	base, changed := rewriteHindsightServers(servers, "project-0123456789abcdef01234567", NetModeHost)
	if base != "" || changed {
		t.Fatalf("disabled-only profile discovered Hindsight: base=%q changed=%v", base, changed)
	}
	if got := servers[0]["hindsight"].(map[string]any)["url"]; got != "http://memory.test/mcp/" {
		t.Errorf("disabled Hindsight URL was rewritten: %v", got)
	}
	if got := servers[0]["disabled-alias"].(map[string]any)["url"]; got != "http://127.0.0.1:8888/mcp/" {
		t.Errorf("disabled alias URL was rewritten: %v", got)
	}

	active := map[string]any{"url": "https://active.test/mcp/stale/"}
	mixed := []map[string]any{{
		"legacy-memory": map[string]any{"url": "http://127.0.0.1:8888/mcp/stale/", "disabled": true},
		"hindsight":     active,
	}}
	base, changed = rewriteHindsightServers(mixed, "project-0123456789abcdef01234567", NetModeHost)
	if base != "https://active.test" || !changed {
		t.Fatalf("mixed profile discovery = base %q changed %v", base, changed)
	}
	if got := active["url"]; got != "https://active.test/mcp/project-0123456789abcdef01234567/" {
		t.Errorf("enabled Hindsight URL was not scoped: %v", got)
	}
	if got := mixed[0]["legacy-memory"].(map[string]any)["disabled"]; got != true {
		t.Errorf("disabled entry state changed: disabled=%v", got)
	}
	if got := mixed[0]["legacy-memory"].(map[string]any)["url"]; got != "http://127.0.0.1:8888/mcp/stale/" {
		t.Errorf("disabled entry URL was rewritten: %v", got)
	}
}

func TestStageMCPConfigRemovesHindsightWhenDisabled(t *testing.T) {
	for _, tc := range []struct {
		harness string
		config  string
	}{
		{"codex", `[mcp_servers.hindsight]\nurl = "http://memory.test/mcp/"\n[mcp_servers.docs]\nurl = "https://docs.test/mcp/"\n`},
		{"opencode", `{"mcp":{"servers":{"hindsight":{"type":"remote","url":"http://memory.test/mcp/"},"legacy-memory":{"type":"remote","url":"http://127.0.0.1:8888/mcp/stale/"},"local-other":{"type":"remote","url":"http://127.0.0.1:8888/api/"},"docs":{"type":"remote","url":"https://docs.test/mcp/"}}}}`},
		{"zcode", `{"mcp":{"servers":{"hindsight":{"type":"http","url":"http://memory.test/mcp/"},"legacy-memory":{"type":"http","url":"http://127.0.0.1:8888/mcp/stale/"},"local-other":{"type":"http","url":"http://127.0.0.1:8888/api/"},"docs":{"type":"http","url":"https://docs.test/mcp/"}}}}`},
		{"agy", `{"mcpServers":{"hindsight":{"url":"http://memory.test/mcp/"},"legacy-memory":{"url":"http://127.0.0.1:8888/mcp/stale/"},"docs":{"url":"https://docs.test/mcp/"}}}`},
		{"kimi", `{"mcpServers":{"hindsight":{"url":"http://memory.test/mcp/"},"legacy-memory":{"url":"http://127.0.0.1:8888/mcp/stale/"},"docs":{"url":"https://docs.test/mcp/"}}}`},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			ext := ".json"
			if tc.harness == "codex" {
				ext = ".toml"
			}
			path := filepath.Join(t.TempDir(), "mcp-config"+ext)
			if err := os.WriteFile(path, []byte(strings.ReplaceAll(tc.config, `\n`, "\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := SandboxBuildCtx{DisableHindsight: true}
			if err := ctx.stageMCPConfig(tc.harness, path); err != nil {
				t.Fatal(err)
			}
			config, err := readModelConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, group := range mcpServerGroups(config, tc.harness) {
				for _, name := range []string{"hindsight", "legacy-memory"} {
					if _, ok := group[name]; ok {
						t.Fatalf("disabled launch retained Hindsight MCP %q", name)
					}
				}
			}
			if !strings.Contains(string(mustReadFile(t, path)), "docs") {
				t.Fatal("unrelated MCP server was removed")
			}
			if tc.harness == "opencode" || tc.harness == "zcode" {
				servers, _ := config["mcp"].(map[string]any)
				servers, _ = servers["servers"].(map[string]any)
				if _, ok := servers["local-other"]; !ok {
					t.Fatal("unrelated :8888 server outside /mcp was removed")
				}
			}
		})
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
