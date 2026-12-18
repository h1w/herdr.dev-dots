package hindroute

import (
	"os"
	"path/filepath"
	"testing"
)

func writeCommandCodeFixture(t *testing.T, vaultRoot, account, content string) {
	t.Helper()
	dir := filepath.Join(vaultRoot, account, ".commandcode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCommandCodeKey(t *testing.T) {
	root := t.TempDir()
	writeCommandCodeFixture(t, root, "commandcode-1", `{"apiKey":"secret-1"}`)
	writeCommandCodeFixture(t, root, "commandcode-2", "secret-2")
	writeCommandCodeFixture(t, root, "commandcode-3", `{"apiKey":"secret-3","token":"mixed"}`)
	writeCommandCodeFixture(t, root, "opencode-1", `{"apiKey":"other-vault"}`)
	// An OpenCode credential in the same vault must never be a Command Code key.
	opencodeAuth := filepath.Join(root, "commandcode-4", ".local", "share", "opencode")
	if err := os.MkdirAll(opencodeAuth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opencodeAuth, "auth.json"), []byte(`{"opencode-go":{"key":"go-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const socks = "socks5://user:pass@127.0.0.1:1080"
	for _, tt := range []struct {
		name              string
		root, account     string
		proxyID, proxyURL string
		want              string
	}{
		{"canonical direct", root, "commandcode-1", "", "", "secret-1"},
		{"raw key file", root, "commandcode-2", "", "", "secret-2"},
		{"valid socks proxy", root, "commandcode-1", "px-1", socks, "secret-1"},
		{"socks5h proxy", root, "commandcode-1", "px-1", "socks5h://127.0.0.1:1080", "secret-1"},
		{"missing assigned proxy", root, "commandcode-1", "px-1", "", ""},
		{"http proxy is unusable", root, "commandcode-1", "px-1", "http://127.0.0.1:8080", ""},
		{"proxy without port", root, "commandcode-1", "px-1", "socks5://127.0.0.1", ""},
		{"proxy with zero port", root, "commandcode-1", "px-1", "socks5://127.0.0.1:0", ""},
		{"malformed proxy", root, "commandcode-1", "px-1", "socks5://[::1", ""},
		{"zero number", root, "commandcode-0", "", "", ""},
		{"leading zero", root, "commandcode-01", "", "", ""},
		{"wrong prefix", root, "opencode-1", "", "", ""},
		{"wrong case", root, "CommandCode-1", "", "", ""},
		{"path traversal", root, "commandcode-1/../commandcode-2", "", "", ""},
		{"missing vault", root, "commandcode-9", "", "", ""},
		{"malformed auth", root, "commandcode-3", "", "", ""},
		{"opencode-only vault", root, "commandcode-4", "", "", ""},
		{"vault root is one vault", filepath.Join(root, "commandcode-1"), "commandcode-1", "", "", ""},
		{"empty vault root", "", "commandcode-1", "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := CommandCodeKey(tt.root, tt.account, tt.proxyID, tt.proxyURL); got != tt.want {
				t.Fatalf("CommandCodeKey(%q, %q, %q, %q) = %q, want %q",
					tt.root, tt.account, tt.proxyID, tt.proxyURL, got, tt.want)
			}
		})
	}
}
