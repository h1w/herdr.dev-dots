package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"herdr-pool/internal/geminiquota"
)

func TestGoogleImportOnlyActivePreRouter429s(t *testing.T) {
	p := Paths{SessionsDir: t.TempDir(), DataDir: t.TempDir()}
	now := time.Now().Truncate(time.Millisecond)
	store := geminiquota.Store{DataDir: p.DataDir}
	keys := []geminiquota.Key{{ID: "gai-1", Project: "group-a"}, {ID: "gai-2", Project: "group-a"}, {ID: "gai-3"}}
	const createDB = `
import json, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.execute("CREATE TABLE session_message(session_id, type, time_updated, data)")
now = int(sys.argv[2])
def insert(at, session="ses_orig", role="assistant", provider="google", model="gemini-4-hydrogen", status=429, body=None):
    if body is None:
        body = "[" + sys.argv[3] + "]"
    data = {"model": {"providerID": provider, "id": model}, "error": {"status": status, "response": {"body": body}}}
    c.execute("INSERT INTO session_message VALUES (?,?,?,?)", (session,role,at,json.dumps(data)))
insert(now-1000)
insert(now-500, body="invalid")
insert(now, session="other")
insert(now, role="user")
insert(now, provider="other")
insert(now, model="gemini-other")
insert(now, status=403)
insert(now-20*3600000)
insert(now+3600000)
c.commit()
c.close()
`
	for i, id := range []string{"gai-1", "gai-3", "gai-missing"} {
		run := filepath.Join(p.SessionsDir, "run-"+strconv.Itoa(i))
		db := filepath.Join(run, "state", "opencode-data", "opencode.db")
		meta, _ := json.Marshal(SessionMeta{Harness: "opencode", AccountID: id, Model: googleTestModel,
			GoogleRouter: id == "gai-3", NativeSessionID: "ses_orig"})
		routerTestFile(t, filepath.Join(run, "meta.json"), string(meta))
		if err := os.MkdirAll(filepath.Dir(db), 0700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(opencodePython, "-I", "-c", createDB, db, strconv.FormatInt(now.UnixMilli(), 10), googleQuotaReply).CombinedOutput(); err != nil {
			t.Fatalf("create fixture: %v %s", err, out)
		}
	}
	// Re-importing the same error must not extend the provider's deadline.
	for _, at := range []time.Time{now, now.Add(5 * time.Minute)} {
		n, err := importGoogleQuotaHistory(p, store, keys, at)
		if err != nil || n != 1 {
			t.Fatalf("want 1 matching error, got %d: %v", n, err)
		}
		state, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		reports := state.Reports(keys, at)
		until := now.Add(-time.Second + 17*time.Hour + 30*time.Minute + 16*time.Second + 387216036*time.Nanosecond)
		if len(reports) != 1 || !slices.Equal(reports[0].Accounts, []string{"gai-1", "gai-2"}) ||
			reports[0].Model != "gemini-4-hydrogen" || reports[0].Limits["rpd"] != 20 || reports[0].Reset != geminiquota.ResetTime(until) ||
			len(reports[0].Local) != 0 || !strings.Contains(reports[0].Reason, "Free Tier") {
			t.Fatalf("unexpected report: %+v", reports)
		}
		raw, _ := json.Marshal(reports)
		if strings.Contains(string(raw), "group-a") || strings.Contains(string(raw), "quotaMetric") {
			t.Fatal("private metadata exposed in quota report")
		}
	}
}
