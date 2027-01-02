package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"herdr-pool/internal/modelcards"
)

func cardStore(p Paths) modelcards.Store {
	ensureGlobalRouterCardAliases(p)
	return modelcards.Store{
		Dir: filepath.Join(p.DataDir, "model-cards"),

		KeyDir: filepath.Join(p.ConfigDir, "model-card-keys"),
		RedirectCurrent: func(r modelcards.Route) bool {
			// A catalog replacement immediately revokes the old evidence,
			// even while a new matching pass is still in progress.
			return r.RedirectUntil.Equal(openRouterRedirectExpiry(p))
		},
	}
}

// Refresh membership uses the same policy and catalog filters as selection.
// A cooldown, exhausted quota or busy lease does not disable a model.
func enabledCardRoutes(st PoolStatus, snaps map[string]AccountQuotaSnap) []modelcards.Route {
	unique := map[string]modelcards.Route{}
	for _, policy := range st.Spaces {
		if !policy.JevAutoSelect {
			continue
		}
		harnesses := map[string]bool{}
		for _, id := range policy.AllowedProfiles {
			harnesses[profileHarnessFromID(id)] = true
		}
		allowed := map[string]bool{}
		for _, id := range policy.AllowedAccounts {
			allowed[id] = true
		}
		for _, acc := range st.Accounts {
			if acc.Pending || !acc.inAutoPool(allowed, nil, policy) {
				continue
			}
			targets := []string{acc.Harness}
			if isZcodeOpencodeAccount(acc.Harness, acc.Provider, acc.AuthProvider) && acc.Harness != "opencode" {
				targets = append(targets, "opencode")
			}
			var eligibleTargets []string
			for _, h := range targets {
				if harnesses[h] {
					eligibleTargets = append(eligibleTargets, h)
				}
			}
			if len(eligibleTargets) == 0 {
				continue
			}
			snap := snaps[acc.ID]
			// A registered but inactive OAuth vault cannot serve this Space.
			if !acc.Active && !snap.APIKeyAccount {
				continue
			}
			for _, h := range eligibleTargets {
				for _, raw := range snap.Models {
					m := normalizeCatalogModelForAccount(h, acc.ID, snap, raw)
					id := formatAccountModelIDForAccount(h, acc.ID, snap, m)
					if id == "" || skipModelInCatalogForAccount(h, acc.ID, snap, m) || isModelIDDisabledOnAccount(policy, acc.ID, h, id, m.ID) {
						continue
					}
					levels, off := allowedReasoningLevelsForAccount(policy, acc.ID, h, id, m)
					if off {
						continue
					}
					key := h + "::" + id
					r, exists := unique[key]
					// Only the explicit provider label is evidence of a current-release
					// endpoint. Do not retain or forward display names.
					current := h == "opencode" && !strings.HasPrefix(id, "custom-") && !strings.HasPrefix(id, "openrouter/~") && !strings.HasPrefix(id, zcodeOpencodeProvider+"/") && strings.HasSuffix(strings.ToLower(strings.TrimSpace(m.Name)), "(latest)")
					r.Current = current && (!exists || r.Current)
					r.Harness = h
					r.Model = id
					if modelcards.IsOpenRouterRolling(r) {
						target := ""
						if acc.Provider == openRouterProvider && snap.APIKeyAccount {
							target = m.AliasTarget
						}
						if !exists {
							r.Redirect = target
						} else if r.Redirect != target {
							r.Redirect = ""
						}
					}
					r.Levels = mergeReasoningLevels(r.Levels, levels)
					slices.Sort(r.Levels)
					unique[key] = r
				}
			}
		}
	}
	routes := make([]modelcards.Route, 0, len(unique))
	for _, r := range unique {
		routes = append(routes, r)
	}
	slices.SortFunc(routes, func(a, b modelcards.Route) int {
		if a.Harness != b.Harness {
			return strings.Compare(a.Harness, b.Harness)
		}
		return strings.Compare(a.Model, b.Model)
	})
	return routes
}

