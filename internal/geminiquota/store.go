// Package geminiquota shares Gemini API usage between Pool processes and the
// Hindsight sidecar on one machine. It never accepts API keys or request bodies.
package geminiquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"herdr-pool/internal/apipool"
)

// Key contains only local, non-secret identifiers. A project alias combines
// the limits of all keys belonging to that Google Cloud project.
type Key struct {
	ID      string
	Project string
}

func (k Key) scope() string {
	if k.Project != "" {
		return "project:" + k.Project
	}
	return "account:" + k.ID
}

var validAlias = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)

// ValidProject accepts a local alias or the default one-project-per-key setting.
func ValidProject(project string) bool {
	return project == "" || validAlias.MatchString(project)
}

func (k Key) valid() bool {
	return validAlias.MatchString(k.ID) && ValidProject(k.Project)
}

func (v Violation) Reason() string {
	name := "Google AI Studio"
	if v.Window == "unavailable" {
		return name + " temporarily unavailable (503)"
	}
	if v.FreeTier {
		name += " Free Tier"
	}
	if v.ProjectWide {
		name += " project"
	}
	if v.Window == "unknown" {
		return name + " rate limit"
	}
	name += " " + strings.ToUpper(v.Window) + " limit"
	if v.Limit >= 0 {
		name += fmt.Sprintf(" %d", v.Limit)
	}
	return name
}

type Store struct {
	DataDir string
}

func (s Store) dir() string {
	return filepath.Join(s.DataDir, "quotas")
}

type Snapshot struct {
	Buckets      map[string]*bucket `json:"buckets"`
	Sequence     uint64             `json:"sequence"`
	Availability map[string]outage  `json:"availability,omitempty"`
}

type bucket struct {
	LastUsed uint64                 `json:"last_used"`
	ByKey    map[string]uint64      `json:"by_key,omitempty"`
	DayEnd   int64                  `json:"day_end"`
	Requests int64                  `json:"requests"`
	Tokens   int64                  `json:"input_tokens,omitempty"`
	Recent   []usage                `json:"recent,omitempty"`
	Limits   map[string]observation `json:"limits,omitempty"`
}

type usage struct {
	Second   int64 `json:"second"`
	Requests int64 `json:"requests,omitempty"`
	Tokens   int64 `json:"input_tokens,omitempty"`
}

type observation struct {
	Value int64     `json:"value"`
	Until time.Time `json:"until"`
	Seen  time.Time `json:"seen"`
	Free  bool      `json:"free,omitempty"`
}

// Load can run concurrently with writers. Atomic replacement keeps readers
// from observing an incomplete update, including on the very first write.
func (s Store) Load() (Snapshot, error) {
	var state Snapshot
	if s.DataDir == "" {
		return state, nil
	}
	data, err := os.ReadFile(filepath.Join(s.dir(), "google-ai-studio.json"))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if json.Unmarshal(data, &state) != nil || state.Buckets == nil {
		return Snapshot{}, errors.New("invalid Google AI Studio quota state")
	}
	return state, nil
}

// Lock only the read/modify/write. In particular no upstream I/O or call into
// the Pool registry is allowed while holding this file lock.
func (s Store) update(now time.Time, change func(*Snapshot) bool) error {
	return s.updateContext(context.Background(), now, change)
}

func (s Store) updateContext(ctx context.Context, now time.Time, change func(*Snapshot) bool) error {
	if s.DataDir == "" {
		return errors.New("missing Google AI Studio quota directory")
	}
	if err := os.MkdirAll(s.dir(), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(s.dir(), ".google-ai-studio.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := apipool.LockQuotaFile(ctx, lock); err != nil {
		return err
	}
	state, err := s.Load()
	if err != nil {
		return err
	}
	if state.Buckets == nil {
		state.Buckets = make(map[string]*bucket)
	}
	for id, b := range state.Buckets {
		if b == nil || b.expire(now) {
			delete(state.Buckets, id)
		}
	}
	for model, failure := range state.Availability {
		if now.Sub(failure.Seen) > outageLifetime {
			delete(state.Availability, model)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !change(&state) {
		return nil
	}
	tmp, err := os.CreateTemp(s.dir(), ".google-ai-studio-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	encodeErr := json.NewEncoder(tmp).Encode(state)
	if err := errors.Join(encodeErr, tmp.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.dir(), "google-ai-studio.json"))
}
