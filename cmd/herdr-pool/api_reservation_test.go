package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAPIReservationWait(t *testing.T) {
	for _, provider := range []string{"fixture", "google-ai-studio"} {
		for _, action := range []string{"cancel", "deadline", "release"} {
			t.Run(provider+"/"+action, func(t *testing.T) {
				var route apiRoute
				store, path, body := "openai-compatible", "/v1/chat/completions", sampleAPIRequest
				if provider == googleStudioKeys.ID {
					route, _, _ = newGoogleRouteFixture(t)
					store, path, body = provider, googleTestPath, "{}"
				} else {
					route, _, _ = compatibleFixture(t, provider, "")
				}
				dir := filepath.Join(route.paths.DataDir, "quotas")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				lock, err := os.OpenFile(filepath.Join(dir, "."+store+".lock"), os.O_CREATE|os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
				monitor := newActivityMonitor(route)
				route.activity = monitor.record
				calls := 0
				g := apiGateway{route: route, token: "fixture", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					return fixtureReply(200, "data: {}\n\n"), nil
				})}}
				if action == "deadline" {
					g.initialResponseTimeoutOverride = 150 * time.Millisecond
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+g.token)
				req.Header.Set("x-goog-api-key", g.token)
				w := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					g.ServeHTTP(w, req)
				}()
				select {
				case <-done:
					t.Fatal("request completed despite locked quota file")
				case <-time.After(30 * time.Millisecond):
				}
				switch action {
				case "cancel":
					cancel()
				case "release":
					if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case <-done:
				case <-time.After(time.Second):
					cancel()
					lock.Close()
					<-done
					t.Fatal("request did not stop waiting for the quota writer")
				}
				s := monitor.snapshot(nil, nil)
				if action == "release" {
					if calls != 1 || w.Code != 200 || s.Attempts != 1 || s.Errors != 0 || s.Blocked != 0 {
						t.Fatalf("reservation did not resume: %d calls, status %d, %+v", calls, w.Code, s)
					}
					return
				}
				if calls != 0 || s.Attempts != 0 || s.Errors != 0 || len(s.Events) != 1 || len(s.Active) != 0 {
					t.Fatalf("unissued request counted: %d calls, %+v", calls, s)
				}
				if action == "cancel" {
					if s.Events[0].Kind != "canceled" || w.Body.Len() != 0 || s.Blocked != 0 {
						t.Fatalf("cancellation reported as an error: %+v, %s", s, w.Body.String())
					}
				} else if w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" ||
					!(strings.Contains(w.Body.String(), apiDeadlineReason) || strings.Contains(w.Body.String(), "Google AI Studio did not start responding")) ||
					s.Events[0].Source != "deadline" || s.Blocked != 1 {
					t.Fatalf("expected a local deadline stop: %+v, %d %s", s, w.Code, w.Body.String())
				}
				if _, err := os.Stat(filepath.Join(dir, store+".json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected reservation or cooldown file: %v", err)
				}
				for _, account := range s.Accounts {
					if account.Usage != nil || account.UntilMS != 0 || account.Reason != "" {
						t.Fatalf("unissued request affected account: %+v", account)
					}
				}
			})
		}
	}
}
