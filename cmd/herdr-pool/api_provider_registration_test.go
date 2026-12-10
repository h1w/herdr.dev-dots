package main

import (
	"os"
	"path/filepath"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestRegisteredProviderUsesOwnAccountsKeyFile(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	registration := `{"providers":[{"id":"test-api","label":"Test API","base_url":"https://example.test/v1","models":[]}]}`
	if err := os.WriteFile(filepath.Join(p.ConfigDir, hindroute.ProvidersFile), []byte(registration), 0600); err != nil {
		t.Fatal(err)
	}
	provider, err := registeredAPIKeyProvider(p, "test-api")
	if err != nil || provider.Prefix != "api-test-api" {
		t.Fatalf("provider=%+v err=%v", provider, err)
	}
	if _, err := registeredAPIKeyProvider(p, "not-registered"); err == nil {
		t.Fatal("an unregistered provider must not get a key store")
	}
	cfg := APIKeyConfig{Keys: []APIKeyEntry{{ID: "api-test-api-7", APIKey: "test-secret", Enabled: true}}}
	pub := cfg.add(provider, false, "another-test-secret", "", "")
	if pub.ID != "api-test-api-8" {
		t.Fatalf("ambiguous or recycled ID: %q", pub.ID)
	}
	if err := saveAPIKeyConfig(p, provider, cfg); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.Stat(filepath.Join(p.ConfigDir, "test-api.json"))
	if err != nil || onDisk.Mode().Perm() != 0600 {
		t.Fatalf("test-api.json info=%v err=%v", onDisk, err)
	}
	loaded, err := loadAPIKeyConfig(p, provider, "")
	if err != nil || len(loaded.Keys) != 2 || loaded.Keys[1].ID != pub.ID {
		t.Fatalf("failed to load registered provider key set: len=%d err=%v", len(loaded.Keys), err)
	}
}
