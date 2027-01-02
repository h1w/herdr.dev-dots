package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type sidebarTerminal struct {
	ID           string `json:"id"`
	CreatedMS    int64  `json:"created_ms"`
	Orchestrator string `json:"orchestrator"`
	SpaceID      string `json:"space_id"`
	Cwd          string `json:"cwd"`
}

// Keep this projection separate from session listings, which also contain task
// prompts, paths and other data the sidebar does not need.
type sidebarSession struct {
	Harness     string           `json:"harness"`
	Profile     string           `json:"profile"`
	Account     string           `json:"account,omitempty"`
	Model       string           `json:"model,omitempty"`
	ModelLabel  string           `json:"model_label,omitempty"`
	Effort      string           `json:"effort,omitempty"`
	Activity    *sidebarActivity `json:"activity,omitempty"`
	ActiveRoute *activityRoute   `json:"active_route,omitempty"`
	Browser     bool             `json:"browser,omitempty"`
}

type sidebarActivity struct {
	RunID         string `json:"run_id"`
	StartedAt     string `json:"started_at"`
	Provider      string `json:"provider"`
	Pinned        bool   `json:"pinned"`
	Legacy        bool   `json:"legacy,omitempty"`
	JEV           bool   `json:"jev,omitempty"`
	PreviousModel string `json:"previous_model,omitempty"`
}

