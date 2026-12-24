package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var reProfileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type ProfileMeta struct {
	Harness      string   `json:"harness"`
	Name         string   `json:"name"`
	SystemPrompt string   `json:"system_prompt,omitempty"`
	Enabled      bool     `json:"enabled"`
	AllowBrowser bool     `json:"allow_browser,omitempty"`
	SandboxProxy string   `json:"sandbox_proxy,omitempty"` // "same_as_account" (default) | "direct" | "<proxy-id>"
	ExtraROPaths []string `json:"extra_ro_paths,omitempty"`
	ExtraRWPaths []string `json:"extra_rw_paths,omitempty"`
	CreatedAt    string   `json:"created_at,omitempty"`
}

type ProfileInfo struct {
	ID              string   `json:"id"`
	Harness         string   `json:"harness"`
	Name            string   `json:"name"`
	SystemPrompt    string   `json:"system_prompt,omitempty"`
	DefaultModel    string   `json:"default_model,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort,omitempty"`
	Enabled         bool     `json:"enabled"`
	AllowBrowser    bool     `json:"allow_browser"`
	System          bool     `json:"system,omitempty"`
	Orchestrator    bool     `json:"orchestrator,omitempty"`
	SandboxProxy    string   `json:"sandbox_proxy"`
	ExtraROPaths    []string `json:"extra_ro_paths,omitempty"`
	ExtraRWPaths    []string `json:"extra_rw_paths,omitempty"`
	MCPCount        int      `json:"mcp_count"`
	SkillCount      int      `json:"skill_count"`
	Path            string   `json:"path"`
	CreatedAt       string   `json:"created_at,omitempty"`
}

type ProfileUpdateOpts struct {
	NewName         string
	SystemPromptSet bool
	SystemPrompt    string
	EnabledSet      bool
	Enabled         bool
	AllowBrowserSet bool
	AllowBrowser    bool
	SandboxProxy    string
	ExtraROSet      bool
	ExtraROPaths    []string
	ExtraRWSet      bool
	ExtraRWPaths    []string
}

func validateProfileName(name string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	if !reProfileName.MatchString(n) {
		return "", fmt.Errorf("invalid profile name %q (use 1-32 lowercase letters, digits, - or _)", name)
	}
	return n, nil
}

func parseProfileID(raw string) (harness, name string, err error) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid profile id %q (expected <harness>/<name>)", raw)
	}
	spec, _, ok := findHarnessSpec(parts[0])
	if !ok {
		return "", "", fmt.Errorf("unsupported harness %q", parts[0])
	}
	n, err := validateProfileName(parts[1])
	if err != nil {
		return "", "", err
	}
	return spec.Meta.ID, n, nil
}

func (p Paths) ProfileDir(harness, name string) string {
	return filepath.Join(p.HarnessesDir, harness, name)
}

func loadProfileInfo(p Paths, harness, name string) (ProfileInfo, error) {
	dir := p.ProfileDir(harness, name)
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return ProfileInfo{}, fmt.Errorf("profile %s/%s not found", harness, name)
	}
	meta := ProfileMeta{
		Harness: harness,
		Name:    name,
		Enabled: true,
	}
	metaFile := filepath.Join(dir, "profile.json")
	if raw, rerr := os.ReadFile(metaFile); rerr == nil && len(strings.TrimSpace(string(raw))) > 0 {
		var disk struct {
			ProfileMeta
			LegacyDescription string `json:"description,omitempty"`
		}
		if jerr := json.Unmarshal(raw, &disk); jerr == nil {
			meta = disk.ProfileMeta
			if strings.TrimSpace(meta.SystemPrompt) == "" && strings.TrimSpace(disk.LegacyDescription) != "" {
				meta.SystemPrompt = strings.TrimSpace(disk.LegacyDescription)
			}
			meta.Harness = harness
			meta.Name = name
		}
	}
	if meta.ExtraROPaths == nil {
		meta.ExtraROPaths = []string{}
	}
	if meta.ExtraRWPaths == nil {
		meta.ExtraRWPaths = []string{}
	}
	if strings.TrimSpace(meta.SandboxProxy) == "" {
		meta.SandboxProxy = SandboxProxySameAsAccount
	}
	var defModel, defEffort string
	if spec, _, ok := findHarnessSpec(harness); ok && spec.ReadProfileModel != nil {
		defModel, defEffort = spec.ReadProfileModel(dir)
	}
	mcpCount, skillCount := countProfileAssets(harness, dir)
	return ProfileInfo{
		ID:              harness + "/" + name,
		Harness:         harness,
		Name:            name,
		SystemPrompt:    strings.TrimSpace(meta.SystemPrompt),
		DefaultModel:    defModel,
		ReasoningEffort: defEffort,
		Enabled:         meta.Enabled,
		AllowBrowser:    meta.AllowBrowser,
		SandboxProxy:    strings.TrimSpace(meta.SandboxProxy),
		ExtraROPaths:    cleanPathList(meta.ExtraROPaths),
		ExtraRWPaths:    cleanPathList(meta.ExtraRWPaths),
		MCPCount:        mcpCount,
		SkillCount:      skillCount,
		Path:            dir,
		CreatedAt:       meta.CreatedAt,
	}, nil
}

