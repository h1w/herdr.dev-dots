package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type gcReport struct {
	Applied                     bool     `json:"applied"`
	MaxAge                      string   `json:"max_age"`
	KeepMeta                    bool     `json:"keep_meta"`
	Scanned                     int      `json:"scanned"`
	SkippedActive               int      `json:"skipped_active"`
	SkippedProtected            int      `json:"skipped_protected"`
	Eligible                    int      `json:"eligible"`
	Removed                     int      `json:"removed"`
	ReclaimedBytes              int64    `json:"reclaimed_bytes"`
	OrchArtifactsRemoved        int      `json:"orch_artifacts_removed,omitempty"`
	OrchArtifactsReclaimedBytes int64    `json:"orch_artifacts_reclaimed_bytes,omitempty"`
	OrchSpacesRemoved           int      `json:"orch_spaces_removed,omitempty"`
	OrchSpacesReclaimedBytes    int64    `json:"orch_spaces_reclaimed_bytes,omitempty"`
	ProfileStateRemoved         int      `json:"profile_state_removed,omitempty"`
	ProfileStateReclaimedBytes  int64    `json:"profile_state_reclaimed_bytes,omitempty"`
	PreviewsRemoved             int      `json:"previews_removed,omitempty"`
	PreviewsReclaimedBytes      int64    `json:"previews_reclaimed_bytes,omitempty"`
	Errors                      []string `json:"errors,omitempty"`
}

type gcOptions struct {
	MaxAge               time.Duration
	KeepMeta             bool
	Apply                bool
	Now                  time.Time
	IncludeWorkers       *bool // nil defaults to true
	IncludeArtifacts     bool
	IncludeOrchestrators bool
	IncludeProfileState  bool
	IncludePreviews      bool
}

func parseGCMaxAge(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 14 * 24 * time.Hour, nil
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		const maxDays = float64(math.MaxInt64/2) / float64(24*time.Hour)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > maxDays {
			return 0, fmt.Errorf("invalid --max-age %q", raw)
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	if strings.HasSuffix(s, "w") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "w"), 64)
		const maxWeeks = float64(math.MaxInt64/2) / float64(7*24*time.Hour)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > maxWeeks {
			return 0, fmt.Errorf("invalid --max-age %q", raw)
		}
		return time.Duration(n * float64(7*24*time.Hour)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid --max-age %q", raw)
	}
	return d, nil
}

