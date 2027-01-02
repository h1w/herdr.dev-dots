package main

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type gcCategoryStats struct {
	Count          int   `json:"count"`
	ActiveCount    int   `json:"active_count,omitempty"`
	Bytes          int64 `json:"bytes"`
	ArtifactsBytes int64 `json:"artifacts_bytes,omitempty"`
	StateBytes     int64 `json:"state_bytes,omitempty"`
}

type gcRetentionBucket struct {
	Label                string `json:"label"`
	Days                 int    `json:"days"`
	WorkerEligible       int    `json:"worker_eligible"`
	WorkerBytes          int64  `json:"worker_bytes"`
	OrchArtifactsFiles             int    `json:"orch_artifacts_files"`
	OrchArtifactsBytes             int64  `json:"orch_artifacts_bytes"`
	OrchArtifactsInKeptSpacesBytes int64  `json:"orch_artifacts_in_kept_spaces_bytes"`
	OrchSpacesEligible             int    `json:"orch_spaces_eligible"`
	OrchSpacesBytes                int64  `json:"orch_spaces_bytes"`
	ProfileStateEligible int    `json:"profile_state_eligible"`
	ProfileStateBytes    int64  `json:"profile_state_bytes"`
	PreviewEntries       int    `json:"preview_entries"`
	PreviewBytes         int64  `json:"preview_bytes"`
}

type gcSpaceStorage struct {
	Key               string `json:"key"`
	Label             string `json:"label"`
	SpaceID           string `json:"space_id,omitempty"`
	WorkerCount       int    `json:"worker_count"`
	WorkerBytes       int64  `json:"worker_bytes"`
	OrchestratorBytes int64  `json:"orchestrator_bytes"`
	ArtifactsBytes    int64  `json:"artifacts_bytes"`
	TotalBytes        int64  `json:"total_bytes"`
	Active            bool   `json:"active,omitempty"`
	LastActivity      string `json:"last_activity,omitempty"`
}

type gcStorageSummary struct {
	ScannedAt         string              `json:"scanned_at"`
	TotalBytes        int64               `json:"total_bytes"`
	WorkerSessions    gcCategoryStats     `json:"worker_sessions"`
	OrchestratorState gcCategoryStats     `json:"orchestrator_state"`
	ProfileState      gcCategoryStats     `json:"profile_state"`
	PreviewCache      gcCategoryStats     `json:"preview_cache"`
	Buckets           []gcRetentionBucket `json:"buckets"`
	Spaces            []gcSpaceStorage    `json:"spaces"`
}

var gcRetentionDays = []int{14, 7, 3, 1}

func gcPreviewCacheDir() string {
	cache, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cache) == "" {
		return ""
	}
	return filepath.Join(cache, "herdr-pool", "previews")
}

// gcDirStats walks root without following symlinks and returns total regular
// file bytes and the newest file/dir modification time observed.
func gcDirStats(root string) (int64, time.Time) {
	var total int64
	var newest time.Time
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if !d.IsDir() && d.Type().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, newest
}

type gcOrchRootInfo struct {
	spaceKey string
	spaceID  string
	label    string
	active   bool
}

func gcHashHex(identity string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
}

