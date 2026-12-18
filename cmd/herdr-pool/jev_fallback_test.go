package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"herdr-pool/internal/hindroute"
)

func TestOrderedJevBackendsDedupAndSkipUnconfigured(t *testing.T) {
	var resolvedIDs []string
	prio := hindroute.Priority{
		Revision: 1,
		Entries: []hindroute.Entry{
			{ID: "1", Provider: JevProviderOpencodeGo, Model: "jev-1.14", Enabled: false},
			{ID: "2", Provider: JevProviderTypesafe, Model: "jev-1.14.0", Enabled: true},
			{ID: "3", Provider: JevProviderOpencodeZen, Model: "jev-1.13-free", Enabled: true},
			{ID: "4", Provider: " " + JevProviderOpencodeZen + " ", Model: "jev-1.13-free", Enabled: true},
			{ID: "5", Provider: JevProviderOpencodeGo, Model: "jev-1.14", Enabled: true},
		},
	}

	b, err := orderedJevBackends(prio, func(entry hindroute.Entry) (JevResolvedBackend, error) {
		resolvedIDs = append(resolvedIDs, entry.ID)
		if entry.ID == "2" {
			return JevResolvedBackend{}, errors.New("no typesafe key")
		}
		return JevResolvedBackend{
			Provider: entry.Provider,
			Model:    entry.Model,
			Source:   "entry-" + entry.ID,
			apiKey:   "key-" + entry.ID,
		}, nil
	})
	if err != nil {
		t.Fatalf("orderedJevBackends error: %v", err)
	}
	// Disabled entry "1" and duplicate entry "4" must not even be resolved.
	if !reflect.DeepEqual(resolvedIDs, []string{"2", "3", "5"}) {
		t.Fatalf("resolvedIDs = %v, want [2 3 5]", resolvedIDs)
	}
	if b.Provider != JevProviderOpencodeZen || b.Model != "jev-1.13-free" || b.Source != "entry-3" {
		t.Fatalf("primary = %+v", b)
	}
	if len(b.alternatives) != 1 || b.alternatives[0].Provider != JevProviderOpencodeGo || b.alternatives[0].Source != "entry-5" {
		t.Fatalf("alternatives = %+v", b.alternatives)
	}
}

func TestOrderedJevBackendsErrorsWhenEmpty(t *testing.T) {
	prio := hindroute.Priority{
		Revision: 1,
		Entries: []hindroute.Entry{
			{ID: "1", Provider: JevProviderTypesafe, Model: "jev-1.14.0", Enabled: false},
			{ID: "2", Provider: JevProviderOpencodeZen, Model: "jev-1.13-free", Enabled: true},
		},
	}
	_, err := orderedJevBackends(prio, func(entry hindroute.Entry) (JevResolvedBackend, error) {
		return JevResolvedBackend{}, errors.New("unconfigured")
	})
	if err == nil {
		t.Fatal("expected error when no eligible configured backends exist")
	}
}

func TestTryJevBackendsOrderingCredentialFallbackAndFirstSuccess(t *testing.T) {
	b := JevResolvedBackend{
		Provider: JevProviderTypesafe,
		Model:    "jev-1.14.0",
		apiKey:   "ts-1",
		fallbacks: []JevResolvedBackend{
			{Provider: JevProviderTypesafe, Model: "jev-1.14.0", apiKey: "ts-2"},
		},
		alternatives: []JevResolvedBackend{
			{Provider: JevProviderOpencodeZen, Model: "jev-1.13-free", apiKey: "zen-1"},
			{Provider: JevProviderOpencodeGo, Model: "jev-1.14", apiKey: "go-1"},
		},
	}

	var tried []string
	err := tryJevBackends(context.Background(), b, func(ctx context.Context, cand JevResolvedBackend) error {
		tried = append(tried, cand.Provider+":"+cand.Model+":"+cand.apiKey)
		if cand.Provider == JevProviderOpencodeZen {
			return nil
		}
		return errors.New("invalid response")
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{
		"typesafe:jev-1.14.0:ts-1",
		"typesafe:jev-1.14.0:ts-2",
		"opencode_zen:jev-1.13-free:zen-1",
	}
	if !reflect.DeepEqual(tried, want) {
		t.Fatalf("tried = %v, want %v", tried, want)
	}
}

func TestTryJevBackendsErrorHandlingReturnsLastError(t *testing.T) {
	b := JevResolvedBackend{
		Provider: JevProviderOpencodeZen,
		Model:    "jev-1.13-free",
		alternatives: []JevResolvedBackend{
			{Provider: JevProviderTypesafe, Model: "jev-1.14.0"},
		},
	}
	err := tryJevBackends(context.Background(), b, func(ctx context.Context, cand JevResolvedBackend) error {
		return fmt.Errorf("fail-%s", cand.Provider)
	})
	if err == nil || err.Error() != "fail-typesafe" {
		t.Fatalf("got %v, want fail-typesafe", err)
	}
}

func TestTryJevBackendsCancellationNotMasked(t *testing.T) {
	b := JevResolvedBackend{
		Provider: JevProviderOpencodeZen,
		Model:    "jev-1.13-free",
		alternatives: []JevResolvedBackend{
			{Provider: JevProviderTypesafe, Model: "jev-1.14.0"},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	err := tryJevBackends(ctx, b, func(attemptCtx context.Context, cand JevResolvedBackend) error {
		attempts++
		cancel()
		return errors.New("should not mask cancellation")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt before cancel stop, got %d", attempts)
	}
}

func TestTryJevBackendsEqualTimeoutSlicesRealisticPrimaryForLargeList(t *testing.T) {
	alts := make([]JevResolvedBackend, 0, 11)
	for i := 1; i <= 11; i++ {
		alts = append(alts, JevResolvedBackend{
			Provider: fmt.Sprintf("prov-%d", i),
			Model:    "m",
		})
	}
	b := JevResolvedBackend{
		Provider:     "primary",
		Model:        "m",
		alternatives: alts,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	var primaryBudget time.Duration
	var attempts int
	err := tryJevBackends(ctx, b, func(attemptCtx context.Context, cand JevResolvedBackend) error {
		attempts++
		if cand.Provider == "primary" {
			dl, ok := attemptCtx.Deadline()
			if !ok {
				t.Fatal("expected bounded deadline on primary attempt")
			}
			primaryBudget = time.Until(dl)
			select {
			case <-time.After(30 * time.Millisecond):
				return errors.New("primary failed")
			case <-attemptCtx.Done():
				return attemptCtx.Err()
			}
		}
		if cand.Provider == "prov-2" {
			return nil
		}
		return errors.New("failed")
	})
	if err != nil {
		t.Fatalf("expected fallback success after realistic primary attempt, got %v", err)
	}
	if primaryBudget < 40*time.Millisecond {
		t.Fatalf("primaryBudget = %v, expected >= 40ms (realistic slice for large list)", primaryBudget)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (primary, prov-1, prov-2)", attempts)
	}
}
