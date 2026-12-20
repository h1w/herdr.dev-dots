package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os/exec"
	"strconv"
	"time"

	"herdr-pool/internal/geminiquota"
)

//go:embed google_quota_history.py
var googleQuotaHistory string

func cmdGoogleQuotas(p Paths, args []string) {
	fs := flag.NewFlagSet("api-keys google-ai-studio quotas", flag.ExitOnError)
	history := fs.Bool("import-sessions", false, "import active Google quota errors from recent pre-router OpenCode sessions")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fatal("usage: herdr-pool api-keys google-ai-studio quotas [--import-sessions]")
	}
	cfg, err := loadAPIKeyConfig(p, googleStudioKeys, "")
	if err != nil {
		fatal("read Google AI Studio keys: %v", err)
	}
	keys := make([]geminiquota.Key, 0, len(cfg.Keys))
	for _, k := range cfg.Keys {
		if validAPIKey(k.APIKey) {
			keys = append(keys, geminiquota.Key{ID: k.ID, Project: k.QuotaProject})
		}
	}
	store := geminiquota.Store{DataDir: p.DataDir}
	now := time.Now()
	out := map[string]any{"as_of": now.UTC().Format(time.RFC3339)}
	if *history {
		n, err := importGoogleQuotaHistory(p, store, keys, now)
		if err != nil {
			fatal("import Google AI Studio quotas: %v", err)
		}
		out["active_429s"] = n
	}
	state, err := store.Load()
	if err != nil {
		fatal("read Google AI Studio quotas: %v", err)
	}
	out["quotas"] = state.Reports(keys, now)
	if pauses := state.ModelPauses(now); len(pauses) > 0 {
		out["model_unavailable_until"] = pauses
	}
	if pauses := state.RoutingPauses(now); len(pauses) > 0 {
		jev := make(map[string]string, len(pauses))
		for model, until := range pauses {
			jev[model] = geminiquota.ResetTime(until)
		}
		out["jev_paused_until"] = jev
	}
	printJSON(out)
}

// The old client pinned a single key. Replaying only its structured provider
// errors on demand avoids re-probing spent quotas during the first upgrade.
func importGoogleQuotaHistory(p Paths, store geminiquota.Store, keys []geminiquota.Key, now time.Time) (int, error) {
	byID := make(map[string]geminiquota.Key)
	for _, k := range keys {
		byID[k.ID] = k
	}
	cutoff := now.Add(-26 * time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, opencodePython, "-I", "-c", googleQuotaHistory, p.SessionsDir, strconv.FormatInt(cutoff.Unix(), 10))
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	dec := json.NewDecoder(pipe)
	imported := 0
	for {
		var event struct {
			ID, Model string
			At        int64
			Response  json.RawMessage
		}
		err = dec.Decode(&event)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cancel()
			_ = cmd.Wait()
			return imported, errors.New("invalid Google AI Studio quota event")
		}
		k, ok := byID[event.ID]
		at := time.UnixMilli(event.At)
		if !ok || googleStudioModelID(event.Model) == "" || at.Before(cutoff) || at.After(now) {
			continue
		}
		var active []geminiquota.Violation
		for _, v := range geminiquota.Parse429(at, nil, event.Response) {
			if v.Until.After(now) {
				active = append(active, v)
			}
		}
		if len(active) == 0 {
			continue
		}
		if err := store.Observe(k, event.Model, at, active); err != nil {
			cancel()
			_ = cmd.Wait()
			return imported, err
		}
		imported++
	}
	return imported, cmd.Wait()
}
