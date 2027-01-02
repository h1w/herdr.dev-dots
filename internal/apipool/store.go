// Package apipool stores provider cooldowns shared by local Pool processes.
// It contains only provider, model, and account identifiers plus deadlines;
// credentials and request or response bodies are never accepted here.
package apipool

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	default429  = time.Minute
	default503  = 30 * time.Second
	maxLifetime = 30 * 24 * time.Hour
)

// Store persists shared provider cooldown state in DataDir/quotas.
type Store struct {
	DataDir string
}

// Block describes why a provider/model/account is temporarily unavailable.
type Block struct {
	Until  time.Time `json:"until"`
	Status int       `json:"status"`
	Shared bool      `json:"shared,omitempty"`
}

// Reason returns a stable, sanitized description that contains no provider,
// account, model, or upstream header values.
func (b Block) Reason() string {
	if b.Until.IsZero() {
		return ""
	}
	switch b.Status {
	case http.StatusTooManyRequests:
		if b.Shared {
			return "shared provider rate limit (429)"
		}
		return "provider rate limit (429)"
	case http.StatusServiceUnavailable:
		if b.Shared {
			return "shared provider temporarily unavailable (503)"
		}
		return "provider temporarily unavailable (503)"
	case http.StatusUnauthorized:
		return "provider authentication failed (401)"
	case http.StatusPaymentRequired:
		return "provider billing denied the request (402)"
	case http.StatusForbidden:
		return "provider access denied (403)"
	case http.StatusRequestTimeout:
		return "provider request timed out (408)"
	case http.StatusBadGateway:
		return "provider connection failed (502)"
	case http.StatusGatewayTimeout:
		return "provider response timed out (504)"
	case http.StatusNotFound, http.StatusGone, http.StatusBadRequest:
		return "provider removed or rejected model (" + strconv.Itoa(b.Status) + ")"
	default:
		return "provider temporarily unavailable (" + strconv.Itoa(b.Status) + ")"
	}
}

type cooldown struct {
	Until  time.Time `json:"until"`
	Status int       `json:"status"`
}

type accountState struct {
	LastUsed map[string]int64    `json:"last_used,omitempty"`
	Models   map[string]cooldown `json:"models,omitempty"`
	// Older gateways validate Models as 429 or 503 only. A separate field
	// keeps their quota files readable during a rolling upgrade.
	Failures map[string]cooldown `json:"failures,omitempty"`
}

type providerState struct {
	Accounts      map[string]*accountState `json:"accounts,omitempty"`
	Models        map[string]cooldown      `json:"models,omitempty"`
	ModelFailures map[string]cooldown      `json:"model_failures,omitempty"`
	Free          *cooldown                `json:"free,omitempty"`
}

type diskState struct {
	Version   int                       `json:"version"`
	Providers map[string]*providerState `json:"providers"`
}

// Snapshot is an immutable view returned by Load. Its fields are private so
// callers cannot mutate the in-memory snapshot through a map reference.
type Snapshot struct {
	providers map[string]*providerState
}

func (s Store) dir() string  { return filepath.Join(s.DataDir, "quotas") }
func (s Store) path() string { return filepath.Join(s.dir(), "openai-compatible.json") }

// Load reads a consistent snapshot without taking a write lock. Writers use
// atomic rename, so readers see either the old complete file or the new one.
func (s Store) Load() (Snapshot, error) {
	if s.DataDir == "" {
		return Snapshot{providers: make(map[string]*providerState)}, nil
	}
	state, err := readState(s.path())
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{providers: state.Providers}, nil
}

// Blocked returns the strongest active block for a provider/account/model.
func (s Snapshot) Blocked(provider, account, model string, now time.Time) Block {
	ps := s.providers[provider]
	if ps == nil {
		return Block{}
	}
	return lookupBlock(ps, ps.Accounts[account], model, now)
}

// Reserve atomically records use of the least-recently-used unblocked account
// for this provider/model. When all accounts are blocked it returns no ID and
// the earliest deadline, allowing the caller to wait or fail over.
func (s Store) Reserve(provider string, ids []string, model string, at time.Time) (string, Block, error) {
	return s.ReserveUntried(provider, ids, model, at, nil)
}

