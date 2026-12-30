package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"slices"
	"strings"
	"time"

	"herdr-pool/internal/modelcards"
)

type cardOption struct {
	Key       string `json:"key"`
	Criterion string `json:"criterion"`
	Effort    string `json:"effort"`
	Tier      string `json:"tier"`
	Context   int64  `json:"ctx,omitempty"`
	Input     int64  `json:"in,omitempty"`
	Output    int64  `json:"out,omitempty"`
	Image     string `json:"image"`
	modelcards.Measurement
}

type cardView struct {
	Harness       string       `json:"harness"`
	Model         string       `json:"model"`
	Provider      string       `json:"provider"`
	ProviderLabel string       `json:"provider_label,omitempty"`
	Scope         string       `json:"scope"`
	Enabled       bool         `json:"enabled"`
	Available     bool         `json:"available"`
	Options       []cardOption `json:"options"`
	modelcards.Details
}

func cmdModelCard(p Paths, action string, args []string) {
	fs := flag.NewFlagSet("jev cards "+action, flag.ExitOnError)
	h := fs.String("harness", "", "client ID")
	id := fs.String("model", "", "full model ID from the account catalog")
	a := fs.String("account", "", "account ID")
	space := fs.String("space", "", "Space folder")
	sid := fs.String("space-id", "", "Herdr Space ID")
	var version, effort, patch string
	if action == "fill" {
		fs.StringVar(&version, "version", "", "fill_version from the current card")
		fs.StringVar(&effort, "effort", "", "selected effort, if any")
		fs.StringVar(&patch, "values", "", "JSON object of missing fields to fill, null clears a manual value")
	}
	_ = fs.Parse(args)
	if *h == "" || *id == "" || fs.NArg() != 0 {
		fatal("jev cards %s requires --harness H and --model ID", action)
	}
	if action == "fill" && (version == "" || patch == "") {
		fatal("jev cards fill requires --version VERSION and --values JSON")
	}
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	scope := "global"
	if *space != "" || *sid != "" {
		scope = "space"
	}
	policy := resolveWorkspacePolicy(reg, st.Profiles, WorkspaceResolution{
		SpaceID: *sid, SpaceKey: canonicalPath(*space), explicitSpace: true,
	})
	snaps := fetchAllQuotaSnapshots(st)
	view := func() (cardView, error) {
		return inspectModelCard(p, reg, st, snaps, policy, *h, *id, *a, scope)
	}
	v, err := view()
	if err != nil {
		fatal("%v", err)
	}
	if action == "fill" {
		if err := applyCardFill(cardStore(p), v, effort, version, patch); err != nil {
			fatal("%v", err)
		}
		v, err = view()
		if err != nil {
			fatal("%v", err)
		}
	}
	printJSON(v)
}

// Check the selected account and Space here. Store.Fill revalidates the
// underlying machine-wide route, version and each field under the cache lock.
func applyCardFill(store modelcards.Store, v cardView, effort, version, patch string) error {
	if !v.Enabled || v.FillVersion == "" || !slices.ContainsFunc(v.Options, func(o cardOption) bool { return o.Effort == effort }) {
		return errors.New("model or effort is not editable in this scope")
	}
	if v.FillVersion != version {
		return errors.New("model card changed, reopen it before saving")
	}
	values, err := decodeCardPatch(patch)
	if err != nil {
		return err
	}
	return store.Fill(modelcards.Route{Harness: v.Harness, Model: v.Model}, effort, version, values)
}

// Accept a single flat object and reject duplicate keys, including escaped
// spellings. Only numbers and explicit resets can reach the card store.
func decodeCardPatch(raw string) (map[string]*float64, error) {
	invalid := errors.New("expected a nonempty JSON object of unique numeric or null fields")
	if len(raw) > 1024 {
		return nil, invalid
	}
	d := json.NewDecoder(strings.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, invalid
	}
	out := make(map[string]*float64)
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok || name == "" {
			return nil, invalid
		}
		if _, exists := out[name]; exists {
			return nil, invalid
		}
		var value *float64
		if err := d.Decode(&value); err != nil {
			return nil, invalid
		}
		out[name] = value
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') || len(out) == 0 {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	return out, nil
}