// Refresh enrollment includes global defaults independently from saved Space
// policies. This is intentionally local to refresh; selection/read callers
// continue to pass their resolved Space policy directly.
func refreshCardRoutes(st PoolStatus, snaps map[string]AccountQuotaSnap, global ResolvedSpacePolicy) []modelcards.Route {
	policies := make(map[string]ResolvedSpacePolicy, len(st.Spaces)+1)
	policies["\x00global"] = global
	for key, policy := range st.Spaces {
		policies[key] = policy
	}
	st.Spaces = policies
	return enabledCardRoutes(st, snaps)
}

// When Global Router Strict JEV is active, Model Info only collects benchmark
// cards for models actually enabled in the Global Router (or enabled via a
// Space's Global Router override) instead of crawling legacy per-account lists.
func globalRouterCardRoutes(p Paths, reg Registry, st PoolStatus, snaps map[string]AccountQuotaSnap, global ResolvedSpacePolicy) ([]modelcards.Route, bool) {
	cfg, err := loadGlobalRouterConfig(p)
	if err != nil || !cfg.StrictJEV {
		return nil, false
	}
	unique := map[string]modelcards.Route{}
	addRoute := func(harness, modelID string, levels []string) {
		harness = strings.ToLower(strings.TrimSpace(harness))
		modelID = strings.TrimSpace(modelID)
		if harness == "" || modelID == "" {
			return
		}
		key := harness + "::" + modelID
		r := unique[key]
		r.Harness = harness
		r.Model = modelID
		r.Levels = mergeReasoningLevels(r.Levels, levels)
		slices.Sort(r.Levels)
		unique[key] = r
	}
	modelEnabledAnywhere := func(m GlobalRouterModel) bool {
		if m.Enabled {
			return true
		}
		for _, sp := range reg.Spaces {
			if ov, ok := sp.GlobalRouterModelOverrides[m.ID]; ok && ov {
				return true
			}
		}
		return false
	}
	for _, model := range cfg.Models {
		if !modelEnabledAnywhere(model) {
			continue
		}
		switch model.Kind {
		case "api_pool":
			var infos []ModelInfoSnap
			var found []bool
			for i, route := range model.Routes {
				if !route.Enabled {
					continue
				}
				target, terr := resolveGlobalRouterRouteTarget(p, reg, global, model, route, i, nil)
				if terr != nil {
					continue
				}
				info, ok := globalRouterRouteModelInfo(p, reg, st, snaps, target)
				infos = append(infos, info)
				found = append(found, ok)
			}
			_, levels, _ := compileGlobalRouterVirtualModel(model, infos, found)
			cardModel := globalRouterCardModelForRoute(model, firstGlobalRouterRoute(model))
			addRoute("opencode", cardModel, levels)
		case "native":
			if info, isVariant := inspectGlobalRouterNativeEffortModel(model); isVariant {
				if len(info.OrderedLevels) == 0 {
					continue
				}
				cardModel := globalRouterCardModelForRoute(model, info.DefaultRoute)
				addRoute(info.Harness, cardModel, info.OrderedLevels)
				continue
			}
			for _, route := range model.Routes {
				if !route.Enabled {
					continue
				}
				h := strings.ToLower(strings.TrimSpace(route.Harness))
				levels := normalizeGlobalRouterLevels(model.ReasoningLevels)
				if len(levels) == 0 {
					for _, acc := range st.Accounts {
						if !accountSupportsHarnessStatus(acc, h) {
							continue
						}
						snap, ok := snaps[acc.ID]
						if !ok || snap.Status != "ok" {
							continue
						}
						for _, raw := range snap.Models {
							m := normalizeCatalogModelForAccount(h, acc.ID, snap, raw)
							fid := formatAccountModelIDForAccount(h, acc.ID, snap, m)
							if strings.EqualFold(fid, route.Model) || strings.EqualFold(strings.TrimSpace(m.ID), route.Model) {
								levels = mergeReasoningLevels(levels, m.ReasoningLevels)
							}
						}
					}
				}
				addRoute(h, globalRouterCardModelForRoute(model, route), levels)
			}
		}
	}
	routes := make([]modelcards.Route, 0, len(unique))
	for _, r := range unique {
		routes = append(routes, r)
	}
	slices.SortFunc(routes, func(a, b modelcards.Route) int {
		if a.Harness != b.Harness {
			return strings.Compare(a.Harness, b.Harness)
		}
		return strings.Compare(a.Model, b.Model)
	})
	return routes, true
}

