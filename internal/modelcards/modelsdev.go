package modelcards

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// v2 is the only Models.dev catalog with openai-codex and provider
// fingerprints. Store just the matching capabilities and release identities.
const modelsBase = "/experimental/v2.0/"

var publicProvider = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,80}$`)
var publicID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.:_+/-]{0,199}$`)

type providerIndex struct {
	Version   int `json:"version"`
	Providers map[string]struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Hash string `json:"hash"`
	} `json:"providers"`
}
type modelMetadata struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	Status       string `json:"status"`
	Canonical    string `json:"canonical_id"`
	Release      string `json:"release_date"`
	Capabilities struct {
		Reasoning struct {
			Effort []string `json:"effort"`
		} `json:"reasoning"`
		Tools struct {
			Supported *bool `json:"supported"`
		} `json:"tools"`
		JSON *bool `json:"structured_output"`
	} `json:"capabilities"`
}

// Retired IDs may still describe a direct endpoint, but are not evidence
// for assigning another provider's model to this release.
func (m modelMetadata) linkable(id string) bool {
	return m.ID == id && m.Type == "chat" && !containsLatest(id) && !m.retired()
}

func (m modelMetadata) retired() bool {
	switch strings.ToLower(strings.TrimSpace(m.Status)) {
	case "deprecated", "retired", "inactive", "disabled", "deleted", "archived":
		return true
	}
	return false
}

func (m modelMetadata) reference(provider, id, hash string, now time.Time) reference {
	r := reference{Checked: now, Hash: hash}
	if m.ID != id || m.Type != "chat" {
		return r
	}
	r.Retired = m.retired()
	r.Tools = m.Capabilities.Tools.Supported
	r.JSON = m.Capabilities.JSON
	r.Efforts = m.Capabilities.Reasoning.Effort
	// A rolling endpoint might have changed since the public catalog was
	// indexed. Never turn its current alias into a versioned benchmark.
	if isLatestAlias(id) || isLatestAlias(m.Canonical) || containsLatest(id) || containsLatest(m.Canonical) {
		return r
	}
	// Older first-party Google rows have no canonical_id. Do not infer the
	// manufacturer of marketplace aliases or dated releases from a substring.
	if m.Canonical == "" && provider == "google" && strings.HasPrefix(id, "gemini-") {
		m.Canonical = "google/" + id
	}
	if publicID.MatchString(m.Canonical) && strings.Contains(m.Canonical, "/") {
		r.Canonical = m.Canonical
		if _, err := time.Parse(time.DateOnly, m.Release); err == nil {
			r.Release = m.Release
		}
	}
	return r
}

func (db *Database) dueReferences(now time.Time, force bool) map[string][]string {
	todo := map[string][]string{}
	for _, route := range db.Active {
		key := route.key()
		if IsOpenRouterRolling(route) {
			key = db.redirectTarget(route)
		}
		provider, id, _ := strings.Cut(key, "/")
		if !publicProvider.MatchString(provider) || id == "" {
			continue
		}
		prev := db.Refs[key]
		if !force && now.Before(prev.coverage().due(prev.Checked)) {
			continue
		}
		if !slices.Contains(todo[provider], id) {
			todo[provider] = append(todo[provider], id)
		}
	}
	return todo
}

// Keep public shards only during this refresh. The same verified response
// serves both direct lookup and matching a missing public reference.
type catalogPass struct {
	get    Fetch
	index  providerIndex
	shards map[string]map[string]json.RawMessage
}

func (db *Database) refreshReferences(ctx context.Context, get Fetch, todo map[string][]string, now time.Time, store Store, force bool) error {
	var idx providerIndex
	if err := get(ctx, modelsBase+"index.json?include=openai-codex,google-ai-plan", &idx); err != nil {
		return err
	}
	if idx.Version != 1 || len(idx.Providers) == 0 {
		return errors.New("invalid provider index")
	}
	pass := catalogPass{get: get, index: idx, shards: map[string]map[string]json.RawMessage{}}
	var firstErr error
	for _, p := range sortedKeys(todo) {
		if err := ctx.Err(); err != nil {
			return err
		}
		hash, listed := idx.Providers[p]
		if listed {
			if _, err := hex.DecodeString(hash.Hash); err != nil || len(hash.Hash) != 16 {
				return errors.New("invalid provider fingerprint")
			}
		}
		var changed []string
		for _, id := range todo[p] {
			key := p + "/" + id
			ref := db.Refs[key]
			switch {
			case !listed:
				db.Refs[key] = reference{Checked: now}
			case ref.Hash == hash.Hash:
				ref.Checked = now
				db.Refs[key] = ref
			default:
				changed = append(changed, id)
			}
		}
		if len(changed) == 0 {
			continue
		}
		err := db.refreshProvider(ctx, &pass, p, hash.Hash, changed, now)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil && store.ChooseLinks != nil {
		return db.refreshLinks(ctx, &pass, store, now, force)
	}
	return firstErr
}

func (pass *catalogPass) provider(ctx context.Context, p string) (map[string]json.RawMessage, error) {
	if cached, ok := pass.shards[p]; ok {
		return cached, nil
	}
	spec, ok := pass.index.Providers[p]
	if !ok {
		return nil, nil
	}
	hash := spec.Hash
	var body json.RawMessage
	if err := pass.get(ctx, modelsBase+"providers/"+p+".json", &body); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(body)
	if hex.EncodeToString(digest[:8]) != hash {
		return nil, errors.New("provider fingerprint changed during refresh")
	}
	var provider struct {
		ID     string                     `json:"id"`
		Models map[string]json.RawMessage `json:"models"`
	}
	if json.Unmarshal(body, &provider) != nil || provider.ID != p || provider.Models == nil {
		return nil, errors.New("invalid provider metadata")
	}

	pass.shards[p] = provider.Models
	return provider.Models, nil
}

func (db *Database) refreshProvider(ctx context.Context, pass *catalogPass, p, hash string, ids []string, now time.Time) error {
	models, err := pass.provider(ctx, p)
	if err != nil {
		return err
	}
	for _, id := range ids {
		var m modelMetadata
		if data, ok := models[id]; ok {
			if json.Unmarshal(data, &m) != nil || m.ID != id || m.Type == "" {
				return fmt.Errorf("invalid model metadata in %s", p)
			}
		}
		db.Refs[p+"/"+id] = m.reference(p, id, hash, now)
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