// The overlay uses the real, eligible model options for the scope. It can
// also show a clearly marked preview for a disabled or exhausted account.
func inspectModelCard(p Paths, reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, policy ResolvedSpacePolicy, h, id, account, scope string) (cardView, error) {
	route := modelcards.Route{Harness: h, Model: id}
	v := cardView{Harness: h, Model: id, Provider: h, Scope: scope, Options: []cardOption{}}
	if h == "opencode" {
		v.Provider, _, _ = strings.Cut(id, "/")
		if provider, ok := reg.apiKeyProvider(v.Provider); ok && strings.HasPrefix(v.Provider, "custom-") {
			v.ProviderLabel = provider.Label
		}
	}
	local := OrchestratorModel{ID: id}
	accounts := make([]AccountStatus, 0)
	for _, acc := range st.Accounts {
		if !accountSupportsHarnessStatus(acc, h) || (account != "" && acc.ID != account) {
			continue
		}
		snap := snaps[acc.ID]
		for _, raw := range snap.Models {
			m := normalizeCatalogModelForAccount(h, acc.ID, snap, raw)
			if formatAccountModelIDForAccount(h, acc.ID, snap, m) != id || skipModelInCatalogForAccount(h, acc.ID, snap, m) {
				continue
			}
			accounts = append(accounts, acc)
			levels, off := allowedReasoningLevelsForAccount(policy, acc.ID, h, id, m)
			if !off {
				local.addFacts(m, levels)
				local.ReasoningLevels = mergeReasoningLevels(local.ReasoningLevels, levels)
			}
			break
		}
	}
	if len(accounts) == 0 {
		return v, errors.New("model unavailable in the local account catalog")
	}
	selected := st
	selected.Accounts = accounts
	selected.Spaces = map[string]ResolvedSpacePolicy{scope: policy}
	v.Enabled = slices.ContainsFunc(enabledCardRoutes(selected, snaps), func(r modelcards.Route) bool { return r.Model == id && r.Harness == h })
	if v.Enabled {
		own := buildOrchestratorCatalog(reg, selected, snaps, policy, h, "", nil, nil)
		for _, m := range own.ModelsByHarness[h] {
			if m.ID == id {
				v.Available = true
				local = m
				break
			}
		}
	}
	store := cardStore(p)
	db, _ := store.Load()
	now := time.Now()
	route.Levels = local.ReasoningLevels
	v.Details = store.Inspect(db, route, now)
	if !v.Enabled {
		v.FillVersion = ""
	}
	// If multiple providers/accounts share the route, display exactly the
	// conservative facts used in the combined Space catalog for each option.
	offered := make(map[string]cardOption)
	if v.Available {
		catalog := buildOrchestratorCatalog(reg, st, snaps, policy, "", "", nil, nil)
		fillModelCards(db, now, catalog)
		criteria, options := buildJevModelOptions(catalog)
		for key, opt := range options {
			if opt.harness != h || !strings.EqualFold(opt.model.ID, id) {
				continue
			}
			offered[opt.effort] = cardOption{Key: key, Effort: opt.effort, Criterion: criteria[key]}
			if f, ok := opt.model.localFacts[opt.effort]; ok {
				local.localFacts[opt.effort] = f
			}
		}
	}
	levels := local.ReasoningLevels
	if len(levels) == 0 {
		levels = []string{""}
	}
	for _, level := range levels {
		f, ok := local.localFacts[level]
		if !ok {
			continue
		}
		option, isOffered := offered[level]
		if !isOffered {
			if v.Available {
				continue
			}
			option.Key, option.Effort = h+"::"+id, level
			if level != "" {
				option.Key += "@" + level
			}
			option.Criterion = db.Describe(route, level, f.describe(h, id), now)
		}
		option.Tier, option.Image, option.Output = f.tier, f.image, f.out
		option.Measurement = db.Mode(route, level, now)
		if h == "opencode" && v.Provider == "google" {
			option.Input = f.ctx
		} else {
			option.Context = f.ctx
		}
		v.Options = append(v.Options, option)
	}
	v.Available = v.Available && len(v.Options) > 0
	return v, nil
}
