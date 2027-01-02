package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"herdr-pool/shared/zcodecatalog"
)

type SessionMeta struct {
	RunID                  string `json:"run_id"`
	ParentRunID            string `json:"parent_run_id,omitempty"`
	NativeSessionID        string `json:"native_session_id,omitempty"`
	NativeSessionVerified  bool   `json:"native_session_verified,omitempty"`
	TerminalID             string `json:"terminal_id,omitempty"`
	Harness                string `json:"harness"`
	Profile                string `json:"profile"`
	Orchestrator           bool   `json:"orchestrator,omitempty"`
	AccountID              string `json:"account_id"`
	GoogleRouter           bool   `json:"google_router,omitempty"`
	APIPoolProvider        string `json:"api_pool_provider,omitempty"`     // Display only. AccountID retains the launch account.
	APIActivityProvider    string `json:"api_activity_provider,omitempty"` // Live monitor, including explicitly pinned API keys.
	Model                  string `json:"model,omitempty"`
	Effort                 string `json:"effort,omitempty"`
	JevSelected            bool   `json:"jev_selected,omitempty"`
	JevProvider            string `json:"jev_provider,omitempty"`
	JevModel               string `json:"jev_model,omitempty"`
	HindsightBank          string `json:"hindsight_bank,omitempty"`
	HindsightDir           string `json:"hindsight_dir,omitempty"`
	WorkerWorktreeRepo     string `json:"worker_worktree_repo,omitempty"`
	WorkerWorktreeBranch   string `json:"worker_worktree_branch,omitempty"`
	WorkerWorktreeIdentity string `json:"worker_worktree_identity,omitempty"`
	SpaceKey               string `json:"space_key"`
	SpaceID                string `json:"space_id,omitempty"`
	Cwd                    string `json:"cwd"`
	Task                   string `json:"task,omitempty"`
	NetworkMode            string `json:"network_mode"`
	SandboxProxy           string `json:"sandbox_proxy"`
	EditProfile            bool   `json:"edit_profile,omitempty"`
	ExternalDataMount      bool   `json:"external_data_mount,omitempty"`
	StartedAt              string `json:"started_at"`
	EndedAt                string `json:"ended_at,omitempty"`
	ExitCode               *int   `json:"exit_code,omitempty"`
}

func canUseUnrankedAccountFallback(harness string, isOrchestrator, editProfile bool) bool {
	return editProfile || (isOrchestrator && !strings.EqualFold(harness, "zcode") && !strings.EqualFold(harness, "opencode"))
}

// ZCode accounts are always policy-ranked; only profile editing may select a
// ZCode account without a ranked quota snapshot.
func canUseUnrankedAccountFallbackFor(harness string, isOrchestrator, editProfile bool, acc AccountStatus) bool {
	if !accountSupportsHarnessStatus(acc, harness) {
		return false
	}
	if isZcodeAccountStatus(acc) {
		return editProfile
	}
	return canUseUnrankedAccountFallback(harness, isOrchestrator, editProfile)
}

func isZcodeAccountAllowed(policy ResolvedSpacePolicy, accountID string) bool {
	return slices.Contains(policy.AllowedAccounts, accountID)
}

func (p Paths) SessionDir(runID string) string {
	return filepath.Join(p.SessionsDir, runID)
}

// A handoff carries the task and transcript into a fresh state directory.
// Only a native resume reopens the original session database.
func workerContinuationIDs(source SessionMeta, resume bool) (parentRunID, nativeSessionID string) {
	if resume {
		return source.ParentRunID, source.NativeSessionID
	}
	return source.RunID, ""
}

func generateRunID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("run-%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(b))
}

func saveSessionMeta(dir string, meta SessionMeta) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := filepath.Join(dir, "meta.json")
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func loadSessionMeta(dir string) (SessionMeta, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return SessionMeta{}, err
	}
	var meta SessionMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return SessionMeta{}, err
	}
	return meta, nil
}

// apiPoolProviderForLaunch records only the gateway provider for an actual
// unpinned online OpenCode API-key launch. Pinned, OAuth, offline and other
// launches keep their actual account identity.
func apiPoolProviderForLaunch(harness string, isAPIKey bool, provider apiKeyProvider, pinned bool, netMode string) string {
	if !isAPIKey || pinned || !provider.OpenCode || !isOpencodeAPIAccount(harness, provider.ID) {
		return ""
	}
	switch strings.TrimSpace(netMode) {
	case NetModeHost, NetModeIsolated:
		return provider.ID
	}
	return ""
}

func resolveHarnessBinary(reg Registry, spec HarnessSpec) (string, error) {
	switch spec.Meta.ID {
	case "agy":
		if reg.AgyBin != "" {
			if _, err := os.Stat(reg.AgyBin); err == nil {
				return reg.AgyBin, nil
			}
		}
	case "codex":
		if reg.CodexBin != "" {
			if _, err := os.Stat(reg.CodexBin); err == nil {
				return reg.CodexBin, nil
			}
		}
	case "zcode":
		if reg.ZcodeBin != "" {
			if _, err := os.Stat(reg.ZcodeBin); err == nil {
				return reg.ZcodeBin, nil
			}
		}
	case "opencode":
		if reg.OpencodeBin != "" {
			if _, err := os.Stat(reg.OpencodeBin); err == nil {
				return reg.OpencodeBin, nil
			}
		}
	case "kimi":
		if reg.KimiBin != "" {
			if _, err := os.Stat(reg.KimiBin); err == nil {
				return reg.KimiBin, nil
			}
		}
	}
	if resolved, err := exec.LookPath(spec.DefaultBin); err == nil && resolved != "" {
		return resolved, nil
	}
	home, _ := os.UserHomeDir()
	cand := filepath.Join(home, ".local", "bin", spec.DefaultBin)
	if _, err := os.Stat(cand); err == nil {
		return cand, nil
	}
	return "", fmt.Errorf("binary for harness %q (%s) not found on host", spec.Meta.ID, spec.DefaultBin)
}

// launchBinaryPath returns the fully resolved path used to exec a harness binary.
// The sandbox mounts a symlink's resolved directory, but bwrap may bind-mount over a
// directory on the symlink chain (Codex's ~/.codex becomes the session state dir).
// Exec'ing the symlink path then fails with ENOENT even though the binary is mounted.
func launchBinaryPath(binPath string) string {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return binPath
	}
	resolved, err := filepath.EvalSymlinks(binPath)
	if err != nil || resolved == "" {
		return binPath
	}
	return resolved
}

func writeSandboxSyncFileAtomic(target string, raw []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(target)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func syncSandboxFiles(p Paths, specs []SyncFileSpec) {
	for i := range specs {
		sf := &specs[i]
		curHash, curMod, ok := fileSHA256AndMod(sf.SandboxPath)
		if !ok {
			continue
		}
		if curHash == sf.OrigHash && curMod == sf.OrigModNano {
			continue
		}
		raw, err := os.ReadFile(sf.SandboxPath)
		if err != nil || len(raw) == 0 {
			continue
		}
		if sf.TransformBeforeSync != nil {
			transformed, terr := sf.TransformBeforeSync(raw)
			if terr != nil || len(transformed) == 0 {
				continue
			}
			raw = transformed
		}
		if sf.IsOAuth {
			if _, _, err := normalizeAndValidateOAuth(sf.Harness, raw); err != nil {
				continue
			}
			if err := p.withLock(func() error {
				// Guard against overwriting an even newer vault file
				if _, targetMod, exists := fileSHA256AndMod(sf.TargetPath); exists && targetMod > curMod {
					return nil
				}
				return writeSandboxSyncFileAtomic(sf.TargetPath, raw, sf.Mode)
			}); err == nil {
				sf.OrigHash = curHash
				sf.OrigModNano = curMod
			}
		} else {
			write := func() error {
				return writeSandboxSyncFileAtomic(sf.TargetPath, raw, sf.Mode)
			}
			var werr error
			if p.LockFile != "" {
				werr = p.withLock(write)
			} else {
				werr = write()
			}
			if werr == nil {
				sf.OrigHash = curHash
				sf.OrigModNano = curMod
			}
		}
	}
}

func rewriteLoopbackForPasta(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := parseProxyURLForRewrite(rawURL)
	if err != nil {
		return rawURL
	}
	return u
}

func parseProxyURLForRewrite(rawURL string) (string, error) {
	parsed, err := parseSocks5Proxy(rawURL)
	if err != nil {
		return rawURL, err
	}
	if isLoopbackHost(parsed.Host) {
		replaced := strings.Replace(parsed.URL, "@"+parsed.Host+":", "@169.254.1.2:", 1)
		if replaced == parsed.URL {
			replaced = strings.Replace(parsed.URL, "://"+parsed.Host+":", "://169.254.1.2:", 1)
		}
		return replaced, nil
	}
	return parsed.URL, nil
}

func resolveExtraPathForSafety(p string) string {
	p = filepath.Clean(strings.TrimSpace(p))
	if p == "" || p == "." {
		return p
	}
	if !filepath.IsAbs(p) {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
	}
	return resolveExtraPathSymlinks(p, 0)
}

func resolveExtraPathSymlinks(p string, depth int) string {
	if depth > 40 {
		return filepath.Clean(p)
	}
	p = filepath.Clean(p)
	info, err := os.Lstat(p)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if target, rerr := os.Readlink(p); rerr == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(p), target)
				}
				return resolveExtraPathSymlinks(target, depth+1)
			}
		}
		if resolved, rerr := filepath.EvalSymlinks(p); rerr == nil {
			return resolved
		}
		return p
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	if os.IsNotExist(err) {
		return filepath.Join(resolveExtraPathSymlinks(parent, depth), filepath.Base(p))
	}
	if resolved, rerr := filepath.EvalSymlinks(p); rerr == nil {
		return resolved
	}
	return filepath.Join(resolveExtraPathSymlinks(parent, depth), filepath.Base(p))
}

func extraPathOverlaps(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || isChildPath(a, b) || isChildPath(b, a)
}

// isSafeExtraMountPath rejects both descendants and ancestors of sensitive
// host/Pool directories, after resolving symlinks along existing and
// prospective path components. Pool-owned read-only mounts (MCP servers and
// shared skills) are allowed when they are already mounted by Pool itself.
func isSafeExtraMountPath(realHome string, paths Paths, rawPath string, allowPoolMounted bool) bool {
	raw := filepath.Clean(strings.TrimSpace(rawPath))
	if raw == "" || raw == "." || raw == "/" {
		return false
	}
	realHome = filepath.Clean(strings.TrimSpace(realHome))
	if realHome == "" {
		return false
	}
	resolved := resolveExtraPathForSafety(raw)
	resolvedHome := resolveExtraPathForSafety(realHome)
	if raw == realHome || raw == resolvedHome || resolved == realHome || resolved == resolvedHome || resolved == "/" {
		return false
	}

	hardSensitive := []string{
		filepath.Join(realHome, ".ssh"),
		filepath.Join(realHome, ".gnupg"),
		filepath.Join(realHome, ".aws"),
		filepath.Join(realHome, ".kube"),
		filepath.Join(realHome, ".config", "herdr-app"),
		filepath.Join(realHome, ".config", "herdr-core"),
		filepath.Join(realHome, ".local", "share", "herdr-pool", "vaults"),
		filepath.Join(realHome, ".local", "share", "herdr-pool", "leases"),
		filepath.Join(realHome, ".local", "share", "herdr-pool", "sessions"),
		paths.VaultsDir,
		paths.LeasesDir,
		paths.SessionsDir,
		paths.RegistryFile,
	}
	for _, s := range hardSensitive {
		if strings.TrimSpace(s) == "" {
			continue
		}
		rs := resolveExtraPathForSafety(s)
		if rs == "" || rs == "/" {
			continue
		}
		for _, candidate := range []string{raw, resolved} {
			if candidate == rs || isChildPath(rs, candidate) || isChildPath(candidate, rs) {
				return false
			}
		}
	}

	if allowPoolMounted {
		exempt := []string{}
		addExempt := func(baseDir, sub string) {
			if strings.TrimSpace(baseDir) == "" {
				return
			}
			full := baseDir
			if sub != "" {
				full = filepath.Join(baseDir, sub)
			}
			if fi, err := os.Lstat(full); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				return
			}
			resolvedBase := resolveExtraPathForSafety(baseDir)
			resolvedFull := resolveExtraPathForSafety(full)
			if resolvedFull == "" || resolvedFull == "/" {
				return
			}
			if sub != "" && resolvedBase != "" && resolvedFull != resolvedBase && !isChildPath(resolvedBase, resolvedFull) {
				return
			}
			exempt = append(exempt, resolvedFull)
		}
		if strings.TrimSpace(paths.MCPDir) != "" {
			addExempt(filepath.Dir(paths.MCPDir), filepath.Base(paths.MCPDir))
		}
		if strings.TrimSpace(paths.SharedSkillsDir) != "" {
			addExempt(filepath.Dir(paths.SharedSkillsDir), filepath.Base(paths.SharedSkillsDir))
		}
		for _, base := range []string{paths.DataDir, filepath.Join(realHome, ".local", "share", "herdr-pool")} {
			for _, safe := range []string{"mcp", "ida-profile", "lsp"} {
				addExempt(base, safe)
			}
		}
		for _, base := range []string{paths.ConfigDir, filepath.Join(realHome, ".config", "herdr-pool")} {
			for _, safe := range []string{"shared-skills", "orchestrator-skill"} {
				addExempt(base, safe)
			}
		}
		for _, dir := range exempt {
			if dir != "" && dir != "/" && (resolved == dir || isChildPath(dir, resolved)) {
				return true
			}
		}
	}

	sensitive := []string{
		filepath.Join(realHome, ".ssh"),
		filepath.Join(realHome, ".gnupg"),
		filepath.Join(realHome, ".aws"),
		filepath.Join(realHome, ".kube"),
		filepath.Join(realHome, ".config", "herdr-pool"),
		filepath.Join(realHome, ".config", "herdr-app"),
		filepath.Join(realHome, ".config", "herdr-core"),
		filepath.Join(realHome, ".local", "share", "herdr-pool"),
		filepath.Join(resolvedHome, ".ssh"),
		filepath.Join(resolvedHome, ".gnupg"),
		filepath.Join(resolvedHome, ".aws"),
		filepath.Join(resolvedHome, ".kube"),
		filepath.Join(resolvedHome, ".config", "herdr-pool"),
		filepath.Join(resolvedHome, ".config", "herdr-app"),
		filepath.Join(resolvedHome, ".config", "herdr-core"),
		filepath.Join(resolvedHome, ".local", "share", "herdr-pool"),
	}
	for _, p := range []string{paths.ConfigDir, paths.DataDir, paths.VaultsDir, paths.LeasesDir, paths.SessionsDir} {
		if strings.TrimSpace(p) != "" {
			sensitive = append(sensitive, filepath.Clean(p), resolveExtraPathForSafety(p))
		}
	}

	candidates := []string{raw, resolved}
	for _, f := range sensitive {
		if f == "" {
			continue
		}
		resolvedF := resolveExtraPathForSafety(f)
		for _, cand := range candidates {
			for _, root := range []string{f, resolvedF} {
				if extraPathOverlaps(root, cand) {
					return false
				}
			}
		}
	}
	return true
}

