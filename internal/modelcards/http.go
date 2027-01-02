package modelcards

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Credentials only travel to these origins. Don't forward them on redirects,
// put them in the URL or persist HTTP bodies or raw network errors in status.
var origins = map[string]string{
	ModelsDev: "https://models.dev",
	Bench:     "https://data.benchlm.ai",
	AA:        "https://artificialanalysis.ai",
}

const maxResponse = 24 << 20

var (
	errReserve = errors.New("automatic refresh paused to preserve the last 20% of quota")
	errLimit   = errors.New("source quota exhausted")
	errKey     = errors.New("check the source API key and plan")
	errRemote  = errors.New("source temporarily unavailable")
	errFormat  = errors.New("source returned an unexpected response")
)

type requestSession struct {
	store    Store
	db       *Database
	state    *sourceState
	source   string
	key      string
	priority bool
}

func (r *requestSession) resetWindow(now time.Time) {
	st := r.state
	if st.Reset.After(now) {
		return
	}
	switch r.source {
	case AA:
		st.Limit = 100
		st.Reset = now.Add(24 * time.Hour)
	case Bench:
		st.Limit = 1000
		st.Reset = now.Add(31 * 24 * time.Hour)
	default:
		return
	}
	st.Used = 0
}

// BenchLM exposes its actual monthly balance through a no-cost usage probe.
// Check daily for an earlier renewal when a local estimate is all we have.
// An explicit Retry-After always wins over this estimate.
func balanceCheck(source string, reset, now time.Time) time.Time {
	if source == Bench && reset.After(now.Add(24*time.Hour)) {
		return now.Add(24 * time.Hour)
	}
	return reset
}

func (r *requestSession) reserve(now time.Time) error {
	st := r.state
	if st.RetryAt.After(now) {
		return errLimit
	}
	r.resetWindow(now)
	if st.Limit == 0 {
		return nil
	}
	if st.Used >= st.Limit {
		st.RetryAt = balanceCheck(r.source, st.Reset, now)
		return errLimit
	}
	if !r.priority && st.Used*10 >= st.Limit*8 {
		return errReserve
	}
	st.Used++
	// A killed process must never refund a request that may have left the host.
	return r.store.save(r.db)
}
func headerNumber(h http.Header, name string) (int, bool) {
	n, err := strconv.Atoi(h.Get(name))
	return n, err == nil && n >= 0
}

func retryTime(value string, now time.Time) time.Time {
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 && seconds <= 366*86400 {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if t, err := http.ParseTime(value); err == nil && t.After(now) {
		return t.UTC()
	}
	return time.Time{}
}

func (r *requestSession) readLimits(resp *http.Response, now time.Time) {
	st, h := r.state, resp.Header
	switch r.source {
	case AA:
		if n, ok := headerNumber(h, "X-RateLimit-Limit"); ok && n > 0 && n <= 100000000 {
			st.Limit = n
		}
		if n, ok := headerNumber(h, "X-RateLimit-Reset"); ok && int64(n) > now.Unix() {
			st.Reset = time.Unix(int64(n), 0).UTC()
		}
		if n, ok := headerNumber(h, "X-RateLimit-Remaining"); ok && n <= st.Limit {
			st.Used = st.Limit - n
		}
	case Bench:
		if n, ok := headerNumber(h, "X-Data-Monthly-Remaining"); ok {
			// Paid plans can exceed the default 1000/month cap. Grow the
			// known limit instead of ignoring the provider's remaining count.
			if n > st.Limit {
				st.Limit = n
			}
			// A higher remaining balance can indicate an anniversary rollover.
			if st.Limit-n < st.Used && resp.StatusCode == 200 {
				st.Reset = now.Add(31 * 24 * time.Hour)
			}
			st.Used = st.Limit - n
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		if t := retryTime(h.Get("Retry-After"), now); !t.IsZero() {
			st.RetryAt = t
		}
	}
}

func (r *requestSession) get(ctx context.Context, path string, dst any) error {
	base := origins[r.source]
	if base == "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return errFormat
	}
	u, err := url.ParseRequestURI(path)
	if err != nil || u.Host != "" || u.IsAbs() {
		return errFormat
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return errFormat
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Herdr-Pool/1.0 (model metadata sync)")
	switch r.source {
	case AA:
		req.Header.Set("x-api-key", r.key)
	case Bench:
		req.Header.Set("Authorization", "Bearer "+r.key)
	}
	now := r.store.now()
	if r.source != Bench || path != "/v1/usage" {
		if err = r.reserve(now); err != nil {
			return err
		}
	}
	client := http.Client{Timeout: 20 * time.Second}
	if r.store.client != nil {
		client = *r.store.client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return errRemote
	}
	defer resp.Body.Close()
	r.readLimits(resp, now)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusForbidden, http.StatusUnauthorized:
		return errKey
	case http.StatusTooManyRequests:
		if !r.state.RetryAt.After(now) {
			r.state.RetryAt = now.Add(15 * time.Minute)
			if r.state.Limit > 0 && r.state.Used >= r.state.Limit {
				r.state.RetryAt = balanceCheck(r.source, r.state.Reset, now)
			}
		}
		return errLimit
	default:
		return fmt.Errorf("source HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(b) > maxResponse || len(b) == 0 {
		return errFormat
	}
	if raw, ok := dst.(*json.RawMessage); ok {
		*raw = b // Preserve exact provider shard bytes for hash verification.
		return nil
	}
	if json.Unmarshal(b, dst) != nil {
		return errFormat
	}
	return nil
}

// The /usage probe is free. Its documented X-Data-Monthly-Remaining header
// takes account of other clients using the same account. The body is optional:
// the service does not guarantee a particular JSON shape for reset metadata.
func (r *requestSession) probeBench(ctx context.Context) error {
	now := r.store.now()
	r.resetWindow(now)
	var usage struct {
		Monthly struct {
			ResetAt  time.Time `json:"resetAt"`
			ResetsAt time.Time `json:"resetsAt"`
		} `json:"monthly"`
		MonthlyResetAt time.Time `json:"monthlyResetAt"`
	}
	var raw json.RawMessage
	if err := r.get(ctx, "/v1/usage", &raw); err != nil {
		return err
	}
	if json.Unmarshal(raw, &usage) == nil {
		for _, reset := range []time.Time{usage.MonthlyResetAt, usage.Monthly.ResetAt, usage.Monthly.ResetsAt} {
			if reset.After(now) && reset.Before(now.Add(32*24*time.Hour)) {
				r.state.Reset = reset.UTC()
				break
			}
		}
	}
	return nil
}
