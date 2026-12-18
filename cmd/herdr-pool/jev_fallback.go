package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"herdr-pool/internal/hindroute"
)

const maxJevTimeoutDivisor = 4

type jevProvModelKey struct {
	provider string
	model    string
}

func normalizeJevRouteKey(provider, model string) (jevProvModelKey, bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.TrimSpace(model)
	if p == "" || m == "" {
		return jevProvModelKey{}, false
	}
	return jevProvModelKey{provider: p, model: m}, true
}

func orderedJevBackends(priority hindroute.Priority, resolve func(hindroute.Entry) (JevResolvedBackend, error)) (JevResolvedBackend, error) {
	seen := make(map[jevProvModelKey]bool, len(priority.Entries))
	eligible := make([]JevResolvedBackend, 0, len(priority.Entries))

	for _, entry := range priority.Entries {
		if !entry.Enabled {
			continue
		}
		key, ok := normalizeJevRouteKey(entry.Provider, entry.Model)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true

		cand, err := resolve(entry)
		if err != nil {
			continue
		}
		cand.alternatives = nil
		eligible = append(eligible, cand)
	}

	if len(eligible) == 0 {
		return JevResolvedBackend{}, errors.New("no configured JEV backends available")
	}

	first := eligible[0]
	if len(eligible) > 1 {
		first.alternatives = append([]JevResolvedBackend(nil), eligible[1:]...)
	}
	return first, nil
}

// resolveJevRoute resolves an ordered list of enabled, configured JEV backends
// from jevPriorityFor and resolveJevEntry without performing any network calls.
func resolveJevRoute(p Paths, reg Registry, cards bool) (JevResolvedBackend, error) {
	prio, err := jevPriorityFor(p, reg, cards)
	if err != nil {
		return JevResolvedBackend{}, err
	}
	return orderedJevBackends(prio, func(entry hindroute.Entry) (JevResolvedBackend, error) {
		return resolveJevEntry(p, reg, entry)
	})
}

func sliceJevAttemptContext(ctx context.Context, remaining int) (context.Context, context.CancelFunc) {
	if remaining <= 1 {
		return ctx, func() {}
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return ctx, func() {}
	}
	divisor := remaining
	if divisor > maxJevTimeoutDivisor {
		divisor = maxJevTimeoutDivisor
	}
	return context.WithTimeout(ctx, rem/time.Duration(divisor))
}

// tryJevBackends tries the primary backend and its same-provider credential
// fallbacks, then each listed alternative backend in order, using bounded equal
// timeout slices capped for large lists and never masking parent cancellation.
func tryJevBackends(ctx context.Context, b JevResolvedBackend, attempt func(context.Context, JevResolvedBackend) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	groups := append([]JevResolvedBackend{b}, b.alternatives...)
	attempts := make([]JevResolvedBackend, 0, len(groups))
	for _, g := range groups {
		for _, cred := range append([]JevResolvedBackend{g}, g.fallbacks...) {
			if cred.Model == "" {
				cred.Model = g.Model
			}
			cred.fallbacks = nil
			cred.alternatives = nil
			attempts = append(attempts, cred)
		}
	}

	var lastErr error
	for i, cand := range attempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		attemptCtx, cancel := sliceJevAttemptContext(ctx, len(attempts)-i)
		err := attempt(attemptCtx, cand)
		cancel()
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		lastErr = err
	}
	return lastErr
}