// ReserveUntried limits a single request to one pass. Include previously
// attempted keys when computing the earliest reset from the latest state.
func (s Store) ReserveUntried(provider string, ids []string, model string, at time.Time, tried map[string]bool) (string, Block, error) {
	return s.ReserveUntriedContext(context.Background(), provider, ids, model, at, tried)
}

// ReserveUntriedContext cancels a pending reservation with its request.
func (s Store) ReserveUntriedContext(ctx context.Context, provider string, ids []string, model string, at time.Time, tried map[string]bool) (string, Block, error) {
	if err := validScope(provider, model); err != nil {
		return "", Block{}, err
	}
	for _, id := range ids {
		if err := validIdentifier(id); err != nil {
			return "", Block{}, err
		}
	}
	selected := ""
	var blocked Block
	err := s.updateContext(ctx, at, func(state *diskState) bool {
		ps := ensureProvider(state, provider)
		var bestUse int64
		var latestUse int64
		for _, a := range ps.Accounts {
			if used := a.LastUsed[model]; used > latestUse {
				latestUse = used
			}
		}
		for _, id := range ids {
			a := ensureAccount(ps, id)
			b := lookupBlock(ps, a, model, at)
			if !b.Until.IsZero() {
				if blocked.Until.IsZero() || b.Until.Before(blocked.Until) {
					blocked = b
				}
				continue
			}
			if tried[id] {
				continue
			}
			used := a.LastUsed[model]
			if selected == "" || used < bestUse {
				selected, bestUse = id, used
			}
		}
		if selected == "" {
			return false
		}
		a := ensureAccount(ps, selected)
		if a.LastUsed == nil {
			a.LastUsed = make(map[string]int64)
		}
		usedAt := at.UnixNano()
		if latestUse >= usedAt {
			usedAt = latestUse + 1
		}
		a.LastUsed[model] = usedAt
		blocked = Block{}
		return true
	})
	return selected, blocked, err
}

// IsKeyFailure identifies failures that can move an unanswered request to
// another key. Rate limits have their own provider-specific quota logic.
func IsKeyFailure(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusPaymentRequired ||
		status == http.StatusForbidden || status == http.StatusRequestTimeout ||
		(status >= 500 && status <= 599)
}

// IsModelUnavailableStatus identifies provider-level HTTP statuses indicating
// a configured model was removed, deprecated, or rejected by that provider.
func IsModelUnavailableStatus(status int) bool {
	return status == http.StatusNotFound || status == http.StatusGone || status == http.StatusBadRequest
}

// ObserveModelUnavailable pauses a (provider, model) route across all keys on
// that provider for ttl so multi-provider gateways immediately fail over to
// healthy sibling providers instead of repeating 404/410 requests.
func (s Store) ObserveModelUnavailable(provider, model string, at time.Time, status int, ttl time.Duration) (Block, error) {
	if err := validScope(provider, model); err != nil {
		return Block{}, err
	}
	if !IsModelUnavailableStatus(status) {
		return Block{}, errors.New("invalid model unavailable status")
	}
	if ttl <= 0 || ttl > maxLifetime {
		ttl = 15 * time.Minute
	}
	at = at.UTC()
	until := at.Add(ttl)
	var result Block
	err := s.update(at, func(state *diskState) bool {
		p := ensureProvider(state, provider)
		if p.ModelFailures == nil {
			p.ModelFailures = make(map[string]cooldown)
		}
		extend := until.After(p.ModelFailures[model].Until)
		if extend {
			p.ModelFailures[model] = cooldown{Status: status, Until: until}
		}
		result = lookupBlock(p, nil, model, at)
		return extend
	})
	return result, err
}

