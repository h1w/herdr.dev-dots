package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

// A resume can reuse a run directory. Match the precise terminal launch
// before waiting, and again in the process that owns the activity.
type activityQuery struct {
	RunID        string  `json:"run_id"`
	StartedAt    string  `json:"started_at"`
	ID           string  `json:"id"`
	CreatedMS    int64   `json:"created_ms"`
	After        *uint64 `json:"after,omitempty"`
	ClientStatus bool    `json:"client_status,omitempty"`
	SummaryOnly  bool    `json:"summary_only,omitempty"`
}

func (q activityQuery) matches(meta SessionMeta) bool {
	return q.ID != "" && q.ID == meta.TerminalID && q.RunID == meta.RunID &&
		q.StartedAt != "" && q.StartedAt == meta.StartedAt &&
		sidebarLaunchDelay(meta, sidebarTerminal{CreatedMS: q.CreatedMS}) >= 0 &&
		meta.EndedAt == "" && onlineOpenCode(meta)
}

// Linux limits sockaddr_un.sun_path to 108 bytes. Resolve the name relative
// to an open session directory even for long home and data directory paths.
func activitySocket(dir *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d/activity.sock", dir.Fd())
}

// Keep this private to the host session directory. The worker's inference
// listener and ephemeral API token provide no access to the monitor.
func (a *activityMonitor) listen(sessionDir string, meta SessionMeta) (func(), error) {
	dir, err := os.Open(sessionDir)
	if err != nil {
		return nil, err
	}
	path := activitySocket(dir)
	// The caller holds the session lock. A killed gateway can leave its socket.
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		dir.Close()
		return nil, err
	}
	done := make(chan struct{})
	stop := func() {
		close(done)
		_ = listener.Close()
		_ = dir.Close()
	}
	if err := os.Chmod(path, 0o600); err != nil {
		stop()
		return nil, err
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(activityRefresh + 2*time.Second))
				var q activityQuery
				if json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&q) != nil || !q.matches(meta) {
					return
				}
				_ = json.NewEncoder(conn).Encode(a.snapshot(q.After, done))
			}()
		}
	}()
	return stop, nil
}

func sessionActivity(p Paths, q activityQuery) activitySnapshot {
	unavailable := activitySnapshot{State: "unavailable"}
	if !validRunID(q.RunID) {
		return unavailable
	}
	path := p.SessionDir(q.RunID)
	meta, err := loadSessionMeta(path)
	if err != nil || !q.matches(meta) {
		return activitySnapshot{State: "ended"}
	}
	if meta.APIActivityProvider == "" {
		return legacyActivity(p, meta, q)
	}
	dir, err := os.Open(path)
	if err != nil {
		return unavailable
	}
	defer dir.Close()
	conn, err := net.DialTimeout("unix", activitySocket(dir), time.Second)
	if err != nil {
		return unavailable
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(activityRefresh + 2*time.Second))
	var snapshot activitySnapshot
	if json.NewEncoder(conn).Encode(q) != nil || json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&snapshot) != nil {
		return unavailable
	}
	// Older live sockets know only the keys present at launch. Explain any
	// additional Space restriction without adding rows the gateway cannot use.
	if snapshot.State == "live" && !snapshot.LiveMembership && meta.APIPoolProvider != "" &&
		meta.APIPoolProvider == meta.APIActivityProvider && meta.SpaceKey != "" {
		if reg, err := loadRegistry(p); err == nil {
			ws := WorkspaceResolution{SpaceKey: meta.SpaceKey, SpaceID: meta.SpaceID, explicitSpace: true}
			snapshot.SpaceExcluded = spaceExcludedPoolKeys(reg, resolveWorkspacePolicy(reg, nil, ws), meta.APIPoolProvider)
		}
	}
	if q.ClientStatus && snapshot.mayHaveClientRetry() {
		snapshot.ClientRetry = readOpenCodeRetry(q, snapshot.NowMS)
	}
	return snapshot
}

// sessionActiveRoute performs a fast local socket probe (summary_only) to fetch
// the currently active or last-used upstream route for a live Global Router
// gateway without loading quota stores or waiting for events.
func sessionActiveRoute(p Paths, meta SessionMeta, terminal sidebarTerminal) *activityRoute {
	if meta.APIActivityProvider == "" || !validRunID(meta.RunID) || meta.TerminalID == "" || meta.StartedAt == "" {
		return nil
	}
	q := activityQuery{
		RunID:       meta.RunID,
		StartedAt:   meta.StartedAt,
		ID:          meta.TerminalID,
		CreatedMS:   terminal.CreatedMS,
		SummaryOnly: true,
	}
	if !q.matches(meta) {
		return nil
	}
	dir, err := os.Open(p.SessionDir(meta.RunID))
	if err != nil {
		return nil
	}
	defer dir.Close()
	conn, err := net.DialTimeout("unix", activitySocket(dir), 150*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(200 * time.Millisecond))
	var snapshot activitySnapshot
	if json.NewEncoder(conn).Encode(q) != nil || json.NewDecoder(io.LimitReader(conn, 1<<18)).Decode(&snapshot) != nil {
		return nil
	}
	if snapshot.State != "live" || snapshot.CurrentRoute == nil {
		return nil
	}
	r := *snapshot.CurrentRoute
	if r.Provider == "" && r.Model == "" && r.Account == "" {
		return nil
	}
	return &r
}

// Older gateways have no event stream. Shared observations under today's Space
// policy are observable, but neither the original exclusions nor the key
// handling a request can be recovered from the launch account.
func legacyActivity(p Paths, meta SessionMeta, q activityQuery) activitySnapshot {
	if q.After != nil {
		time.Sleep(activityRefresh)
		current, err := loadSessionMeta(p.SessionDir(q.RunID))
		if err != nil || !q.matches(current) {
			return activitySnapshot{State: "ended"}
		}
	}
	reg, _ := loadRegistry(p)
	providerID := sidebarPoolProvider(meta, reg)
	if providerID == "" {
		return activitySnapshot{State: "unavailable"}
	}
	now := time.Now()
	s := activitySnapshot{State: "legacy", NowMS: now.UnixMilli(),
		Accounts: []activityAccount{}, Active: []apiEvent{}, Events: []apiEvent{}}
	provider, ok := reg.apiKeyProvider(providerID)
	if !ok || workerAPIModelID(provider, meta.Model) == "" || meta.SpaceKey == "" {
		return s
	}
	ws := WorkspaceResolution{SpaceKey: meta.SpaceKey, SpaceID: meta.SpaceID, explicitSpace: true}
	model := ModelInfoSnap{ID: meta.Model}
	if meta.Effort != "" {
		model.ReasoningLevels = []string{meta.Effort}
	}
	route := newAPIRoute(p, ws, reg, resolveWorkspacePolicy(reg, nil, ws), provider, meta.AccountID, false, nil, model, meta.Effort)
	s.readAccounts(route, now)
	return s
}
