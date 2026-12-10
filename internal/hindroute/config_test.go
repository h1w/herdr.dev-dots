package hindroute

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyEntries(t *testing.T) {
	defaults := LegacyEntries(nil, true, false, true)
	if len(defaults) != 19 || defaults[0].ID != "go:beam-contributor" ||
		defaults[3].Enabled || !defaults[11].Enabled ||
		defaults[18].Model != "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free" {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	custom := LegacyEntries([]string{" OR:team/sample:free, zen:example ", "openrouter:team/sample:free", "bare"}, false, true, false)
	if len(custom) != 3 || custom[0].Provider != "openrouter" || custom[0].Model != "team/sample:free" ||
		custom[0].Enabled || !custom[1].Enabled || custom[2].Provider != "go" || custom[2].Enabled {
		t.Fatalf("unexpected custom migration: %+v", custom)
	}
}

func TestReadPriorityDistinguishesEmptyMissingAndInvalid(t *testing.T) {
	dir := t.TempDir()
	if _, exists, err := ReadPriority(dir); exists || err != nil {
		t.Fatalf("missing file: exists=%t err=%v", exists, err)
	}
	writeFixture(t, dir, PriorityFile, `{"revision":7,"entries":[]}`)
	got, exists, err := ReadPriority(dir)
	if err != nil || !exists || got.Revision != 7 || got.Entries == nil || len(got.Entries) != 0 {
		t.Fatalf("saved empty file: policy=%+v exists=%t err=%v", got, exists, err)
	}
	for _, invalid := range []string{
		`{}`,
		`{"revision":7,"entries":null}`,
		`{"revision":8,"entries":[{"id":"a","provider":"../go","model":"test","enabled":true}]}`,
		`{"revision":8,"entries":[{"id":"a","provider":"go","model":"test"},{"id":"a","provider":"go","model":"test"}]}`,
	} {
		writeFixture(t, dir, PriorityFile, invalid)
		if _, exists, err := ReadPriority(dir); !exists || err == nil {
			t.Errorf("invalid file not rejected: %s", invalid)
		}
	}
}

func TestProvidersRegistry(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, ProvidersFile, `{"providers":[{"id":"new-api","label":"New API","base_url":"https://example.test/api/","models":[{"id":"new","reasoning_levels":["low"]}]}]}`)
	providers, err := Providers(dir)
	if err != nil || len(providers) != 1 || providers[0].BaseURL != "https://example.test/api" ||
		providers[0].Models[0].Name != "new" || providers[0].Models[0].ReasoningLevels != nil {
		t.Fatalf("providers=%+v err=%v", providers, err)
	}
	for _, invalid := range []string{
		`{"id":"accounts","label":"Accounts","base_url":"https://example.test"}`,
		`{"id":"new-api","label":"New","base_url":"https://name:secret@example.test"}`,
		`{"id":"new-api","label":"New","base_url":"file:///tmp/foo"}`,
		`{"id":"new-api","label":"New","base_url":"https://example.test?ignore=1"}`,
		`{"id":"new-api","label":"New","base_url":"https://example.test","models":[{"id":"a"},{"id":"a"}]}`,
	} {
		writeFixture(t, dir, ProvidersFile, `{"providers":[`+invalid+`]}`)
		if _, err := Providers(dir); err == nil {
			t.Errorf("invalid provider not rejected: %s", invalid)
		}
	}
}

func writeFixture(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