func collectSidebarSessions(p Paths, terminals []sidebarTerminal) map[string]sidebarSession {
	result := make(map[string]sidebarSession)
	if len(terminals) == 0 {
		return result
	}
	type legacyKey struct{ harness, cwd string }
	wanted := make(map[string]sidebarTerminal, len(terminals))
	legacy := make(map[legacyKey][]sidebarTerminal)
	for _, terminal := range terminals {
		if terminal.ID == "" {
			continue
		}
		wanted[terminal.ID] = terminal
		if terminal.Orchestrator != "" && terminal.Cwd != "" && terminal.CreatedMS > 0 {
			key := legacyKey{terminal.Orchestrator, filepath.Clean(terminal.Cwd)}
			legacy[key] = append(legacy[key], terminal)
		}
	}
	exact := make(map[string]SessionMeta)
	exactTime := make(map[string]time.Time)
	fallback := make(map[string]SessionMeta)
	fallbackTime := make(map[string]time.Time)

	matchMeta := func(dirName string, meta SessionMeta) {
		if meta.EndedAt != "" || (meta.RunID != "" && meta.RunID != dirName) {
			return
		}
		started, hasTime := parseSidebarTime(meta.StartedAt)
		if meta.TerminalID != "" {
			terminal, ok := wanted[meta.TerminalID]
			if !ok || sidebarLaunchDelay(meta, terminal) < 0 {
				return
			}
			prev, exists := exactTime[terminal.ID]
			if !exists {
				if _, okExact := exact[terminal.ID]; !okExact || (hasTime && !started.Before(prev)) {
					exact[terminal.ID] = meta
					if hasTime {
						exactTime[terminal.ID] = started
					}
				}
			} else if hasTime && started.After(prev) {
				exact[terminal.ID] = meta
				exactTime[terminal.ID] = started
			}
		} else if meta.Orchestrator {
			// Older Pool versions did not record terminal IDs. Only correlate
			// an actual orchestrator launch in the same cwd and startup window.
			for _, terminal := range legacy[legacyKey{meta.Harness, meta.Cwd}] {
				if delay := sidebarLaunchDelay(meta, terminal); delay < 0 || delay > 30*time.Second {
					continue
				}
				prev, exists := fallbackTime[terminal.ID]
				if fallback[terminal.ID].RunID == "" || (!exists && hasTime) || (hasTime && exists && started.Before(prev)) {
					fallback[terminal.ID] = meta
					if hasTime {
						fallbackTime[terminal.ID] = started
					}
				}
			}
		}
	}

	// Fast path: read only active lease files in p.LeasesDir (O(active)) instead
	// of scanning every historical session directory in p.SessionsDir.
	leasesDirExists := false
	if p.LeasesDir != "" {
		if leaseIDs, ok := activeLeaseRunIDs(p); ok {
			leasesDirExists = true
			for _, runID := range leaseIDs {
				if !validRunID(runID) {
					continue
				}
				meta, err := loadSessionMeta(p.SessionDir(runID))
				if err != nil {
					continue
				}
				matchMeta(runID, meta)
			}
		}
	}

	needFallback := !leasesDirExists
	if !needFallback {
		for id, terminal := range wanted {
			if _, ok := exact[id]; ok {
				continue
			}
			if _, ok := fallback[id]; ok {
				continue
			}
			if terminal.Orchestrator != "" && terminal.Cwd != "" && terminal.CreatedMS > 0 {
				needFallback = true
				break
			}
		}
	}

	if needFallback {
		if entries, err := os.ReadDir(p.SessionsDir); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				meta, err := loadSessionMeta(p.SessionDir(entry.Name()))
				if err != nil {
					continue
				}
				matchMeta(entry.Name(), meta)
			}
		}
	}
	reg, _ := loadRegistry(p)
	labels := make(map[string]string, len(reg.Accounts))
	for _, account := range reg.Accounts {
		labels[account.ID] = account.Label
	}
	for id, terminal := range wanted {
		meta, ok := exact[id]
		if !ok {
			meta, ok = fallback[id]
		}
		if !ok {
			continue
		}
		_, profile, found := strings.Cut(meta.Profile, "/")
		if !found {
			profile = meta.Profile
		}
		model, effort := meta.Model, meta.Effort
		if meta.Orchestrator {
			spaceID := firstSidebarValue(meta.SpaceID, terminal.SpaceID)
			root := orchestratorStateRoot(p, spaceID, meta.SpaceKey, meta.Harness)
			if meta.Profile == "orchestrator/"+meta.Harness {
				profile = "Orchestrator"
			} else if harness, name, err := parseProfileID(meta.Profile); err == nil && harness == meta.Harness {
				profile = name
				root = orchestratorProfileStateRoot(p, spaceID, meta.SpaceKey, meta.Harness, name)
			}
			if model == "" || effort == "" {
				savedModel, savedEffort := readOrchestratorModelDefaults(root, meta.Harness)
				if meta.Harness == "opencode" && savedModel == "" {
					savedModel, savedEffort = readOpencodeProfileModel(filepath.Join(p.SessionDir(meta.RunID), "state", "opencode-cfg"))
				}
				model = firstSidebarValue(model, savedModel)
				effort = firstSidebarValue(effort, savedEffort)
			}
		}
		row := sidebarSession{
			Harness: meta.Harness, Profile: profile, Account: firstSidebarValue(labels[meta.AccountID], meta.AccountID),
			Model: model, Effort: effort,
			Browser: meta.TerminalID == id && activityTerminalID.MatchString(meta.TerminalID) &&
				browserSessionEligible(p, meta, terminal.SpaceID) &&
				browserInstalled() && sessionLeaseActive(p, meta),
		}
		providerID := sidebarPoolProvider(meta, reg)
		if gatewayID := firstSidebarValue(meta.APIActivityProvider, providerID); gatewayID != "" &&
			meta.TerminalID == id && validRunID(meta.RunID) && onlineOpenCode(meta) {
			provider, _ := reg.apiKeyProvider(gatewayID)
			row.Activity = &sidebarActivity{
				RunID: meta.RunID, StartedAt: meta.StartedAt,
				Provider: firstSidebarValue(provider.Label, "API provider"),
				Pinned:   providerID == "", Legacy: meta.APIActivityProvider == "",
				JEV: meta.JevSelected, PreviousModel: previousActivityModel(p, meta),
			}
		}
		switch providerID {
		case "":
			// A pinned key or an ordinary account keeps its launch label.
		case googleStudioKeys.ID:
			row.Account = "gai-pool"
		case openRouterKeys.ID:
			row.Account = "or-pool"
		case globalRouterProviderID:
			row.Account = "Global Router"
			slug := strings.TrimPrefix(model, globalRouterProviderID+"/")
			row.ModelLabel = slug
			if cfg, cfgErr := loadGlobalRouterConfig(p); cfgErr == nil {
				if grModel, _, ok := findGlobalRouterModel(cfg, slug); ok && strings.TrimSpace(grModel.Name) != "" {
					row.ModelLabel = strings.TrimSpace(grModel.Name)
				}
			}
			if row.Activity != nil {
				row.Activity.Provider = "Global Router"
			}
			if activeRoute := sessionActiveRoute(p, meta, terminal); activeRoute != nil {
				if activeRoute.Account != "" {
					if lbl := strings.TrimSpace(labels[activeRoute.Account]); lbl != "" {
						activeRoute.Account = lbl
					}
				}
				row.ActiveRoute = activeRoute
			}
		default:
			// A provider may have been removed since launch. Never display
			// an unrecognized marker or a generated registration ID as its name.
			row.Account = "API pool"
			if provider, ok := reg.apiKeyProvider(providerID); ok {
				row.Account = provider.Label + " pool"
				row.ModelLabel = workerAPIModelID(provider, model)
			}
		}
		result[id] = row
	}
	return result
}

