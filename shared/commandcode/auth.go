// Package commandcode contains Command Code's vault credential format shared
// by the pool CLI and the runtime that launches Command Code sessions.
package commandcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// AuthPath is the Command Code credential file relative to an account vault.
const AuthPath = ".commandcode/auth.json"

// maxAuthSize bounds credential input. Command Code keys are short; refusing
// oversized documents keeps accidental session dumps from entering a vault.
const maxAuthSize = 1 << 20

// NormalizeAuth accepts either a raw API key or the strict API key JSON
// object {"apiKey":"..."} and returns the canonical JSON document.
//
// It fails closed on empty input, non-object JSON, unknown or duplicate
// fields, non-string values, and keys containing whitespace or control
// characters. A document mixing apiKey with OAuth/token fields is rejected
// rather than guessing which secret is authoritative.
func NormalizeAuth(raw []byte) ([]byte, error) {
	normalized, _, err := ParseAuth(raw)
	return normalized, err
}

// ParseAuth returns both the canonical vault document and the validated key.
func ParseAuth(raw []byte) ([]byte, string, error) {
	if len(raw) > maxAuthSize {
		return nil, "", fmt.Errorf("Command Code auth is larger than %d bytes", maxAuthSize)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("Command Code API key is empty")
	}

	var key string
	switch trimmed[0] {
	case '{':
		parsed, err := parseAuthJSON(trimmed)
		if err != nil {
			return nil, "", err
		}
		key = parsed
	case '[', '"':
		return nil, "", errors.New("Command Code auth must be a JSON object with an apiKey field")
	default:
		if json.Valid(trimmed) {
			// A JSON scalar (null, true, 123, ...) is not a raw key and is
			// not the strict API key object either.
			return nil, "", errors.New("Command Code auth must be a JSON object with an apiKey field")
		}
		candidate := string(trimmed)
		if err := validateKey(candidate); err != nil {
			return nil, "", err
		}
		key = candidate
	}

	out, err := json.Marshal(struct {
		APIKey string `json:"apiKey"`
	}{APIKey: key})
	if err != nil {
		return nil, "", errors.New("encode Command Code auth")
	}
	return append(out, '\n'), key, nil
}

// ReadKey returns the API key stored at <vault>/.commandcode/auth.json.
func ReadKey(vault string) (string, error) {
	vault = strings.TrimSpace(vault)
	if vault == "" {
		return "", errors.New("Command Code vault path is empty")
	}
	raw, err := os.ReadFile(filepath.Join(vault, AuthPath))
	if err != nil {
		return "", fmt.Errorf("read Command Code auth: %w", err)
	}
	_, key, err := ParseAuth(raw)
	if err != nil {
		return "", err
	}
	return key, nil
}

func validateKey(key string) error {
	if key == "" {
		return errors.New("Command Code API key is empty")
	}
	if strings.ContainsFunc(key, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return errors.New("Command Code API key must be a single line without whitespace")
	}
	return nil
}

// parseAuthJSON enforces exactly one apiKey string field. Token-level parsing
// is deliberate: unmarshalling into a map would silently accept duplicate
// apiKey members and keep only the last value.
func parseAuthJSON(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return "", errors.New("Command Code auth must be valid JSON")
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return "", errors.New("Command Code auth must be a JSON object")
	}
	key := ""
	seen := false
	for dec.More() {
		nameTok, err := dec.Token()
		if err != nil {
			return "", errors.New("Command Code auth must be valid JSON")
		}
		name, ok := nameTok.(string)
		if !ok {
			return "", errors.New("Command Code auth must be a JSON object")
		}
		if name != "apiKey" {
			return "", errors.New("Command Code auth must contain only an apiKey field")
		}
		if seen {
			return "", errors.New("Command Code auth contains duplicate apiKey fields")
		}
		valueTok, err := dec.Token()
		if err != nil {
			return "", errors.New("Command Code auth must be valid JSON")
		}
		value, ok := valueTok.(string)
		if !ok {
			return "", errors.New("Command Code auth apiKey must be a string")
		}
		key, seen = value, true
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return "", errors.New("Command Code auth must be valid JSON")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", errors.New("Command Code auth must contain exactly one JSON object")
	}
	if !seen {
		return "", errors.New("Command Code auth is missing apiKey")
	}
	if err := validateKey(key); err != nil {
		return "", err
	}
	return key, nil
}
