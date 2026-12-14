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
