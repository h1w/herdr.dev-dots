package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

type LeaseEntry struct {
	RunID     string `json:"run_id"`
	PID       int    `json:"pid"`
	AccountID string `json:"account_id"`
	Harness   string `json:"harness"`
	Profile   string `json:"profile"`
	SpaceKey  string `json:"space_key"`
	Cwd       string `json:"cwd,omitempty"`
	StartedAt string `json:"started_at"`
}

func (p Paths) LeasePath(runID string) string {
	return filepath.Join(p.LeasesDir, runID+".json")
}

func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

func pruneAndListLeases(p Paths) []LeaseEntry {
	entries, err := os.ReadDir(p.LeasesDir)
	if err != nil {
		return []LeaseEntry{}
	}
	out := make([]LeaseEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		full := filepath.Join(p.LeasesDir, e.Name())
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		var le LeaseEntry
		if json.Unmarshal(raw, &le) != nil || !isPIDAlive(le.PID) {
			_ = os.Remove(full)
			continue
		}
		out = append(out, le)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt < out[j].StartedAt
	})
	return out
}

func countLeasesByAccount(leases []LeaseEntry) map[string]int {
	counts := make(map[string]int, len(leases))
	for _, le := range leases {
		if le.AccountID != "" {
			counts[le.AccountID]++
		}
	}
	return counts
}

func writeLease(p Paths, le LeaseEntry) error {
	if err := os.MkdirAll(p.LeasesDir, 0o700); err != nil {
		return err
	}
	if le.StartedAt == "" {
		le.StartedAt = time.Now().UTC().Format(time.RFC3339)
	}
	b, err := json.MarshalIndent(le, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := p.LeasePath(le.RunID)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func removeLease(p Paths, runID string) {
	if runID == "" {
		return
	}
	_ = os.Remove(p.LeasePath(runID))
}