func saveProfileMeta(dir string, meta ProfileMeta) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	meta.ExtraROPaths = cleanPathList(meta.ExtraROPaths)
	meta.ExtraRWPaths = cleanPathList(meta.ExtraRWPaths)
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := filepath.Join(dir, "profile.json")
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func listProfiles(p Paths) []ProfileInfo {
	var out []ProfileInfo
	for _, spec := range harnessSpecs {
		hDir := filepath.Join(p.HarnessesDir, spec.Meta.ID)
		entries, err := os.ReadDir(hDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			name, err := validateProfileName(e.Name())
			if err != nil {
				continue
			}
			info, err := loadProfileInfo(p, spec.Meta.ID, name)
			if err != nil {
				continue
			}
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := harnessRank(out[i].Harness), harnessRank(out[j].Harness)
		if ri != rj {
			return ri < rj
		}
		if out[i].Name == "default" && out[j].Name != "default" {
			return true
		}
		if out[i].Name != "default" && out[j].Name == "default" {
			return false
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func cleanPathList(items []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(items))
	for _, it := range items {
		s := strings.TrimSpace(it)
		if s == "" {
			continue
		}
		s = filepath.Clean(expandHomePath(s))
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, pt := range parts {
		if s := strings.TrimSpace(pt); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func cmdProfile(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool profile <list|add|set|remove|path|inspect|mcp|skill> ...")
	}
	switch args[0] {
	case "list", "ls":
		cmdProfileList(p)
	case "add", "create":
		cmdProfileAdd(p, args[1:])
	case "set", "update":
		cmdProfileSet(p, args[1:])
	case "remove", "rm", "delete":
		cmdProfileRemove(p, args[1:])
	case "path":
		cmdProfilePath(p, args[1:])
	case "inspect", "show":
		cmdProfileInspect(p, args[1:])
	case "mcp":
		cmdProfileMCP(p, args[1:])
	case "skill", "skills":
		cmdProfileSkill(p, args[1:])
	default:
		fatal("unknown profile subcommand %q (expected: list, add, set, remove, path, inspect, mcp, skill)", args[0])
	}
}

func cmdProfileList(p Paths) {
	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"profiles":  st.Profiles,
		"defaults":  st.Defaults,
		"harnesses": st.Harnesses,
	})
}

func cmdProfileAdd(p Paths, args []string) {
	var pos []string
	var flagArgs []string
	for _, a := range args {
		if len(flagArgs) > 0 || strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		} else {
			pos = append(pos, a)
		}
	}

	fs := flag.NewFlagSet("profile add", flag.ExitOnError)
	promptFlag := fs.String("system-prompt", "", "system prompt applied inside the harness")
	enabledFlag := fs.Bool("enabled", true, "globally enabled for orchestration")
	allowBrowserFlag := fs.Bool("allow-browser", false, "allow workers on this profile to use the isolated Pool browser")
	proxyFlag := fs.String("sandbox-proxy", SandboxProxySameAsAccount, "sandbox internet proxy: same_as_account, direct, or <proxy-id>")
	extraROFlag := fs.String("extra-ro", "", "comma-separated extra read-only host paths")
	extraRWFlag := fs.String("extra-rw", "", "comma-separated extra read-write host paths")
	_ = fs.Parse(flagArgs)
	pos = append(pos, fs.Args()...)

	if len(pos) < 2 {
		fatal("usage: herdr-pool profile add <%s> <name> [--system-prompt \"...\"] [--enabled=true] [--allow-browser=false] [--sandbox-proxy=same_as_account|direct|<proxy-id>]", supportedHarnessPipe())
	}
	spec, _, ok := findHarnessSpec(pos[0])
	if !ok {
		fatal("unsupported harness %q", pos[0])
	}
	name, err := validateProfileName(pos[1])
	if err != nil {
		fatal("%v", err)
	}

	var added ProfileInfo
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		normProxy, err := normalizeSandboxProxy(*proxyFlag, reg.Proxies, false)
		if err != nil {
			return err
		}
		dir := p.ProfileDir(spec.Meta.ID, name)
		if _, err := os.Stat(dir); err == nil {
			return fmt.Errorf("profile %s/%s already exists", spec.Meta.ID, name)
		}
		if err := spec.InitProfileDir(dir); err != nil {
			_ = os.RemoveAll(dir)
			return err
		}
		meta := ProfileMeta{
			Harness:      spec.Meta.ID,
			Name:         name,
			SystemPrompt: workerLaunchPrompt(name, *promptFlag),
			Enabled:      *enabledFlag,
			AllowBrowser: *allowBrowserFlag,
			SandboxProxy: normProxy,
			ExtraROPaths: cleanPathList(splitCSV(*extraROFlag)),
			ExtraRWPaths: cleanPathList(splitCSV(*extraRWFlag)),
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		}
		if err := saveProfileMeta(dir, meta); err != nil {
			_ = os.RemoveAll(dir)
			return err
		}
		added, err = loadProfileInfo(p, spec.Meta.ID, name)
		if err != nil {
			return err
		}
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"added":      added,
		"profiles":   st.Profiles,
		"defaults":   st.Defaults,
		"harnesses":  st.Harnesses,
		"accounts":   st.Accounts,
		"containers": st.Containers,
		"proxies":    st.Proxies,
		"spaces":     st.Spaces,
	})
}