func buildOrchHashLookup(p Paths, reg Registry, metas []SessionMeta, activeLeases map[string]struct{}) (map[string]gcOrchRootInfo, map[string]bool) {
	byHash := make(map[string]gcOrchRootInfo)
	activeRoots := make(map[string]bool)

	addIdentity := func(spaceID, spaceKey, label, harness, profile string, active bool) {
		identity := "id:" + spaceID
		if spaceID == "" {
			if spaceKey == "" {
				return
			}
			identity = "path:" + spaceKey
		}
		if label == "" && spaceKey != "" {
			label = filepath.Base(spaceKey)
		}
		hBase := gcHashHex(identity)
		prev := byHash[hBase]
		if prev.label == "" || (label != "" && prev.spaceKey == "") {
			byHash[hBase] = gcOrchRootInfo{spaceKey: spaceKey, spaceID: spaceID, label: label, active: prev.active || active}
		} else if active {
			prev.active = true
			byHash[hBase] = prev
		}
		if active && harness != "" {
			activeRoots[filepath.Clean(orchestratorStateRoot(p, spaceID, spaceKey, harness))] = true
		}
		if profile != "" && profile != "orchestrator/"+harness {
			if h, profName, err := parseProfileID(profile); err == nil && h == harness {
				profKey := identity + "\x00profile\x00" + h + "/" + profName
				hProf := gcHashHex(profKey)
				pPrev := byHash[hProf]
				pLabel := label
				if pLabel == "" {
					pLabel = profName
				}
				if pPrev.label == "" || (spaceKey != "" && pPrev.spaceKey == "") {
					byHash[hProf] = gcOrchRootInfo{spaceKey: spaceKey, spaceID: spaceID, label: pLabel, active: pPrev.active || active}
				} else if active {
					pPrev.active = true
					byHash[hProf] = pPrev
				}
				if active {
					activeRoots[filepath.Clean(orchestratorProfileStateRoot(p, spaceID, spaceKey, h, profName))] = true
				}
			}
		}
	}

	profiles := listProfiles(p)
	for rawKey, sp := range reg.Spaces {
		if strings.HasPrefix(rawKey, "id:") {
			sid := strings.TrimPrefix(rawKey, "id:")
			lbl := strings.TrimSpace(sp.Label)
			addIdentity(sid, "", lbl, "", "", false)
			for _, pr := range profiles {
				addIdentity(sid, "", lbl, pr.Harness, pr.ID, false)
			}
		} else {
			lbl := strings.TrimSpace(sp.Label)
			if lbl == "" {
				lbl = filepath.Base(rawKey)
			}
			addIdentity("", rawKey, lbl, "", "", false)
			for _, pr := range profiles {
				addIdentity("", rawKey, lbl, pr.Harness, pr.ID, false)
			}
		}
	}

	for _, meta := range metas {
		_, isActive := activeLeases[meta.RunID]
		lbl := ""
		if meta.SpaceID != "" {
			if sp, ok := reg.Spaces["id:"+meta.SpaceID]; ok && strings.TrimSpace(sp.Label) != "" {
				lbl = strings.TrimSpace(sp.Label)
			}
		}
		if lbl == "" && meta.SpaceKey != "" {
			lbl = filepath.Base(meta.SpaceKey)
		}
		addIdentity(meta.SpaceID, meta.SpaceKey, lbl, meta.Harness, meta.Profile, isActive && meta.Orchestrator)
		if meta.SpaceKey != "" && meta.SpaceID != "" {
			addIdentity("", meta.SpaceKey, lbl, meta.Harness, meta.Profile, isActive && meta.Orchestrator)
		}
	}

	return byHash, activeRoots
}

