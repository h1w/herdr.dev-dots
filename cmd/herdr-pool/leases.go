package main

import (
	"encoding/json"
	"errors"
	"io"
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

type leaseFileEntry struct {
	LeaseEntry
	LeaseLock bool `json:"lease_lock,omitempty"`
}

func (p Paths) LeasePath(runID string) string {
	return filepath.Join(p.LeasesDir, runID+".json")
}

func pruneAndListLeases(p Paths) []LeaseEntry {
	if _, err := os.Stat(p.LeasesDir); err != nil {
		return []LeaseEntry{}
	}
	lock, err := lockLeaseDirectory(p)
	if err != nil {
		return []LeaseEntry{}
	}
	defer unlockLeaseDirectory(lock)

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
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(f)
		if err != nil {
			_ = f.Close()
			continue
		}
		var disk leaseFileEntry
		if json.Unmarshal(raw, &disk) != nil {
			_ = f.Close()
			_ = os.Remove(full)
			continue
		}
		active := false
		if disk.LeaseLock {
			active = leaseFileLocked(f)
		} else {
			active = legacyLeaseActive(disk.PID)
		}
		_ = f.Close()
		if !active {
			_ = os.Remove(full)
			continue
		}
		le := disk.LeaseEntry
		out = append(out, le)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt < out[j].StartedAt
	})
	return out
}

func leaseFileLocked(f *os.File) bool {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		// Any probe error is uncertain, so retain the lease conservatively.
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func legacyLeaseActive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if strings.TrimSpace(os.Getenv("HERDR_POOL_ORCHESTRATOR")) == "1" {
		// A sandbox PID can be absent or refer to an unrelated process in its
		// private namespace; legacy records have no lock to disambiguate them.
		return true
	}
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true
	}
	return !errors.Is(err, syscall.ESRCH)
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

func writeLease(p Paths, le LeaseEntry) (*os.File, error) {
	if err := os.MkdirAll(p.LeasesDir, 0o700); err != nil {
		return nil, err
	}
	dirLock, err := lockLeaseDirectory(p)
	if err != nil {
		return nil, err
	}
	defer unlockLeaseDirectory(dirLock)
	if le.StartedAt == "" {
		le.StartedAt = time.Now().UTC().Format(time.RFC3339)
	}
	dst := p.LeasePath(le.RunID)
	disk, err := json.MarshalIndent(leaseFileEntry{LeaseEntry: le, LeaseLock: true}, "", "  ")
	if err != nil {
		return nil, err
	}
	disk = append(disk, '\n')
	tmp, err := os.CreateTemp(p.LeasesDir, le.RunID+"-*.tmp")
	if err != nil {
		return nil, err
	}
	cleanup := func(err error) (*os.File, error) {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return nil, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		return cleanup(err)
	}
	if _, err := tmp.Write(disk); err != nil {
		return cleanup(err)
	}
	if err := syscall.Flock(int(tmp.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return cleanup(err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return cleanup(err)
	}
	return tmp, nil
}

func removeLease(p Paths, runID string) {
	if runID == "" {
		return
	}
	if _, err := os.Stat(p.LeasesDir); err != nil {
		return
	}
	lock, err := lockLeaseDirectory(p)
	if err != nil {
		return
	}
	defer unlockLeaseDirectory(lock)
	_ = os.Remove(p.LeasePath(runID))
}

func lockLeaseDirectory(p Paths) (*os.File, error) {
	if err := os.MkdirAll(p.LeasesDir, 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(p.LeasesDir, ".leases.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func unlockLeaseDirectory(lock *os.File) {
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	_ = lock.Close()
}
