package main

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
)

const (
	activityHistory = 96
	activityRefresh = 3 * time.Second
)

// Activity lives only in the gateway process. Keep a request's current attempt
// separate from history: even a long stream can outlive the whole event buffer.
type activityMonitor struct {
	route apiRoute

	mu      sync.Mutex
	changed chan struct{}
	active  map[uint64]apiEvent
	summary activitySnapshot
}

type activitySnapshot struct {
	State            string            `json:"state"`
	Revision         uint64            `json:"revision"`
	NowMS            int64             `json:"now_ms"`
	Requests         uint64            `json:"requests"`
	Attempts         uint64            `json:"attempts"`
	Retries          uint64            `json:"retries"`
	Errors           uint64            `json:"errors"`
	Blocked          uint64            `json:"blocked"`
	Active           []apiEvent        `json:"active"`
	Events           []apiEvent        `json:"events"`
	Accounts         []activityAccount `json:"accounts"`
	CurrentRoute     *activityRoute    `json:"current_route,omitempty"`
	SharedPause      *activityPause    `json:"shared_pause,omitempty"`
	JEVPausedUntilMS int64             `json:"jev_paused_until_ms,omitempty"`
	ClientRetry      *activityRetry    `json:"client_retry,omitempty"`

	// This gateway recomputes pool membership for each snapshot. Its absence
	// identifies a live socket owned by a pre-membership gateway.
	LiveMembership bool `json:"live_membership,omitempty"`
	SpaceExcluded  int  `json:"space_excluded,omitempty"`

	// Report the serving process's own deadlines. A newer CLI reading an
	// older live socket must not substitute its own retry policy.
	ConnectTimeoutMS int64 `json:"connect_timeout_ms,omitempty"`
	InitialTimeoutMS int64 `json:"initial_timeout_ms,omitempty"`
	AttemptTimeoutMS int64 `json:"attempt_timeout_ms,omitempty"`
}

type activityRoute struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Account  string `json:"account,omitempty"`
	State    string `json:"state,omitempty"`
}

type activityPause struct {
	Status  int   `json:"status"`
	UntilMS int64 `json:"until_ms"`
}

type activityAccount struct {
	ID      string         `json:"id"`
	Label   string         `json:"label"`
	Reason  string         `json:"reason,omitempty"`
	UntilMS int64          `json:"until_ms,omitempty"`
	Usage   *activityUsage `json:"usage,omitempty"`
}

// Google counts are shared by project. Never expose the project alias or
// other accounts in the group. A missing observed limit stays unknown.
type activityUsage struct {
	RPM      int64 `json:"rpm"`
	RPD      int64 `json:"rpd"`
	RPDLimit int64 `json:"rpd_limit,omitempty"`
}

func newActivityMonitor(route apiRoute) *activityMonitor {
	g := apiGateway{route: route}
	var attempt int64
	if route.provider.ID == googleStudioKeys.ID {
		attempt = g.initialResponseTimeout().Milliseconds()
	}
	return &activityMonitor{
		route: route, active: make(map[uint64]apiEvent),
		summary: activitySnapshot{
			State: "live", Events: make([]apiEvent, 0, activityHistory),
			LiveMembership:   true,
			ConnectTimeoutMS: apiConnectTimeout.Milliseconds(),
			InitialTimeoutMS: g.responseBudget().Milliseconds(),
			AttemptTimeoutMS: attempt,
		},
	}
}

// record runs on the request path. It never waits on the UI, disk or network.
func (a *activityMonitor) record(event apiEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.summary
	s.Revision++
	s.Requests = max(s.Requests, event.Request)
	switch event.Kind {
	case "attempt", "streaming":
		a.active[event.Request] = event
		if event.Kind == "attempt" {
			s.Attempts++
			if event.Attempt > 1 {
				s.Retries++
			}
		}
	default:
		delete(a.active, event.Request)
		if event.Kind == "error" {
			s.Errors++
		} else if event.Kind == "blocked" && event.Attempt == 0 {
			// A client that retries during a pause can receive many local
			// refusals without a single new provider failure.
			s.Blocked++
		}
	}
	if len(s.Events) == activityHistory {
		copy(s.Events, s.Events[1:])
		s.Events = s.Events[:activityHistory-1]
	}
	s.Events = append(s.Events, event)
	if a.changed != nil {
		close(a.changed)
		a.changed = nil
	}
}