func updateProfile(p Paths, reg *Registry, harness, name string, opts ProfileUpdateOpts) (ProfileInfo, bool, error) {
	cur, err := loadProfileInfo(p, harness, name)
	if err != nil {
		return ProfileInfo{}, false, err
	}

	targetName := cur.Name
	targetDir := cur.Path
	renamed := false
	oldID := cur.ID
	if strings.TrimSpace(opts.NewName) != "" {
		validNew, err := validateProfileName(opts.NewName)
		if err != nil {
			return ProfileInfo{}, false, err
		}
		if validNew != cur.Name {
			newDir := p.ProfileDir(harness, validNew)
			if !strings.HasPrefix(cur.Path, p.HarnessesDir+string(os.PathSeparator)) ||
				!strings.HasPrefix(newDir, p.HarnessesDir+string(os.PathSeparator)) {
				return ProfileInfo{}, false, errors.New("refusing to rename profile outside harnesses directory")
			}
			if _, err := os.Stat(newDir); err == nil {
				return ProfileInfo{}, false, fmt.Errorf("profile %s/%s already exists", harness, validNew)
			}
			if err := os.Rename(cur.Path, newDir); err != nil {
				return ProfileInfo{}, false, fmt.Errorf("rename profile dir: %w", err)
			}
			targetName = validNew
			targetDir = newDir
			renamed = true
		}
	}

	meta := ProfileMeta{
		Harness:      cur.Harness,
		Name:         targetName,
		SystemPrompt: cur.SystemPrompt,
		Enabled:      cur.Enabled,
		AllowBrowser: cur.AllowBrowser,
		SandboxProxy: cur.SandboxProxy,
		ExtraROPaths: cur.ExtraROPaths,
		ExtraRWPaths: cur.ExtraRWPaths,
		CreatedAt:    cur.CreatedAt,
	}
	if opts.SystemPromptSet {
		meta.SystemPrompt = strings.TrimSpace(opts.SystemPrompt)
	}
	if opts.EnabledSet {
		meta.Enabled = opts.Enabled
	}
	if opts.AllowBrowserSet {
		meta.AllowBrowser = opts.AllowBrowser
	}
	if opts.SandboxProxy != "" {
		v, err := normalizeSandboxProxy(opts.SandboxProxy, reg.Proxies, false)
		if err != nil {
			if renamed {
				_ = os.Rename(targetDir, cur.Path)
			}
			return ProfileInfo{}, false, err
		}
		meta.SandboxProxy = v
	}
	if opts.ExtraROSet {
		meta.ExtraROPaths = cleanPathList(opts.ExtraROPaths)
	}
	if opts.ExtraRWSet {
		meta.ExtraRWPaths = cleanPathList(opts.ExtraRWPaths)
	}
	if err := saveProfileMeta(targetDir, meta); err != nil {
		if renamed {
			_ = os.Rename(targetDir, cur.Path)
		}
		return ProfileInfo{}, false, err
	}

	regChanged := false
	if renamed {
		newID := harness + "/" + targetName
		for k, sp := range reg.Spaces {
			spaceChanged := false
			if len(sp.AllowedProfiles) > 0 {
				seen := map[string]bool{}
				updatedAllowed := make([]string, 0, len(sp.AllowedProfiles))
				for _, pid := range sp.AllowedProfiles {
					if pid == oldID {
						pid = newID
						spaceChanged = true
					}
					if !seen[pid] {
						seen[pid] = true
						updatedAllowed = append(updatedAllowed, pid)
					}
				}
				sp.AllowedProfiles = updatedAllowed
			}
			if sp.ProfileProxies != nil {
				if val, ok := sp.ProfileProxies[oldID]; ok {
					delete(sp.ProfileProxies, oldID)
					sp.ProfileProxies[newID] = val
					spaceChanged = true
				}
			}
			if spaceChanged {
				reg.Spaces[k] = sp
				regChanged = true
			}
		}
		if home, herr := os.UserHomeDir(); herr == nil && home != "" {
			oldTpl := filepath.Join(home, ".config", "herdr-core", "templates", fmt.Sprintf("pool-%s-%s.md", harness, cur.Name))
			_ = os.Remove(oldTpl)
		}
	}

	updated, err := loadProfileInfo(p, harness, targetName)
	if err != nil {
		return ProfileInfo{}, regChanged, err
	}
	return updated, regChanged, nil
}