// ObserveKeyFailure pauses only the failing credential for this model. A
// timeout or 503 on one attempt says nothing about another account's health.
func (s Store) ObserveKeyFailure(provider, account, model string, at time.Time, status int, headers http.Header) (Block, error) {
	if err := validScope(provider, model); err != nil {
		return Block{}, err
	}
	if err := validIdentifier(account); err != nil {
		return Block{}, err
	}
	if !IsKeyFailure(status) {
		return Block{}, errors.New("invalid key failure status")
	}
	at = at.UTC()
	until := headerCooldownReset(at, headers)
	if !until.After(at) || until.After(at.Add(maxLifetime)) {
		delay := default503
		if status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden {
			delay = 5 * time.Minute
		}
		until = at.Add(delay)
	}
	var result Block
	err := s.update(at, func(state *diskState) bool {
		p := ensureProvider(state, provider)
		a := ensureAccount(p, account)
		if a.Failures == nil {
			a.Failures = make(map[string]cooldown)
		}
		extend := until.After(a.Failures[model].Until)
		if extend {
			a.Failures[model] = cooldown{Status: status, Until: until}
		}
		result = lookupBlock(p, a, model, at)
		return extend
	})
	return result, err
}

// Observe records only 429 and 503 responses. Header-derived deadlines are
// parsed locally; response bodies and credentials are intentionally absent.
func (s Store) Observe(provider, account, model string, at time.Time, status int, headers http.Header) (Block, error) {
	if err := validScope(provider, model); err != nil {
		return Block{}, err
	}
	if err := validIdentifier(account); err != nil {
		return Block{}, err
	}
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return Block{}, nil
	}
	at = at.UTC()
	base := default429
	if status == http.StatusServiceUnavailable {
		base = default503
	}
	deadline := headerCooldownReset(at, headers)
	shared := false
	if status == http.StatusServiceUnavailable {
		shared = true
	} else if provider == "openrouter" && isFreeModel(model) && freeTierExhausted(at, headers) {
		shared = true
	}
	if deadline.IsZero() {
		deadline = at.Add(base)
	}
	next := cooldown{Until: deadline, Status: status}
	var result Block
	err := s.update(at, func(state *diskState) bool {
		ps := ensureProvider(state, provider)
		if status == http.StatusTooManyRequests && shared && provider == "openrouter" && isFreeModel(model) {
			if ps.Free == nil {
				ps.Free = &cooldown{}
			}
			old := *ps.Free
			if old.Until.After(next.Until) {
				next = old
			}
			*ps.Free = next
			result = Block{Until: next.Until, Status: next.Status, Shared: true}
			return true
		}
		if status == http.StatusServiceUnavailable {
			if ps.Models == nil {
				ps.Models = make(map[string]cooldown)
			}
			old := ps.Models[model]
			if old.Until.After(next.Until) {
				next = old
			}
			ps.Models[model] = next
		} else {
			a := ensureAccount(ps, account)
			old := a.Models[model]
			if old.Until.After(next.Until) {
				next = old
			}
			a.Models[model] = next
		}
		result = Block{Until: next.Until, Status: status, Shared: status == http.StatusServiceUnavailable}
		return true
	})
	return result, err
}

func (s Store) update(at time.Time, change func(*diskState) bool) error {
	return s.updateContext(context.Background(), at, change)
}

func (s Store) updateContext(ctx context.Context, at time.Time, change func(*diskState) bool) error {
	if s.DataDir == "" {
		return errors.New("missing provider cooldown directory")
	}
	dir := s.dir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".openai-compatible.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := lock.Chmod(0600); err != nil {
		return err
	}
	if err := LockQuotaFile(ctx, lock); err != nil {
		return err
	}
	state, err := readState(s.path())
	if err != nil {
		return err
	}
	prune(&state, at)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !change(&state) {
		return nil
	}
	tmp, err := os.CreateTemp(dir, ".openai-compatible-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	encodeErr := json.NewEncoder(tmp).Encode(state)
	if err := errors.Join(encodeErr, tmp.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(name, s.path())
}

func readState(path string) (diskState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return diskState{Version: 1, Providers: make(map[string]*providerState)}, nil
	}
	if err != nil {
		return diskState{}, err
	}
	var state diskState
	if err := json.Unmarshal(data, &state); err != nil || state.Version != 1 || state.Providers == nil {
		return diskState{}, errors.New("invalid provider cooldown state")
	}
	if err := validateState(&state); err != nil {
		return diskState{}, errors.New("invalid provider cooldown state")
	}
	return state, nil
}

