package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"herdr-pool/shared/commandcode"
)

// Command Code is an account provider inside the existing OpenCode harness:
// it has its own vault credential and account numbering, but launches through
// the opencode binary. It is deliberately not a HarnessSpec entry, so the
// public harness list stays unchanged.
const commandCodeAuthProvider = commandcode.Provider

var commandCodeAccountProvider = HarnessAccountProvider{
	ID:        commandCodeAuthProvider,
	Label:     "Command Code",
	Prefix:    "COMMAND CODE",
	InputKind: "api_key",
}

var commandCodeAccountMeta = HarnessMeta{
	ID:        commandCodeAccountProvider.ID,
	Label:     commandCodeAccountProvider.Label,
	Prefix:    commandCodeAccountProvider.Prefix,
	InputKind: commandCodeAccountProvider.InputKind,
}

func isCommandCodeAuthProvider(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), commandCodeAuthProvider)
}

func accountKindPipe() string {
	return supportedHarnessPipe() + "|" + commandCodeAuthProvider
}

// harnessMetasForStatus keeps the harness list itself unchanged and advertises
// Command Code as an account provider on the OpenCode entry.
func harnessMetasForStatus() []HarnessMeta {
	metas := allHarnessMetas()
	for i := range metas {
		if metas[i].ID == "opencode" {
			metas[i].AccountProviders = []HarnessAccountProvider{commandCodeAccountProvider}
		}
	}
	return metas
}

func normalizeAuthProvider(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "":
		return "", nil
	case commandCodeAuthProvider:
		return value, nil
	default:
		return "", fmt.Errorf("unsupported auth_provider %q", value)
	}
}

// accountKind is the identity namespace used for numbering and uniqueness.
// Accounts without an auth provider keep the historical harness namespace.
func accountKind(a Account) string {
	return accountKindFor(a.Harness, a.AuthProvider)
}

func accountKindFor(harness, authProvider string) string {
	if authProvider != "" {
		return authProvider
	}
	return harness
}

// resolveAccountTarget maps a CLI account kind to the launch harness and the
// optional auth provider stored on the account.
func resolveAccountTarget(arg string) (meta HarnessMeta, harness string, authProvider string, ok bool) {
	if isCommandCodeAuthProvider(arg) {
		return commandCodeAccountMeta, "opencode", commandCodeAuthProvider, true
	}
	meta, _, ok = findHarness(arg)
	if !ok {
		return HarnessMeta{}, "", "", false
	}
	return meta, meta.ID, "", true
}

func accountAuthPath(vault, authProvider string) string {
	if isCommandCodeAuthProvider(authProvider) {
		return filepath.Join(vault, commandcode.AuthPath)
	}
	return ""
}

func normalizeAccountAuth(harness, authProvider string, raw []byte) ([]byte, string, error) {
	if isCommandCodeAuthProvider(authProvider) {
		normalized, err := commandcode.NormalizeAuth(raw)
		return normalized, "", err
	}
	return normalizeAndValidateOAuth(harness, raw)
}

func writeAccountVaultAuth(vault, harness, authProvider string, data []byte) error {
	if !isCommandCodeAuthProvider(authProvider) {
		if commandCodeVaultHasAuth(vault) {
			return errors.New("vault already holds Command Code credentials; refusing to mix account providers")
		}
		return writeVaultOAuth(vault, harness, data)
	}
	if opencodeVaultAuthPresent(vault) {
		return errors.New("vault already holds OpenCode credentials; refusing to mix account providers")
	}
	path := accountAuthPath(vault, authProvider)
	if path == "" {
		return errors.New("Command Code auth path is unavailable")
	}
	return writeTextFileAtomic(path, string(data), 0o600)
}

func opencodeVaultAuthPresent(vault string) bool {
	_, err := os.Stat(filepath.Join(vault, ".local", "share", "opencode", "auth.json"))
	return err == nil
}

// inspectCommandCodeAPIKey classifies a Command Code vault using only its own
// credential file. It never selects an OpenCode Go/Zen credential as its source.
func inspectCommandCodeAPIKey(vault string) (apiKey string, baseURL string, isOAuth bool, pending bool) {
	// A vault holding both Command Code and OpenCode credentials is
	// ambiguous. Fail closed instead of choosing one secret over the other.
	if opencodeVaultAuthPresent(vault) {
		return "", "", true, false
	}
	path := filepath.Join(vault, commandcode.AuthPath)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", false, true
		}
		return "", "", true, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", "", false, true
	}
	_, key, err := commandcode.ParseAuth(raw)
	if err != nil || !validAPIKey(key) {
		// Malformed or mixed credentials are treated as OAuth-like: never
		// exported and never overwritten by a sync import.
		return "", "", true, false
	}
	return key, "", false, false
}

func commandCodeVaultHasAuth(vault string) bool {
	_, err := os.Stat(filepath.Join(vault, commandcode.AuthPath))
	return err == nil
}