func cmdProfileSet(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool profile set <harness/name> [--name <new-name>] [--system-prompt \"...\"] [--enabled=true|false] [--allow-browser=true|false] [--sandbox-proxy=...] [--extra-ro=/a,/b]")
	}
	profileID := strings.TrimSpace(args[0])
	harness, name, err := parseProfileID(profileID)
	if err != nil {
		fatal("%v", err)
	}

	fs := flag.NewFlagSet("profile set", flag.ExitOnError)
	nameFlag := fs.String("name", "", "new profile name")
	promptFlag := fs.String("system-prompt", "", "new system prompt applied inside the harness")
	enabledStr := fs.String("enabled", "", "true or false")
	allowBrowserStr := fs.String("allow-browser", "", "true or false")
	proxyStr := fs.String("sandbox-proxy", "", "same_as_account, direct, or <proxy-id>")
	extraROStr := fs.String("extra-ro", "", "comma-separated extra read-only host paths (or 'none' to clear)")
	extraRWStr := fs.String("extra-rw", "", "comma-separated extra read-write host paths (or 'none' to clear)")
	_ = fs.Parse(args[1:])

	// Detect whether --system-prompt, --extra-ro, or --extra-rw was explicitly passed
	promptSet := false
	extraROSet := false
	extraRWSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "system-prompt" {
			promptSet = true
		}
		if f.Name == "extra-ro" {
			extraROSet = true
		}
		if f.Name == "extra-rw" {
			extraRWSet = true
		}
	})

	opts := ProfileUpdateOpts{
		NewName:         strings.TrimSpace(*nameFlag),
		SystemPromptSet: promptSet,
		SystemPrompt:    *promptFlag,
		SandboxProxy:    strings.TrimSpace(*proxyStr),
		ExtraROSet:      extraROSet,
		ExtraRWSet:      extraRWSet,
	}
	if *enabledStr != "" {
		v, err := strconv.ParseBool(*enabledStr)
		if err != nil {
			fatal("invalid --enabled: %v", err)
		}
		opts.EnabledSet = true
		opts.Enabled = v
	}
	if *allowBrowserStr != "" {
		v, err := strconv.ParseBool(*allowBrowserStr)
		if err != nil {
			fatal("invalid --allow-browser: %v", err)
		}
		opts.AllowBrowserSet = true
		opts.AllowBrowser = v
	}
	if extraROSet {
		raw := strings.TrimSpace(*extraROStr)
		if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
			opts.ExtraROPaths = []string{}
		} else {
			opts.ExtraROPaths = cleanPathList(splitCSV(raw))
		}
	}
	if extraRWSet {
		raw := strings.TrimSpace(*extraRWStr)
		if raw == "" || strings.EqualFold(raw, "none") || raw == "-" {
			opts.ExtraRWPaths = []string{}
		} else {
			opts.ExtraRWPaths = cleanPathList(splitCSV(raw))
		}
	}

	var updated ProfileInfo
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		var regChanged bool
		updated, regChanged, err = updateProfile(p, &reg, harness, name, opts)
		if err != nil {
			return err
		}
		if regChanged {
			if err := saveRegistry(p, reg); err != nil {
				return err
			}
		}
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	if opts.AllowBrowserSet && !opts.AllowBrowser {
		closeProfileWorkerBrowsers(p, updated.ID, harness+"/"+name)
	}
	printJSON(map[string]any{
		"profile":    updated,
		"profiles":   st.Profiles,
		"defaults":   st.Defaults,
		"harnesses":  st.Harnesses,
		"accounts":   st.Accounts,
		"containers": st.Containers,
		"proxies":    st.Proxies,
		"spaces":     st.Spaces,
	})
}