func discoverCardRoutes(p Paths) ([]modelcards.Route, error) {
	expiry := openRouterRedirectExpiry(p)
	reg, err := loadRegistry(p)
	if err != nil {
		return nil, err
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		return nil, err
	}
	// A running Space can still use defaults without a record in accounts.json.
	// Consult only active session metadata, never task text or transcripts.
	for _, lease := range st.ActiveLeases {
		if !validRunID(lease.RunID) {
			continue
		}
		meta, err := loadSessionMeta(p.SessionDir(lease.RunID))
		if err != nil || meta.RunID != lease.RunID || !meta.Orchestrator {
			continue
		}
		key := meta.SpaceKey
		if meta.SpaceID != "" {
			key = spaceIDPolicyKey(meta.SpaceID)
		}
		if _, ok := st.Spaces[key]; ok || key == "" {
			continue
		}
		st.Spaces[key] = resolveWorkspacePolicy(reg, st.Profiles, WorkspaceResolution{SpaceKey: meta.SpaceKey, SpaceID: meta.SpaceID, explicitSpace: true})
	}
	global := resolveSpacePolicyExact(reg, st.Profiles, "")
	snaps := fetchAllQuotaSnapshots(st)
	var routes []modelcards.Route
	if grRoutes, strict := globalRouterCardRoutes(p, reg, st, snaps, global); strict {
		routes = grRoutes
	} else {
		routes = refreshCardRoutes(st, snaps, global)
	}
	for i := range routes {
		if routes[i].Redirect != "" {
			routes[i].RedirectUntil = expiry
		}
	}
	return routes, nil
}

// Only the local updater touches third-party sources. The child does not
// inherit the parent's terminal or a key in its command line.
func startCardRefresh(p Paths, force bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.HasSuffix(exe, ".test") {
		return nil
	}
	args := []string{"jev", "cards", "refresh"}
	if !force {
		args = append(args, "--due")
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = p.DataDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = envWithout(os.Environ(), "HC_SCOPE", "HERDR_POOL_CONFIG_DIR", "HERDR_POOL_DATA_DIR")
	cmd.Env = append(cmd.Env, "HERDR_POOL_CONFIG_DIR="+p.ConfigDir, "HERDR_POOL_DATA_DIR="+p.DataDir)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// Called after the corresponding CLI mutation has returned and released its
// locks. No source requests from run/select/available or status polling.
func cardInputsChanged(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "set", "remove", "rm", "delete", "add", "import", "set-auth", "sync-account":
		return true
	case "jev":
		return len(args) > 1 && args[1] == "set-priority" && (slices.Contains(args, "--scope=cards") || slices.Contains(args, "cards"))
	case "sync-api-keys":
		return len(args) > 1 && args[1] == "import"
	case "global-router":
		return len(args) > 1 && slices.Contains([]string{"save", "toggle", "set-strict", "remove", "seed"}, args[1])
	case "space", "spaces", "config", "profile", "profiles":
		return len(args) > 1 && slices.Contains([]string{"set", "reset", "delete", "remove", "rm", "create", "add", "update", "copy"}, args[1])
	case "api-keys":
		return (len(args) > 1 && slices.Contains([]string{"add-provider", "set-provider", "remove-provider", "rm-provider", "delete-provider"}, args[1])) ||
			(len(args) > 2 && slices.Contains([]string{"set", "set-all", "add", "remove", "rm", "delete", "share-models", "pool-herdr", "override", "add-model", "remove-model", "models"}, args[2]))
	}
	return false
}

func readCardKey(path string, stdin bool) (string, error) {
	if (path != "") == stdin {
		return "", errors.New("use exactly one of --file PATH or --stdin")
	}
	var in io.Reader = os.Stdin
	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		in = f
	}
	raw, err := io.ReadAll(io.LimitReader(in, 4097))
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	if len(raw) > 4096 || key == "" {
		return "", errors.New("invalid or empty API key")
	}
	return key, nil
}