func collectGCStorageSummary(p Paths, now time.Time) (gcStorageSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	summary := gcStorageSummary{
		ScannedAt: now.Format(time.RFC3339),
		Buckets:   make([]gcRetentionBucket, len(gcRetentionDays)),
		Spaces:    []gcSpaceStorage{},
	}
	cutoffs := make([]time.Time, len(gcRetentionDays))
	for i, d := range gcRetentionDays {
		summary.Buckets[i] = gcRetentionBucket{Label: fmt.Sprintf("%dd", d), Days: d}
		cutoffs[i] = now.Add(-time.Duration(d) * 24 * time.Hour)
	}

	reg, _ := loadRegistry(p)

	activeLeases := make(map[string]struct{})
	if p.LeasesDir != "" {
		if ids, ok := activeLeaseRunIDs(p); ok {
			for _, id := range ids {
				activeLeases[id] = struct{}{}
			}
		}
	}

	type spaceAgg struct {
		gcSpaceStorage
		lastTime time.Time
	}
	spacesMap := make(map[string]*spaceAgg)
	getSpace := func(spaceID, spaceKey, label string) *spaceAgg {
		key := spaceKey
		if key == "" && spaceID != "" {
			key = "id:" + spaceID
		}
		if key == "" {
			key = "(unassigned)"
		}
		agg, ok := spacesMap[key]
		if !ok {
			lbl := strings.TrimSpace(label)
			if lbl == "" && spaceKey != "" {
				lbl = filepath.Base(spaceKey)
			}
			if lbl == "" {
				lbl = key
			}
			agg = &spaceAgg{gcSpaceStorage: gcSpaceStorage{Key: key, Label: lbl, SpaceID: spaceID}}
			spacesMap[key] = agg
		} else {
			if agg.SpaceID == "" && spaceID != "" {
				agg.SpaceID = spaceID
			}
			if (agg.Label == agg.Key || agg.Label == "(unassigned)") && label != "" {
				agg.Label = label
			}
		}
		return agg
	}

	// 1. Scan worker sessions directory.
	var allMetas []SessionMeta
	if p.SessionsDir != "" {
		if entries, err := os.ReadDir(p.SessionsDir); err == nil {
			for _, entry := range entries {
				if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() || !validRunID(entry.Name()) {
					continue
				}
				sessDir := filepath.Join(p.SessionsDir, entry.Name())
				info, ierr := entry.Info()
				if ierr != nil {
					continue
				}
				meta, merr := loadSessionMeta(sessDir)
				hasMeta := merr == nil && (meta.RunID == "" || meta.RunID == entry.Name())
				if hasMeta {
					allMetas = append(allMetas, meta)
				}

				_, leased := activeLeases[entry.Name()]
				active := leased || sessionLocksHeld(sessDir)

				sz, newest := gcDirStats(sessDir)
				refTime := info.ModTime()
				if newest.After(refTime) {
					refTime = newest
				}
				if hasMeta {
					if ended, ok := parseSidebarTime(meta.EndedAt); ok {
						refTime = ended
					} else if started, ok := parseSidebarTime(meta.StartedAt); ok {
						refTime = started
					}
				}

				summary.WorkerSessions.Count++
				summary.WorkerSessions.Bytes += sz
				if active {
					summary.WorkerSessions.ActiveCount++
				} else {
					for i, cutoff := range cutoffs {
						if refTime.Before(cutoff) {
							summary.Buckets[i].WorkerEligible++
							summary.Buckets[i].WorkerBytes += sz
						}
					}
				}

				var spID, spKey, spLabel string
				if hasMeta {
					spID = meta.SpaceID
					spKey = meta.SpaceKey
					if spID != "" {
						if sp, ok := reg.Spaces["id:"+spID]; ok && strings.TrimSpace(sp.Label) != "" {
							spLabel = strings.TrimSpace(sp.Label)
						}
					}
				}
				agg := getSpace(spID, spKey, spLabel)
				agg.WorkerCount++
				agg.WorkerBytes += sz
				if active {
					agg.Active = true
				}
				if refTime.After(agg.lastTime) {
					agg.lastTime = refTime
				}
			}
		}
	}

	byHash, activeOrchRoots := buildOrchHashLookup(p, reg, allMetas, activeLeases)

	// 2. Scan orchestrator-state/<hash>/<harness>.
	orchBase := filepath.Join(p.DataDir, "orchestrator-state")
	if hashDirs, err := os.ReadDir(orchBase); err == nil {
		for _, hd := range hashDirs {
			if hd.Type()&os.ModeSymlink != 0 || !hd.IsDir() {
				continue
			}
			hashPath := filepath.Join(orchBase, hd.Name())
			harnessDirs, herr := os.ReadDir(hashPath)
			if herr != nil {
				continue
			}
			info, known := byHash[hd.Name()]
			for _, hdir := range harnessDirs {
				if hdir.Type()&os.ModeSymlink != 0 || !hdir.IsDir() {
					continue
				}
				rootPath := filepath.Clean(filepath.Join(hashPath, hdir.Name()))
				totalSz, newest := gcDirStats(rootPath)
				isActive := activeOrchRoots[rootPath]
				artPath := filepath.Join(rootPath, "artifacts")
				artSz := int64(0)
				if aInfo, aerr := os.Lstat(artPath); aerr == nil && aInfo.IsDir() && aInfo.Mode()&os.ModeSymlink == 0 {
					_ = filepath.WalkDir(artPath, func(_ string, d fs.DirEntry, werr error) error {
						if werr != nil {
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
						fi, ferr := d.Info()
						if ferr != nil {
							return nil
						}
						artSz += fi.Size()
						for i, cutoff := range cutoffs {
							if fi.ModTime().Before(cutoff) {
								summary.Buckets[i].OrchArtifactsFiles++
								summary.Buckets[i].OrchArtifactsBytes += fi.Size()
								orchRemoved := !isActive && !newest.IsZero() && newest.Before(cutoff)
								if !orchRemoved {
									summary.Buckets[i].OrchArtifactsInKeptSpacesBytes += fi.Size()
								}
							}
						}
						return nil
					})
				}
				stateSz := max(int64(0), totalSz-artSz)

				summary.OrchestratorState.Count++
				summary.OrchestratorState.Bytes += totalSz
				summary.OrchestratorState.ArtifactsBytes += artSz
				summary.OrchestratorState.StateBytes += stateSz
				if isActive {
					summary.OrchestratorState.ActiveCount++
				} else if !newest.IsZero() {
					for i, cutoff := range cutoffs {
						if newest.Before(cutoff) {
							summary.Buckets[i].OrchSpacesEligible++
							summary.Buckets[i].OrchSpacesBytes += totalSz
						}
					}
				}

				spKey := info.spaceKey
				spID := info.spaceID
				spLabel := info.label
				if !known || (spKey == "" && spID == "" && spLabel == "") {
					shortHash := hd.Name()
					if len(shortHash) > 8 {
						shortHash = shortHash[:8]
					}
					spKey = "orphan:" + hd.Name()
					spLabel = fmt.Sprintf("Old Space (%s)", shortHash)
				}
				agg := getSpace(spID, spKey, spLabel)
				agg.OrchestratorBytes += totalSz
				agg.ArtifactsBytes += artSz
				if isActive {
					agg.Active = true
				}
				if newest.After(agg.lastTime) {
					agg.lastTime = newest
				}
			}
		}
	}

	// 3. Scan profile-state/<hash>/<harness>.
	profBase := filepath.Join(p.DataDir, "profile-state")
	if hashDirs, err := os.ReadDir(profBase); err == nil {
		for _, hd := range hashDirs {
			if hd.Type()&os.ModeSymlink != 0 || !hd.IsDir() {
				continue
			}
			hashPath := filepath.Join(profBase, hd.Name())
			harnessDirs, herr := os.ReadDir(hashPath)
			if herr != nil {
				continue
			}
			for _, hdir := range harnessDirs {
				if hdir.Type()&os.ModeSymlink != 0 || !hdir.IsDir() {
					continue
				}
				rootPath := filepath.Join(hashPath, hdir.Name())
				sz, newest := gcDirStats(rootPath)
				summary.ProfileState.Count++
				summary.ProfileState.Bytes += sz
				if !newest.IsZero() {
					for i, cutoff := range cutoffs {
						if newest.Before(cutoff) {
							summary.Buckets[i].ProfileStateEligible++
							summary.Buckets[i].ProfileStateBytes += sz
						}
					}
				}
			}
		}
	}

	// 4. Scan preview cache (~/.cache/herdr-pool/previews).
	if previewBase := gcPreviewCacheDir(); previewBase != "" {
		if entries, err := os.ReadDir(previewBase); err == nil {
			for _, ent := range entries {
				if ent.Type()&os.ModeSymlink != 0 {
					continue
				}
				full := filepath.Join(previewBase, ent.Name())
				sz, newest := gcDirStats(full)
				summary.PreviewCache.Count++
				summary.PreviewCache.Bytes += sz
				if !newest.IsZero() {
					for i, cutoff := range cutoffs {
						if newest.Before(cutoff) {
							summary.Buckets[i].PreviewEntries++
							summary.Buckets[i].PreviewBytes += sz
						}
					}
				}
			}
		}
	}

	summary.TotalBytes = summary.WorkerSessions.Bytes + summary.OrchestratorState.Bytes +
		summary.ProfileState.Bytes + summary.PreviewCache.Bytes

	spaces := make([]gcSpaceStorage, 0, len(spacesMap))
	for _, agg := range spacesMap {
		agg.TotalBytes = agg.WorkerBytes + agg.OrchestratorBytes
		if agg.TotalBytes == 0 && agg.WorkerCount == 0 {
			continue
		}
		if !agg.lastTime.IsZero() {
			agg.LastActivity = agg.lastTime.UTC().Format(time.RFC3339)
		}
		spaces = append(spaces, agg.gcSpaceStorage)
	}
	sort.Slice(spaces, func(i, j int) bool {
		if spaces[i].TotalBytes != spaces[j].TotalBytes {
			return spaces[i].TotalBytes > spaces[j].TotalBytes
		}
		return spaces[i].Label < spaces[j].Label
	})
	if len(spaces) > 50 {
		spaces = spaces[:50]
	}
	summary.Spaces = spaces
	return summary, nil
}

// runGCExtraScopes cleans optional non-worker storage categories (orchestrator
// artifacts, inactive orchestrator chats, profile-state, and preview cache)
// older than cutoff. It never touches active leases or vaults.
func runGCExtraScopes(p Paths, opts gcOptions, activeLeases map[string]struct{}, cutoff time.Time, report *gcReport) {
	if !opts.IncludeArtifacts && !opts.IncludeOrchestrators && !opts.IncludePreviews && !opts.IncludeProfileState {
		return
	}
	reg, _ := loadRegistry(p)
	var allMetas []SessionMeta
	if p.SessionsDir != "" {
		if entries, err := os.ReadDir(p.SessionsDir); err == nil {
			for _, ent := range entries {
				if ent.Type()&os.ModeSymlink != 0 || !ent.IsDir() || !validRunID(ent.Name()) {
					continue
				}
				if meta, err := loadSessionMeta(filepath.Join(p.SessionsDir, ent.Name())); err == nil {
					allMetas = append(allMetas, meta)
				}
			}
		}
	}
	_, activeOrchRoots := buildOrchHashLookup(p, reg, allMetas, activeLeases)

	if opts.IncludeOrchestrators || opts.IncludeArtifacts {
		orchBase := filepath.Join(p.DataDir, "orchestrator-state")
		if hashDirs, err := os.ReadDir(orchBase); err == nil {
			for _, hd := range hashDirs {
				if hd.Type()&os.ModeSymlink != 0 || !hd.IsDir() {
					continue
				}
				hashPath := filepath.Join(orchBase, hd.Name())
				harnessDirs, herr := os.ReadDir(hashPath)
				if herr != nil {
					continue
				}
				for _, hdir := range harnessDirs {
					if hdir.Type()&os.ModeSymlink != 0 || !hdir.IsDir() {
						continue
					}
					rootPath := filepath.Clean(filepath.Join(hashPath, hdir.Name()))
					isActive := activeOrchRoots[rootPath]

					// Option A: Remove entire inactive orchestrator state dir if older than cutoff.
					if opts.IncludeOrchestrators && !isActive {
						sz, newest := gcDirStats(rootPath)
						if !newest.IsZero() && newest.Before(cutoff) {
							if !opts.Apply {
								report.OrchSpacesRemoved++
								report.OrchSpacesReclaimedBytes += sz
								report.ReclaimedBytes += sz
								continue
							}
							if err := os.RemoveAll(rootPath); err != nil {
								report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", rootPath, err))
							} else {
								report.OrchSpacesRemoved++
								report.OrchSpacesReclaimedBytes += sz
								report.ReclaimedBytes += sz
								continue
							}
						}
					}

					// Option B: Prune only old artifact files inside artifacts/ (safe even for active Spaces).
					if opts.IncludeArtifacts {
						artPath := filepath.Join(rootPath, "artifacts")
						if aInfo, aerr := os.Lstat(artPath); aerr == nil && aInfo.IsDir() && aInfo.Mode()&os.ModeSymlink == 0 {
							var dirsToPrune []string
							_ = filepath.WalkDir(artPath, func(path string, d fs.DirEntry, werr error) error {
								if werr != nil || path == artPath {
									return nil
								}
								if d.Type()&os.ModeSymlink != 0 {
									if d.IsDir() {
										return filepath.SkipDir
									}
									return nil
								}
								if d.IsDir() {
									dirsToPrune = append(dirsToPrune, path)
									return nil
								}
								if !d.Type().IsRegular() {
									return nil
								}
								fi, ferr := d.Info()
								if ferr != nil || !fi.ModTime().Before(cutoff) {
									return nil
								}
								if !opts.Apply {
									report.OrchArtifactsRemoved++
									report.OrchArtifactsReclaimedBytes += fi.Size()
									report.ReclaimedBytes += fi.Size()
									return nil
								}
								if err := os.Remove(path); err != nil {
									report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", path, err))
								} else {
									report.OrchArtifactsRemoved++
									report.OrchArtifactsReclaimedBytes += fi.Size()
									report.ReclaimedBytes += fi.Size()
								}
								return nil
							})
							if opts.Apply {
								for i := len(dirsToPrune) - 1; i >= 0; i-- {
									_ = os.Remove(dirsToPrune[i]) // only removes if empty
								}
							}
						}
					}
				}
				if opts.Apply && opts.IncludeOrchestrators {
					_ = os.Remove(hashPath) // removes only if now empty
				}
			}
		}
	}

	if opts.IncludeProfileState {
		profBase := filepath.Join(p.DataDir, "profile-state")
		if hashDirs, err := os.ReadDir(profBase); err == nil {
			for _, hd := range hashDirs {
				if hd.Type()&os.ModeSymlink != 0 || !hd.IsDir() {
					continue
				}
				hashPath := filepath.Join(profBase, hd.Name())
				harnessDirs, herr := os.ReadDir(hashPath)
				if herr != nil {
					continue
				}
				for _, hdir := range harnessDirs {
					if hdir.Type()&os.ModeSymlink != 0 || !hdir.IsDir() {
						continue
					}
					rootPath := filepath.Join(hashPath, hdir.Name())
					sz, newest := gcDirStats(rootPath)
					if newest.IsZero() || !newest.Before(cutoff) {
						continue
					}
					if !opts.Apply {
						report.ProfileStateRemoved++
						report.ProfileStateReclaimedBytes += sz
						report.ReclaimedBytes += sz
						continue
					}
					if err := os.RemoveAll(rootPath); err != nil {
						report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", rootPath, err))
					} else {
						report.ProfileStateRemoved++
						report.ProfileStateReclaimedBytes += sz
						report.ReclaimedBytes += sz
					}
				}
				if opts.Apply {
					_ = os.Remove(hashPath)
				}
			}
		}
	}

	if opts.IncludePreviews {
		if previewBase := gcPreviewCacheDir(); previewBase != "" {
			if entries, err := os.ReadDir(previewBase); err == nil {
				for _, ent := range entries {
					if ent.Type()&os.ModeSymlink != 0 {
						continue
					}
					full := filepath.Join(previewBase, ent.Name())
					sz, newest := gcDirStats(full)
					if newest.IsZero() || !newest.Before(cutoff) {
						continue
					}
					if !opts.Apply {
						report.PreviewsRemoved++
						report.PreviewsReclaimedBytes += sz
						report.ReclaimedBytes += sz
						continue
					}
					if err := os.RemoveAll(full); err != nil {
						report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", full, err))
					} else {
						report.PreviewsRemoved++
						report.PreviewsReclaimedBytes += sz
						report.ReclaimedBytes += sz
					}
				}
			}
		}
	}
}
