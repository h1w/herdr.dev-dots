package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/geminiquota"
	"herdr-pool/internal/hindroute"
)

func googleModelCooldowns(state geminiquota.Snapshot, readErr error, account Account, models []ModelInfoSnap, now time.Time) map[string]ModelCooldown {
	var out map[string]ModelCooldown
	key := geminiquota.Key{ID: account.ID, Project: account.QuotaProject}
	for _, model := range models {
		var cd ModelCooldown
		if readErr != nil {
			cd.Reason = "Google AI Studio quota state unavailable"
		} else if v := state.Blocked(key, model.ID, now); !v.Until.IsZero() {
			cd = ModelCooldown{ResetTime: geminiquota.ResetTime(v.Until), Reason: v.Reason()}
		} else {
			continue
		}
		if out == nil {
			out = make(map[string]ModelCooldown)
		}
		out[model.ID] = cd
	}
	return out
}

func googleError(w http.ResponseWriter, code int, message string) {
	detail := map[string]any{"code": code, "message": message}
	switch code {
	case http.StatusTooManyRequests:
		detail["status"] = "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable:
		detail["status"] = "UNAVAILABLE"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": detail})
}

func googleRetryAfter(w http.ResponseWriter, model string, block geminiquota.Violation) {
	delay := max(1, int((time.Until(block.Until)+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(delay))
	code := http.StatusTooManyRequests
	if block.Window == "unavailable" {
		code = http.StatusServiceUnavailable
	}
	googleError(w, code, block.Reason()+" for "+model+", earliest reset "+geminiquota.ResetTime(block.Until))
}

func (g *apiGateway) serveGoogle(w http.ResponseWriter, r *http.Request) {
	if g.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("x-goog-api-key")), []byte(g.token)) != 1 {
		googleError(w, 401, "Invalid Pool token")
		return
	}
	model := googleStudioModelID(g.route.model.ID)
	path := "/v1beta/models/" + model
	if r.Method != http.MethodPost || model == "" || (r.URL.Path != path+":generateContent" && r.URL.Path != path+":streamGenerateContent") {
		googleError(w, 403, "This session can only generate content with its selected Google model")
		return
	}
	target := hindroute.GoogleGeminiBaseURL + strings.TrimPrefix(r.URL.Path, "/v1beta")
	if r.URL.Query().Get("alt") == "sse" {
		target += "?alt=sse"
	}
	// Buffer the request only. Never replay a partially delivered response.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		googleError(w, 413, "Could not read Gemini request (maximum 32 MiB)")
		return
	}
	store := geminiquota.Store{DataDir: g.route.paths.DataDir}
	var earliest geminiquota.Violation
	var triedIDs, triedProjects = map[string]bool{}, map[string]bool{}
	for r.Context().Err() == nil {
		// Check current key access and proxy settings again on failover. A
		// refusal must never cause us to use a key revoked during the request.
		ids, creds, err := g.route.credentials()
		if err != nil || len(ids) == 0 {
			googleError(w, 403, "No authorized Google AI Studio key for this model")
			return
		}
		keys := make([]geminiquota.Key, 0, len(ids))
		for _, id := range ids {
			if project := creds[id].project; !triedIDs[id] && !triedProjects[project] {
				keys = append(keys, geminiquota.Key{ID: id, Project: project})
			}
		}
		if len(keys) == 0 {
			break
		}
		key, block, err := store.Reserve(keys, model, time.Now())
		if err != nil {
			googleError(w, 503, "Google AI Studio quota state unavailable")
			return
		}
		if key.ID == "" {
			if earliest.Until.IsZero() || block.Until.Before(earliest.Until) {
				earliest = block
			}
			break
		}
		resp, err := g.request(r, target, body, creds[key.ID])
		if err != nil {
			googleError(w, 502, "Google AI Studio connection failed")
			return
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			now := time.Now()
			if resp.StatusCode == http.StatusServiceUnavailable {
				// Do not replay a failed generation. If the caller retries,
				// workers and the sidecar will share this backoff.
				v, err := store.ObserveUnavailable(key, model, now, resp.Header, raw)
				if err != nil {
					googleError(w, 503, "Could not record Google AI Studio availability")
					return
				}
				googleRetryAfter(w, model, v)
				return
			}
			violations := geminiquota.Parse429(now, resp.Header, raw)
			if err := store.Observe(key, model, now, violations); err != nil {
				googleError(w, 503, "Could not record Google AI Studio quota")
				return
			}
			var latest geminiquota.Violation
			for _, v := range violations {
				if v.Until.After(latest.Until) {
					latest = v
				}
			}
			if earliest.Until.IsZero() || latest.Until.Before(earliest.Until) {
				earliest = latest
			}
			// A refused request can be retried once per distinct budget. No
			// automatic replays on authentication, network or stream errors.
			triedIDs[key.ID] = true
			if key.Project != "" {
				triedProjects[key.Project] = true
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			googleError(w, resp.StatusCode, "Google AI Studio returned "+http.StatusText(resp.StatusCode))
			return
		}
		store.TrackResponse(resp, key, model)
		streamAPIResponse(w, resp)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	googleRetryAfter(w, model, earliest)
}
