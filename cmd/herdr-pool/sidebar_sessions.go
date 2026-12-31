package main

import (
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
	Harness    string           `json:"harness"`
	Profile    string           `json:"profile"`
	Account    string           `json:"account,omitempty"`
	Model      string           `json:"model,omitempty"`
	ModelLabel string           `json:"model_label,omitempty"`
	Effort     string           `json:"effort,omitempty"`
	Activity   *sidebarActivity `json:"activity,omitempty"`
	Browser    bool             `json:"browser,omitempty"`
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
	entries, err := os.ReadDir(p.SessionsDir)
	if err != nil {
		return result
	}
	exact := make(map[string]SessionMeta)
	fallback := make(map[string]SessionMeta)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		meta, err := loadSessionMeta(p.SessionDir(entry.Name()))
		if err != nil || meta.EndedAt != "" || (meta.RunID != "" && meta.RunID != entry.Name()) {
			continue
		}
		if meta.TerminalID != "" {
			terminal, ok := wanted[meta.TerminalID]
			if ok && sidebarLaunchDelay(meta, terminal) >= 0 && meta.StartedAt > exact[terminal.ID].StartedAt {
				exact[terminal.ID] = meta
			}
		} else if meta.Orchestrator {
			// Older Pool versions did not record terminal IDs. Only correlate
			// an actual orchestrator launch in the same cwd and startup window.
			for _, terminal := range legacy[legacyKey{meta.Harness, meta.Cwd}] {
				if delay := sidebarLaunchDelay(meta, terminal); delay >= 0 && delay <= 30*time.Second &&
					(fallback[terminal.ID].RunID == "" || meta.StartedAt < fallback[terminal.ID].StartedAt) {
					fallback[terminal.ID] = meta
				}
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

func firstSidebarValue(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