// Subscribe under the same lock as the revision check. The timeout refreshes
// cooldowns shared with other gateways even while this agent is idle.
func (a *activityMonitor) snapshot(after *uint64, done <-chan struct{}) activitySnapshot {
	a.mu.Lock()
	if after != nil && *after == a.summary.Revision {
		if a.changed == nil {
			a.changed = make(chan struct{})
		}
		changed := a.changed
		a.mu.Unlock()
		select {
		case <-done:
			return activitySnapshot{State: "ended"}
		case <-changed:
		case <-time.After(activityRefresh):
		}
		a.mu.Lock()
	}
	s := a.summary
	s.Events = slices.Clone(s.Events)
	s.Active = make([]apiEvent, 0, len(a.active))
	for _, current := range a.active {
		s.Active = append(s.Active, current)
	}
	a.mu.Unlock()
	slices.SortFunc(s.Active, func(x, y apiEvent) int {
		return cmp.Compare(y.Request, x.Request)
	})
	s.readAccounts(a.route, time.Now())
	return s
}

// Refresh current membership and cooldowns without reserving a key or rotating
// the pool. Use the same Space policy snapshot as the gateway.
func (s *activitySnapshot) readAccounts(route apiRoute, now time.Time) {
	s.NowMS = now.UnixMilli()
	s.SharedPause = nil
	s.JEVPausedUntilMS = 0
	ids, creds, excluded, err := route.resolveCredentials()
	s.SpaceExcluded = excluded
	model := workerAPIModelID(route.provider, route.model.ID)
	var google geminiquota.Snapshot
	var usage map[string][]geminiquota.Report
	compatible, readErr := (apipool.Store{DataDir: route.paths.DataDir}).Load()
	if route.provider.ID == googleStudioKeys.ID {
		var quotaErr error
		google, quotaErr = (geminiquota.Store{DataDir: route.paths.DataDir}).Load()
		readErr = errors.Join(readErr, quotaErr)
		keys := make([]geminiquota.Key, 0, len(ids))
		for _, id := range ids {
			keys = append(keys, geminiquota.Key{ID: id, Project: creds[id].project})
		}
		usage = google.ByAccount(keys, now)
		// An individual project can have a longer Retry-After than a
		// model-wide outage. Show the two deadlines independently.
		if until := google.Availability[model].Until; readErr == nil && len(ids) != 0 && until.After(now) {
			s.SharedPause = &activityPause{Status: http.StatusServiceUnavailable, UntilMS: until.UnixMilli()}
		}
		if until := google.RoutingPauseUntil(model); readErr == nil && len(ids) != 0 && until.After(now) {
			s.JEVPausedUntilMS = until.UnixMilli()
		}
	} else {
		if block := compatible.Blocked(route.provider.ID, "", model, now); readErr == nil && len(ids) != 0 && block.Shared {
			s.SharedPause = &activityPause{Status: block.Status, UntilMS: block.Until.UnixMilli()}
		}
	}
	// A successful credential refresh is the current eligible membership. Keep
	// the launch grant only when refresh itself fails, and mark every such row
	// unavailable rather than implying it remains ready.
	accountIDs := ids
	if err != nil {
		accountIDs = route.allowed
	}
	s.Accounts = make([]activityAccount, 0, len(accountIDs))
	for _, id := range accountIDs {
		cred := creds[id]
		row := activityAccount{ID: id, Label: firstSidebarValue(historyPlainText(cred.label, 128), id)}
		switch {
		case err != nil:
			row.Reason = "Route unavailable"
		case readErr != nil:
			row.Reason = "Quota state unavailable"
		case route.provider.ID == googleStudioKeys.ID:
			for _, report := range usage[id] {
				if report.Model == model {
					row.Usage = &activityUsage{RPM: report.Local["rpm"], RPD: report.Local["rpd"], RPDLimit: report.Limits["rpd"]}
					break
				}
			}
			block := googleKeyCooldown(google, compatible, geminiquota.Key{ID: id, Project: cred.project}, model, now)
			if !block.until.IsZero() {
				row.UntilMS, row.Reason = block.until.UnixMilli(), block.reason
			}
		default:
			block := compatible.Blocked(route.provider.ID, id, model, now)
			if !block.Until.IsZero() {
				row.UntilMS, row.Reason = block.Until.UnixMilli(), block.Reason()
			}
		}
		s.Accounts = append(s.Accounts, row)
	}
}
