package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"herdr-pool/internal/apipool"
	"herdr-pool/internal/geminiquota"
)

// The provider's raw model ID is used on the wire and by Hindsight. Pool
// snapshots use the same qualified IDs as the local OpenCode catalog.
func compatibleModelCooldowns(state apipool.Snapshot, readErr error, provider apiKeyProvider, id string, models []ModelInfoSnap, now time.Time) map[string]ModelCooldown {
	var out map[string]ModelCooldown
	for _, m := range models {
		var cd ModelCooldown
		if readErr != nil {
			cd.Reason = "API cooldown state unavailable"
		} else if b := state.Blocked(provider.ID, id, workerAPIModelID(provider, m.ID), now); !b.Until.IsZero() {
			cd = ModelCooldown{ResetTime: geminiquota.ResetTime(b.Until), Reason: b.Reason()}
		} else {
			continue
		}
		if out == nil {
			out = make(map[string]ModelCooldown)
		}
		out[m.ID] = cd
	}
	return out
}

func compatibleError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}

func compatibleRetryAfter(w http.ResponseWriter, b apipool.Block) {
	seconds := max(1, int((time.Until(b.Until)+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	compatibleError(w, b.Status, b.Reason()+", earliest reset "+geminiquota.ResetTime(b.Until))
}

// Check the original JSON without rewriting large tool arguments, data URLs
// or numbers. Reject duplicate model fields and alternate routing directives
// even when a downstream JSON parser would choose a different occurrence.
func hasSelectedAPIModel(body []byte, model string) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') || model == "" {
		return false
	}
	found := false
	var skip json.RawMessage
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		name, ok := key.(string)
		if !ok {
			return false
		}
		switch strings.ToLower(name) {
		case "model":
			var id string
			if found || name != "model" || dec.Decode(&id) != nil || id != model {
				return false
			}
			found = true
		case "models", "route", "preset":
			return false
		default:
			if dec.Decode(&skip) != nil {
				return false
			}
		}
	}
	end, err := dec.Token()
	return found && err == nil && end == json.Delim('}') && dec.Decode(&skip) == io.EOF
}

func (g *apiGateway) serveOpenAI(w http.ResponseWriter, r *http.Request) {
	if g.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+g.token)) != 1 {
		compatibleError(w, 401, "Invalid Pool token")
		return
	}
	provider := g.route.provider
	model := workerAPIModelID(provider, g.route.model.ID)
	if r.Method != http.MethodPost || r.URL.RawQuery != "" ||
		(r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/responses") {
		compatibleError(w, 403, "Only chat and responses are allowed for this session")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		compatibleError(w, 413, "Could not read request (maximum 32 MiB)")
		return
	}
	if !hasSelectedAPIModel(body, model) {
		compatibleError(w, 403, "Only the selected model is allowed for this session")
		return
	}
	activity := g.newActivityRequest()

	target := strings.TrimRight(provider.BaseURL, "/") + strings.TrimPrefix(r.URL.Path, "/v1")
	store := apipool.Store{DataDir: g.route.paths.DataDir}
	tried := make(map[string]bool)
	var earliest apipool.Block
	for r.Context().Err() == nil {
		ids, creds, err := g.route.credentials()
		if err != nil || len(ids) == 0 {
			activity.emit("blocked", "", 403, "No authorized API key for this model", time.Time{})
			compatibleError(w, 403, "No authorized API key for this model")
			return
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return tried[id] })
		if len(ids) == 0 {
			break
		}
		id, blocked, err := store.Reserve(provider.ID, ids, model, time.Now())
		if err != nil {
			activity.emit("blocked", "", 503, "API cooldown state unavailable", time.Time{})
			compatibleError(w, 503, "API cooldown state unavailable")
			return
		}
		if id == "" {
			if earliest.Until.IsZero() || blocked.Until.Before(earliest.Until) {
				earliest = blocked
			}
			break
		}
		activity.beginAttempt(id)
		resp, err := g.request(r, target, body, creds[id])
		if err != nil {
			activity.transportFailure(r, id)
			compatibleError(w, 502, "Provider connection failed")
			return
		}
		switch resp.StatusCode {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			status := resp.StatusCode
			_ = resp.Body.Close()
			block, err := store.Observe(provider.ID, id, model, time.Now(), resp.StatusCode, resp.Header)
			if err != nil {
				activity.emit("error", id, 503, "Could not record API cooldown", time.Time{})
				compatibleError(w, 503, "Could not record API cooldown")
				return
			}
			activity.emit("error", id, status, block.Reason(), block.Until)
			// Only an explicit, key-specific 429 before any output permits
			// another attempt. Never replay a 503, network error or stream.
			if block.Shared || resp.StatusCode != http.StatusTooManyRequests || g.route.pinned {
				if status == http.StatusTooManyRequests {
					activity.emit("blocked", "", status, block.Reason(), block.Until)
				}
				compatibleRetryAfter(w, block)
				return
			}
			if earliest.Until.IsZero() || block.Until.Before(earliest.Until) {
				earliest = block
			}
			tried[id] = true
		default:
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				activity.emit("error", id, resp.StatusCode, apiStatusReason(resp.StatusCode), time.Time{})
				compatibleError(w, resp.StatusCode, "Provider returned "+http.StatusText(resp.StatusCode))
				return
			}
			activity.stream(w, r, resp, id, nil)
			return
		}
	}
	if r.Context().Err() == nil {
		status := earliest.Status
		if status == 0 {
			status = http.StatusTooManyRequests
		}
		reason := earliest.Reason()
		if reason == "" {
			reason = "All eligible API keys are cooling down"
		}
		activity.emit("blocked", "", status, reason, earliest.Until)
		compatibleRetryAfter(w, earliest)
	} else {
		activity.emit("canceled", "", 0, "Request canceled", time.Time{})
	}
}