func cmdJevCards(p Paths, args []string) {
	store := cardStore(p)
	if len(args) == 0 {
		args = []string{"status"}
	}
	switch args[0] {
	case "aliases":
		report, err := handleCardAliases(p, args[1:])
		if err != nil {
			fatal("%v", err)
		}
		printJSON(report)
		return
	case "show", "fill":
		cmdModelCard(p, args[0], args[1:])
		return
	case "status":
		if len(args) > 1 {
			fatal("usage: herdr-pool jev cards status")
		}
	case "set-key", "clear-key":
		if len(args) < 2 {
			fatal("expected source benchlm or aa")
		}
		key := ""
		if args[0] == "set-key" {
			fs := flag.NewFlagSet("jev cards set-key", flag.ExitOnError)
			path := fs.String("file", "", "private file containing the API key")
			stdin := fs.Bool("stdin", false, "read the API key from standard input")
			_ = fs.Parse(args[2:])
			if fs.NArg() != 0 {
				fatal("use --file PATH or --stdin")
			}
			var err error
			key, err = readCardKey(*path, *stdin)
			if err != nil {
				fatal("%v", err)
			}
		} else if len(args) != 2 {
			fatal("usage: herdr-pool jev cards clear-key <benchlm|aa>")
		}
		if err := store.SetKey(args[1], key); err != nil {
			fatal("%v", err)
		}
		if key != "" {
			if err := startCardRefresh(p, false); err != nil {
				fmt.Fprintln(os.Stderr, "key saved, automatic refresh unavailable")
			}
		}
	case "refresh":
		fs := flag.NewFlagSet("jev cards refresh", flag.ExitOnError)
		background := fs.Bool("background", false, "start the update in the background")
		due := fs.Bool("due", false, "update only new or due entries")
		_ = fs.Parse(args[1:])
		if fs.NArg() != 0 {
			fatal("usage: herdr-pool jev cards refresh [--background] [--due]")
		}
		if *background {
			if !store.Running() {
				if err := startCardRefresh(p, !*due); err != nil {
					fatal("start model card refresh: %v", err)
				}
			}
			status := store.Status()
			status.Running = true
			printJSON(status)
			return
		}
		if reg, err := loadRegistry(p); err == nil {
			if priority, err := jevPriorityFor(p, reg, true); err == nil {
				store.LinkRevision = priority.Revision
				if _, err := resolveJevRoute(p, reg, true); err == nil {
					store.ChooseLinks = cardLinker(p)
				}
			}
		}
		ctx := context.Background()
		err := store.Refresh(ctx, cardRefreshDiscovery(ctx, p, !*due, discoverCardRoutes, refreshOpenRouterForCards), !*due)
		if err != nil && !errors.Is(err, modelcards.ErrBusy) {
			fatal("refresh model cards: %v", err)
		}
	default:
		fatal("usage: herdr-pool jev cards <status|show|fill|aliases|refresh|set-key|clear-key>")
	}
	printJSON(store.Status())
}

type cardAliasReport struct {
	Aliases []modelcards.Alias `json:"aliases"`
}

// The alias list is a read-only view of the current routing metadata.
func handleCardAliases(p Paths, args []string) (cardAliasReport, error) {
	if len(args) != 0 {
		return cardAliasReport{}, errors.New("model aliases are managed automatically by JEV. Use jev cards aliases to view them")
	}
	rows, err := cardStore(p).Aliases()
	if err != nil {
		return cardAliasReport{}, err
	}
	return cardAliasReport{Aliases: rows}, nil
}
