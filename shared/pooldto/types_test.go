package pooldto

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestUsageSnapshotJSONCompatibility(t *testing.T) {
	credits := 12.5
	bucket := LimitBucket{
		ID: "five_hour", Name: "5-Hour", Window: "5h", WindowSeconds: 18000,
		RemainingFraction: 0.75, RemainingPercent: 75, ResetTime: "2027-01-02T15:00:00Z",
		Description: "primary window",
	}
	snap := UsageSnapshot{
		AccountID:        "account-1",
		AccountName:      "Account One",
		Harness:          "zcode",
		Provider:         "zai-glm",
		Email:            "user@example.com",
		PlanType:         "max",
		RemainingCredits: &credits,
		Status:           "ok",
		UpdatedAt:        "2027-01-02T14:00:00Z",
		Limits: LimitsSummary{
			Primary: &GroupLimits{FiveHour: &bucket},
		},
		Groups: []UsageGroup{{
			Name: "ZCode", Description: "quota", Buckets: []LimitBucket{bucket},
		}},
		Models: []ModelInfo{{
			ID: "GLM-5.3", Name: "GLM-5.3", Type: "chat", Group: "ZCode",
			Description: "reasoning model", IsFree: boolPtr(false),
			InputPricePer1M: floatPtr(1.25), OutputPricePer1M: floatPtr(2.5),
			CacheReadPer1M: floatPtr(0.25), CostNote: "plan included",
			ContextWindow: 200000, MaxOutputTokens: 64000,
			ReasoningDefault: "high", ReasoningLevels: []string{"low", "high", "max"},
			IsDefault: true, SupportedEndpoints: []string{"/v1/messages"},
			InputModalities: []string{"text", "image"},
		}},
		RetryAfter: 30 * time.Second,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"account_id":"account-1","account_name":"Account One","harness":"zcode","provider":"zai-glm","email":"user@example.com","plan_type":"max","remaining_credits":12.5,"status":"ok","updated_at":"2027-01-02T14:00:00Z","limits":{"primary":{"five_hour":{"id":"five_hour","name":"5-Hour","window":"5h","window_seconds":18000,"remaining_fraction":0.75,"remaining_percent":75,"reset_time":"2027-01-02T15:00:00Z","description":"primary window"}}},"groups":[{"name":"ZCode","description":"quota","buckets":[{"id":"five_hour","name":"5-Hour","window":"5h","window_seconds":18000,"remaining_fraction":0.75,"remaining_percent":75,"reset_time":"2027-01-02T15:00:00Z","description":"primary window"}]}],"models":[{"id":"GLM-5.3","name":"GLM-5.3","type":"chat","group":"ZCode","description":"reasoning model","is_free":false,"input_price_per_1m":1.25,"output_price_per_1m":2.5,"cache_read_per_1m":0.25,"cost_note":"plan included","context_window":200000,"max_output_tokens":64000,"reasoning_default":"high","reasoning_levels":["low","high","max"],"is_default":true,"supported_endpoints":["/v1/messages"],"input_modalities":["text","image"]}]}`
	if string(raw) != want {
		t.Fatalf("unexpected JSON:\n got: %s\nwant: %s", raw, want)
	}
	var decoded UsageSnapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.RetryAfter != 0 {
		t.Fatalf("RetryAfter should not be serialized, got %v", decoded.RetryAfter)
	}
	wantDecoded := snap
	wantDecoded.RetryAfter = 0
	if !reflect.DeepEqual(decoded, wantDecoded) {
		t.Fatalf("round trip mismatch:\n got: %+v\nwant: %+v", decoded, wantDecoded)
	}
}

func TestWriteFileAtomicCreatesReplacesAndSetsMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "state.json")
	if err := WriteFileAtomic(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("initial write: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "first" {
		t.Fatalf("content = %q, err = %v", raw, err)
	}
	if err := WriteFileAtomic(path, []byte("second"), 0o640); err != nil {
		t.Fatalf("replace write: %v", err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat replaced: %v", err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", info.Mode().Perm())
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "second" {
		t.Fatalf("content = %q, err = %v", raw, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("unexpected leftover files: %+v", entries)
	}
}

func TestWriteFileAtomicCleansUpOnFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(target, []byte("data"), 0o600); err == nil {
		t.Fatal("expected rename over directory to fail")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "target" {
		t.Fatalf("unexpected leftover files after failure: %+v", entries)
	}

	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(filepath.Join(blocker, "child"), []byte("data"), 0o600); err == nil {
		t.Fatal("expected parent-directory creation failure")
	}
}

func boolPtr(v bool) *bool { return &v }

func floatPtr(v float64) *float64 { return &v }