func cmdProfileRemove(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool profile remove <harness/name>")
	}
	harness, name, err := parseProfileID(args[0])
	if err != nil {
		fatal("%v", err)
	}
	targetID := harness + "/" + name

	var st PoolStatus
	err = p.withLock(func() error {
		dir := p.ProfileDir(harness, name)
		if !strings.HasPrefix(dir, p.HarnessesDir+string(os.PathSeparator)) {
			return errors.New("refusing to remove path outside harnesses directory")
		}
		if _, err := os.Stat(dir); err != nil {
			return fmt.Errorf("profile %s not found", targetID)
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		// Clean up space policies referencing this removed profile
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		changed := false
		for k, sp := range reg.Spaces {
			var filtered []string
			for _, pid := range sp.AllowedProfiles {
				if pid == targetID {
					changed = true
					continue
				}
				filtered = append(filtered, pid)
			}
			sp.AllowedProfiles = filtered
			if sp.ProfileProxies != nil {
				if _, ok := sp.ProfileProxies[targetID]; ok {
					delete(sp.ProfileProxies, targetID)
					changed = true
				}
			}
			reg.Spaces[k] = sp
		}
		if changed {
			if err := saveRegistry(p, reg); err != nil {
				return err
			}
		}
		st, err = computeCurrentStatus(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdProfilePath(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool profile path <harness/name>")
	}
	harness, name, err := parseProfileID(args[0])
	if err != nil {
		fatal("%v", err)
	}
	info, err := loadProfileInfo(p, harness, name)
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"id":   info.ID,
		"path": info.Path,
	})
}
