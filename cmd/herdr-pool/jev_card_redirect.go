package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"herdr-pool/internal/modelcards"
)

// The normal maintenance tick is 15 minutes. A rolling endpoint needs
// fresher evidence than a versioned benchmark. Allow one tick of slack.
const (
	redirectCheckInterval = time.Hour
	redirectGrace         = 15 * time.Minute
)

func openRouterCatalogTime(p Paths) time.Time {
	info, err := os.Stat(openRouterCatalogPath(p))
	if err != nil {
		return time.Time{}
	}
	return info.ModTime().UTC()
}

func openRouterRedirectExpiry(p Paths) time.Time {
	checked := openRouterCatalogTime(p)
	if checked.IsZero() {
		return time.Time{}
	}
	return checked.Add(redirectCheckInterval + redirectGrace)
}

// Only the updater calls this, under its own lock. An ordinary settings
// change inside the interval uses the existing public catalog. Re-read all
// eligibility filters after a successful download to honor withdrawals.
func cardRefreshDiscovery(ctx context.Context, p Paths, force bool, discover func(Paths) ([]modelcards.Route, error), update func(context.Context, Paths) error) func() ([]modelcards.Route, error) {
	// Settings writes may each trigger maintenance. A failure suppresses
	// repeated attempts until the next tick, even across updater processes.
	failurePath := filepath.Join(cardStore(p).Dir, ".openrouter-check-failed")
	attempted := false
	return func() ([]modelcards.Route, error) {
		active, err := discover(p)
		if err != nil || !slices.ContainsFunc(active, modelcards.IsOpenRouterRolling) {
			return active, err
		}
		checked := openRouterCatalogTime(p)
		lastFailure, statErr := os.Stat(failurePath)
		failed := statErr == nil && !lastFailure.ModTime().Before(checked)
		due := time.Since(checked) >= redirectCheckInterval
		if failed {
			due = time.Since(lastFailure.ModTime()) >= redirectGrace
		}
		if !attempted && (force || due) {
			attempted = true
			if err := update(ctx, p); err == nil {
				_ = os.Remove(failurePath)
				return discover(p)
			}
			// A temporary provider outage must not cancel unrelated lookups
			// or lend an old release's scores to an unverified endpoint.
			failed = true
			_ = writeTextFileAtomic(failurePath, "", 0600)
			fmt.Fprintln(os.Stderr, "OpenRouter alias check failed, rolling model scores withheld")
		}
		if failed {
			for i, r := range active {
				if modelcards.IsOpenRouterRolling(r) {
					active[i].Redirect = ""
					active[i].RedirectUntil = time.Time{}
				}
			}
		}
		return active, nil
	}
}

func refreshOpenRouterForCards(ctx context.Context, p Paths) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	models, err := fetchOpenRouterCatalog(ctx, client, openRouterKeys.BaseURL+"/models")
	if err != nil {
		return err
	}
	return saveWorkerAPICatalog(p, openRouterKeys, models)
}
