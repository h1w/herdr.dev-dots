package geminiquota

import (
	"slices"
	"strings"
	"time"
)

// ResetTime rounds up so clients never retry before a fractional delay ends.
func ResetTime(until time.Time) string {
	return until.UTC().Add(time.Second - time.Nanosecond).Truncate(time.Second).Format(time.RFC3339)
}

// Report separates locally observed activity from limits actually returned
// by Google. Another application can consume a project's quota independently.
type Report struct {
	Accounts []string         `json:"account_ids,omitempty"`
	Model    string           `json:"model,omitempty"` // empty for the whole project's aggregate
	Local    map[string]int64 `json:"local_usage"`
	Limits   map[string]int64 `json:"observed_limits,omitempty"`
	Reset    string           `json:"reset_time,omitempty"`
	Reason   string           `json:"reason,omitempty"`
}

// ByAccount returns the same project statistics without revealing which
// other accounts are in a group. It is intended for per-key status views.
func (s Snapshot) ByAccount(keys []Key, now time.Time) map[string][]Report {
	out := make(map[string][]Report)
	for _, report := range s.Reports(keys, now) {
		ids := report.Accounts
		report.Accounts = nil
		for _, id := range ids {
			out[id] = append(out[id], report)
		}
	}
	return out
}

func (s Snapshot) Reports(keys []Key, now time.Time) []Report {
	groups := make(map[string][]string)
	for _, k := range keys {
		groups[k.scope()] = append(groups[k.scope()], k.ID)
	}
	out := []Report{}
	for id, b := range s.Buckets {
		scope, model, _ := strings.Cut(id, "/")
		if b == nil || len(groups[scope]) == 0 {
			continue
		}
		r := Report{Accounts: groups[scope], Model: model, Local: map[string]int64{}, Limits: map[string]int64{}}
		if b.DayEnd > now.Unix() {
			r.Local["rpd"], r.Local["tpd"] = b.Requests, b.Tokens
		}
		for _, u := range b.Recent {
			if u.Second+61 > now.Unix() {
				r.Local["rpm"] += u.Requests
				r.Local["tpm"] += u.Tokens
			}
		}
		var latest time.Time
		for window, l := range b.Limits {
			if l.Value >= 0 && (now.Before(l.Until) || l.Value > 0 && now.Before(l.Seen.Add(limitLifetime))) {
				r.Limits[window] = l.Value
			}
			if end := b.retryTime(window, l, now); end.After(now) && end.After(latest) {
				latest = end
				r.Reset = ResetTime(end)
				r.Reason = Violation{Window: window, Limit: l.Value, FreeTier: l.Free, ProjectWide: model == ""}.Reason()
			}
		}
		if len(r.Local) > 0 || len(r.Limits) > 0 || r.Reset != "" {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b Report) int {
		if a.Accounts[0] != b.Accounts[0] {
			return strings.Compare(a.Accounts[0], b.Accounts[0])
		}
		return strings.Compare(a.Model, b.Model)
	})
	return out
}