func validateState(s *diskState) error {
	for provider, p := range s.Providers {
		if validIdentifier(provider) != nil || p == nil {
			return errors.New("bad provider")
		}
		for account, a := range p.Accounts {
			if validIdentifier(account) != nil || a == nil {
				return errors.New("bad account")
			}
			for model, c := range a.Models {
				if validIdentifier(model) != nil || !validCooldown(c) {
					return errors.New("bad cooldown")
				}
			}
			for model, c := range a.Failures {
				if validIdentifier(model) != nil || !IsKeyFailure(c.Status) || c.Until.IsZero() {
					return errors.New("bad key failure")
				}
			}
		}
		for model, c := range p.Models {
			if validIdentifier(model) != nil || !validCooldown(c) {
				return errors.New("bad cooldown")
			}
		}
		for model, c := range p.ModelFailures {
			if validIdentifier(model) != nil || !IsModelUnavailableStatus(c.Status) || c.Until.IsZero() {
				return errors.New("bad model failure")
			}
		}
		if p.Free != nil && !validCooldown(*p.Free) {
			return errors.New("bad cooldown")
		}
	}
	return nil
}

func validCooldown(c cooldown) bool { return !c.Until.IsZero() && (c.Status == 429 || c.Status == 503) }
func validScope(provider, model string) error {
	if err := validIdentifier(provider); err != nil {
		return errors.New("invalid provider")
	}
	if err := validIdentifier(model); err != nil {
		return errors.New("invalid model")
	}
	return nil
}
func validIdentifier(s string) error {
	if s == "" || len(s) > 1024 || strings.ContainsRune(s, '\x00') {
		return errors.New("invalid identifier")
	}
	return nil
}
func ensureProvider(s *diskState, provider string) *providerState {
	if s.Providers == nil {
		s.Providers = make(map[string]*providerState)
	}
	if s.Providers[provider] == nil {
		s.Providers[provider] = &providerState{Accounts: make(map[string]*accountState)}
	}
	return s.Providers[provider]
}
func ensureAccount(p *providerState, account string) *accountState {
	if p.Accounts == nil {
		p.Accounts = make(map[string]*accountState)
	}
	if p.Accounts[account] == nil {
		p.Accounts[account] = &accountState{Models: make(map[string]cooldown), LastUsed: make(map[string]int64)}
	}
	a := p.Accounts[account]
	if a.Models == nil {
		a.Models = make(map[string]cooldown)
	}
	if a.LastUsed == nil {
		a.LastUsed = make(map[string]int64)
	}
	return a
}
func lookupBlock(p *providerState, a *accountState, model string, now time.Time) Block {
	var b Block
	consider := func(c cooldown, shared bool) {
		if c.Until.After(now) && c.Until.After(b.Until) {
			b = Block{Until: c.Until, Status: c.Status, Shared: shared}
		}
	}
	if a != nil {
		consider(a.Models[model], false)
		consider(a.Failures[model], false)
	}
	consider(p.Models[model], true)
	consider(p.ModelFailures[model], true)
	if isFreeModel(model) && p.Free != nil {
		consider(*p.Free, true)
	}
	return b
}

func prune(s *diskState, now time.Time) {
	cutoff := now.Add(-maxLifetime)
	for _, p := range s.Providers {
		for model, c := range p.Models {
			if !c.Until.After(now) {
				delete(p.Models, model)
			}
		}
		for model, c := range p.ModelFailures {
			if !c.Until.After(now) {
				delete(p.ModelFailures, model)
			}
		}
		if p.Free != nil && !p.Free.Until.After(now) {
			p.Free = nil
		}
		for id, a := range p.Accounts {
			for model, used := range a.LastUsed {
				if used < cutoff.UnixNano() {
					delete(a.LastUsed, model)
				}
			}
			for model, c := range a.Models {
				if !c.Until.After(now) {
					delete(a.Models, model)
				}
			}
			for model, c := range a.Failures {
				if !c.Until.After(now) {
					delete(a.Failures, model)
				}
			}
			if len(a.Models) == 0 && len(a.LastUsed) == 0 && len(a.Failures) == 0 {
				delete(p.Accounts, id)
			}
		}
	}
}

func isFreeModel(model string) bool {
	return model == "openrouter/free" || strings.HasSuffix(model, ":free")
}