func isSafeExtraRWPath(realHome, p string) bool {
	return isSafeExtraMountPath(realHome, Paths{}, p, false)
}

func isSafeExtraROPath(realHome, p string) bool {
	return isSafeExtraMountPath(realHome, Paths{}, p, true)
}

// Neither the plugin nor its control socket belongs in an agent filesystem.
// Check optional bindings before bubblewrap can put them back over the
// private HOME. Workers must also stay outside the desktop's control paths.
func checkBrowserMounts(home string, p Paths, ws WorkspaceResolution, orchestrator bool, extraRO, extraRW []string) error {
	b := browserPaths(home)
	private := []string{filepath.Dir(b.plugin), b.state}
	if !orchestrator {
		app := os.Getenv("HERDR_APP_HOME")
		if app == "" {
			app = filepath.Join(home, ".config", "herdr-app")
		}
		private = append(private, filepath.Join(app, "herdr-app.sock"), p.LeasesDir,
			p.SessionsDir, filepath.Join(p.DataDir, "orchestrator-state"), filepath.Join(p.DataDir, "profile-state"), os.Getenv("HC_SOCKET"), os.Getenv("HC_TERMINAL_SOCKET"))
		if runtime := os.Getenv("XDG_RUNTIME_DIR"); runtime != "" {
			private = append(private, filepath.Join(runtime, "herdr-core"))
		}
	}
	bindings := append(cleanPathList(extraRO), cleanPathList(extraRW)...)
	repo := ws.MainRepo
	if repo == "" {
		repo = ws.SpaceKey
	}
	for _, path := range []string{repo, ws.WorktreesDir, ws.Cwd} {
		if path != "" && path != home && path != "/" {
			bindings = append(bindings, path)
		}
	}
	for _, path := range bindings {
		resolved, _ := filepath.EvalSymlinks(path)
		for _, protected := range private {
			if !filepath.IsAbs(protected) {
				continue
			}
			for _, candidate := range []string{path, resolved} {
				if candidate == protected || isChildPath(protected, candidate) || isChildPath(candidate, protected) {
					return fmt.Errorf("mount %q overlaps private Pool browser or desktop state", path)
				}
			}
		}
	}
	return nil
}

func isAutoCreatableCacheDir(realHome, p string) bool {
	p = filepath.Clean(p)
	realHome = filepath.Clean(realHome)
	allowedPrefixes := []string{
		filepath.Join(realHome, ".cache") + string(os.PathSeparator),
		filepath.Join(realHome, ".cargo") + string(os.PathSeparator),
		filepath.Join(realHome, "go") + string(os.PathSeparator),
	}
	for _, pref := range allowedPrefixes {
		if strings.HasPrefix(p, pref) {
			return true
		}
	}
	return false
}

type displayClipboardSpec struct {
	TmpfsDirs []string
	Mounts    []SandboxMount
	Env       []string
}

func parseLocalX11DisplayNum(display string) (string, bool) {
	d := strings.TrimSpace(display)
	if d == "" {
		return "", false
	}
	if strings.HasPrefix(d, "unix:") {
		d = strings.TrimPrefix(d, "unix:")
	} else if !strings.HasPrefix(d, ":") {
		return "", false
	}
	d = strings.TrimPrefix(d, ":")
	if dot := strings.IndexByte(d, '.'); dot >= 0 {
		d = d[:dot]
	}
	if d == "" {
		return "", false
	}
	for i := 0; i < len(d); i++ {
		if d[i] < '0' || d[i] > '9' {
			return "", false
		}
	}
	return d, true
}