// Only an explicit handoff can link a change of model to this worker. A
// different key serving another attempt uses the same fixed session model.
func previousActivityModel(p Paths, meta SessionMeta) string {
	if !validRunID(meta.ParentRunID) || meta.Orchestrator || meta.Cwd == "" || meta.SpaceKey == "" {
		return ""
	}
	parent, err := loadSessionMeta(p.SessionDir(meta.ParentRunID))
	if err != nil || !validHistoryMeta(meta.ParentRunID, parent) || parent.Cwd != meta.Cwd ||
		!sameWorkerSpace(parent, meta) || parent.Model == meta.Model {
		return ""
	}
	return historyPlainText(parent.Model, 256)
}

func onlineOpenCode(meta SessionMeta) bool {
	return !meta.EditProfile && meta.Harness == "opencode" &&
		(meta.NetworkMode == NetModeHost || meta.NetworkMode == NetModeIsolated)
}

// The launch marker records routing independently of subsequent account edits.
// Before this marker existed, only JEV workers unambiguously used Auto.
func sidebarPoolProvider(meta SessionMeta, reg Registry) string {
	if !onlineOpenCode(meta) {
		return ""
	}
	if meta.APIPoolProvider != "" || meta.APIActivityProvider != "" {
		return meta.APIPoolProvider
	}
	if meta.Orchestrator || !meta.JevSelected {
		return ""
	}
	if meta.GoogleRouter {
		return googleStudioKeys.ID
	}
	// Older compatible gateways have no dedicated flag. Require an exact
	// registered account and a model in the same provider's namespace.
	for _, account := range reg.OpenCodeAPIAccounts {
		if account.ID != meta.AccountID {
			continue
		}
		provider, ok := reg.apiKeyProvider(account.Provider)
		if ok && provider.ID != googleStudioKeys.ID && workerAPIModelID(provider, meta.Model) != "" {
			return provider.ID
		}
		break
	}
	return ""
}

func sidebarLaunchDelay(meta SessionMeta, terminal sidebarTerminal) time.Duration {
	if terminal.CreatedMS <= 0 {
		return 0
	}
	started, err := time.Parse(time.RFC3339, meta.StartedAt)
	if err != nil {
		return -1
	}
	// Session timestamps have second precision, unlike terminal timestamps.
	return started.Sub(time.UnixMilli(terminal.CreatedMS).Truncate(time.Second))
}

func parseSidebarTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// activeLeaseRunIDs reads active lease files without modifying or pruning them.
// The second return value is false if p.LeasesDir cannot be read (e.g. unset in tests).
func activeLeaseRunIDs(p Paths) ([]string, bool) {
	entries, err := os.ReadDir(p.LeasesDir)
	if err != nil || len(entries) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(entries))
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		full := filepath.Join(p.LeasesDir, e.Name())
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		var disk leaseFileEntry
		err = json.NewDecoder(io.LimitReader(f, 32768)).Decode(&disk)
		active := false
		if err == nil {
			if disk.LeaseLock {
				active = leaseFileLocked(f)
			} else {
				active = legacyLeaseActive(disk.PID)
			}
		}
		_ = f.Close()
		if !active {
			continue
		}
		runID := firstSidebarValue(disk.RunID, strings.TrimSuffix(e.Name(), ".json"))
		if runID == "" {
			continue
		}
		if _, dup := seen[runID]; dup {
			continue
		}
		seen[runID] = struct{}{}
		ids = append(ids, runID)
	}
	return ids, true
}

func firstSidebarValue(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