func retryAfter(at time.Time, h http.Header) time.Time {
	v := strings.TrimSpace(headerValue(h, "Retry-After"))
	if seconds, err := strconv.ParseFloat(v, 64); err == nil && seconds > 0 && seconds < float64(maxLifetime/time.Second) {
		return at.Add(time.Duration(seconds * float64(time.Second)))
	}
	if t, err := http.ParseTime(v); err == nil && t.After(at) && t.Before(at.Add(maxLifetime)) {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil && t.After(at) && t.Before(at.Add(maxLifetime)) {
		return t.UTC()
	}
	return time.Time{}
}

func headerCooldownReset(at time.Time, h http.Header) time.Time {
	var latest time.Time
	consider := func(t time.Time) {
		if t.After(at) && t.Before(at.Add(maxLifetime)) && t.After(latest) {
			latest = t
		}
	}
	consider(retryAfter(at, h))
	for _, name := range []string{"x-dl-quota-resets-at", "X-Quota-Resets-At", "X-Quota-Reset", "X-RateLimit-Reset-At"} {
		consider(parseResetHeaderTimestamp(at, headerValue(h, name), true))
	}
	consider(parseResetHeaderTimestamp(at, headerValue(h, "X-RateLimit-Reset"), false))
	consider(parseResetHeaderTimestamp(at, headerValue(h, "RateLimit-Reset"), true))
	consider(exhaustedReset(at, h))
	return latest
}

func parseResetHeaderTimestamp(at time.Time, v string, allowRelative bool) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil && t.After(at) && t.Before(at.Add(maxLifetime)) {
		return t.UTC()
	}
	if t, err := http.ParseTime(v); err == nil && t.After(at) && t.Before(at.Add(maxLifetime)) {
		return t.UTC()
	}
	if t := resetEpoch(at, v); !t.IsZero() {
		return t
	}
	if allowRelative {
		return resetDuration(at, v)
	}
	return time.Time{}
}

func resetEpoch(at time.Time, v string) time.Time {
	v = strings.TrimSpace(v)
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		var reset time.Time
		if n > 1e11 || n < -1e11 {
			reset = time.Unix(n/1000, (n%1000)*int64(time.Millisecond)).UTC()
		} else {
			reset = time.Unix(n, 0).UTC()
		}
		if reset.After(at) && reset.Before(at.Add(maxLifetime)) {
			return reset
		}
		return time.Time{}
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return time.Time{}
	}
	// Current epoch seconds are 10 digits and milliseconds are 13 digits.
	if n > 1e11 {
		n /= 1000
	}
	seconds, fraction := math.Modf(n)
	reset := time.Unix(int64(seconds), int64(math.Round(fraction*float64(time.Second)))).UTC()
	if reset.After(at) && reset.Before(at.Add(maxLifetime)) {
		return reset
	}
	return time.Time{}
}

func exhaustedReset(at time.Time, h http.Header) time.Time {
	var latest time.Time
	for _, scope := range []string{"requests", "tokens", "project-tokens"} {
		remaining := headerValue(h, "X-RateLimit-Remaining-"+scope)
		if remaining == "" {
			continue
		}
		r, err := strconv.ParseFloat(strings.TrimSpace(remaining), 64)
		if err != nil || r > 0 {
			continue
		}
		if t := resetDuration(at, headerValue(h, "X-RateLimit-Reset-"+scope)); t.After(latest) {
			latest = t
		}
	}
	return latest
}

func resetDuration(at time.Time, value string) time.Time {
	v := strings.TrimSpace(value)
	if d, err := time.ParseDuration(v); err == nil && d > 0 && d < maxLifetime {
		return at.Add(d)
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 && n < float64(maxLifetime/time.Second) {
		return at.Add(time.Duration(n * float64(time.Second)))
	}
	return time.Time{}
}

func freeTierExhausted(at time.Time, h http.Header) bool {
	limit, e1 := strconv.ParseFloat(strings.TrimSpace(headerValue(h, "X-RateLimit-Limit")), 64)
	remaining, e2 := strconv.ParseFloat(strings.TrimSpace(headerValue(h, "X-RateLimit-Remaining")), 64)
	return e1 == nil && e2 == nil && limit > 0 && remaining <= 0 && !resetEpoch(at, headerValue(h, "X-RateLimit-Reset")).IsZero()
}

func headerValue(h http.Header, name string) string {
	for key, values := range h {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}