func collectDisplayClipboardSpec(realHome string, getenv func(string) string, x11UnixDir string) displayClipboardSpec {
	var spec displayClipboardSpec
	if x11UnixDir == "" {
		x11UnixDir = "/tmp/.X11-unix"
	}
	realHome = filepath.Clean(strings.TrimSpace(realHome))
	xdgRuntime := strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
	if xdgRuntime != "" {
		if filepath.IsAbs(xdgRuntime) {
			xdgRuntime = filepath.Clean(xdgRuntime)
			if xdgRuntime == "/" {
				xdgRuntime = ""
			}
		} else {
			xdgRuntime = ""
		}
	}

	waylandDisplay := strings.TrimSpace(getenv("WAYLAND_DISPLAY"))
	display := strings.TrimSpace(getenv("DISPLAY"))
	xauth := strings.TrimSpace(getenv("XAUTHORITY"))
	sessionType := strings.TrimSpace(getenv("XDG_SESSION_TYPE"))

	hasWayland := false
	hasX11 := false
	needRuntimeTmpfs := false

	// Wayland display socket (read/write socket bind inside private 0700 tmpfs XDG_RUNTIME_DIR)
	if waylandDisplay != "" {
		var waylandSock string
		if filepath.IsAbs(waylandDisplay) {
			waylandSock = filepath.Clean(waylandDisplay)
		} else if xdgRuntime != "" && !strings.ContainsAny(waylandDisplay, `/\`) && waylandDisplay != "." && waylandDisplay != ".." {
			waylandSock = filepath.Join(xdgRuntime, waylandDisplay)
		}
		if waylandSock != "" {
			if fi, err := os.Stat(waylandSock); err == nil && fi.Mode()&os.ModeSocket != 0 {
				hasWayland = true
				if xdgRuntime != "" && strings.HasPrefix(waylandSock, xdgRuntime+string(os.PathSeparator)) {
					needRuntimeTmpfs = true
				}
				spec.Mounts = append(spec.Mounts, SandboxMount{
					Src:      waylandSock,
					Dst:      waylandSock,
					ReadOnly: false,
				})
				spec.Env = append(spec.Env, "WAYLAND_DISPLAY="+waylandDisplay)
			}
		}
	}

	// X11 / XWayland display socket + optional XAUTHORITY (read-only)
	if num, ok := parseLocalX11DisplayNum(display); ok {
		x11Sock := filepath.Join(x11UnixDir, "X"+num)
		if fi, err := os.Stat(x11Sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			hasX11 = true
			spec.Mounts = append(spec.Mounts, SandboxMount{
				Src:      x11Sock,
				Dst:      x11Sock,
				ReadOnly: false,
			})
			spec.Env = append(spec.Env, "DISPLAY="+display)

			if xauth != "" && filepath.IsAbs(xauth) {
				xauth = filepath.Clean(xauth)
				if fi, err := os.Stat(xauth); err == nil && fi.Mode().IsRegular() {
					if xdgRuntime != "" && strings.HasPrefix(xauth, xdgRuntime+string(os.PathSeparator)) {
						needRuntimeTmpfs = true
					}
					spec.Mounts = append(spec.Mounts, SandboxMount{
						Src:      xauth,
						Dst:      xauth,
						ReadOnly: true,
					})
					spec.Env = append(spec.Env, "XAUTHORITY="+xauth)
				}
			}
		}
	}

	// Provide a private empty 0700 XDG_RUNTIME_DIR so ONLY the mounted Wayland socket/XAUTHORITY
	// are visible (keeping herdr-core, D-Bus, keyring, ssh-agent, gpg, podman hidden).
	if (needRuntimeTmpfs || (hasWayland && xdgRuntime != "")) && xdgRuntime != "" {
		if xdgRuntime != "/" && xdgRuntime != "/tmp" && xdgRuntime != realHome {
			spec.TmpfsDirs = append(spec.TmpfsDirs, xdgRuntime)
		}
		spec.Env = append(spec.Env, "XDG_RUNTIME_DIR="+xdgRuntime)
	}

	if (hasWayland || hasX11) && sessionType != "" {
		spec.Env = append(spec.Env, "XDG_SESSION_TYPE="+sessionType)
	}

	return spec
}

func collectOrchestratorSandboxSpec(realHome string, p Paths, getenv func(string) string) displayClipboardSpec {
	var spec displayClipboardSpec
	realHome = filepath.Clean(strings.TrimSpace(realHome))
	seenMount := map[string]bool{}
	addMount := func(src string, ro, try bool) {
		src = filepath.Clean(strings.TrimSpace(src))
		if src == "" || src == "/" || src == realHome || seenMount[src] {
			return
		}
		if !try {
			if _, err := os.Stat(src); err != nil {
				return
			}
		}
		seenMount[src] = true
		spec.Mounts = append(spec.Mounts, SandboxMount{
			Src:      src,
			Dst:      src,
			ReadOnly: ro,
			Try:      try,
		})
	}

	// Pool config & data (needed for herdr-pool available/select/sessions/handoff)
	addMount(p.ConfigDir, false, false)
	addMount(p.DataDir, false, false)

	// Protect the installed directory inside the writable config mount.
	// A directory bind lets running orchestrators see atomic SKILL.md updates.
	if skillDir := resolveOrchestratorSkillSource(p); skillDir != "" {
		addMount(skillDir, true, true)
	}

	// Herdr Core & Herdr App configs/sockets
	addMount(filepath.Join(realHome, ".config", "herdr-core"), false, true)
	herdrAppHome := strings.TrimSpace(getenv("HERDR_APP_HOME"))
	if herdrAppHome == "" {
		herdrAppHome = filepath.Join(realHome, ".config", "herdr-app")
	}
	addMount(herdrAppHome, false, true)

	// Herdr worktrees root so orchestrators can create/remove worktrees for parallel workers
	wtRoot := filepath.Join(realHome, ".herdr", "worktrees")
	_ = os.MkdirAll(wtRoot, 0o755)
	addMount(wtRoot, false, true)

	// Mount only the herdr-core runtime socket directory inside private XDG_RUNTIME_DIR tmpfs
	xdgRuntime := strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
	if xdgRuntime != "" && filepath.IsAbs(xdgRuntime) {
		xdgRuntime = filepath.Clean(xdgRuntime)
		if xdgRuntime == "/" || xdgRuntime == "/tmp" || xdgRuntime == realHome {
			xdgRuntime = ""
		}
	} else {
		xdgRuntime = ""
	}

	needRuntimeTmpfs := false
	hcSockDirs := []string{}
	for _, k := range []string{"HC_TERMINAL_SOCKET", "HC_SOCKET"} {
		if v := strings.TrimSpace(getenv(k)); v != "" && filepath.IsAbs(v) {
			hcSockDirs = append(hcSockDirs, filepath.Dir(filepath.Clean(v)))
		}
	}
	if xdgRuntime != "" {
		hcSockDirs = append(hcSockDirs, filepath.Join(xdgRuntime, "herdr-core"))
	}
	for _, d := range hcSockDirs {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			if xdgRuntime != "" && strings.HasPrefix(d, xdgRuntime+string(os.PathSeparator)) {
				needRuntimeTmpfs = true
			}
			addMount(d, false, false)
		}
	}
	if needRuntimeTmpfs && xdgRuntime != "" {
		spec.TmpfsDirs = append(spec.TmpfsDirs, xdgRuntime)
		spec.Env = append(spec.Env, "XDG_RUNTIME_DIR="+xdgRuntime)
	}

	spec.Env = append(spec.Env, "HERDR_POOL_ORCHESTRATOR=1")
	for _, k := range []string{
		"HC_TERMINAL_SOCKET",
		"HC_TERMINAL_ID",
		"HC_SCOPE",
		"HC_SOCKET",
		"HC_SESSION",
		"HERDR_APP_HOME",
		"HERDR_POOL_CONFIG_DIR",
		"HERDR_POOL_DATA_DIR",
	} {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			spec.Env = append(spec.Env, k+"="+v)
		}
	}
	return spec
}

func buildBwrapArgs(
	realHome string,
	p Paths,
	ws WorkspaceResolution,
	netMode string,
	layout *SandboxLayout,
	extraRO []string,
	extraRW []string,
	envVars []string,
	launchArgv []string,
) []string {
	args := []string{
		"--die-with-parent",
		"--unshare-pid",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
	}
	if layout.GPUAccess {
		args = append(args, gpuDeviceArgs("/dev", "/sys")...)
		for _, path := range []string{"/etc/vulkan", "/etc/glvnd", "/etc/OpenCL/vendors"} {
			args = append(args, "--ro-bind-try", path, path)
		}
	}

	if netMode == NetModeHost {
		// Expose the TUN device when present, without granting network capabilities.
		const tunDevice = "/dev/net/tun"
		args = append(args, "--share-net", "--dev-bind-try", tunDevice, tunDevice)
	} else {
		// isolated (wrapped by pasta) or offline (no pasta)
		if netMode == NetModeOffline {
			args = append(args, "--unshare-net")
		}
		// In isolated mode, pasta already created the isolated network namespace!
	}

	// Read-only host OS roots
	for _, sysDir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/opt"} {
		if _, err := os.Lstat(sysDir); err == nil {
			args = append(args, "--ro-bind-try", sysDir, sysDir)
		}
	}

	// Essential /etc entries (read-only)
	etcEntries := []string{
		"/etc/ssl",
		"/etc/ca-certificates",
		"/etc/pki",
		// Fedora OpenSSL includes this policy when Node starts (e.g. Kimi).
		"/etc/crypto-policies/back-ends/opensslcnf.config",
		"/etc/resolv.conf",
		"/etc/hosts",
		"/etc/nsswitch.conf",
		"/etc/passwd",
		"/etc/group",
		"/etc/localtime",
		"/etc/timezone",
		"/etc/alternatives",
		"/etc/ld.so.cache",
		"/etc/ld.so.conf",
		"/etc/ld.so.conf.d",
		"/etc/profile",
		"/etc/bash.bashrc",
		"/etc/gitconfig",
		"/etc/mime.types",
		"/etc/fonts",
		"/etc/protocols",
		"/etc/services",
	}
	for _, e := range etcEntries {
		args = append(args, "--ro-bind-try", e, e)
	}

	// Hide real host $HOME behind tmpfs
	args = append(args, "--tmpfs", realHome)

	// Safe host user toolchains (read-only)
	userToolDirs := []string{
		filepath.Join(realHome, ".local", "bin"),
		filepath.Join(realHome, ".cargo", "bin"),
		filepath.Join(realHome, ".rustup"),
		filepath.Join(realHome, "go", "bin"),
		filepath.Join(realHome, ".nvm"),
		filepath.Join(realHome, ".local", "share", "mise"),
		filepath.Join(realHome, ".local", "share", "uv"),
		filepath.Join(realHome, ".pyenv"),
		filepath.Join(realHome, ".bun"),
		filepath.Join(realHome, ".gitconfig"),
		filepath.Join(realHome, ".config", "git", "config"),
		filepath.Join(realHome, ".config", "git", "ignore"),
		filepath.Join(realHome, ".config", "git", "attributes"),
	}
	for _, d := range userToolDirs {
		args = append(args, "--ro-bind-try", d, d)
	}
	// Shared pool skills and local MCP servers (read-only; never exposes accounts.json or vaults)
	if p.SharedSkillsDir != "" {
		args = append(args, "--ro-bind-try", p.SharedSkillsDir, p.SharedSkillsDir)
	}
	if p.MCPDir != "" {
		args = append(args, "--ro-bind-try", p.MCPDir, p.MCPDir)
	}
	// Mask herdr-pool binary inside worker sandboxes so workers cannot invoke pool management.
	// System orchestrator sandboxes intentionally keep herdr-pool accessible.
	if !layout.IsOrchestrator {
		poolExe := filepath.Join(realHome, ".local", "bin", "herdr-pool")
		if _, err := os.Stat(poolExe); err == nil {
			args = append(args, "--ro-bind", "/dev/null", poolExe)
		}
	}

	// Extra read-only host paths (from global defaults, space policy, profile)
	for _, ro := range cleanPathList(extraRO) {
		if !isSafeExtraMountPath(realHome, p, ro, true) {
			continue
		}
		args = append(args, "--ro-bind-try", ro, ro)
	}

	// Extra read-write host paths (from global defaults, space policy, profile — e.g. build/REA/Playwright caches)
	for _, rw := range cleanPathList(extraRW) {
		if !isSafeExtraMountPath(realHome, p, rw, false) {
			continue
		}
		if _, err := os.Stat(rw); err != nil && isAutoCreatableCacheDir(realHome, rw) {
			_ = os.MkdirAll(rw, 0o755)
		}
		if _, err := os.Stat(rw); err == nil {
			args = append(args, "--bind", rw, rw)
		}
	}

	// Workspace mounts (rw): entire Space dir + Herdr worktrees dir for this repo
	boundRW := map[string]bool{}
	addRW := func(dir string) {
		dir = filepath.Clean(strings.TrimSpace(dir))
		if dir == "" || dir == "/" || dir == realHome || boundRW[dir] {
			return
		}
		if _, err := os.Stat(dir); err == nil {
			boundRW[dir] = true
			args = append(args, "--bind", dir, dir)
		}
	}
	if ws.MainRepo != "" {
		addRW(ws.MainRepo)
	} else {
		addRW(ws.SpaceKey)
	}
	if ws.WorktreesDir != "" {
		// Ensure repo worktrees dir exists if Herdr worktrees root exists or cwd is inside it
		if _, err := os.Stat(ws.WorktreesDir); err != nil && ws.IsGit {
			parent := filepath.Dir(ws.WorktreesDir)
			if _, perr := os.Stat(parent); perr == nil || strings.HasPrefix(ws.Cwd, ws.WorktreesDir) {
				_ = os.MkdirAll(ws.WorktreesDir, 0o755)
			}
		}
		addRW(ws.WorktreesDir)
	}
	addRW(ws.Cwd)

	// Private 0700 tmpfs directories (e.g. isolated XDG_RUNTIME_DIR for Wayland socket only)
	for _, dir := range cleanPathList(layout.TmpfsDirs) {
		args = append(args, "--perms", "0700", "--tmpfs", dir)
	}

	// Harness profile, runtime state & binary mounts
	for _, m := range layout.Mounts {
		flagName := "--bind"
		if m.ReadOnly && m.Try {
			flagName = "--ro-bind-try"
		} else if m.ReadOnly {
			flagName = "--ro-bind"
		} else if m.Try {
			flagName = "--bind-try"
		}
		args = append(args, flagName, m.Src, m.Dst)
	}

	// Technically block external desktop browsers & URL openers inside every
	// agent sandbox while keeping the host-side built-in Herdr Pool browser working.
	if layout.ExternalBrowserBlock != nil {
		args = append(args, layout.ExternalBrowserBlock.bwrapArgs()...)
		envVars = layout.ExternalBrowserBlock.patchEnv(envVars)
	}

	// Sanitized environment (deduplicate keys, last wins)
	args = append(args, "--clearenv")
	seenEnv := make(map[string]int, len(envVars))
	dedupEnv := make([][2]string, 0, len(envVars))
	for _, kv := range envVars {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k, v := kv[:idx], kv[idx+1:]
		if pos, ok := seenEnv[k]; ok {
			dedupEnv[pos][1] = v
		} else {
			seenEnv[k] = len(dedupEnv)
			dedupEnv = append(dedupEnv, [2]string{k, v})
		}
	}
	for _, pair := range dedupEnv {
		args = append(args, "--setenv", pair[0], pair[1])
	}
	if layout.PrivateEnvFD {
		args = append(args, "--args", "3")
	}

	args = append(args, "--chdir", ws.Cwd, "--")
	args = append(args, launchArgv...)
	return args
}

type JevRunPolicyCheck struct {
	SpaceKey           string
	IsOrchestrator     bool
	UseAutoJev         bool
	ManualOverride     bool
	EditProfile        bool
	Resume             bool
	ResumeSessionValid bool
	HasExtraArgs       bool
	InOrchestratorEnv  bool
	Profile            string
	Role               string
	Harness            string
	Model              string
	Effort             string
	Account            string
	Task               string
}

// validateJevRunPolicy strictly enforces JEV auto-selection whenever jev_auto_select is enabled
// (resolved with Space > Global priority). Orchestrators physically cannot bypass JEV via
// --manual, --profile, --role, --harness, --model, --effort, explicit --account, empty --task
// (e.g. hc pool-* templates), spoofed --resume, or --edit-profile with --task.
func validateJevRunPolicy(policy ResolvedSpacePolicy, req JevRunPolicyCheck) error {
	if !policy.JevAutoSelect || req.IsOrchestrator {
		return nil
	}
	if req.EditProfile {
		if req.InOrchestratorEnv || strings.TrimSpace(req.Task) != "" {
			return fmt.Errorf(
				"JEV auto-selection is ENFORCED for Space %s: --edit-profile cannot be used for delegated tasks or from an orchestrator. Use `"+jevWorkerLaunchExample+"`",
				req.SpaceKey,
			)
		}
		return nil
	}
	if req.HasExtraArgs {
		return fmt.Errorf("JEV auto-selection is enforced for Space %s: raw harness arguments after -- are not accepted for delegated workers", req.SpaceKey)
	}
	if req.Resume {
		if !req.ResumeSessionValid {
			return fmt.Errorf(
				"JEV auto-selection is ENFORCED for Space %s: --resume requires an existing matching --session-id from a prior run (spoofed --resume is blocked)",
				req.SpaceKey,
			)
		}
		if strings.TrimSpace(req.Model) != "" || strings.TrimSpace(req.Effort) != "" {
			return fmt.Errorf(
				"JEV auto-selection is ENFORCED for Space %s: --model/--effort overrides are blocked even with --resume",
				req.SpaceKey,
			)
		}
		acc := strings.TrimSpace(req.Account)
		if acc != "" && !strings.EqualFold(acc, "auto") {
			return fmt.Errorf(
				"JEV auto-selection is ENFORCED for Space %s: explicit --account is blocked; use `--account auto` (optionally with `--exclude-account`)",
				req.SpaceKey,
			)
		}
		return nil
	}
	if req.ManualOverride {
		return fmt.Errorf(
			"JEV auto-selection is ENFORCED for Space %s: `--manual` bypass is physically disabled while JEV is enabled globally or on this Space. Launch workers strictly with `"+jevWorkerLaunchExample+"` (or turn JEV off in Herdr Pool settings)",
			req.SpaceKey,
		)
	}
	if !req.UseAutoJev {
		return fmt.Errorf(
			"JEV auto-selection is ENFORCED for Space %s: manual --profile/--role/template launches are physically blocked while JEV is enabled. Launch workers strictly with `"+jevWorkerLaunchExample+"`",
			req.SpaceKey,
		)
	}
	if strings.TrimSpace(req.Profile) != "" || strings.TrimSpace(req.Role) != "" || strings.TrimSpace(req.Harness) != "" ||
		strings.TrimSpace(req.Model) != "" || strings.TrimSpace(req.Effort) != "" {
		return fmt.Errorf(
			"JEV auto-selection is ENFORCED for Space %s: do not pass --profile, --role, --harness, --model, or --effort. JEV selects profile, harness, model, and effort automatically from --task and available model cards. Re-run with `"+jevWorkerLaunchExample+"`",
			req.SpaceKey,
		)
	}
	acc := strings.TrimSpace(req.Account)
	if acc != "" && !strings.EqualFold(acc, "auto") {
		return fmt.Errorf(
			"JEV auto-selection is ENFORCED for Space %s: explicit --account %q is blocked while JEV is enabled; use `--account auto`",
			req.SpaceKey, acc,
		)
	}
	return nil
}

// --as-orchestrator elevates a regular profile to host orchestrator capabilities.
// It must never be requested from inside another orchestrator sandbox, where a
// delegated worker command is the only supported way to start child work.
func validateAsOrchestratorLaunch(profile, orchestrator, role, harness, handoffFrom, sessionID string, auto, editProfile, resume, inOrchestratorEnv bool) error {
	switch {
	case strings.TrimSpace(orchestrator) != "":
		return errors.New("--as-orchestrator cannot be combined with --orchestrator")
	case inOrchestratorEnv:
		return errors.New("--as-orchestrator is not allowed inside another orchestrator; launch delegated workers with normal worker commands")
	case auto || strings.EqualFold(strings.TrimSpace(profile), "auto"):
		return errors.New("--as-orchestrator requires --profile <harness>/<name> (not 'auto')")
	case strings.TrimSpace(profile) == "":
		return errors.New("--as-orchestrator requires --profile <harness>/<name>")
	case strings.TrimSpace(role) != "":
		return errors.New("--as-orchestrator cannot be combined with --role")
	case strings.TrimSpace(harness) != "":
		return errors.New("--as-orchestrator cannot be combined with --harness")
	case editProfile:
		return errors.New("--as-orchestrator cannot be combined with --edit-profile")
	case strings.TrimSpace(handoffFrom) != "":
		return errors.New("--as-orchestrator cannot be combined with --handoff-from")
	case resume && strings.TrimSpace(sessionID) != "":
		return errors.New("--as-orchestrator cannot be combined with --resume --session-id")
	}
	return nil
}

type runExitError struct{ code int }

func (e *runExitError) Error() string {
	return fmt.Sprintf("sandbox exited with status %d", e.code)
}

func cmdRun(p Paths, args []string) {
	if err := runCmd(p, args); err != nil {
		var exitErr *runExitError
		if errors.As(err, &exitErr) {
			if exitErr.code != 0 {
				os.Exit(exitErr.code)
			}
			return
		}
		fatal("%v", err)
	}
}

func runCmd(p Paths, args []string) error {
	// Split args before and after "--"
	var flagArgs []string
	var extraArgs []string
	for i, a := range args {
		if a == "--" {
			flagArgs = args[:i]
			extraArgs = args[i+1:]
			break
		}
	}
	if flagArgs == nil && extraArgs == nil {
		flagArgs = args
	}

	fs := flag.NewFlagSet("run", flag.ExitOnError)
	orchestratorFlag := fs.String("orchestrator", "", "launch the built-in system orchestrator sandbox for a harness ("+supportedHarnessIDs()+")")
	asOrchestratorFlag := fs.Bool("as-orchestrator", false, "launch --profile <harness>/<name> with full orchestrator host capabilities while keeping only the profile prompt, MCP servers and skills")
	profileFlag := fs.String("profile", "", "profile ID (<harness>/<name>, or 'auto' for JEV auto-selection)")
	roleFlag := fs.String("role", "", "role profile name in manual mode (e.g. developer, reviewer)")
	harnessFlag := fs.String("harness", "", "legacy filter, unavailable for JEV worker launches")
	autoFlag := fs.Bool("auto", false, "let JEV automatically select profile and model from Space catalog (requires JEV auto-select enabled)")
	manualFlag := fs.Bool("manual", false, "legacy flag, rejected for new workers when Space JEV auto-selection is enabled")
	accountFlag := fs.String("account", "auto", "account ID or 'auto'")
	excludeFlag := fs.String("exclude-account", "", "comma-separated account IDs to exclude")
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	spaceIDFlag := fs.String("space-id", "", "Herdr Space ID for orchestrator state and worker history")
	sessionIDFlag := fs.String("session-id", "", "name a new session or reuse this ID with --resume")
	resumeFlag := fs.Bool("resume", false, "resume the most recent harness session in this Space (or worker session-id)")
	noPromptFlag := fs.Bool("no-prompt", false, "open a saved worker chat without sending a continuation prompt")
	handoffFromFlag := fs.String("handoff-from", "", "continue a stopped worker in a fresh harness session using its saved task and transcript")
	editProfileFlag := fs.Bool("edit-profile", false, "mount profile config dirs rw for interactive setup")
	autonomousFlag := fs.Bool("autonomous", true, "run without interactive tool-approval prompts (YOLO mode; default true inside bwrap sandbox)")
	modelFlag := fs.String("model", "", "override model for this run (defaults to profile config; used for cross-harness routing with --role)")
	effortFlag := fs.String("effort", "", "override reasoning effort level (e.g. low, medium, high, xhigh, max, ultra)")
	netFlag := fs.String("net", "", "override network mode (cannot weaken Space policy): host, isolated, offline")
	sandboxProxyFlag := fs.String("sandbox-proxy", "", "override sandbox proxy: same_as_account, direct, or <proxy-id>")
	taskFlag := fs.String("task", "", "initial interactive task prompt")
	_ = fs.Parse(flagArgs)

	orchestratorStr := strings.TrimSpace(*orchestratorFlag)
	isSystemOrchestrator := orchestratorStr != ""
	isHostProfile := *asOrchestratorFlag
	isOrchestrator := isSystemOrchestrator || isHostProfile
	inOrchestratorEnv := strings.TrimSpace(os.Getenv("HERDR_POOL_ORCHESTRATOR")) == "1"
	spaceID := strings.TrimSpace(*spaceIDFlag)
	if !isOrchestrator {
		spaceID, _, _ = spaceCommandContext(p, *spaceFlag, spaceID)
	}
	profileStr := strings.TrimSpace(*profileFlag)
	roleStr := strings.TrimSpace(*roleFlag)
	harnessFilter := strings.ToLower(strings.TrimSpace(*harnessFlag))
	if harnessFilter != "" {
		if _, _, ok := findHarnessSpec(harnessFilter); !ok {
			return fmt.Errorf("unsupported harness %q", harnessFilter)
		}
	}
	modelQuery := strings.TrimSpace(*modelFlag)
	effortQuery := strings.ToLower(strings.TrimSpace(*effortFlag))
	requestedID := strings.TrimSpace(*sessionIDFlag)
	if requestedID != "" && !validRunID(requestedID) {
		return fmt.Errorf("invalid worker run ID %q", requestedID)
	}
	handoffFrom := strings.TrimSpace(*handoffFromFlag)
	if isHostProfile {
		if err := validateAsOrchestratorLaunch(profileStr, orchestratorStr, roleStr, harnessFilter, handoffFrom, requestedID,
			*autoFlag, *editProfileFlag, *resumeFlag, inOrchestratorEnv); err != nil {
			return fmt.Errorf("%v", err)
		}
	}
	useAutoJev := *autoFlag || strings.EqualFold(profileStr, "auto")
	if strings.EqualFold(profileStr, "auto") {
		profileStr = ""
	}
	sessionID := ""
	if *resumeFlag {
		sessionID = requestedID
	}
	if handoffFrom != "" && *resumeFlag {
		return fmt.Errorf("--handoff-from starts a fresh session and cannot be combined with --resume")
	}
	sourceID := handoffFrom
	if sessionID != "" {
		sourceID = sessionID
	}
	var source SessionMeta
	task := strings.TrimSpace(*taskFlag)
	if *noPromptFlag && (sessionID == "" || task != "" || len(extraArgs) != 0) {
		return fmt.Errorf("--no-prompt requires --resume --session-id <run-id> without a task or extra arguments")
	}
	if *resumeFlag && !isOrchestrator && sessionID == "" {
		return fmt.Errorf("choose a worker from herdr-pool history and pass --resume --session-id <run-id>")
	}
	workerTask, originalTask := task, task
	if sourceID != "" {
		if isOrchestrator || *editProfileFlag || !validRunID(sourceID) {
			return fmt.Errorf("continuation requires a valid worker run ID and cannot edit a profile or start an orchestrator")
		}
		lock, err := lockWorkerSession(p.SessionDir(sourceID))
		if err != nil {
			return fmt.Errorf("open previous worker %q: %v", sourceID, err)
		}
		defer lock.Close()
		expectedSpace := *spaceFlag
		if expectedSpace == "" && os.Getenv("HERDR_POOL_ORCHESTRATOR") == "1" {
			expectedSpace = os.Getenv("HERDR_POOL_SPACE")
		}
		source, err = loadWorkerForContinuation(p, sourceID, *cwdFlag, expectedSpace, spaceID)
		if err != nil {
			return fmt.Errorf("load previous worker %q: %v", sourceID, err)
		}
		if source.SpaceID != "" {
			if spaceID != "" && source.SpaceID != spaceID {
				return fmt.Errorf("continue %q in its original Herdr Space", sourceID)
			}
			spaceID = source.SpaceID
		}
		*cwdFlag, *spaceFlag = source.Cwd, source.SpaceKey
		originalTask = source.Task
		if handoffFrom != "" {
			// Only the original task goes to JEV. The private transcript is for the
			// next worker, not part of the external routing request.
			if originalTask == "" {
				originalTask = task
			}
			task = originalTask
			workerTask = task
		} else {
			if useAutoJev || roleStr != "" || (profileStr != "" && !strings.EqualFold(profileStr, source.Profile)) {
				return fmt.Errorf("native resume reuses profile %s; use --handoff-from for a fresh selection", source.Profile)
			}
			profileStr = source.Profile
			if workerTask == "" && !*noPromptFlag {
				workerTask = "Continue the original task from where the previous turn stopped. Inspect the worktree and verify any partial work before repeating it."
			}
		}
	}
	if isSystemOrchestrator {
		if useAutoJev || profileStr != "" || roleStr != "" || harnessFilter != "" {
			return fmt.Errorf("--orchestrator cannot be combined with --auto, --profile, --role, or --harness")
		}
	} else if !isHostProfile {
		if !useAutoJev && profileStr == "" && roleStr == "" {
			return fmt.Errorf("usage: herdr-pool run (--orchestrator <%s> | --auto | --profile <%s>/<name> | --role <name>) [--account auto] [--cwd <path>] [--space <path>] [--space-id <id>] [--task \"...\"]", supportedHarnessPipe(), supportedHarnessPipe())
		}
		if useAutoJev && profileStr != "" {
			return fmt.Errorf("cannot combine --auto with explicit --profile. For JEV use `" + jevWorkerLaunchExample + "`")
		}
		if !useAutoJev && harnessFilter != "" {
			return fmt.Errorf("--harness filter is only supported with --auto")
		}
		if !useAutoJev && profileStr != "" && roleStr != "" {
			return fmt.Errorf("specify either --profile or --role, not both")
		}
		if *editProfileFlag && (roleStr != "" || useAutoJev) {
			return fmt.Errorf("--edit-profile requires an explicit --profile <harness>/<name>")
		}
	}

	var (
		harness  string
		profName string
		spec     HarnessSpec
	)
	if isSystemOrchestrator {
		var oerr error
		spec, oerr = parseOrchestratorHarness(orchestratorStr)
		if oerr != nil {
			return fmt.Errorf("%v", oerr)
		}
		harness = spec.Meta.ID
		profName = orchestratorProfileName
	} else if profileStr != "" {
		var perr error
		harness, profName, perr = parseProfileID(profileStr)
		if perr != nil {
			return fmt.Errorf("%v", perr)
		}
		var ok bool
		spec, _, ok = findHarnessSpec(harness)
		if !ok {
			return fmt.Errorf("unsupported harness %q", harness)
		}
	}

	if _, err := exec.LookPath("bwrap"); err != nil {
		return fmt.Errorf("bwrap (bubblewrap) not found in PATH: %v", err)
	}

	var ws WorkspaceResolution
	var err error
	if sourceID != "" {
		ws, err = resolveWorkspace(*cwdFlag, *spaceFlag)
		ws.SpaceID = spaceID
	} else {
		launchReg, loadErr := loadRegistry(p)
		if loadErr != nil {
			return fmt.Errorf("%v", loadErr)
		}
		ws, err = resolveSpaceWorkspace(p, launchReg, *cwdFlag, *spaceFlag, spaceID, isOrchestrator)
	}
	if err != nil {
		return fmt.Errorf("%v", err)
	}

	var orchestratorRoot string
	if isOrchestrator {
		if isHostProfile {
			orchestratorRoot = orchestratorProfileStateRoot(p, spaceID, ws.SpaceKey, harness, profName)
		} else {
			orchestratorRoot = orchestratorStateRoot(p, spaceID, ws.SpaceKey, harness)
		}
		lock, err := lockOrchestratorState(orchestratorRoot)
		if err != nil {
			return fmt.Errorf("open orchestrator state: %v", err)
		}
		defer lock.Close()
	}

	var profileRoot string
	if *editProfileFlag && !isOrchestrator && sourceID == "" && os.Getenv("HERDR_POOL_ORCHESTRATOR") != "1" {
		if candidate := profileEditStateRoot(p, spaceID, ws.SpaceKey, harness, profName); candidate != "" {
			if lock, locked, lerr := lockProfileEditState(candidate); lerr == nil && locked {
				defer lock.Close()
				profileRoot = candidate
				seedProfileEditStateIfEmpty(p, profileRoot, spaceID, ws.SpaceKey, harness, profName)
			}
		}
	}

	realHome, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %v", err)
	}

	runID := requestedID
	if runID == "" {
		runID = generateRunID()
	}

	sessionDir := p.SessionDir(runID)
	var sessionLock *os.File
	var leaseLock *os.File

	exclude := map[string]bool{}
	for _, id := range splitCSV(*excludeFlag) {
		exclude[id] = true
	}

	if handoffFrom != "" {
		exclude[source.AccountID] = true
		for meta, i := source, 0; validRunID(meta.ParentRunID) && i < 32; i++ {
			prev, err := loadSessionMeta(p.SessionDir(meta.ParentRunID))
			if err != nil || prev.RunID != meta.ParentRunID || !sameWorkerSpace(prev, source) || prev.Cwd != source.Cwd {
				break
			}
			exclude[prev.AccountID] = true
			meta = prev
		}
	}

	var (
		jevSelected bool
		jevProvider string
		jevModel    string
	)

	resumeSessionValid := sessionID != "" && source.Harness == harness && source.Profile == harness+"/"+profName
	if sessionID != "" && !resumeSessionValid {
		return fmt.Errorf("worker session %q has an incompatible harness or profile", sessionID)
	}
	if resumeSessionValid {
		// A resume keeps the saved selection and its provenance.
		jevSelected, jevProvider, jevModel = source.JevSelected, source.JevProvider, source.JevModel
		if state, err := os.Lstat(filepath.Join(sessionDir, "state")); err != nil || !state.IsDir() {
			return fmt.Errorf("worker %q has no saved state; continue with --handoff-from %s", sourceID, sourceID)
		}
	}
	if resumeSessionValid && harness == "opencode" && source.NativeSessionID == "" {
		return fmt.Errorf("this OpenCode run has no verified native session ID; continue with --handoff-from %s", sourceID)
	}
	interactiveTTY := isInteractiveTTY()
	if resumeSessionValid && harness == "zcode" {
		if !source.NativeSessionVerified || !zcodeSessionIDPattern.MatchString(source.NativeSessionID) {
			return fmt.Errorf("this ZCode run has no verified native session ID; continue with --handoff-from %s", sourceID)
		}
		// The native --continue option may select a different conversation.
		// Only the interactive adapter resumes a worker by exact session ID.
		if !interactiveTTY || !*autonomousFlag || len(extraArgs) != 0 {
			return fmt.Errorf("reopen ZCode workers in an autonomous terminal without extra arguments, or use --handoff-from %s", sourceID)
		}
	}
	jevReqCheck := JevRunPolicyCheck{
		SpaceKey:           ws.SpaceKey,
		IsOrchestrator:     isOrchestrator,
		UseAutoJev:         useAutoJev,
		ManualOverride:     *manualFlag,
		EditProfile:        *editProfileFlag,
		Resume:             *resumeFlag,
		ResumeSessionValid: resumeSessionValid,
		HasExtraArgs:       len(extraArgs) != 0,
		InOrchestratorEnv:  inOrchestratorEnv,
		Profile:            profileStr,
		Role:               roleStr,
		Harness:            harnessFilter,
		Model:              modelQuery,
		Effort:             effortQuery,
		Account:            strings.TrimSpace(*accountFlag),
		Task:               workerTask,
	}

	// If --auto / --profile auto was requested, run JEV selection BEFORE acquiring the registry flock.
	if useAutoJev {
		taskText := task
		if taskText == "" {
			return fmt.Errorf("--auto requires --task \"<description>\" so JEV can select the best profile and model")
		}
		preReg, lerr := loadRegistry(p)
		if lerr != nil {
			return fmt.Errorf("%v", lerr)
		}
		preSt, lerr := computeCurrentStatus(p, preReg)
		if lerr != nil {
			return fmt.Errorf("%v", lerr)
		}
		prePolicy := resolveWorkspacePolicy(preReg, preSt.Profiles, ws)
		if !prePolicy.JevAutoSelect {
			return fmt.Errorf("JEV auto-selection is disabled for Space %s; choose --profile and --model manually from `herdr-pool available`", ws.SpaceKey)
		}
		if verr := validateJevRunPolicy(prePolicy, jevReqCheck); verr != nil {
			return fmt.Errorf("%v", verr)
		}
		preSnaps := fetchAllQuotaSnapshots(preSt)
		preLeases := pruneAndListLeases(p)
		preLeaseCounts := countLeasesByAccount(preLeases)
		catalog := buildOrchestratorCatalog(preReg, preSt, preSnaps, prePolicy, harnessFilter, roleStr, exclude, preLeaseCounts)
		attachModelCards(p, catalog)
		backend, berr := resolveJevRoute(p, preReg, false)
		if berr != nil {
			return fmt.Errorf("JEV backend unavailable: %v", berr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		sel, serr := selectWithJev(ctx, backend, taskText, catalog)
		cancel()
		if serr != nil {
			return fmt.Errorf("JEV selection failed: %v", serr)
		}
		var perr error
		harness, profName, perr = parseProfileID(sel.Profile)
		if perr != nil {
			return fmt.Errorf("JEV returned invalid profile %q: %v", sel.Profile, perr)
		}
		var ok bool
		spec, _, ok = findHarnessSpec(harness)
		if !ok {
			return fmt.Errorf("JEV returned unsupported harness %q", harness)
		}
		if modelQuery == "" {
			modelQuery = sel.Model
		}
		if effortQuery == "" && sel.Effort != "" {
			effortQuery = sel.Effort
		}
		jevSelected = true
		jevProvider = sel.JevProvider
		jevModel = sel.JevModel
		// Profile was resolved by JEV; prevent manual --role fallback routing inside withLock.
		roleStr = ""
	}

	var (
		reg                 Registry
		profInfo            ProfileInfo
		policy              ResolvedSpacePolicy
		chosenAcc           AccountStatus
		chosenRanked        *RankedAccount
		chosenSnap          AccountQuotaSnap
		hasChosenSnap       bool
		chosenProxy         string
		netMode             string
		sandboxProxy        string
		binPath             string
		globalVirtual       bool
		globalModelID       string
		globalModelCfg      GlobalRouterModel
		globalActivity      *globalRouterActivityMonitor
		stagedModelOverride string
	)
	requestedAccount := strings.TrimSpace(*accountFlag)
	pinned := requestedAccount != "" && !strings.EqualFold(requestedAccount, "auto")

	// Atomically validate policy, pick harness/profile/account, and acquire lease under flock
	err = p.withLock(func() error {
		var lerr error
		reg, lerr = loadRegistry(p)
		if lerr != nil {
			return lerr
		}
		st, lerr := computeCurrentStatus(p, reg)
		if lerr != nil {
			return lerr
		}
		policy = resolveWorkspacePolicy(reg, st.Profiles, ws)
		if !isOrchestrator && !*editProfileFlag && len(extraArgs) != 0 && !policy.JevAutoSelect {
			return fmt.Errorf("raw harness arguments after -- are not accepted for routed workers; configure the profile instead")
		}

		if !isOrchestrator {
			if useAutoJev && !policy.JevAutoSelect {
				return fmt.Errorf("JEV was disabled for Space %s during selection; check `herdr-pool available` and retry", ws.SpaceKey)
			}
			if err := validateJevRunPolicy(policy, jevReqCheck); err != nil {
				return err
			}
		}
		if exclude[requestedAccount] {
			return fmt.Errorf("account %q is excluded for this run", requestedAccount)
		}
		if resumeSessionValid {
			if modelQuery == "" {
				modelQuery = source.Model
			}
			if effortQuery == "" {
				effortQuery = source.Effort
			}
			if policy.JevAutoSelect && modelQuery == "" {
				return fmt.Errorf("prior session has no recorded model to validate; use --handoff-from %s", sourceID)
			}
		}

		if virtualID, ok := parseGlobalRouterVirtualModelID(modelQuery); ok && !*editProfileFlag {
			if isOrchestrator {
				return fmt.Errorf("global router virtual models are only available for OpenCode workers")
			}
			if harness != "" && harness != "opencode" {
				return fmt.Errorf("global router virtual model %q requires the opencode harness", modelQuery)
			}
			if pinned {
				return fmt.Errorf("global router virtual model %q uses its configured routes; use --account auto", modelQuery)
			}
			cfg, cfgErr := loadGlobalRouterConfig(p)
			if cfgErr != nil {
				return cfgErr
			}
			modelCfg, _, found := findGlobalRouterModel(cfg, virtualID)
			if !found {
				return fmt.Errorf("global router model %q not found", virtualID)
			}
			if modelCfg.Kind != "api_pool" {
				return fmt.Errorf("global router model %q is not an api_pool model", virtualID)
			}
			if !globalRouterModelEnabledForPolicy(modelCfg, policy) {
				return fmt.Errorf("global router model %q is disabled", virtualID)
			}
			globalVirtual, globalModelID, globalModelCfg = true, virtualID, modelCfg
			harness = "opencode"
			if roleStr != "" {
				profName = roleStr
			}
			var specOK bool
			spec, _, specOK = findHarnessSpec("opencode")
			if !specOK {
				return fmt.Errorf("unsupported harness %q", "opencode")
			}
		}

		if !globalVirtual && !*editProfileFlag && modelQuery != "" {
			if resolvedHarness, resolvedModel, resolvedEffort, resolvedPolicy, ok, rerr := resolveGlobalRouterNativeLaunch(p, harness, modelQuery, effortQuery, policy); rerr != nil {
				return rerr
			} else if ok {
				if harness == "" {
					harness = resolvedHarness
					var specOK bool
					spec, _, specOK = findHarnessSpec(harness)
					if !specOK {
						return fmt.Errorf("unsupported harness %q", harness)
					}
				}
				modelQuery = resolvedModel
				effortQuery = resolvedEffort
				policy = resolvedPolicy
			}
		}

		// If --role was given without --profile, auto-route harness + account by --model and Space quota policy
		if roleStr != "" && !globalVirtual {
			if !pinned {
				snaps := fetchAllQuotaSnapshots(st)
				leases := pruneAndListLeases(p)
				leaseCounts := countLeasesByAccount(leases)
				rankPolicy := globalRouterNativeLaunchPolicy(p, harness, modelQuery, policy)
				ranked, _, earliestReset := rankCandidatesForModelWithEffort(reg, st, snaps, rankPolicy, "", roleStr, modelQuery, effortQuery, exclude, leaseCounts)
				if len(ranked) == 0 {
					target := "role " + roleStr
					if modelQuery != "" {
						target += " with model " + modelQuery
					}
					if effortQuery != "" {
						target += " (effort " + effortQuery + ")"
					}
					if earliestReset != "" {
						return fmt.Errorf("no eligible harness/account available for %s in Space %s (earliest reset: %s)", target, ws.SpaceKey, earliestReset)
					}
					return fmt.Errorf("no eligible harness/account available for %s in Space %s", target, ws.SpaceKey)
				}
				best := ranked[0]
				chosenRanked = &best
				chosenSnap, hasChosenSnap = snaps[best.AccountID]
				harness = best.Harness
				profName = roleStr
				var ok bool
				spec, _, ok = findHarnessSpec(harness)
				if !ok {
					return fmt.Errorf("unsupported harness %q", harness)
				}
				for _, a := range st.Accounts {
					if a.ID == best.AccountID {
						chosenAcc = a
						break
					}
				}
			} else {
				found := false
				for _, a := range st.Accounts {
					if a.ID == requestedAccount {
						chosenAcc = a
						harness = a.Harness
						if isZcodeAccountStatus(a) {
							roleProfiles := allowedProfilesByRole(policy, roleStr)
							if strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelQuery)), zcodeOpencodeProvider+"/") {
								harness = "opencode"
							} else if roleProfiles["zcode"] == "" && roleProfiles["opencode"] != "" {
								harness = "opencode"
							}
						}
						profName = roleStr
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("account %q not found", requestedAccount)
				}
				var ok bool
				spec, _, ok = findHarnessSpec(harness)
				if !ok {
					return fmt.Errorf("unsupported harness %q", harness)
				}
				allowed := false
				for _, aid := range policy.AllowedAccounts {
					if aid == chosenAcc.ID {
						allowed = true
						break
					}
				}
				if !allowed {
					return fmt.Errorf("account %q is not allowed by Space policy for %s", chosenAcc.ID, ws.SpaceKey)
				}
			}
		}

		if isOrchestrator {
			if isHostProfile {
				profInfo, lerr = loadProfileInfo(p, harness, profName)
			} else {
				profInfo, lerr = loadOrchestratorInfo(p, harness)
			}
			if lerr != nil {
				return lerr
			}
			if isHostProfile {
				// Runtime model reconciliation treats elevated profiles like
				// system orchestrators without altering the profile on disk.
				profInfo.Orchestrator = true
			}
			savedModel, savedEffort := readOrchestratorModelDefaults(orchestratorRoot, harness)
			if savedModel != "" {
				profInfo.DefaultModel = savedModel
				profInfo.ReasoningEffort = savedEffort
			} else if savedEffort != "" {
				profInfo.ReasoningEffort = savedEffort
			}
		} else {
			profInfo, lerr = loadProfileInfo(p, harness, profName)
			if lerr != nil {
				return lerr
			}
		}

		// Enforce profile policy in normal worker mode (system orchestrators and --edit-profile bypass worker allowlist)
		if !isOrchestrator && !*editProfileFlag {
			allowed := false
			for _, pid := range policy.AllowedProfiles {
				if pid == profInfo.ID {
					allowed = true
					break
				}
			}
			if !allowed {
				return fmt.Errorf("profile %q is not allowed by Space policy for %s", profInfo.ID, ws.SpaceKey)
			}
		}

		// Resolve network mode: orchestrators always use host loopback (--share-net) so herdr-pool / hc / Hindsight work;
		// workers enforce Space network monotonicity.
		if isOrchestrator {
			netMode = NetModeHost
		} else {
			netMode = policy.NetworkMode
			if *netFlag != "" {
				reqNet, nerr := normalizeNetworkMode(*netFlag, false)
				if nerr != nil {
					return nerr
				}
				if !*editProfileFlag && networkModeRank(reqNet) < networkModeRank(policy.NetworkMode) {
					return fmt.Errorf("cannot weaken Space network policy %q to %q", policy.NetworkMode, reqNet)
				}
				netMode = reqNet
			}
		}

		// Resolve sandbox proxy: CLI -> Space per-profile override -> Profile global setting -> same_as_account
		sandboxProxy = SandboxProxySameAsAccount
		if v, ok := policy.EffectiveProfileProxies[profInfo.ID]; ok && v != "" {
			sandboxProxy = v
		} else if profInfo.SandboxProxy != "" {
			sandboxProxy = profInfo.SandboxProxy
		}
		if *sandboxProxyFlag != "" {
			reqProxy, perr := normalizeSandboxProxy(*sandboxProxyFlag, reg.Proxies, false)
			if perr != nil {
				return perr
			}
			sandboxProxy = reqProxy
		}

		// Resolve harness binary
		binPath, lerr = resolveHarnessBinary(reg, spec)
		if lerr != nil {
			return lerr
		}

		// Pick or validate account (if not already selected by --role routing)
		if globalVirtual {
			chosenAcc = AccountStatus{
				ID: globalRouterProviderID, Harness: "opencode", Label: "Herdr Pool",
				AllowHerdr: true, Active: true, EnabledModels: []string{},
			}
		}
		if chosenAcc.ID == "" {
			if !pinned {
				snaps := fetchAllQuotaSnapshots(st)
				leases := pruneAndListLeases(p)
				leaseCounts := countLeasesByAccount(leases)
				rankPolicy := globalRouterNativeLaunchPolicy(p, harness, modelQuery, policy)
				var ranked []RankedAccount
				var earliestReset string
				if !*editProfileFlag && modelQuery != "" {
					ranked, _, earliestReset = rankCandidatesForModelWithEffort(reg, st, snaps, rankPolicy, harness, "", modelQuery, effortQuery, exclude, leaseCounts)
				} else {
					ranked, _, earliestReset = rankAccountsForHarness(reg, st, snaps, rankPolicy, harness, exclude, leaseCounts)
				}
				if len(ranked) == 0 {
					if canUseUnrankedAccountFallback(harness, isOrchestrator, *editProfileFlag) {
						// Keep the legacy orchestrator/edit fallback for non-ZCode harnesses.
						for _, a := range st.Accounts {
							if canUseUnrankedAccountFallbackFor(harness, isOrchestrator, *editProfileFlag, a) &&
								a.AuthProvider == "" && !isOpencodeAPIAccount(a.Harness, a.Provider) && !exclude[a.ID] {
								chosenAcc = a
								break
							}
						}
						if chosenAcc.ID == "" {
							return fmt.Errorf("no %s account exists yet; add and sign in an account first", harness)
						}
					} else {
						target := harness
						if modelQuery != "" {
							target += " (model " + modelQuery
							if effortQuery != "" {
								target += ", effort " + effortQuery
							}
							target += ")"
						}
						if earliestReset != "" {
							return fmt.Errorf("no eligible %s account available (earliest reset: %s)", target, earliestReset)
						}
						return fmt.Errorf("no eligible %s account available for Space %s", target, ws.SpaceKey)
					}
				} else {
					best := ranked[0]
					if resumeSessionValid {
						// Auto still applies the current model and quota policy. Never
						// move a history picker launch to a different account.
						if i := slices.IndexFunc(ranked, func(r RankedAccount) bool { return r.AccountID == source.AccountID }); i >= 0 {
							best = ranked[i]
						}
					}
					chosenRanked = &best
					chosenSnap, hasChosenSnap = snaps[best.AccountID]
					bestID := best.AccountID
					for _, a := range st.Accounts {
						if a.ID == bestID {
							chosenAcc = a
							break
						}
					}
				}
			} else {
				found := false
				for _, a := range st.Accounts {
					if a.ID == requestedAccount {
						chosenAcc = a
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("account %q not found", requestedAccount)
				}
				if !isOrchestrator && !*editProfileFlag {
					allowed := false
					for _, aid := range policy.AllowedAccounts {
						if aid == chosenAcc.ID {
							allowed = true
							break
						}
					}
					if !allowed {
						return fmt.Errorf("account %q is not allowed by Space policy for %s", chosenAcc.ID, ws.SpaceKey)
					}
				}
			}
		}

		// Check every selection path before acquiring a lease or staging
		// credentials. Similar model names never make accounts interchangeable.
		if !accountSupportsHarnessStatus(chosenAcc, harness) {
			return fmt.Errorf("account %q is harness %q, expected %q", chosenAcc.ID, chosenAcc.Harness, harness)
		}
		isCommandCode := isCommandCodeAuthProvider(chosenAcc.AuthProvider)
		if chosenAcc.AuthProvider != "" && (!isCommandCode || harness != "opencode" || chosenAcc.Provider != "") {
			return fmt.Errorf("unsupported account provider for %q", chosenAcc.ID)
		}
		if isCommandCode && !*editProfileFlag && !slices.Contains(policy.AllowedAccounts, chosenAcc.ID) {
			return fmt.Errorf("Command Code account %q is not allowed in this Space", chosenAcc.ID)
		}
		if isZcodeAccountStatus(chosenAcc) && !*editProfileFlag && !isZcodeAccountAllowed(policy, chosenAcc.ID) {
			return fmt.Errorf("account %q is not allowed by Space policy for %s", chosenAcc.ID, ws.SpaceKey)
		}
		if provider, ok := reg.apiKeyProvider(chosenAcc.Provider); ok {
			if *editProfileFlag || !apiKeyModeAllows(policy, chosenAcc.ID, pinned, chosenAcc.AllowHerdr, chosenAcc.ManualOnly) || !slices.Contains(policy.AllowedAccounts, chosenAcc.ID) {
				return fmt.Errorf("%s key %q is not enabled for Herdr in this Space", provider.Label, chosenAcc.ID)
			}
		}

		zcodeOpencode := isZcodeOpencodeLaunch(harness, chosenAcc)
		if !globalVirtual && (!isOrchestrator || strings.EqualFold(harness, "zcode") || isCommandCode || zcodeOpencode) && !*editProfileFlag {
			if !hasChosenSnap {
				if provider, ok := reg.apiKeyProvider(chosenAcc.Provider); ok {
					chosenSnap = workerAPISnapshot(chosenAcc, provider)
				} else {
					chosenSnap = fetchAllQuotaSnapshots(st)[chosenAcc.ID]
				}
				hasChosenSnap = true
			}
			if isOrchestrator && harness == "opencode" && (isCommandCode || zcodeOpencode) && modelQuery == "" {
				savedModel, savedEffort := readOpencodeRuntimeModel(orchestratorRoot)
				if isZcodePolicyContext(harness, chosenAcc.ID) {
					savedEffort = zcodecatalog.NormalizeEffort(savedEffort)
				}
				if info, canonical, ok := matchAccountModelForAccount(harness, chosenAcc.ID, chosenSnap, savedModel); ok &&
					slices.Contains(extractUsableModelsForAccount(harness, chosenAcc.ID, chosenSnap, policy, false), canonical) {
					modelQuery = canonical
					if effortQuery == "" && allowsAPIModel(policy, chosenAcc.ID, info, savedEffort) {
						effortQuery = savedEffort
					}
				}
			}
			if isOrchestrator && strings.EqualFold(harness, "zcode") && strings.TrimSpace(modelQuery) == "" {
				previous := readZcodeRuntimeModel(orchestratorRoot)
				var savedEffort string
				modelQuery, savedEffort = permittedSavedZcodePreference(chosenAcc.ID, chosenSnap, policy, previous)
				if effortQuery == "" {
					effortQuery = savedEffort
				}
			}
			modelQuery, effortQuery, lerr = resolveWorkerLaunchModel(profInfo, chosenAcc.ID, chosenSnap, chosenRanked, policy, modelQuery, effortQuery)
			if lerr != nil {
				return lerr
			}
		}

		if chosenAcc.ProxyID != "" {
			if pr, _, ok := findProxyByID(reg.Proxies, chosenAcc.ProxyID); ok {
				chosenProxy = pr.URL
			}
		}

		if resumeSessionValid && chosenAcc.ID != source.AccountID && (*noPromptFlag || !spec.SupportsCrossAccountResume) {
			return fmt.Errorf("%s cannot safely resume on another account; use --handoff-from %s", harness, sourceID)
		}
		if resumeSessionValid && harness == "zcode" {
			if err := validateZcodeResumeIdentity(source, chosenAcc.ID, modelQuery, effortQuery); err != nil {
				return err
			}
		}
		if sessionID == "" {
			if err := os.Mkdir(sessionDir, 0o700); err != nil {
				return fmt.Errorf("create session directory: %w", err)
			}
			sessionLock, lerr = lockWorkerSession(sessionDir)
			if lerr != nil {
				return lerr
			}
		}

		// Record active lease (for normal agent runs)
		if !*editProfileFlag {
			leaseLock, err = writeLease(p, LeaseEntry{
				RunID:     runID,
				PID:       os.Getpid(),
				AccountID: chosenAcc.ID,
				Harness:   harness,
				Profile:   profInfo.ID,
				SpaceKey:  ws.SpaceKey,
				Cwd:       ws.Cwd,
			})
			if err != nil {
				return fmt.Errorf("write active lease: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		if leaseLock != nil {
			_ = leaseLock.Close()
		}
		if sessionLock != nil {
			_ = sessionLock.Close()
		}
		return err
	}
	if leaseLock != nil {
		defer leaseLock.Close()
	}
	if sessionLock != nil {
		defer sessionLock.Close()
	}
	defer removeLease(p, runID)

	if sourceID != "" {
		// Check policy and account eligibility before recreating any checkout.
		// The initial routing lookup only needs the saved Space folder. Resolve
		// the Git mounts again once the worker's own directory is available.
		if err := ensureWorkerWorktree(source); err != nil {
			removeLease(p, runID)
			return fmt.Errorf("open previous workspace: %v", err)
		}
		ws, err = resolveWorkspace(source.Cwd, source.SpaceKey)
		ws.SpaceID = spaceID
		if err != nil || ws.Cwd != source.Cwd || ws.SpaceKey != source.SpaceKey {
			removeLease(p, runID)
			return fmt.Errorf("cannot reopen the original workspace for %q", sourceID)
		}
		if handoffFrom != "" {
			workerTask = buildHandoffPacket(p.SessionDir(sourceID), source, 8000).Markdown
			if note := strings.TrimSpace(*taskFlag); note != "" {
				workerTask += "\n## Orchestrator continuation note\n" + note + "\n"
			}
		}
	}

	effectiveModel := modelQuery
	if isOrchestrator && (strings.EqualFold(harness, "zcode") || isCommandCodeAuthProvider(chosenAcc.AuthProvider) || isZcodeOpencodeLaunch(harness, chosenAcc)) && strings.TrimSpace(modelQuery) != "" {
		effectiveModel = strings.TrimSpace(modelQuery)
	} else if isOrchestrator && chosenRanked != nil && strings.TrimSpace(chosenRanked.ResolvedModel) != "" {
		effectiveModel = strings.TrimSpace(chosenRanked.ResolvedModel)
	} else if isOrchestrator && effectiveModel == "" && chosenRanked != nil {
		if chosenRanked.FreeModelsOnly && len(chosenRanked.FreeModels) > 0 {
			defaultIsFree := false
			if profModel := profileModelForAccount(profInfo, chosenSnap); profModel != "" {
				for _, fm := range chosenRanked.FreeModels {
					if strings.EqualFold(fm, profModel) {
						defaultIsFree = true
						break
					}
				}
			}
			if !defaultIsFree {
				effectiveModel = chooseFallbackFreeModel(chosenRanked.FreeModels)
			}
		} else if _, strict := policy.EffectiveEnabledModels[chosenAcc.ID]; len(chosenRanked.AvailableModels) > 0 && (strict || len(policy.EffectiveDisabledModels[chosenAcc.ID]) > 0) {
			// Corner case: the chosen account has per-account disabled models (e.g. only Luna enabled on codex-2).
			// If the profile's default model is empty or disabled on this account, force an enabled model so the
			// harness CLI never falls back to its built-in disabled default.
			profModel := profileModelForAccount(profInfo, chosenSnap)
			defaultAllowed := false
			if profModel != "" && !isModelIDDisabledOnAccount(policy, chosenAcc.ID, harness, profModel, profModel) {
				for _, am := range chosenRanked.AvailableModels {
					if strings.EqualFold(am, profModel) {
						defaultAllowed = true
						break
					}
				}
			}
			if defaultAllowed && isOpencodeAPIAccount(chosenAcc.Harness, chosenAcc.Provider) {
				effectiveModel = profModel
			} else if !defaultAllowed {
				effectiveModel = chooseFallbackFreeModel(chosenRanked.AvailableModels)
			}
		}
	}

	apiProvider, isAPIKey := reg.apiKeyProvider(chosenAcc.Provider)
	var commandCode *commandCodeRuntime
	var commandCodeToken string
	if isCommandCodeAuthProvider(chosenAcc.AuthProvider) {
		// Editing the profile also needs to skip Go/Zen auth sync, but
		// must never write the launch-only provider into the profile.
		commandCode = &commandCodeRuntime{}
	}
	var zcode *zcodeRuntime
	var zcodeToken string
	if isZcodeOpencodeLaunch(harness, chosenAcc) {
		// Editing the profile must also skip OpenCode auth.json sync so no
		// OpenCode credential is written into the ZCode vault.
		zcode = &zcodeRuntime{}
	}
	if commandCode != nil && !*editProfileFlag {
		commandCode.models = commandCodeModels(chosenAcc.ID, chosenSnap, policy, chosenRanked != nil && chosenRanked.FreeModelsOnly)
		_, rawID, _ := strings.Cut(effectiveModel, "/")
		selected, ok := commandCode.models[rawID]
		if !ok || selected.ID != effectiveModel || !allowsAPIModel(policy, chosenAcc.ID, selected, effortQuery) {
			return fmt.Errorf("choose an enabled Command Code model and effort for this account")
		}
		if netMode != NetModeOffline {
			if _, err := commandCodeCredential(p, ws, chosenAcc.ID, selected, effortQuery); err != nil {
				return fmt.Errorf("verify Command Code account: %v", err)
			}
		}
		session := runID
		if resumeSessionValid && source.NativeSessionID != "" {
			session = source.NativeSessionID
		}
		token, closeGateway, err := startCommandCodeGateway(p, ws, netMode, chosenAcc.ID, session, commandCode)
		if err != nil {
			return fmt.Errorf("start Command Code gateway: %v", err)
		}
		defer closeGateway()
		commandCodeToken = token
	}
	if zcode != nil {
		if *editProfileFlag {
			if !hasChosenSnap {
				if st, serr := computeCurrentStatus(p, reg); serr == nil {
					chosenSnap = fetchAllQuotaSnapshots(st)[chosenAcc.ID]
					hasChosenSnap = true
				}
			}
			zcode.models = zcodeEditProfileModels(chosenAcc.ID, chosenSnap, policy)
			selModel, selected, selEffort, ok := selectZcodeEditProfileModel(zcode.models, effectiveModel, effortQuery)
			if !ok {
				return fmt.Errorf("choose an enabled ZCode model and effort for this account")
			}
			effectiveModel, effortQuery = selModel, selEffort
			if netMode != NetModeOffline {
				if _, err := zcodeCredentialFor(p, ws, chosenAcc.ID, selected, selEffort, true); err != nil {
					return fmt.Errorf("verify ZCode account: %v", err)
				}
			}
			token, closeGateway, err := startZcodeGatewayWithMode(p, ws, netMode, chosenAcc.ID, zcode, true)
			if err != nil {
				return fmt.Errorf("start ZCode gateway: %v", err)
			}
			defer closeGateway()
			zcodeToken = token
		} else {
			zcode.models = zcodeModels(chosenAcc.ID, chosenSnap, policy, chosenRanked != nil && chosenRanked.FreeModelsOnly)
			rawID := stripZcodeProviderPrefix(effectiveModel)
			selected, ok := zcode.models[rawID]
			normalizedEffort := zcodecatalog.NormalizeEffort(effortQuery)
			if !ok || !strings.EqualFold(formatZcodeOpencodeModelID(selected), effectiveModel) ||
				!allowsAPIModel(policy, chosenAcc.ID, selected, normalizedEffort) {
				return fmt.Errorf("choose an enabled ZCode model and effort for this account")
			}
			if netMode != NetModeOffline {
				if _, err := zcodeCredential(p, ws, chosenAcc.ID, selected, normalizedEffort); err != nil {
					return fmt.Errorf("verify ZCode account: %v", err)
				}
			}
			token, closeGateway, err := startZcodeGateway(p, ws, netMode, chosenAcc.ID, zcode)
			if err != nil {
				return fmt.Errorf("start ZCode gateway: %v", err)
			}
			defer closeGateway()
			zcodeToken = token
		}
	}
	var launchAPIKey string
	var launchAPIModel ModelInfoSnap
	var activity interface {
		listen(string, SessionMeta) (func(), error)
	}
	if isAPIKey {
		snap := workerAPISnapshot(chosenAcc, apiProvider)
		usable := extractUsableModelsForAccount(harness, chosenAcc.ID, snap, policy, false)
		if isOrchestrator && effectiveModel == "" {
			if preferred := profileModelForAccount(profInfo, snap); slices.Contains(usable, preferred) {
				effectiveModel = preferred
			} else {
				effectiveModel = chooseFallbackFreeModel(usable)
			}
		}
		if slices.ContainsFunc(usable, func(id string) bool { return strings.EqualFold(id, effectiveModel) }) {
			for _, model := range chosenAcc.CatalogModels {
				if strings.EqualFold(model.ID, effectiveModel) {
					launchAPIModel, effectiveModel = model, model.ID
					break
				}
			}
		}
		if launchAPIModel.ID == "" {
			return fmt.Errorf("choose an enabled %s model from the local catalog", apiProvider.Label)
		}
		route := newAPIRoute(p, ws, reg, policy, apiProvider, chosenAcc.ID, pinned, exclude, launchAPIModel, effortQuery)
		if !*editProfileFlag && netMode != NetModeOffline && os.Getenv("HC_TERMINAL_ID") != "" {
			monitor := newActivityMonitor(route)
			route.activity = monitor.record
			activity = monitor
		}
		base, token, closeGateway, err := startAPIGateway(route, netMode)
		if err != nil {
			return fmt.Errorf("start %s router: %v", apiProvider.Label, err)
		}
		defer closeGateway()
		apiProvider.BaseURL, launchAPIKey = base, token
	}
	if globalVirtual {
		if !*editProfileFlag && netMode != NetModeOffline && os.Getenv("HC_TERMINAL_ID") != "" {
			globalActivity = newGlobalRouterActivityMonitor(p, ws, globalModelID)
			activity = globalActivity
		}
		var callback func(apiEvent)
		if globalActivity != nil {
			callback = globalActivity.record
		}
		switch globalRouterModelProtocol(globalModelCfg) {
		case globalRouterProtocolGemini:
			rawModel := ""
			for _, route := range globalModelCfg.Routes {
				if route.Enabled && strings.TrimSpace(route.Provider) == googleStudioKeys.ID {
					rawModel = normalizeGlobalRouterRawModel(googleStudioKeys.ID, route.Model)
					break
				}
			}
			if rawModel == "" {
				return fmt.Errorf("global router model %q has no enabled Google AI Studio route", globalModelID)
			}
			base, token, closeGateway, gerr := startGlobalRouterGoogleGatewayWithActivity(p, ws, globalModelID, netMode, callback)
			if gerr != nil {
				return fmt.Errorf("start global router Google AI Studio gateway: %v", gerr)
			}
			defer closeGateway()
			launchAPIModel = globalRouterLaunchModelSnapshot(p, globalModelCfg)
			launchAPIModel.ID = googleOpencodeProvider + "/" + rawModel
			if strings.TrimSpace(effortQuery) != "" {
				launchAPIModel.ReasoningLevels = mergeReasoningLevels(launchAPIModel.ReasoningLevels, []string{effortQuery})
			}
			apiProvider = apiKeyProvider{
				ID: googleStudioKeys.ID, Label: googleStudioKeys.Label, Prefix: token,
				Env: googleStudioKeys.Env, BaseURL: base, OpenCode: true,
			}
			launchAPIKey = token
			stagedModelOverride = googleOpencodeProvider + "/" + rawModel
		case globalRouterProtocolAnthropic:
			selection, serr := selectGlobalRouterAnthropicLaunch(p, ws, globalModelCfg, exclude)
			if serr != nil {
				return fmt.Errorf("start global router Anthropic gateway: %v", serr)
			}
			launchAPIModel = selection.Model
			launchAPIModel.ID = selection.StagedModel
			if strings.TrimSpace(effortQuery) != "" {
				launchAPIModel.ReasoningLevels = mergeReasoningLevels(launchAPIModel.ReasoningLevels, []string{effortQuery})
			}
			if selection.ProviderID == "zcode" {
				zcode = &zcodeRuntime{models: map[string]ModelInfoSnap{selection.ModelRaw: selection.Model}}
				token, closeGateway, gerr := startGlobalRouterZcodeGateway(p, ws, netMode, selection.AccountID, zcode)
				if gerr != nil {
					return fmt.Errorf("start global router ZCode gateway: %v", gerr)
				}
				defer closeGateway()
				zcodeToken = token
			} else {
				commandCode = &commandCodeRuntime{models: map[string]ModelInfoSnap{selection.ModelRaw: selection.Model}}
				session := runID
				if resumeSessionValid && source.NativeSessionID != "" {
					session = source.NativeSessionID
				}
				token, closeGateway, gerr := startGlobalRouterCommandCodeGateway(p, ws, netMode, selection.AccountID, session, commandCode)
				if gerr != nil {
					return fmt.Errorf("start global router Command Code gateway: %v", gerr)
				}
				defer closeGateway()
				commandCodeToken = token
			}
			stagedModelOverride = selection.StagedModel
		default:
			base, token, closeGateway, gerr := startGlobalRouterGatewayWithActivity(p, ws, globalModelID, netMode, callback)
			if gerr != nil {
				return fmt.Errorf("start global router gateway: %v", gerr)
			}
			defer closeGateway()
			launchAPIModel = globalRouterLaunchModelSnapshot(p, globalModelCfg)
			if strings.TrimSpace(effortQuery) != "" {
				launchAPIModel.ReasoningLevels = mergeReasoningLevels(launchAPIModel.ReasoningLevels, []string{effortQuery})
			}
			apiProvider = apiKeyProvider{
				ID: globalRouterProviderID, Label: "Herdr Pool", Prefix: token,
				Env: globalRouterTokenEnv, BaseURL: base, OpenCode: true,
			}
			launchAPIKey = token
		}
	}

	// Scope even offline runs so their staged files never refer to another project.
	hindsightDisabled := hindsightDisabledForRun(ws.Cwd)
	var hindsightBankID, hindsightProject string
	effectiveSystemPrompt := profInfo.SystemPrompt
	if isSystemOrchestrator {
		effectiveSystemPrompt = orchestratorLaunchPrompt(effectiveSystemPrompt)
	} else if !isHostProfile {
		effectiveSystemPrompt = workerLaunchPrompt(profInfo.Name, effectiveSystemPrompt)
		if !*editProfileFlag && profInfo.AllowBrowser {
			effectiveSystemPrompt = appendWorkerBrowserPromptHint(effectiveSystemPrompt)
		}
	}
	if !*editProfileFlag && !hindsightDisabled {
		hsBaseHTTP, err := profileHindsightBaseURL(harness, profInfo.Path)
		if err != nil {
			return fmt.Errorf("read %s MCP config: %v", harness, err)
		}
		if hsBaseHTTP != "" {
			hindsightProject = ws.hindsightProjectDir()
			hindsightBankID, err = ws.resolveHindsightBank("")
			if err != nil {
				removeLease(p, runID)
				return fmt.Errorf("resolve Hindsight bank: %v", err)
			}
		}
		if hsBaseHTTP != "" && netMode != NetModeOffline {
			hsCtx, hsCancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := ensureHindsightBank(hsCtx, hsBaseHTTP, hindsightBankID, hindsightProject)
			hsCancel()
			if err == nil {
				effectiveSystemPrompt = appendHindsightPromptHint(effectiveSystemPrompt, hindsightBankID)
			} else {
				fmt.Fprintf(os.Stderr, "herdr-pool: Hindsight bank not ready: %v\n", err)
			}
		}
	}

	// Prepare session directory & metadata
	pinOpenCode := harness == "opencode" && !isOrchestrator && !*editProfileFlag && effectiveModel != ""
	// Registered OpenAI-compatible providers publish their catalog after the
	// TUI's first render. Warm the private server only for those pinned
	// interactive launches so their startup prompt is submitted exactly once.
	opencodeWarm := opencodeWarmLaunch(pinOpenCode, interactiveTTY, isAPIKey, apiProvider, workerTask)
	if (commandCode != nil || zcode != nil || globalVirtual) && pinOpenCode && interactiveTTY && strings.TrimSpace(workerTask) != "" {
		opencodeWarm = true
	}
	parentRunID, nativeSessionID := workerContinuationIDs(source, resumeSessionValid)
	var workerWorktreeRepo, workerWorktreeBranch, workerWorktreeIdentity string
	if !isOrchestrator && !*editProfileFlag {
		workerWorktreeRepo, workerWorktreeBranch, workerWorktreeIdentity = captureWorkerWorktree(ws)
	}
	extraRO := append(append([]string(nil), policy.ExtraROPaths...), profInfo.ExtraROPaths...)
	extraRW := append(append([]string(nil), policy.ExtraRWPaths...), profInfo.ExtraRWPaths...)
	meta := SessionMeta{
		ParentRunID:            parentRunID,
		TerminalID:             os.Getenv("HC_TERMINAL_ID"),
		NativeSessionID:        nativeSessionID,
		NativeSessionVerified:  resumeSessionValid && source.NativeSessionVerified,
		RunID:                  runID,
		Harness:                harness,
		Profile:                profInfo.ID,
		Orchestrator:           isOrchestrator,
		AccountID:              chosenAcc.ID,
		Model:                  effectiveModel,
		Effort:                 effortQuery,
		JevSelected:            jevSelected,
		JevProvider:            jevProvider,
		JevModel:               jevModel,
		HindsightBank:          hindsightBankID,
		HindsightDir:           hindsightProject,
		WorkerWorktreeRepo:     workerWorktreeRepo,
		WorkerWorktreeBranch:   workerWorktreeBranch,
		WorkerWorktreeIdentity: workerWorktreeIdentity,
		SpaceKey:               ws.SpaceKey,
		SpaceID:                spaceID,
		Cwd:                    ws.Cwd,
		Task:                   originalTask,
		GoogleRouter:           isAPIKey && apiProvider.ID == googleStudioKeys.ID && netMode != NetModeOffline,
		APIPoolProvider:        apiPoolProviderForLaunch(harness, isAPIKey, apiProvider, pinned, netMode),
		NetworkMode:            netMode,
		SandboxProxy:           sandboxProxy,
		EditProfile:            *editProfileFlag,
		ExternalDataMount:      usesExternalDataMount(ws, extraRO, extraRW),
		StartedAt:              time.Now().UTC().Format(time.RFC3339),
	}
	if activity != nil {
		meta.APIActivityProvider = apiProvider.ID
	}
	if globalVirtual {
		meta.APIPoolProvider = globalRouterProviderID
		if meta.APIActivityProvider == "" && activity != nil {
			meta.APIActivityProvider = globalRouterProviderID
		}
	}
	// A refused resume must not overwrite the original account/model metadata.
	if !resumeSessionValid {
		if err := saveSessionMeta(sessionDir, meta); err != nil {
			return fmt.Errorf("save session meta: %v", err)
		}
	}

	// Build harness-specific sandbox layout (copies OAuth & editable config files to avoid EBUSY)
	launchModel := effectiveModel
	if stagedModelOverride != "" {
		launchModel = stagedModelOverride
	} else if !isOrchestrator && !*editProfileFlag {
		launchModel = workerHarnessModel(harness, effectiveModel)
	}
	var nativeAllowedModels []string
	if strings.EqualFold(harness, "zcode") && !*editProfileFlag && hasChosenSnap {
		nativeAllowedModels = extractUsableModelsForAccount(harness, chosenAcc.ID, chosenSnap, policy, false)
	}
	layout, err := spec.BuildSandboxLayout(SandboxBuildCtx{
		OpencodeAPIProvider:   apiProvider,
		OpencodeAPIModel:      launchAPIModel,
		CommandCode:           commandCode,
		Zcode:                 zcode,
		RealHome:              realHome,
		ProfileDir:            profInfo.Path,
		SystemPrompt:          effectiveSystemPrompt,
		VaultPath:             chosenAcc.VaultPath,
		SessionDir:            sessionDir,
		OrchestratorStateRoot: orchestratorRoot,
		ProfileStateRoot:      profileRoot,
		EditProfile:           *editProfileFlag,
		Autonomous:            *autonomousFlag,
		Model:                 launchModel,
		Effort:                effortQuery,
		AllowedModels:         nativeAllowedModels,
		BinPath:               binPath,
		TrustedPaths:          []string{ws.Cwd, ws.MainRepo, ws.WorktreesDir},
		HindsightBankID:       hindsightBankID,
		DisableHindsight:      hindsightDisabled,
		NetworkMode:           netMode,
	})
	if err != nil {
		return fmt.Errorf("prepare sandbox layout: %v", err)
	}
	if err := mountArtifacts(p, meta, layout); err != nil {
		return fmt.Errorf("prepare sandbox artifacts: %v", err)
	}
	extBrowserBlock, err := stageExternalBrowserBlock()
	if err != nil {
		return fmt.Errorf("prepare external browser blocker: %v", err)
	}
	defer extBrowserBlock.Cleanup()
	layout.ExternalBrowserBlock = extBrowserBlock
	// Exec the resolved binary: bwrap may replace a directory on the symlink chain
	// (e.g. Codex's ~/.codex) with a bind mount, hiding intermediate symlinks.
	layout.LaunchBin = launchBinaryPath(layout.LaunchBin)

	// Resolve proxy env & optional in-process split-proxy router
	var router *SplitProxyRouter
	var proxyEnv []string

	if netMode != NetModeOffline {
		sandboxUpstream := ""
		needSplitRouter := false

		if sandboxProxy == SandboxProxySameAsAccount {
			sandboxUpstream = chosenProxy
		} else if sandboxProxy == SandboxProxyDirect {
			sandboxUpstream = ""
			if chosenProxy != "" {
				needSplitRouter = true
			}
		} else {
			// Explicit proxy ID for general sandbox traffic
			if pr, _, ok := findProxyByID(reg.Proxies, sandboxProxy); ok {
				sandboxUpstream = pr.URL
			}
			if sandboxUpstream != chosenProxy {
				needSplitRouter = true
			}
		}

		// Node.js/Bun/HTTP-only harnesses cannot speak socks5:// directly in HTTPS_PROXY:
		// always bridge through our local HTTP CONNECT router when a SOCKS5 upstream is active.
		if !needSplitRouter && spec.RequireHTTPProxyBridge && strings.HasPrefix(strings.ToLower(sandboxUpstream), "socks5") {
			needSplitRouter = true
		}

		if needSplitRouter {
			// The local API gateway applies the proxy of each key itself.
			router, err = startSplitProxyRouter(spec.APIDomains, chosenProxy, sandboxUpstream)
			if err != nil {
				return fmt.Errorf("%v", err)
			}
			defer router.Close()

			routerHost := "127.0.0.1"
			if netMode == NetModeIsolated {
				routerHost = "169.254.1.2"
			}
			httpURL := fmt.Sprintf("http://%s:%d", routerHost, router.Port())
			socksURL := fmt.Sprintf("socks5h://%s:%d", routerHost, router.Port())
			proxyEnv = []string{
				"HTTP_PROXY=" + httpURL,
				"http_proxy=" + httpURL,
				"HTTPS_PROXY=" + httpURL,
				"https_proxy=" + httpURL,
				"ALL_PROXY=" + socksURL,
				"all_proxy=" + socksURL,
				"NO_PROXY=127.0.0.1,localhost,169.254.1.2",
				"no_proxy=127.0.0.1,localhost,169.254.1.2",
			}
			if harness == "zcode" {
				// ZCode v0.18+ ignores standard HTTP_PROXY/HTTPS_PROXY and only reads ZCODE_HTTP_PROXY/ZCODE_NO_PROXY.
				proxyEnv = append(proxyEnv,
					"ZCODE_HTTP_PROXY="+httpURL,
					"ZCODE_NO_PROXY=127.0.0.1,localhost,169.254.1.2",
				)
			}
		} else if sandboxUpstream != "" {
			effURL := sandboxUpstream
			if netMode == NetModeIsolated {
				effURL = rewriteLoopbackForPasta(sandboxUpstream)
			}
			proxyEnv = []string{
				"HTTP_PROXY=" + effURL,
				"http_proxy=" + effURL,
				"HTTPS_PROXY=" + effURL,
				"https_proxy=" + effURL,
				"ALL_PROXY=" + effURL,
				"all_proxy=" + effURL,
				"NO_PROXY=127.0.0.1,localhost,169.254.1.2",
				"no_proxy=127.0.0.1,localhost,169.254.1.2",
			}
			if harness == "zcode" {
				proxyEnv = append(proxyEnv,
					"ZCODE_HTTP_PROXY="+effURL,
					"ZCODE_NO_PROXY=127.0.0.1,localhost,169.254.1.2",
				)
			}
		}
	}

	// Build clean environment for sandbox
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	userName := os.Getenv("USER")
	if userName == "" {
		userName = filepath.Base(realHome)
	}
	termEnv := envOrDefault("TERM", "xterm-256color")
	langEnv := envOrDefault("LANG", "C.UTF-8")

	envVars := []string{
		"HOME=" + realHome,
		"USER=" + userName,
		"LOGNAME=" + userName,
		"SHELL=/bin/bash",
		"PATH=" + pathEnv,
		"TERM=" + termEnv,
		"LANG=" + langEnv,
		"XDG_CONFIG_HOME=" + filepath.Join(realHome, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(realHome, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(realHome, ".cache"),
		"HERDR_SANDBOX=1",
		"HERDR_POOL_RUN_ID=" + runID,
		"HERDR_POOL_PROFILE=" + profInfo.ID,
		"HERDR_POOL_ACCOUNT=" + chosenAcc.ID,
		"HERDR_POOL_SPACE=" + ws.SpaceKey,
	}
	if hindsightBankID != "" {
		envVars = append(envVars, "HERDR_HINDSIGHT_BANK="+hindsightBankID)
	}
	envVars = appendForwardedSandboxEnv(envVars, os.Getenv)
	envVars = append(envVars, layout.ExtraEnv...)

	launchOpts := LaunchOpts{
		BinPath:        layout.LaunchBin,
		Resume:         *resumeFlag,
		EditProfile:    *editProfileFlag,
		Autonomous:     *autonomousFlag,
		InteractiveTTY: interactiveTTY,
		Model:          launchModel,
		Effort:         effortQuery,
		SystemPrompt:   effectiveSystemPrompt,
		Task:           workerTask,
		ExtraArgs:      extraArgs,
		OpencodeWarm:   opencodeWarm,
	}

	// Expose only the active Wayland/X11 display socket (never whole XDG_RUNTIME_DIR)
	// so sandboxed TUI agents can read/paste clipboard images.
	dispSpec := collectDisplayClipboardSpec(realHome, os.Getenv, "/tmp/.X11-unix")
	layout.GPUAccess = policy.GPUAccess
	layout.TmpfsDirs = append(layout.TmpfsDirs, dispSpec.TmpfsDirs...)
	layout.Mounts = append(layout.Mounts, dispSpec.Mounts...)
	envVars = append(envVars, dispSpec.Env...)

	// For built-in system orchestrators, additionally expose hc/herdr-app sockets, herdr-pool state,
	// worktrees root, and the shared local orchestrator skill while keeping real host $HOME isolated.
	// Proxy credentials never belong in visible bwrap --setenv argv.
	privateValues := append([]string(nil), proxyEnv...)
	if commandCodeToken != "" {
		privateValues = append(privateValues, commandCodeTokenEnv+"="+commandCodeToken)
	}
	if zcodeToken != "" {
		privateValues = append(privateValues, zcodeTokenEnv+"="+zcodeToken)
	}
	if launchAPIKey != "" {
		privateValues = append(privateValues, apiProvider.Env+"="+launchAPIKey)
	}
	if isOrchestrator {
		layout.IsOrchestrator = true
		envVars = append(envVars, "HERDR_POOL_SPACE_ID="+spaceID)
		orchSpec := collectOrchestratorSandboxSpec(realHome, p, os.Getenv)
		layout.TmpfsDirs = append(layout.TmpfsDirs, orchSpec.TmpfsDirs...)
		layout.Mounts = append(layout.Mounts, orchSpec.Mounts...)
		envVars = append(envVars, orchSpec.Env...)
		gitAuth := collectOrchestratorGitAuth(realHome, os.Getenv)
		layout.Mounts = append(layout.Mounts, gitAuth.Mounts...)
		envVars = append(envVars, gitAuth.Env...)
		tokens := orchestratorGHTokens(os.Getenv, hostGitHubToken)
		if len(tokens) != 0 {
			privateValues = append(privateValues, tokens...)
			// Use gh as a fallback for GitHub HTTPS if the host helper did not
			// provide a credential. Other Git hosts keep their usual helpers.
			envVars = append(envVars, "GIT_CONFIG_COUNT=1",
				"GIT_CONFIG_KEY_0=credential.https://github.com.helper",
				"GIT_CONFIG_VALUE_0=!gh auth git-credential")
		}
	}

	newCommand := func(ctx context.Context, argv []string) (*exec.Cmd, func(), error) {
		if err := checkBrowserMounts(realHome, p, ws, layout.IsOrchestrator, extraRO, extraRW); err != nil {
			return nil, nil, err
		}
		var pastaPath string
		if netMode == NetModeIsolated {
			var err error
			pastaPath, err = exec.LookPath("pasta")
			if err != nil {
				return nil, nil, fmt.Errorf("isolated network mode requires 'pasta' in PATH: %w", err)
			}
		}
		privateEnv, err := privateBwrapEnv(privateValues)
		if err != nil {
			return nil, nil, fmt.Errorf("prepare private sandbox environment: %w", err)
		}
		layout.PrivateEnvFD = privateEnv != ""
		bwrapArgs := buildBwrapArgs(realHome, p, ws, netMode, layout, extraRO, extraRW, envVars, argv)
		launcher := bwrapLauncher(privateEnv, bwrapArgs)
		if pastaPath != "" {
			launcher = append([]string{pastaPath, "--quiet", "--config-net", "--no-map-gw", "--map-host-loopback", "169.254.1.2", "--"}, launcher...)
		}
		cmd := exec.CommandContext(ctx, launcher[0], launcher[1:]...)
		cmd.Env = withoutGHTokens(os.Environ())
		return cmd, func() {
			if privateEnv != "" {
				_ = os.Remove(privateEnv)
			}
		}, nil
	}

	runPreflight := func(ctx context.Context, argv ...string) ([]byte, error) {
		cmd, cleanup, err := newCommand(ctx, argv)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		return cmd.Output()
	}
	if harness == "agy" && !isOrchestrator && !*editProfileFlag {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		catalog, err := runPreflight(ctx, layout.LaunchBin, "models")
		cancel()
		if err != nil {
			removeLease(p, runID)
			return fmt.Errorf("cannot verify AGY model %q with the native account catalog: %v", effectiveModel, err)
		}
		if err := pinAgyWorkerModel(layout.StateDir, catalog, effectiveModel, effortQuery); err != nil {
			removeLease(p, runID)
			return fmt.Errorf("prepare AGY launch: %v", err)
		}
	}
	if pinOpenCode {
		if _, err := exec.LookPath(opencodePython); err != nil {
			removeLease(p, runID)
			return fmt.Errorf("OpenCode worker model verification requires %s: %v", opencodePython, err)
		}
		preflightCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		requested := formatOpencodeModelWithEffort(launchModel, effortQuery)
		nativeSession, err := prepareOpencodeSession(preflightCtx, func(ctx context.Context, args ...string) ([]byte, error) {
			return runPreflight(ctx, opencodePreflightArgs(layout.LaunchBin, requested, opencodeWarm, args...)...)
		}, ws.Cwd, launchModel, effortQuery, meta.NativeSessionID)
		cancel()
		if err != nil {
			removeLease(p, runID)
			if *resumeFlag {
				return fmt.Errorf("%v; continue with --handoff-from %s", err, sourceID)
			}
			return fmt.Errorf("%v", err)
		}
		meta.NativeSessionID = nativeSession
		launchOpts.NativeSession = nativeSession
	}

	var observer ptyObserver
	var terminal *terminalQuestions
	if interactiveTTY && !*editProfileFlag && (workerTask != "" || activityTerminalID.MatchString(meta.TerminalID) || harness == "zcode" && !isOrchestrator && *autonomousFlag) {
		terminal = newTerminalQuestions(p, meta, os.Stdout, workerTask != "")
	}
	if harness == "kimi" && terminal != nil && workerTask != "" {
		observer, err = newKimiTerminal(workerTask)
		if err != nil {
			removeLease(p, runID)
			return fmt.Errorf("prepare Kimi terminal: %v", err)
		}
	}
	if harness == "zcode" && terminal != nil && isOrchestrator {
		observer, err = newZcodeOrchestrator(orchestratorRoot, workerTask, terminal)
		if err != nil {
			removeLease(p, runID)
			return fmt.Errorf("prepare ZCode terminal: %v", err)
		}
		launchOpts.Task = ""
	}
	if harness == "zcode" && interactiveTTY && !isOrchestrator && !*editProfileFlag && *autonomousFlag {
		// --prompt is one-shot. Leave ZCode in its own TUI and submit the
		// initial task through that terminal once its composer is ready.
		launchOpts.Task = ""
		launchOpts.Resume = false // The TUI restores the full transcript with /resume <id>.
		if resumeSessionValid {
			selection := readZcodeRuntimeModel(filepath.Join(sessionDir, "state"))
			if err := verifyZcodeSavedSelection(runPreflight, nativeSessionID, selection.ProviderID, effectiveModel, effortQuery); err != nil {
				removeLease(p, runID)
				return fmt.Errorf("%v. Continue with --handoff-from %s", err, sourceID)
			}
		}
		observer, err = newZcodeTerminal(filepath.Join(sessionDir, "state"), workerTask, nativeSessionID,
			effectiveModel, effortQuery, terminal, func(id string) error {
				meta.NativeSessionID = id
				meta.NativeSessionVerified = true
				return saveSessionMeta(sessionDir, meta)
			})
		if err != nil {
			removeLease(p, runID)
			return fmt.Errorf("prepare ZCode terminal: %v", err)
		}
	}
	var browserBridge *workerBrowserBridge
	if !isOrchestrator && !*editProfileFlag && validRunID(runID) {
		var bridgeErr error
		browserBridge, bridgeErr = startWorkerBrowserBridge(realHome, p, meta)
		if bridgeErr != nil {
			fmt.Fprintf(os.Stderr, "herdr-pool: worker browser bridge unavailable: %v\n", bridgeErr)
		} else {
			defer browserBridge.Close()
			layout.Mounts = append(layout.Mounts, browserBridge.sandboxMounts()...)
			envVars = append(envVars, browserBridge.sandboxEnv(pathEnv)...)
		}
	}
	cmd, cleanupPrivateEnv, err := newCommand(context.Background(), spec.BuildLaunchArgs(launchOpts))
	if err != nil {
		return err
	}
	defer cleanupPrivateEnv()
	if resumeSessionValid || pinOpenCode {
		if err := saveSessionMeta(sessionDir, meta); err != nil {
			return fmt.Errorf("save session meta: %v", err)
		}
	}

	var stopActivity func()
	if activity != nil {
		// Monitoring is best effort. A missing socket must never prevent inference.
		stopActivity, err = activity.listen(sessionDir, meta)
		if err != nil {
			fmt.Fprintln(os.Stderr, "herdr-pool: live API activity unavailable")
		}
	}

	exitCode := 0
	if terminal != nil {
		stopSync := make(chan struct{})
		syncDone := make(chan struct{})
		go func() {
			defer close(syncDone)
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-stopSync:
					return
				case <-ticker.C:
					syncSandboxFiles(p, layout.SyncFiles)
				}
			}
		}()
		code, runErr := runInteractiveTerminal(cmd, terminal, observer)
		close(stopSync)
		<-syncDone
		if runErr != nil {
			fmt.Fprintf(os.Stderr, "herdr-pool: %v\n", runErr)
			code = 1
		}
		exitCode = code
	} else {
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		if err := cmd.Start(); err != nil {
			if stopActivity != nil {
				stopActivity()
			}
			return fmt.Errorf("start sandbox: %v", err)
		}

		// Forward termination and resize signals to sandbox child
		sigCh := make(chan os.Signal, 4)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		stopSync := make(chan struct{})
		syncDone := make(chan struct{})

		go func() {
			defer close(syncDone)
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-stopSync:
					return
				case sig := <-sigCh:
					if cmd.Process != nil {
						_ = cmd.Process.Signal(sig)
					}
				case <-ticker.C:
					syncSandboxFiles(p, layout.SyncFiles)
				}
			}
		}()

		waitErr := cmd.Wait()
		close(stopSync)
		signal.Stop(sigCh)
		<-syncDone

		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
			}
		}
	}

	if stopActivity != nil {
		stopActivity()
	}
	cleanupPrivateEnv()
	// Final sync-back of OAuth and --edit-profile files
	syncSandboxFiles(p, layout.SyncFiles)
	meta.EndedAt = time.Now().UTC().Format(time.RFC3339)
	meta.ExitCode = &exitCode
	_ = saveSessionMeta(sessionDir, meta)

	removeLease(p, runID)
	if router != nil {
		router.Close()
	}
	shareCacheOnExit(p, meta, orchestratorRoot)
	if browserBridge != nil {
		browserBridge.Close()
	}
	if exitCode != 0 {
		return &runExitError{code: exitCode}
	}
	return nil
}

func appendForwardedSandboxEnv(envVars []string, getenv func(string) string) []string {
	for _, key := range []string{
		"COLORTERM",
		"TERM_PROGRAM",
		"TERM_PROGRAM_VERSION",
		"KITTY_WINDOW_ID",
		"WT_SESSION",
		"LC_ALL",
	} {
		if val := getenv(key); val != "" {
			envVars = append(envVars, key+"="+val)
		}
	}
	return envVars
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