func runGC(p Paths, opts gcOptions) (gcReport, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	report := gcReport{
		Applied:  opts.Apply,
		MaxAge:   opts.MaxAge.String(),
		KeepMeta: opts.KeepMeta,
	}
	var entries []os.DirEntry
	if strings.TrimSpace(p.SessionsDir) != "" {
		var err error
		entries, err = os.ReadDir(p.SessionsDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return report, err
		}
	}

	activeLeases := make(map[string]struct{})
	if p.LeasesDir != "" {
		if _, statErr := os.Stat(p.LeasesDir); statErr == nil {
			if _, dirErr := os.ReadDir(p.LeasesDir); dirErr != nil {
				return report, fmt.Errorf("read leases directory: %w", dirErr)
			}
			if ids, ok := activeLeaseRunIDs(p); ok {
				for _, id := range ids {
					activeLeases[id] = struct{}{}
				}
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return report, fmt.Errorf("stat leases directory: %w", statErr)
		}
	}

	type sessionCandidate struct {
		name     string
		dir      string
		meta     SessionMeta
		hasMeta  bool
		modTime  time.Time
		editRoot string
	}

	var candidates []sessionCandidate
	// Track the newest stopped --edit-profile session per (Space, profile) when
	// profile-state/ has not been seeded yet.
	type editKeep struct {
		name    string
		started time.Time
		hasTime bool
	}
	newestUnseededEdit := make(map[string]editKeep)

	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() || !validRunID(entry.Name()) {
			continue
		}
		report.Scanned++
		sessDir := filepath.Join(p.SessionsDir, entry.Name())
		if _, leased := activeLeases[entry.Name()]; leased || sessionLocksHeld(sessDir) {
			report.SkippedActive++
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}
		meta, metaErr := loadSessionMeta(sessDir)
		hasMeta := metaErr == nil && (meta.RunID == "" || meta.RunID == entry.Name())

		c := sessionCandidate{
			name:    entry.Name(),
			dir:     sessDir,
			meta:    meta,
			hasMeta: hasMeta,
			modTime: info.ModTime(),
		}

		if hasMeta && meta.EditProfile && !meta.Orchestrator {
			if harness, profName, err := parseProfileID(meta.Profile); err == nil && strings.EqualFold(harness, meta.Harness) {
				profileRoot := profileEditStateRoot(p, meta.SpaceID, meta.SpaceKey, meta.Harness, profName)
				stateName := harnessRuntimeStateSubdir(meta.Harness)
				if profileRoot != "" && stateName != "" {
					if _, err := os.Lstat(filepath.Join(profileRoot, stateName)); errors.Is(err, os.ErrNotExist) {
						c.editRoot = profileRoot
						started, hasTime := parseSidebarTime(meta.StartedAt)
						prev, exists := newestUnseededEdit[profileRoot]
						replace := !exists ||
							(hasTime && (!prev.hasTime || started.After(prev.started))) ||
							(hasTime == prev.hasTime && (!hasTime || started.Equal(prev.started)) && entry.Name() > prev.name)
						if replace {
							newestUnseededEdit[profileRoot] = editKeep{name: entry.Name(), started: started, hasTime: hasTime}
						}
					}
				}
			}
		}

		candidates = append(candidates, c)
	}

	cutoff := now.Add(-opts.MaxAge)
	pruneWorkers := opts.IncludeWorkers == nil || *opts.IncludeWorkers
	if pruneWorkers {
		for _, c := range candidates {
		if c.editRoot != "" {
			if keep, ok := newestUnseededEdit[c.editRoot]; ok && keep.name == c.name {
				report.SkippedProtected++
				continue
			}
		}

		refTime := c.modTime
		if c.hasMeta {
			if ended, ok := parseSidebarTime(c.meta.EndedAt); ok {
				refTime = ended
			} else if started, ok := parseSidebarTime(c.meta.StartedAt); ok {
				refTime = started
			}
		}

		// Sessions are only eligible once their reference timestamp is older than max-age.
		// Active/leased/locked sessions were already skipped above.
		if !refTime.Before(cutoff) {
			continue
		}

		var targets []string
		if opts.KeepMeta {
			for _, sub := range []string{"state", "artifacts"} {
				target := filepath.Join(c.dir, sub)
				if info, err := os.Lstat(target); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					targets = append(targets, target)
				}
			}
			if len(targets) == 0 {
				continue
			}
		} else {
			targets = []string{c.dir}
		}

		bytes := int64(0)
		for _, target := range targets {
			bytes += gcDirSize(target)
		}
		report.Eligible++

		if !opts.Apply {
			report.ReclaimedBytes += bytes
			continue
		}

		// Acquire an exclusive lock on the session across removal so a concurrent
		// resume/launch cannot race between the probe and os.RemoveAll.
		unlock, locked := acquireSessionGCLock(c.dir)
		if !locked || pathLockHeld(filepath.Join(c.dir, "state", ".lock")) {
			if unlock != nil {
				unlock()
			}
			report.Eligible--
			report.SkippedActive++
			continue
		}
		if p.LeasesDir != "" {
			if liveIDs, ok := activeLeaseRunIDs(p); ok {
				nowLeased := false
				for _, id := range liveIDs {
					if id == c.name {
						nowLeased = true
						break
					}
				}
				if nowLeased {
					unlock()
					report.Eligible--
					report.SkippedActive++
					continue
				}
			}
		}

		removeFailed := false
		for _, target := range targets {
			if err := os.RemoveAll(target); err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", target, err))
				removeFailed = true
			}
		}
		unlock()
		if !removeFailed {
			report.Removed++
			report.ReclaimedBytes += bytes
		}
	}
	}

	runGCExtraScopes(p, opts, activeLeases, cutoff, &report)

	return report, nil
}

