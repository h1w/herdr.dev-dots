package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAPISSEFirstErrorSwapsKeyBeforeOutput(t *testing.T) {
	const result = ": provider keepalive\r\n\r\ndata: {\"output\":\"done\"}\r\n\r\ndata: [DONE]\n\n"
	for _, provider := range []string{"fixture", "openrouter", "google-ai-studio"} {
		for _, code := range []int{503, 429} {
			t.Run(provider+"/"+strconv.Itoa(code), func(t *testing.T) {
				var route apiRoute
				if provider == googleStudioKeys.ID {
					route, _, _ = newGoogleRouteFixture(t)
				} else {
					route, _, _ = compatibleFixture(t, provider, "")
				}
				m := newActivityMonitor(route)
				route.activity = m.record
				msg := `{"error":{"code":503,"status":"UNAVAILABLE",` + "\n" + `"message":"private detail"}}`
				if code == 429 {
					msg = googleQuotaReply
				}
				payload := ": OPENROUTER PROCESSING\r\n\r\nevent: error\r\ndata: " + strings.ReplaceAll(msg, "\n", "\r\ndata: ") + "\r\n\r\n"
				calls := 0
				g := &apiGateway{route: route, token: "test", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls > 1 {
						return fixtureReply(200, result), nil
					}
					resp := fixtureReply(200, "")
					resp.Header.Set("Content-Type", "Text/Event-Stream; charset=utf-8")
					resp.Body = io.NopCloser(&fragmentedReader{data: []byte(payload), chunk: 1})
					return resp, nil
				})}}
				var w *httptest.ResponseRecorder
				if provider == googleStudioKeys.ID {
					w = callGoogleGateway(g, googleTestPath, g.token)
				} else {
					w = compatibleCall(g, "/v1/chat/completions", sampleAPIRequest)
				}
				if w.Code != 200 || w.Body.String() != result || calls != 2 {
					t.Fatalf("first event not handled before output: %d calls, HTTP %d %q", calls, w.Code, w.Body.String())
				}
				s := m.snapshot(nil, nil)
				sameDeadline := s.Events[0].DeadlineMS == s.Events[2].DeadlineMS
				if provider == googleStudioKeys.ID {
					// Google reports the real per-attempt deadline on each attempt.
					sameDeadline = s.Events[0].DeadlineMS > 0 && s.Events[2].DeadlineMS >= s.Events[0].DeadlineMS
				}
				if s.Requests != 1 || s.Attempts != 2 || s.Errors != 1 || s.Retries != 1 || len(s.Events) != 5 ||
					s.Events[1].Status != code || s.Events[1].Source != "stream" || s.Events[1].Kind != "error" ||
					s.Events[2].Account == s.Events[0].Account || s.Events[4].Kind != "success" ||
					!sameDeadline {
					t.Fatalf("unexpected stream failover: %+v", s)
				}
				if provider == googleStudioKeys.ID && code == 429 {
					if s.Events[2].Account != "gai-3" || !strings.Contains(s.Events[1].Reason, "RPD limit 20") ||
						s.Accounts[1].UntilMS <= s.NowMS || s.Accounts[2].UntilMS != 0 {
						t.Fatalf("missing structured quota or retried shared project: %+v", s)
					}
				}
				raw, _ := json.Marshal(s)
				if strings.Contains(string(raw), "private detail") || strings.Contains(string(raw), "Please retry") || strings.Contains(string(raw), "PROCESSING") {
					t.Fatal("provider payload entered activity")
				}
			})
		}
	}
}

func TestAPISSEFirstErrorStopsWhenExhausted(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		route, _, _ := compatibleFixture(t, "openrouter", "")
		want := "Pool exhausted"
		if pinned {
			route.allowed, route.pinned = route.allowed[:1], true
			want = "Account unavailable"
		}
		calls := 0
		g := &apiGateway{route: route, token: "test", client: &http.Client{Transport: googleTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			return fixtureReply(200, `data: {"error":{"code":503,"message":"private"}}`+"\n\n"), nil
		})}}
		for i := 0; i < 2; i++ {
			w := compatibleCall(g, "/v1/chat/completions", sampleAPIRequest)
			if calls != len(route.allowed) || w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" ||
				!strings.Contains(w.Body.String(), want) || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("pinned %v: %d calls, status %d %s", pinned, calls, w.Code, w.Body.String())
			}
		}
	}
}

func TestAPISSENeverReplayAmbiguousOrLateError(t *testing.T) {
	for _, payload := range []string{
		`data: {"choices":[{"delta":{"content":"yes"}}],"error":{"code":503}}` + "\n\n",
		`data: {"choices":[{"delta":{"content":{"error":{"code":429}}}}]}` + "\n\n",
		"data: {}\n\n" + `data: {"error":{"code":503}}` + "\n\n",
		`data: {"error":{"code":503}` + "\n\n",
		`data: {"error":{"code":400}}` + "\n\n",
		`data: {"error":{"code":"server_error"}}` + "\n\n",
		`data: {"error":{"code":503,"extra":"` + strings.Repeat("x", apiStreamFrameLimit) + `"}}` + "\n\n",
	} {
		route, _, _ := compatibleFixture(t, "fixture", "")
		calls := 0
		g := &apiGateway{route: route, token: "test", client: &http.Client{Transport: googleTestTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return fixtureReply(200, payload), nil
		})}}
		w := compatibleCall(g, "/v1/chat/completions", sampleAPIRequest)
		if w.Code != 200 || w.Body.String() != payload || calls != 1 {
			t.Fatalf("replayed or changed %.100q: HTTP %d, %d calls", payload, w.Code, calls)
		}
	}
}

func TestAPISSEKeepaliveDoesNotDisableDeadlineOrCancellation(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(strconv.FormatBool(abort), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, ": keepalive\n\n")
				w.(http.Flusher).Flush()
				if abort {
					cancel()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
					t.Error("keepalive left the stream open")
				}
			}))
			defer srv.Close()
			route, _ := failoverLoopbackFixture(t, srv.URL, 2)
			m := newActivityMonitor(route)
			route.activity = m.record
			g := initialResponseGateway(route, 250*time.Millisecond)
			g.token = "test"
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(sampleAPIRequest)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer "+g.token)
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			waitUpstreamClosed(t, done)
			s := m.snapshot(nil, nil)
			if s.Attempts != 1 || len(s.Active) != 0 || s.Accounts[1].UntilMS != 0 {
				t.Fatalf("unexpected retry or foreign cooldown: %+v", s)
			}
			if abort {
				if s.Errors != 0 || s.Blocked != 0 || s.Accounts[0].UntilMS != 0 || s.Events[1].Kind != "canceled" {
					t.Fatalf("cancellation affected key health: %+v", s)
				}
			} else if w.Code != 400 || !strings.Contains(w.Body.String(), apiDeadlineReason) || s.Errors != 1 {
				t.Fatalf("keepalive consumed the entire response window: %d, %+v", w.Code, s)
			}
		})
	}
}
