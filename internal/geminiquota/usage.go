package geminiquota

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// A project bucket covers aggregate limits. Each model also gets a separate
// bucket so e.g. a daily limit on Hydrogen leaves other models usable.
func scopes(key Key, model string) [2]string {
	root := key.scope()
	return [2]string{root, root + "/" + strings.TrimPrefix(model, "google/")}
}

// Observations are hints about future budgets. They can change with the
// project's billing tier. Never make a zero allowance a permanent ban.
const limitLifetime = 7 * 24 * time.Hour

func (b *bucket) expire(now time.Time) bool {
	b.Recent = slices.DeleteFunc(b.Recent, func(u usage) bool { return u.Second+61 <= now.Unix() })
	for window, l := range b.Limits {
		if !now.Before(l.Until) && (l.Value <= 0 || !now.Before(l.Seen.Add(limitLifetime))) {
			delete(b.Limits, window)
		}
	}
	if b.DayEnd <= now.Unix() {
		b.Requests, b.Tokens = 0, 0
		return len(b.Recent) == 0 && len(b.Limits) == 0
	}
	return false
}

func (b *bucket) add(at time.Time, requests, tokens int64) {
	end := defaultUntil(at, "rpd").Unix()
	if at.Unix() >= b.DayEnd {
		b.DayEnd = end
		b.Requests, b.Tokens = 0, 0
	}
	if end == b.DayEnd {
		b.Requests += requests
		b.Tokens += tokens
	}
	// Streams finish out of order. Keep the rolling window in request order
	// so retryTime can find the exact second that frees up the next slot.
	sec := at.Unix()
	i, found := slices.BinarySearchFunc(b.Recent, sec, func(u usage, t int64) int { return cmp.Compare(u.Second, t) })
	if found {
		b.Recent[i].Requests += requests
		b.Recent[i].Tokens += tokens
		return
	}
	b.Recent = slices.Insert(b.Recent, i, usage{sec, requests, tokens})
}

func (b *bucket) retryTime(window string, l observation, now time.Time) time.Time {
	if now.Before(l.Until) {
		return l.Until
	}
	if l.Value <= 0 || !now.Before(l.Seen.Add(limitLifetime)) {
		return time.Time{}
	}
	switch window {
	case "rpd", "tpd":
		if (window == "rpd" && b.Requests >= l.Value) || (window == "tpd" && b.Tokens >= l.Value) {
			return time.Unix(b.DayEnd, 0)
		}
	case "rpm", "tpm":
		// Once the provider's explicit delay elapses, count only the
		// subsequent requests in this rolling window.
		var total int64
		for i := len(b.Recent) - 1; i >= 0; i-- {
			u := b.Recent[i]
			if u.Second+61 <= now.Unix() || u.Second < l.Until.Unix() {
				continue
			}
			if window == "rpm" {
				total += u.Requests
			} else {
				total += u.Tokens
			}
			if total >= l.Value {
				return time.Unix(u.Second+61, 0)
			}
		}
	}
	return time.Time{}
}

// Blocked returns the latest reset of all binding limits for one candidate.
// A zero Until means that we have no evidence of exhaustion.
func (s Snapshot) Blocked(key Key, model string, now time.Time) Violation {
	var result Violation
	if end := s.Availability[strings.TrimPrefix(model, "google/")].Until; end.After(now) {
		result = Violation{Window: "unavailable", Limit: -1, Until: end}
	}
	for i, id := range scopes(key, model) {
		b := s.Buckets[id]
		if b == nil {
			continue
		}
		for window, l := range b.Limits {
			until := b.retryTime(window, l, now)
			if until.After(now) && until.After(result.Until) {
				result = Violation{Window: window, Limit: l.Value, Until: until, ProjectWide: i == 0, FreeTier: l.Free}
			}
		}
	}
	return result
}

func (s *Snapshot) ensure(id string) *bucket {
	if s.Buckets[id] == nil {
		s.Buckets[id] = &bucket{}
	}
	return s.Buckets[id]
}

// Reserve chooses the least recently used eligible project, then the least
// recently used key in it. The check, rotation and counters are atomic across
// workers. No key means all candidates are blocked until the earliest reset.
func (store Store) Reserve(keys []Key, model string, now time.Time) (Key, Violation, error) {
	return store.ReserveContext(context.Background(), keys, model, now)
}

// ReserveContext cancels a pending reservation with its request.
func (store Store) ReserveContext(ctx context.Context, keys []Key, model string, now time.Time) (Key, Violation, error) {
	var chosen Key
	var blocked Violation
	if len(keys) == 0 || model == "" {
		return chosen, blocked, errors.New("no Gemini route")
	}
	err := store.updateContext(ctx, now, func(s *Snapshot) bool {
		var oldest, oldestKey uint64
		for _, k := range keys {
			if !k.valid() {
				continue
			}
			if v := s.Blocked(k, model, now); !v.Until.IsZero() {
				if blocked.Until.IsZero() || v.Until.Before(blocked.Until) {
					blocked = v
				}
				continue
			}
			var group, key uint64
			if b := s.Buckets[k.scope()]; b != nil {
				group, key = b.LastUsed, b.ByKey[k.ID]
			}
			if chosen.ID == "" || group < oldest || group == oldest && key < oldestKey {
				chosen, oldest, oldestKey = k, group, key
			}
		}
		if chosen.ID == "" {
			return false
		}
		s.Sequence++
		for i, scope := range scopes(chosen, model) {
			b := s.ensure(scope)
			b.add(now, 1, 0)
			if i == 0 {
				b.LastUsed = s.Sequence
				if b.ByKey == nil {
					b.ByKey = make(map[string]uint64)
				}
				b.ByKey[chosen.ID] = s.Sequence
			}
		}
		blocked = Violation{}
		return true
	})
	if err == nil && blocked.Until.IsZero() && chosen.ID == "" {
		err = errors.New("no valid Gemini quota group")
	}
	return chosen, blocked, err
}

// Observe records provider errors even when the caller disconnects during
// the response. A concurrent shorter delay cannot reopen an exhausted window.
func (store Store) Observe(key Key, model string, at time.Time, violations []Violation) error {
	if !key.valid() || model == "" {
		return errors.New("invalid Gemini quota group")
	}
	return store.update(at, func(s *Snapshot) bool {
		ids := scopes(key, model)
		for _, v := range violations {
			id := ids[1]
			if v.ProjectWide {
				id = ids[0]
			}
			b := s.ensure(id)
			if b.Limits == nil {
				b.Limits = make(map[string]observation)
			}
			prev := b.Limits[v.Window]
			l := observation{v.Limit, v.Until.UTC(), at.UTC(), v.FreeTier}
			if prev.Seen.After(at) {
				l = prev
			}
			if prev.Until.After(l.Until) {
				l.Until = prev.Until
			}
			if v.Until.After(l.Until) {
				l.Until = v.Until.UTC()
			}
			b.Limits[v.Window] = l
		}
		return len(violations) > 0
	})
}

func (store Store) AddTokens(key Key, model string, at time.Time, tokens int64) error {
	if tokens <= 0 {
		return nil
	}
	return store.update(at, func(s *Snapshot) bool {
		for _, id := range scopes(key, model) {
			s.ensure(id).add(at, 0, tokens)
		}
		return true
	})
}
