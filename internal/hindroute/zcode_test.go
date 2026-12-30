package hindroute

import (
	"os"
	"path/filepath"
	"testing"
)

func writeZcodeFixture(t *testing.T, vaultRoot, account, rel, content string) {
	t.Helper()
	full := filepath.Join(vaultRoot, account, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestZcodeCredentialsExtractionAndBaseURLs(t *testing.T) {
	root := t.TempDir()
	// Primary cli/config.json shapes.
	writeZcodeFixture(t, root, "zcode-1", ".zcode/cli/config.json",
		`{"provider":{"zai":{"options":{"baseURL":"https://api.z.ai/api/anthropic","apiKey":"zai-key"}}}}`)
	writeZcodeFixture(t, root, "zcode-2", ".zcode/cli/config.json",
		`{"provider":{"zai":{"options":{"apiKey":"zai-default"}}}}`)
	writeZcodeFixture(t, root, "zcode-3", ".zcode/cli/config.json",
		`{"provider":{"zai":{"options":{"baseURL":"https://open.bigmodel.cn/api/anthropic/","apiKey":"bigmodel-key"}}}}`)
	writeZcodeFixture(t, root, "zcode-4", ".zcode/cli/config.json",
		`{"provider":{"bigmodel":{"options":{"apiKey":"bigmodel-entry-key"}}}}`)
	writeZcodeFixture(t, root, "zcode-5", ".zcode/cli/config.json",
		`{"provider":{"glm":{"options":{"baseURL":"https://proxy.example/v1/","apiKey":"glm-custom"}}}}`)
	writeZcodeFixture(t, root, "zcode-6", ".zcode/cli/config.json",
		`{"provider":{"custom-any":{"options":{"baseURL":"https://any.example/api/","apiKey":"any-key"}}}}`)
	writeZcodeFixture(t, root, "zcode-7", ".zcode/cli/config.json",
		`{"api_key":"top-level-key","base_url":"https://top.example/v1/"}`)
	writeZcodeFixture(t, root, "zcode-8", ".zcode/cli/config.json",
		`{"ZAI_API_KEY":"zai-top"}`)
	writeZcodeFixture(t, root, "zcode-9", ".zcode/cli/config.json",
		`{"GLM_API_KEY":"glm-top"}`)
	writeZcodeFixture(t, root, "zcode-10", ".zcode/cli/config.json",
		`{"provider":{"zai":{"options":{"baseURL":"https://api.z.ai/custom/path/","apiKey":"custom-zai"}}}}`)
	// V2 credentials.json fallback shapes.
	writeZcodeFixture(t, root, "zcode-11", ".zcode/v2/credentials.json",
		`{"oauth:zai:access_token":"oauth-zai"}`)
	writeZcodeFixture(t, root, "zcode-12", ".zcode/v2/credentials.json",
		`{"oauth:bigmodel:access_token":"oauth-bigmodel"}`)
	writeZcodeFixture(t, root, "zcode-13", ".zcode/v2/credentials.json",
		`{"oauth:zai_cn:access_token":"oauth-zai-cn"}`)
	writeZcodeFixture(t, root, "zcode-14", ".zcode/v2/credentials.json",
		`{"account-provider:coding-plan:account:zai-individual-coding-plan:account:a:api-key":"cp-zai"}`)
	writeZcodeFixture(t, root, "zcode-15", ".zcode/v2/credentials.json",
		`{"account-provider:coding-plan:account:bigmodel-individual-coding-plan:account:a:api-key":"cp-bigmodel"}`)
	writeZcodeFixture(t, root, "zcode-16", ".zcode/v2/credentials.json",
		`{"api_key":"v2-top","baseURL":"https://v2.example/v1/"}`)
	writeZcodeFixture(t, root, "zcode-17", ".zcode/v2/credentials.json",
		`{"oauth:custom:access_token":"oauth-custom"}`)
	// cli/config.json takes precedence over v2/credentials.json.
	writeZcodeFixture(t, root, "zcode-18", ".zcode/cli/config.json",
		`{"api_key":"primary-key"}`)
	writeZcodeFixture(t, root, "zcode-18", ".zcode/v2/credentials.json",
		`{"api_key":"fallback-key"}`)
	// An empty primary key falls back to v2/credentials.json.
	writeZcodeFixture(t, root, "zcode-19", ".zcode/cli/config.json",
		`{"provider":{"zai":{"options":{"apiKey":""}}}}`)
	writeZcodeFixture(t, root, "zcode-19", ".zcode/v2/credentials.json",
		`{"api_key":"fallback-key"}`)
	// Malformed JSON misses and falls back.
	writeZcodeFixture(t, root, "zcode-20", ".zcode/cli/config.json", `{`)
	writeZcodeFixture(t, root, "zcode-20", ".zcode/v2/credentials.json",
		`{"apiKey":"fallback-after-bad-json"}`)
	// Malformed key shapes fail closed.
	writeZcodeFixture(t, root, "zcode-21", ".zcode/cli/config.json",
		`{"api_key":"bad key"}`)
	writeZcodeFixture(t, root, "zcode-22", ".zcode/cli/config.json",
		`{"api_key":"line\nbreak"}`)
	writeZcodeFixture(t, root, "zcode-23", ".zcode/cli/config.json",
		`{"api_key":"secret-only"}`)
	writeZcodeFixture(t, root, "zcode-23", ".zcode/v2/credentials.json", `{invalid`)
	// Wrong harness/vault content and raw non-JSON are never ZCode keys.
	writeZcodeFixture(t, root, "zcode-24", ".local/share/opencode/auth.json",
		`{"opencode-go":{"key":"go-secret"}}`)
	writeZcodeFixture(t, root, "zcode-25", ".zcode/cli/config.json", `raw-api-key`)

	for _, tt := range []struct {
		name, account, wantKey, wantURL string
	}{
		{"zai anthropic base maps to coding chat", "zcode-1", "zai-key", DefaultZcodeChatBaseURL},
		{"zai missing base defaults global", "zcode-2", "zai-default", DefaultZcodeChatBaseURL},
		{"bigmodel anthropic base maps to CN chat", "zcode-3", "bigmodel-key", DefaultBigModelChatBaseURL},
		{"bigmodel provider entry maps to CN", "zcode-4", "bigmodel-entry-key", DefaultBigModelChatBaseURL},
		{"custom glm base is preserved", "zcode-5", "glm-custom", "https://proxy.example/v1"},
		{"any provider entry preserves custom base", "zcode-6", "any-key", "https://any.example/api"},
		{"top-level key and base", "zcode-7", "top-level-key", "https://top.example/v1"},
		{"top-level ZAI_API_KEY", "zcode-8", "zai-top", DefaultZcodeChatBaseURL},
		{"top-level GLM_API_KEY", "zcode-9", "glm-top", DefaultZcodeChatBaseURL},
		{"z.ai custom path maps to global coding base", "zcode-10", "custom-zai", DefaultZcodeChatBaseURL},
		{"v2 oauth zai", "zcode-11", "oauth-zai", DefaultZcodeChatBaseURL},
		{"v2 oauth bigmodel", "zcode-12", "oauth-bigmodel", DefaultBigModelChatBaseURL},
		{"v2 oauth zai cn", "zcode-13", "oauth-zai-cn", DefaultZcodeChatBaseURL},
		{"v2 coding-plan zai", "zcode-14", "cp-zai", DefaultZcodeChatBaseURL},
		{"v2 coding-plan bigmodel", "zcode-15", "cp-bigmodel", DefaultBigModelChatBaseURL},
		{"v2 top-level key and base", "zcode-16", "v2-top", "https://v2.example/v1"},
		{"v2 generic oauth", "zcode-17", "oauth-custom", DefaultZcodeChatBaseURL},
		{"primary config wins", "zcode-18", "primary-key", DefaultZcodeChatBaseURL},
		{"empty primary key falls back", "zcode-19", "fallback-key", DefaultZcodeChatBaseURL},
		{"malformed primary falls back", "zcode-20", "fallback-after-bad-json", DefaultZcodeChatBaseURL},
		{"key with whitespace invalid", "zcode-21", "", ""},
		{"key with newline invalid", "zcode-22", "", ""},
		{"only primary without v2", "zcode-23", "secret-only", DefaultZcodeChatBaseURL},
		{"opencode auth is not zcode", "zcode-24", "", ""},
		{"raw key file is not config schema", "zcode-25", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key, base := ZcodeCredentials(root, tt.account, "", "")
			if key != tt.wantKey || base != tt.wantURL {
				t.Fatalf("ZcodeCredentials(%q) = (%q, %q), want (%q, %q)",
					tt.account, key, base, tt.wantKey, tt.wantURL)
			}
		})
	}
}

func TestZcodeCredentialsVaultAndProxyValidation(t *testing.T) {
	root := t.TempDir()
	writeZcodeFixture(t, root, "zcode-1", ".zcode/cli/config.json", `{"api_key":"secret-1"}`)

	writeZcodeFixture(t, root, "zcode-2", ".zcode/cli/config.json",
		`{"provider":{"bigmodel":{"options":{"apiKey":"bm-proxy","baseURL":"https://proxy.example/v1"}}}}`)
	writeZcodeFixture(t, root, "zcode-3", ".zcode/cli/config.json",
		`{"provider":{"zai":{"options":{"apiKey":"bad-scheme","baseURL":"file:///etc/passwd"}}}}`)

	const socks = "socks5://user:pass@127.0.0.1:1080"
	for _, tt := range []struct {
		name              string
		root, account     string
		proxyID, proxyURL string
		wantKey, wantURL  string
	}{
		{"bigmodel explicit custom base url preserved", root, "zcode-2", "", "", "bm-proxy", "https://proxy.example/v1"},
		{"invalid base url scheme rejected", root, "zcode-3", "", "", "", ""},
		{"valid socks5 proxy", root, "zcode-1", "px-1", socks, "secret-1", DefaultZcodeChatBaseURL},
		{"socks5h proxy", root, "zcode-1", "px-1", "socks5h://127.0.0.1:1080", "secret-1", DefaultZcodeChatBaseURL},
		{"proxy url without proxy id still validated", root, "zcode-1", "", "socks5://127.0.0.1:1080", "secret-1", DefaultZcodeChatBaseURL},
		{"missing assigned proxy", root, "zcode-1", "px-1", "", "", ""},
		{"http proxy is unusable", root, "zcode-1", "px-1", "http://127.0.0.1:8080", "", ""},
		{"proxy without port", root, "zcode-1", "px-1", "socks5://127.0.0.1", "", ""},
		{"proxy with zero port", root, "zcode-1", "px-1", "socks5://127.0.0.1:0", "", ""},
		{"malformed proxy", root, "zcode-1", "px-1", "socks5://[::1", "", ""},
		{"zero number", root, "zcode-0", "", "", "", ""},
		{"leading zero", root, "zcode-01", "", "", "", ""},
		{"wrong prefix", root, "opencode-1", "", "", "", ""},
		{"wrong case", root, "Zcode-1", "", "", "", ""},
		{"path traversal", root, "zcode-1/../zcode-1", "", "", "", ""},
		{"missing vault", root, "zcode-9", "", "", "", ""},
		{"vault root is one vault", filepath.Join(root, "zcode-1"), "zcode-1", "", "", "", ""},
		{"empty vault root", "", "zcode-1", "", "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key, base := ZcodeCredentials(tt.root, tt.account, tt.proxyID, tt.proxyURL)
			if key != tt.wantKey || base != tt.wantURL {
				t.Fatalf("ZcodeCredentials(%q, %q, %q, %q) = (%q, %q), want (%q, %q)",
					tt.root, tt.account, tt.proxyID, tt.proxyURL, key, base, tt.wantKey, tt.wantURL)
			}
		})
	}
}
