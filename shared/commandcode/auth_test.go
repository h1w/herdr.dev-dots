package commandcode

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureKey = "cmd_fixture_key_0123456789"

func decodeCanonical(t *testing.T, raw []byte) string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("normalized auth is not JSON: %v: %q", err, raw)
	}
	if len(obj) != 1 {
		t.Fatalf("normalized auth has extra fields: %v", obj)
	}
	key, _ := obj["apiKey"].(string)
	return key
}

func TestNormalizeAuthAcceptsRawKeyAndStrictJSON(t *testing.T) {
	for name, input := range map[string]string{
		"raw":            fixtureKey,
		"raw with space": "  " + fixtureKey + "\n",
		"strict JSON":    `{"apiKey":"` + fixtureKey + `"}`,
		"strict pretty":  "{\n  \"apiKey\": \"" + fixtureKey + "\"\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, err := NormalizeAuth([]byte(input))
			if err != nil {
				t.Fatalf("NormalizeAuth: %v", err)
			}
			if got := decodeCanonical(t, out); got != fixtureKey {
				t.Fatalf("apiKey = %q, want %q", got, fixtureKey)
			}
			if bytes.Contains(out, []byte("\n\n")) {
				t.Fatalf("unexpected canonical formatting: %q", out)
			}
		})
	}
}

func TestNormalizeAuthFailsClosed(t *testing.T) {
	for name, input := range map[string]string{
		"empty":              "",
		"whitespace":         " \n\t ",
		"array":              `["` + fixtureKey + `"]`,
		"quoted string":      `"` + fixtureKey + `"`,
		"null":               `null`,
		"number":             `12345`,
		"empty object":       `{}`,
		"missing apiKey":     `{"token":"other-secret"}`,
		"non-string apiKey":  `{"apiKey":42}`,
		"empty apiKey":       `{"apiKey":""}`,
		"unknown field":      `{"apiKey":"` + fixtureKey + `","email":"a@b.test"}`,
		"mixed oauth secret": `{"apiKey":"` + fixtureKey + `","access_token":"oauth-secret"}`,
		"mixed snake case":   `{"apiKey":"` + fixtureKey + `","api_key":"other-secret"}`,
		"duplicate apiKey":   `{"apiKey":"first-secret","apiKey":"second-secret"}`,
		"nested apiKey":      `{"apiKey":{"key":"nested-secret"}}`,
		"trailing object":    `{"apiKey":"` + fixtureKey + `"}{"apiKey":"other"}`,
		"raw multiline":      "first\nsecond",
		"raw with tab":       "first\tsecond",
	} {
		t.Run(name, func(t *testing.T) {
			out, err := NormalizeAuth([]byte(input))
			if err == nil {
				t.Fatalf("NormalizeAuth accepted %q as %q", input, out)
			}
			for _, secret := range []string{fixtureKey, "oauth-secret", "other-secret", "first-secret", "second-secret", "nested-secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error disclosed a secret: %v", err)
				}
			}
		})
	}
}

func TestReadKey(t *testing.T) {
	vault := t.TempDir()
	path := filepath.Join(vault, AuthPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"apiKey":"`+fixtureKey+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := ReadKey(vault)
	if err != nil || key != fixtureKey {
		t.Fatalf("ReadKey = %q, %v", key, err)
	}

	if err := os.WriteFile(path, []byte(`{"apiKey":"`+fixtureKey+`","token":"mixed-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKey(vault); err == nil || strings.Contains(err.Error(), fixtureKey) {
		t.Fatalf("mixed auth should fail closed without disclosing the key: %v", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKey(vault); err == nil {
		t.Fatal("missing auth file accepted")
	}
	if _, err := ReadKey(""); err == nil {
		t.Fatal("empty vault path accepted")
	}
}
