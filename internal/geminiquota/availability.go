package geminiquota

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

// Keep 503s separate from budget observations. A single project's failure
// isn't evidence that other projects can't use this model. Escalate only
// after two independent projects fail without an intervening success.
type outage struct {
	Project string    `json:"project"`
	Seen    time.Time `json:"seen"`
	Seconds int       `json:"backoff_seconds"`
	Until   time.Time `json:"model_until"`
}

const outageLifetime = 3 * time.Minute

// Keep this independent of successful requests. OpenCode can generate a
// title successfully just after the main request failed on several projects.
const routingPause = 5 * time.Minute

// Older gateways and Hindsight rewrite this store, dropping unknown fields.
// The existing bucket format survives their updates and expires automatically.
// A routing scope never matches the project: or account: scopes used by
// Blocked, Reserve and Reports.
const routingPrefix = "jev/"

func (s Snapshot) RoutingPauseUntil(model string) time.Time {
	if b := s.Buckets[routingPrefix+strings.TrimPrefix(model, "google/")]; b != nil {
		return b.Limits["unavailable"].Until
	}
	return time.Time{}
}

// RoutingPauses returns model IDs and deadlines for new JEV selections only.
func (s Snapshot) RoutingPauses(now time.Time) map[string]time.Time {
	var out map[string]time.Time
	for id, b := range s.Buckets {
		model, ok := strings.CutPrefix(id, routingPrefix)
		if !ok || model == "" || b == nil {
			continue
		}
		if until := b.Limits["unavailable"].Until; until.After(now) {
			if out == nil {
				out = make(map[string]time.Time)
			}
			out[model] = until
		}
	}
	return out
}

// ObserveRoutingFailure is called once when a request failed before output.
// Only independent projects corroborate an outage. Keep the specific keys
// and project aliases out of the routing hint.
func (s Store) ObserveRoutingFailure(model string, at time.Time, failed []Key) (time.Time, error) {
	model = strings.TrimPrefix(model, "google/")
	if model == "" {
		return time.Time{}, errors.New("missing Gemini model")
	}
	if !MultipleProjects(failed) {
		return time.Time{}, nil
	}
	until := at.UTC().Add(routingPause)
	err := s.update(at, func(state *Snapshot) bool {
		b := state.ensure(routingPrefix + model)
		if prev := b.Limits["unavailable"].Until; !until.After(prev) {
			until = prev
			return false
		}
		b.Limits = map[string]observation{"unavailable": {Value: -1, Seen: at.UTC(), Until: until}}
		return true
	})
	if err != nil {
		return time.Time{}, err
	}
	return until, nil
}

// MultipleProjects checks distinct quota scopes, ignoring invalid keys.
func MultipleProjects(keys []Key) bool {
	var first string
	for _, k := range keys {
		if !k.valid() {
			continue
		}
		if first == "" {
			first = k.scope()
		} else if first != k.scope() {
			return true
		}
	}
	return false
}

func (s Store) ObserveUnavailable(key Key, model string, at time.Time, header http.Header, body []byte) (Violation, error) {
	model = strings.TrimPrefix(model, "google/")
	if !key.valid() || model == "" {
		return Violation{}, errors.New("invalid Gemini availability scope")
	}
	at = at.UTC()
	_, hint := parseProviderError(at, header, body)
	var result Violation
	err := s.update(at, func(state *Snapshot) bool {
		if state.Availability == nil {
			state.Availability = make(map[string]outage)
		}
		prev := state.Availability[model]
		delay := min(120, max(5, 2*prev.Seconds))
		if prev.Seen.After(at) {
			at = prev.Seen
		}
		next := outage{Project: key.scope(), Seen: at, Seconds: delay}
		if !prev.Until.IsZero() || (prev.Project != "" && prev.Project != next.Project) {
			next.Until = at.Add(time.Duration(delay) * time.Second)
		}
		state.Availability[model] = next

		// Respect a longer provider deadline on the affected project only.
		until := at.Add(max(hint, time.Duration(delay)*time.Second))
		b := state.ensure(scopes(key, model)[1])
		if b.Limits == nil {
			b.Limits = make(map[string]observation)
		}
		if until.After(b.Limits["unavailable"].Until) {
			b.Limits["unavailable"] = observation{Value: -1, Until: until, Seen: at}
		}
		result = Violation{Window: "unavailable", Limit: -1, Until: b.Limits["unavailable"].Until}
		return true
	})
	return result, err
}

// Success clears only the failure streak. Never erase any project's
// explicit Retry-After or an independently observed quota.
func (s Store) markAvailable(model string, at time.Time) {
	model = strings.TrimPrefix(model, "google/")
	_ = s.update(at, func(state *Snapshot) bool {
		if last, ok := state.Availability[model]; ok && !last.Seen.After(at) {
			delete(state.Availability, model)
			return true
		}
		return false
	})
}

// ModelPauses is safe to show in the admin report without local project names.
func (s Snapshot) ModelPauses(at time.Time) map[string]string {
	var pauses map[string]string
	for model, failure := range s.Availability {
		if failure.Until.After(at) {
			if pauses == nil {
				pauses = map[string]string{}
			}
			pauses[model] = ResetTime(failure.Until)
		}
	}
	return pauses
}