func acquireSessionGCLock(sessDir string) (func(), bool) {
	lockPath := filepath.Join(sessDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, false
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true
}

// sessionLocksHeld performs non-blocking shared flock probes on both
// <session>/.lock and <session>/state/.lock without creating lock files.
func sessionLocksHeld(sessDir string) bool {
	return pathLockHeld(filepath.Join(sessDir, ".lock")) ||
		pathLockHeld(filepath.Join(sessDir, "state", ".lock"))
}

func pathLockHeld(lockPath string) bool {
	f, err := os.OpenFile(lockPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func gcDirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func cmdGC(p Paths, args []string) {
	fs := flag.NewFlagSet("gc", flag.ExitOnError)
	summaryFlag := fs.Bool("summary", false, "report saved sessions and cache disk usage breakdown as JSON")
	maxAgeStr := fs.String("max-age", "14d", "minimum age for eligible sessions (e.g. 14d, 72h, 2w)")
	keepMeta := fs.Bool("keep-meta", false, "prune state/ and artifacts/ while keeping meta.json (default: remove full session directory)")
	includeWorkers := fs.Bool("include-workers", true, "include stopped worker sessions older than --max-age")
	includeArtifacts := fs.Bool("include-artifacts", false, "also prune old files inside orchestrator-state/*/*/artifacts/")
	includeOrchestrators := fs.Bool("include-orchestrators", false, "also remove inactive orchestrator-state directories older than --max-age")
	includeProfileState := fs.Bool("include-profile-state", false, "also remove old profile-state directories older than --max-age")
	includePreviews := fs.Bool("include-previews", false, "also remove old preview cache entries")
	apply := fs.Bool("apply", false, "delete eligible sessions (default: read-only dry-run preview)")
	jsonOut := fs.Bool("json", false, "print report as JSON")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fatal("usage: herdr-pool gc [--summary] [--max-age 14d] [--keep-meta] [--include-workers] [--include-artifacts] [--include-orchestrators] [--include-profile-state] [--include-previews] [--apply] [--json]")
	}
	if *summaryFlag {
		summary, err := collectGCStorageSummary(p, time.Now().UTC())
		if err != nil {
			fatal("gc summary: %v", err)
		}
		printJSON(summary)
		return
	}
	maxAge, err := parseGCMaxAge(*maxAgeStr)
	if err != nil {
		fatal("%v", err)
	}
	workers := *includeWorkers
	report, err := runGC(p, gcOptions{
		MaxAge:               maxAge,
		KeepMeta:             *keepMeta,
		Apply:                *apply,
		Now:                  time.Now().UTC(),
		IncludeWorkers:       &workers,
		IncludeArtifacts:     *includeArtifacts,
		IncludeOrchestrators: *includeOrchestrators,
		IncludeProfileState:  *includeProfileState,
		IncludePreviews:      *includePreviews,
	})
	if err != nil {
		fatal("gc: %v", err)
	}
	if *jsonOut {
		printJSON(report)
		return
	}
	mode := "dry-run"
	if report.Applied {
		mode = "applied"
	}
	fmt.Printf("gc (%s, max-age=%s, keep-meta=%t): scanned=%d skipped_active=%d skipped_protected=%d eligible=%d removed=%d reclaimed_bytes=%d\n",
		mode, report.MaxAge, report.KeepMeta, report.Scanned, report.SkippedActive, report.SkippedProtected,
		report.Eligible, report.Removed, report.ReclaimedBytes)
	for _, msg := range report.Errors {
		fmt.Fprintf(os.Stderr, "gc error: %s\n", msg)
	}
}
