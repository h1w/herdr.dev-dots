package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type HarnessMeta struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Prefix    string `json:"prefix"`
	InputKind string `json:"input_kind"` // "code" | "callback_url"
}

var supportedHarnesses = []HarnessMeta{
	{ID: "agy", Label: "AGY", Prefix: "AGY", InputKind: "code"},
	{ID: "codex", Label: "CODEX", Prefix: "CODEX", InputKind: "callback_url"},
}

func findHarness(id string) (HarnessMeta, int, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for i, h := range supportedHarnesses {
		if h.ID == id {
			return h, i, true
		}
	}
	return HarnessMeta{}, 999, false
}

func harnessRank(id string) int {
	_, idx, ok := findHarness(id)
	if ok {
		return idx
	}
	return 999
}

type Account struct {
	ID         string `json:"id"`
	Harness    string `json:"harness"`
	Number     int    `json:"number"`
	Label      string `json:"label"`
	ShowUsage  bool   `json:"show_usage"`
	AllowHerdr bool   `json:"allow_herdr"`
	ProxyID    string `json:"proxy_id,omitempty"`
	CreatedAt  string `json:"created_at"`
}

func (a Account) IsActive() bool {
	return a.ShowUsage || a.AllowHerdr
}

type Registry struct {
	Version      int          `json:"version"`
	Image        string       `json:"image"`
	BasePort     int          `json:"base_port"`
	PollInterval string       `json:"poll_interval"`
	AgyBin       string       `json:"agy_bin"`
	Proxies      []ProxyEntry `json:"proxies,omitempty"`
	Accounts     []Account    `json:"accounts"`
}

type SlotSpec struct {
	ID       string `json:"id"`
	Harness  string `json:"harness"`
	Label    string `json:"label"`
	Home     string `json:"home"`
	ProxyURL string `json:"proxy_url,omitempty"`
}

type ContainerPlan struct {
	Name              string
	Index             int
	Port              int
	Slots             []SlotSpec
	VaultMaps         map[string]string // containerPath -> hostVaultPath
	SlotsJSON         string
	NeedsHostLoopback bool
	SpecHash          string
}

type ContainerStatus struct {
	Name    string   `json:"name"`
	Index   int      `json:"index"`
	Port    int      `json:"port"`
	BaseURL string   `json:"base_url"`
	Running bool     `json:"running"`
	Slots   []string `json:"slots"`
}

type AccountStatus struct {
	ID           string `json:"id"`
	Harness      string `json:"harness"`
	Number       int    `json:"number"`
	Label        string `json:"label"`
	ShowUsage    bool   `json:"show_usage"`
	AllowHerdr   bool   `json:"allow_herdr"`
	Active       bool   `json:"active"`
	VaultPath    string `json:"vault_path"`
	Container    string `json:"container,omitempty"`
	Port         int    `json:"port,omitempty"`
	BaseURL      string `json:"base_url,omitempty"`
	UsageURL     string `json:"usage_url,omitempty"`
	ProxyID      string `json:"proxy_id,omitempty"`
	ProxyLabel   string `json:"proxy_label,omitempty"`
	ProxyHost    string `json:"proxy_host,omitempty"`
	ProxyStatus  string `json:"proxy_status,omitempty"`
	ProxyExitIP  string `json:"proxy_exit_ip,omitempty"`
	ProxyCountry string `json:"proxy_country,omitempty"`
	ProxyPingMs  int    `json:"proxy_ping_ms,omitempty"`
}

type PoolStatus struct {
	Harnesses  []HarnessMeta     `json:"harnesses"`
	Containers []ContainerStatus `json:"containers"`
	Accounts   []AccountStatus   `json:"accounts"`
	Proxies    []ProxyEntry      `json:"proxies"`
}

type Paths struct {
	ConfigDir    string
	RegistryFile string
	LockFile     string
	DataDir      string
	VaultsDir    string
}

func resolvePaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, err
	}
	cfgDir := strings.TrimSpace(os.Getenv("HERDR_POOL_CONFIG_DIR"))
	if cfgDir == "" {
		cfgDir = filepath.Join(home, ".config", "herdr-pool")
	}
	dataDir := strings.TrimSpace(os.Getenv("HERDR_POOL_DATA_DIR"))
	if dataDir == "" {
		dataDir = filepath.Join(home, ".local", "share", "herdr-pool")
	}
	p := Paths{
		ConfigDir:    cfgDir,
		RegistryFile: filepath.Join(cfgDir, "accounts.json"),
		LockFile:     filepath.Join(cfgDir, ".lock"),
		DataDir:      dataDir,
		VaultsDir:    filepath.Join(dataDir, "vaults"),
	}
	if err := os.MkdirAll(p.ConfigDir, 0o700); err != nil {
		return Paths{}, err
	}
	if err := os.MkdirAll(p.VaultsDir, 0o700); err != nil {
		return Paths{}, err
	}
	return p, nil
}

func (p Paths) VaultPath(accountID string) string {
	return filepath.Join(p.VaultsDir, accountID)
}

func (p Paths) withLock(fn func() error) error {
	f, err := os.OpenFile(p.LockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire lock: %w", err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func defaultRegistry() Registry {
	home, _ := os.UserHomeDir()
	agyBin := filepath.Join(home, ".local", "bin", "agy")
	if resolved, err := exec.LookPath("agy"); err == nil && resolved != "" {
		agyBin = resolved
	}
	return Registry{
		Version:      1,
		Image:        "localhost/usage-streamer:latest",
		BasePort:     18701,
		PollInterval: "10s",
		AgyBin:       agyBin,
		Proxies:      []ProxyEntry{},
		Accounts:     []Account{},
	}
}

func loadRegistry(p Paths) (Registry, error) {
	reg := defaultRegistry()
	raw, err := os.ReadFile(p.RegistryFile)
	if errors.Is(err, os.ErrNotExist) {
		return reg, nil
	}
	if err != nil {
		return reg, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return reg, nil
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		return reg, fmt.Errorf("parse %s: %w", p.RegistryFile, err)
	}
	if reg.Version == 0 {
		reg.Version = 1
	}
	if reg.Image == "" {
		reg.Image = "localhost/usage-streamer:latest"
	}
	if reg.BasePort == 0 {
		reg.BasePort = 18701
	}
	if reg.PollInterval == "" {
		reg.PollInterval = "10s"
	}
	if reg.AgyBin == "" {
		reg.AgyBin = defaultRegistry().AgyBin
	}
	if reg.Proxies == nil {
		reg.Proxies = []ProxyEntry{}
	}
	if reg.Accounts == nil {
		reg.Accounts = []Account{}
	}
	sortAccounts(reg.Accounts)
	return reg, nil
}

func saveRegistry(p Paths, reg Registry) error {
	sortAccounts(reg.Accounts)
	b, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := p.RegistryFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.RegistryFile)
}

func sortAccounts(accs []Account) {
	sort.Slice(accs, func(i, j int) bool {
		ri, rj := harnessRank(accs[i].Harness), harnessRank(accs[j].Harness)
		if ri != rj {
			return ri < rj
		}
		if accs[i].Harness != accs[j].Harness {
			return accs[i].Harness < accs[j].Harness
		}
		if accs[i].Number != accs[j].Number {
			return accs[i].Number < accs[j].Number
		}
		return accs[i].ID < accs[j].ID
	})
}

func nextAccountNumber(accs []Account, harness string) int {
	used := map[int]bool{}
	for _, a := range accs {
		if a.Harness == harness {
			used[a.Number] = true
		}
	}
	for n := 1; ; n++ {
		if !used[n] {
			return n
		}
	}
}

func inspectImageID(image string) string {
	out, err := exec.Command("podman", "image", "inspect", "--format", "{{.Id}}", image).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func computePlans(p Paths, reg Registry, imageID string) ([]ContainerPlan, map[string]ContainerPlan) {
	sorted := append([]Account(nil), reg.Accounts...)
	sortAccounts(sorted)

	activeByHarness := map[string][]Account{}
	var harnessKeys []string
	seenH := map[string]bool{}
	for _, a := range sorted {
		if !a.IsActive() {
			continue
		}
		activeByHarness[a.Harness] = append(activeByHarness[a.Harness], a)
		if !seenH[a.Harness] {
			seenH[a.Harness] = true
			harnessKeys = append(harnessKeys, a.Harness)
		}
	}
	sort.Slice(harnessKeys, func(i, j int) bool {
		ri, rj := harnessRank(harnessKeys[i]), harnessRank(harnessKeys[j])
		if ri != rj {
			return ri < rj
		}
		return harnessKeys[i] < harnessKeys[j]
	})

	maxContainers := 0
	for _, list := range activeByHarness {
		if len(list) > maxContainers {
			maxContainers = len(list)
		}
	}

	plans := make([]ContainerPlan, 0, maxContainers)
	byAccount := make(map[string]ContainerPlan)

	proxyByID := make(map[string]ProxyEntry, len(reg.Proxies))
	for _, pr := range reg.Proxies {
		proxyByID[pr.ID] = pr
	}

	for i := 1; i <= maxContainers; i++ {
		name := fmt.Sprintf("usage-streamer-%d", i)
		port := reg.BasePort + i - 1
		var slots []SlotSpec
		vaultMaps := map[string]string{}
		needsHostLoopback := false

		for _, h := range harnessKeys {
			list := activeByHarness[h]
			if len(list) < i {
				continue
			}
			acc := list[i-1]
			containerHome := "/vaults/" + acc.Harness
			proxyURL := ""
			if acc.ProxyID != "" {
				if pr, ok := proxyByID[acc.ProxyID]; ok {
					var isLoopback bool
					proxyURL, isLoopback = containerProxyURL(pr.URL)
					if isLoopback {
						needsHostLoopback = true
					}
				}
			}
			slots = append(slots, SlotSpec{
				ID:       acc.ID,
				Harness:  acc.Harness,
				Label:    acc.Label,
				Home:     containerHome,
				ProxyURL: proxyURL,
			})
			vaultMaps[containerHome] = p.VaultPath(acc.ID)
		}

		slotsBytes, _ := json.Marshal(slots)
		hashInput := fmt.Sprintf("img=%s|id=%s|port=%d|poll=%s|agy=%s|loopback=%t|slots=%s|vaults=%v",
			reg.Image, imageID, port, reg.PollInterval, reg.AgyBin, needsHostLoopback, string(slotsBytes), vaultMaps)
		sum := sha256.Sum256([]byte(hashInput))

		plan := ContainerPlan{
			Name:              name,
			Index:             i,
			Port:              port,
			Slots:             slots,
			VaultMaps:         vaultMaps,
			SlotsJSON:         string(slotsBytes),
			NeedsHostLoopback: needsHostLoopback,
			SpecHash:          hex.EncodeToString(sum[:12]),
		}
		plans = append(plans, plan)
		for _, s := range slots {
			byAccount[s.ID] = plan
		}
	}

	return plans, byAccount
}

type podmanPSItem struct {
	Names  []string          `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

func listManagedContainers() (map[string]podmanPSItem, error) {
	out, err := exec.Command("podman", "ps", "-a", "--filter", "label=herdr.pool.managed=true", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("podman ps: %w", err)
	}
	res := map[string]podmanPSItem{}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return res, nil
	}
	var items []podmanPSItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("parse podman ps json: %w", err)
	}
	for _, it := range items {
		if len(it.Names) > 0 {
			res[it.Names[0]] = it
		}
	}
	return res, nil
}

func waitHealthy(port int, timeout time.Duration) {
	client := &http.Client{Timeout: 600 * time.Millisecond}
	deadline := time.Now().Add(timeout)
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(120 * time.Millisecond)
	}
}

func reconcile(p Paths, reg Registry) (PoolStatus, error) {
	imageID := inspectImageID(reg.Image)
	if imageID == "" {
		return PoolStatus{}, fmt.Errorf("container image %q not found; build it first with: podman build -t %s .", reg.Image, reg.Image)
	}

	plans, byAccount := computePlans(p, reg, imageID)
	existing, err := listManagedContainers()
	if err != nil {
		return PoolStatus{}, err
	}

	desiredNames := map[string]bool{}
	for _, pl := range plans {
		desiredNames[pl.Name] = true
	}

	// Remove surplus managed containers
	for name := range existing {
		if !desiredNames[name] {
			_ = exec.Command("podman", "rm", "-f", name).Run()
		}
	}

	var startedPorts []int
	for _, pl := range plans {
		cur, exists := existing[pl.Name]
		running := exists && strings.EqualFold(cur.State, "running")
		sameSpec := exists && cur.Labels["herdr.pool.spec_hash"] == pl.SpecHash
		if running && sameSpec {
			continue
		}

		// Ensure vault dirs exist with user-only permissions
		for _, hostDir := range pl.VaultMaps {
			if err := os.MkdirAll(hostDir, 0o700); err != nil {
				return PoolStatus{}, fmt.Errorf("mkdir vault %s: %w", hostDir, err)
			}
		}

		// Remove stale container (including any legacy podman-compose container with same name)
		_ = exec.Command("podman", "rm", "-f", pl.Name).Run()

		args := []string{
			"run", "-d",
			"--name", pl.Name,
			"--label", "herdr.pool.managed=true",
			"--label", "herdr.pool.index=" + strconv.Itoa(pl.Index),
			"--label", "herdr.pool.spec_hash=" + pl.SpecHash,
			"--restart", "unless-stopped",
			"--read-only",
			"--tmpfs", "/tmp:rw,noexec,nosuid,size=32m",
			"--cap-drop", "ALL",
			"--security-opt", "no-new-privileges:true",
			"--memory", "512m",
			"--pids-limit", "128",
			"-p", fmt.Sprintf("127.0.0.1:%d:8080", pl.Port),
			"-e", "CONTAINER_NAME=" + pl.Name,
			"-e", "POLL_INTERVAL=" + reg.PollInterval,
			"-e", "UNAUTH_POLL_INTERVAL=" + reg.PollInterval,
			"-e", "SLOTS_JSON=" + pl.SlotsJSON,
		}
		if pl.NeedsHostLoopback {
			args = append(args, "--network", "pasta:--map-host-loopback,169.254.1.2")
		}

		if reg.AgyBin != "" {
			if _, stErr := os.Stat(reg.AgyBin); stErr == nil {
				args = append(args, "-v", reg.AgyBin+":/usr/local/bin/agy:ro")
			}
		}

		// Deterministic mount order
		var mountKeys []string
		for k := range pl.VaultMaps {
			mountKeys = append(mountKeys, k)
		}
		sort.Strings(mountKeys)
		for _, containerPath := range mountKeys {
			hostPath := pl.VaultMaps[containerPath]
			args = append(args, "-v", hostPath+":"+containerPath+":rw")
		}

		args = append(args, reg.Image)
		cmd := exec.Command("podman", args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return PoolStatus{}, fmt.Errorf("start %s: %w (%s)", pl.Name, err, strings.TrimSpace(stderr.String()))
		}
		startedPorts = append(startedPorts, pl.Port)
	}

	for _, port := range startedPorts {
		waitHealthy(port, 4*time.Second)
	}

	return buildStatus(p, reg, plans, byAccount)
}

func buildStatus(p Paths, reg Registry, plans []ContainerPlan, byAccount map[string]ContainerPlan) (PoolStatus, error) {
	existing, _ := listManagedContainers()

	containers := make([]ContainerStatus, 0, len(plans))
	for _, pl := range plans {
		slotIDs := make([]string, 0, len(pl.Slots))
		for _, s := range pl.Slots {
			slotIDs = append(slotIDs, s.ID)
		}
		cur, ok := existing[pl.Name]
		containers = append(containers, ContainerStatus{
			Name:    pl.Name,
			Index:   pl.Index,
			Port:    pl.Port,
			BaseURL: fmt.Sprintf("http://127.0.0.1:%d", pl.Port),
			Running: ok && strings.EqualFold(cur.State, "running"),
			Slots:   slotIDs,
		})
	}

	proxyByID := make(map[string]ProxyEntry, len(reg.Proxies))
	for _, pr := range reg.Proxies {
		proxyByID[pr.ID] = pr
	}

	sorted := append([]Account(nil), reg.Accounts...)
	sortAccounts(sorted)
	accounts := make([]AccountStatus, 0, len(sorted))
	for _, a := range sorted {
		as := AccountStatus{
			ID:         a.ID,
			Harness:    a.Harness,
			Number:     a.Number,
			Label:      a.Label,
			ShowUsage:  a.ShowUsage,
			AllowHerdr: a.AllowHerdr,
			Active:     a.IsActive(),
			VaultPath:  p.VaultPath(a.ID),
		}
		if a.ProxyID != "" {
			if pr, ok := proxyByID[a.ProxyID]; ok {
				as.ProxyID = pr.ID
				as.ProxyLabel = pr.Label
				as.ProxyHost = fmt.Sprintf("%s:%d", pr.Host, pr.Port)
				as.ProxyStatus = pr.Status
				as.ProxyExitIP = pr.ExitIP
				as.ProxyCountry = pr.Country
				as.ProxyPingMs = pr.PingMs
			}
		}
		if pl, ok := byAccount[a.ID]; ok {
			as.Container = pl.Name
			as.Port = pl.Port
			as.BaseURL = fmt.Sprintf("http://127.0.0.1:%d", pl.Port)
			as.UsageURL = fmt.Sprintf("http://127.0.0.1:%d/usage?account=%s", pl.Port, a.ID)
		}
		accounts = append(accounts, as)
	}

	proxies := make([]ProxyEntry, len(reg.Proxies))
	copy(proxies, reg.Proxies)

	return PoolStatus{
		Harnesses:  supportedHarnesses,
		Containers: containers,
		Accounts:   accounts,
		Proxies:    proxies,
	}, nil
}

func computeCurrentStatus(p Paths, reg Registry) (PoolStatus, error) {
	imageID := inspectImageID(reg.Image)
	plans, byAccount := computePlans(p, reg, imageID)
	return buildStatus(p, reg, plans, byAccount)
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "herdr-pool: "+format+"\n", args...)
	os.Exit(1)
}

func cmdStatus(p Paths, args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	doReconcile := fs.Bool("reconcile", false, "reconcile containers before reporting status")
	_ = fs.Parse(args)

	if *doReconcile {
		var st PoolStatus
		err := p.withLock(func() error {
			reg, err := loadRegistry(p)
			if err != nil {
				return err
			}
			st, err = reconcile(p, reg)
			return err
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(st)
		return
	}

	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdReconcile(p Paths, _ []string) {
	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		st, err = reconcile(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdAdd(p Paths, args []string) {
	fs := flag.NewFlagSet("add", flag.ExitOnError)
	labelFlag := fs.String("label", "", "custom account label")
	showUsage := fs.Bool("show-usage", true, "show account in Herdr usage footer")
	allowHerdr := fs.Bool("allow-herdr", true, "allow Herdr orchestrator to use account")
	noReconcile := fs.Bool("no-reconcile", false, "skip reconciling containers")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fatal("usage: herdr-pool add <agy|codex> [--label NAME] [--show-usage=true] [--allow-herdr=true]")
	}
	harnessArg := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	meta, _, ok := findHarness(harnessArg)
	if !ok {
		fatal("unsupported harness %q (supported: agy, codex)", harnessArg)
	}

	var added AccountStatus
	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		num := nextAccountNumber(reg.Accounts, meta.ID)
		id := fmt.Sprintf("%s-%d", meta.ID, num)
		label := strings.TrimSpace(*labelFlag)
		if label == "" {
			label = fmt.Sprintf("%s %d", meta.Prefix, num)
		}
		acc := Account{
			ID:         id,
			Harness:    meta.ID,
			Number:     num,
			Label:      label,
			ShowUsage:  *showUsage,
			AllowHerdr: *allowHerdr,
			CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		}
		if err := os.MkdirAll(p.VaultPath(id), 0o700); err != nil {
			return err
		}
		reg.Accounts = append(reg.Accounts, acc)
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		if *noReconcile {
			st, err = computeCurrentStatus(p, reg)
		} else {
			st, err = reconcile(p, reg)
		}
		if err != nil {
			return err
		}
		for _, a := range st.Accounts {
			if a.ID == id {
				added = a
				break
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(map[string]any{
		"added":      added,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}

func cmdRemove(p Paths, args []string) {
	fs := flag.NewFlagSet("remove", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fatal("usage: herdr-pool remove <account-id>")
	}
	targetID := strings.TrimSpace(fs.Arg(0))

	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		found := false
		next := make([]Account, 0, len(reg.Accounts))
		for _, a := range reg.Accounts {
			if a.ID == targetID {
				found = true
				continue
			}
			next = append(next, a)
		}
		if !found {
			return fmt.Errorf("account %q not found", targetID)
		}
		reg.Accounts = next
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		// Reconcile containers first so no container holds the vault mount open
		st, err = reconcile(p, reg)
		if err != nil {
			return err
		}
		// Permanently wipe OAuth vault directory
		vault := p.VaultPath(targetID)
		if strings.HasPrefix(vault, p.VaultsDir+string(os.PathSeparator)) {
			if rmErr := os.RemoveAll(vault); rmErr != nil {
				return fmt.Errorf("remove vault %s: %w", vault, rmErr)
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdSet(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool set <account-id> [--show-usage=true|false] [--allow-herdr=true|false] [--label=NAME] [--proxy=<proxy-id|none>]")
	}
	targetID := strings.TrimSpace(args[0])
	fs := flag.NewFlagSet("set", flag.ExitOnError)
	showUsageStr := fs.String("show-usage", "", "true or false")
	allowHerdrStr := fs.String("allow-herdr", "", "true or false")
	labelStr := fs.String("label", "", "new label")
	proxyStr := fs.String("proxy", "", "proxy ID from pool, or none/direct to clear")
	_ = fs.Parse(args[1:])

	var st PoolStatus
	err := p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		idx := -1
		for i, a := range reg.Accounts {
			if a.ID == targetID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("account %q not found", targetID)
		}
		if *showUsageStr != "" {
			v, err := strconv.ParseBool(*showUsageStr)
			if err != nil {
				return fmt.Errorf("invalid --show-usage: %w", err)
			}
			reg.Accounts[idx].ShowUsage = v
		}
		if *allowHerdrStr != "" {
			v, err := strconv.ParseBool(*allowHerdrStr)
			if err != nil {
				return fmt.Errorf("invalid --allow-herdr: %w", err)
			}
			reg.Accounts[idx].AllowHerdr = v
		}
		if strings.TrimSpace(*labelStr) != "" {
			reg.Accounts[idx].Label = strings.TrimSpace(*labelStr)
		}
		if *proxyStr != "" {
			pv := strings.TrimSpace(*proxyStr)
			lower := strings.ToLower(pv)
			if lower == "none" || lower == "direct" || lower == "-" {
				reg.Accounts[idx].ProxyID = ""
			} else {
				if _, _, ok := findProxyByID(reg.Proxies, pv); !ok {
					return fmt.Errorf("proxy %q not found in pool", pv)
				}
				reg.Accounts[idx].ProxyID = pv
			}
		}
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = reconcile(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func cmdPick(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool pick <agy|codex>")
	}
	harness := strings.ToLower(strings.TrimSpace(args[0]))
	if _, _, ok := findHarness(harness); !ok {
		fatal("unsupported harness %q", harness)
	}

	reg, err := loadRegistry(p)
	if err != nil {
		fatal("%v", err)
	}
	st, err := computeCurrentStatus(p, reg)
	if err != nil {
		fatal("%v", err)
	}

	type candidate struct {
		acc      AccountStatus
		fivePct  int
		weekPct  int
		minPct   int
		planType string
	}
	client := &http.Client{Timeout: 3 * time.Second}
	var best *candidate

	for _, a := range st.Accounts {
		if a.Harness != harness || !a.AllowHerdr || a.UsageURL == "" {
			continue
		}
		resp, err := client.Get(a.UsageURL)
		if err != nil {
			continue
		}
		var snap struct {
			Status   string `json:"status"`
			PlanType string `json:"plan_type"`
			Limits   struct {
				Primary *struct {
					FiveHour *struct {
						RemainingPercent int `json:"remaining_percent"`
					} `json:"five_hour"`
					Weekly *struct {
						RemainingPercent int `json:"remaining_percent"`
					} `json:"weekly"`
				} `json:"primary"`
			} `json:"limits"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&snap)
		_ = resp.Body.Close()
		if snap.Status != "ok" || snap.Limits.Primary == nil {
			continue
		}
		p5, pw := 100, 100
		if snap.Limits.Primary.FiveHour != nil {
			p5 = snap.Limits.Primary.FiveHour.RemainingPercent
		}
		if snap.Limits.Primary.Weekly != nil {
			pw = snap.Limits.Primary.Weekly.RemainingPercent
		}
		minP := p5
		if pw < minP {
			minP = pw
		}
		cand := &candidate{acc: a, fivePct: p5, weekPct: pw, minPct: minP, planType: snap.PlanType}
		if best == nil ||
			cand.minPct > best.minPct ||
			(cand.minPct == best.minPct && cand.fivePct > best.fivePct) ||
			(cand.minPct == best.minPct && cand.fivePct == best.fivePct && cand.weekPct > best.weekPct) {
			best = cand
		}
	}

	if best == nil {
		fatal("no authenticated allow_herdr account available for harness %q", harness)
	}
	out := map[string]any{
		"account_id":    best.acc.ID,
		"label":         best.acc.Label,
		"harness":       best.acc.Harness,
		"vault_path":    best.acc.VaultPath,
		"five_hour_pct": best.fivePct,
		"weekly_pct":    best.weekPct,
		"plan_type":     best.planType,
	}
	if best.acc.ProxyID != "" {
		if pr, _, ok := findProxyByID(reg.Proxies, best.acc.ProxyID); ok {
			out["proxy_id"] = pr.ID
			out["proxy_url"] = pr.URL
		}
	}
	printJSON(out)
}

func copyDirRecursive(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.Remove(target)
			return os.Symlink(link, target)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

func cmdMigrateVolume(p Paths, args []string) {
	fs := flag.NewFlagSet("migrate-volume", flag.ExitOnError)
	labelFlag := fs.String("label", "", "account label")
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		fatal("usage: herdr-pool migrate-volume <podman-volume-name> <agy|codex> [--label NAME]")
	}
	volName := strings.TrimSpace(fs.Arg(0))
	harnessArg := strings.ToLower(strings.TrimSpace(fs.Arg(1)))
	meta, _, ok := findHarness(harnessArg)
	if !ok {
		fatal("unsupported harness %q", harnessArg)
	}

	mountOut, err := exec.Command("podman", "volume", "inspect", "--format", "{{.Mountpoint}}", volName).Output()
	if err != nil {
		fatal("inspect volume %q: %v", volName, err)
	}
	srcDir := strings.TrimSpace(string(mountOut))
	if srcDir == "" {
		fatal("empty mountpoint for volume %q", volName)
	}

	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		num := nextAccountNumber(reg.Accounts, meta.ID)
		id := fmt.Sprintf("%s-%d", meta.ID, num)
		label := strings.TrimSpace(*labelFlag)
		if label == "" {
			label = fmt.Sprintf("%s %d", meta.Prefix, num)
		}
		dst := p.VaultPath(id)
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
		if err := copyDirRecursive(srcDir, dst); err != nil {
			return fmt.Errorf("copy volume data: %w", err)
		}
		reg.Accounts = append(reg.Accounts, Account{
			ID:         id,
			Harness:    meta.ID,
			Number:     num,
			Label:      label,
			ShowUsage:  true,
			AllowHerdr: true,
			CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		})
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = reconcile(p, reg)
		return err
	})
	if err != nil {
		fatal("%v", err)
	}
	printJSON(st)
}

func expandHomePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func readOAuthPayload(filePath string, useStdin bool, deleteSource bool) ([]byte, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath != "" {
		resolved := expandHomePath(filePath)
		if deleteSource {
			defer func() { _ = os.Remove(resolved) }()
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("read oauth file: %w", err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s is a directory, expected an OAuth file", resolved)
		}
		if info.Size() > 2*1024*1024 {
			return nil, errors.New("oauth file is larger than 2 MiB")
		}
		return os.ReadFile(resolved)
	}
	if useStdin {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 2*1024*1024+1))
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		if len(raw) > 2*1024*1024 {
			return nil, errors.New("oauth stdin payload is larger than 2 MiB")
		}
		return raw, nil
	}
	return nil, errors.New("specify --file <path> or --stdin")
}

func extractEmailFromJWT(jwt string) string {
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return strings.TrimSpace(claims.Email)
}

func normalizeAndValidateOAuth(harness string, raw []byte) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("OAuth content is empty")
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, "", errors.New("OAuth content must be a valid JSON object")
	}

	switch harness {
	case "agy":
		email := ""
		if v, ok := obj["id_token_email"].(string); ok {
			email = strings.TrimSpace(v)
		} else if v, ok := obj["email"].(string); ok {
			email = strings.TrimSpace(v)
		}
		if tok, ok := obj["token"]; ok && tok != nil {
			switch tv := tok.(type) {
			case map[string]any:
				if len(tv) == 0 {
					return nil, "", errors.New("AGY OAuth JSON has an empty \"token\" object")
				}
			case string:
				if strings.TrimSpace(tv) == "" {
					return nil, "", errors.New("AGY OAuth JSON has an empty \"token\" string")
				}
			default:
				return nil, "", errors.New("AGY OAuth JSON has an invalid \"token\" field")
			}
			return append(trimmed, '\n'), email, nil
		}
		// Allow raw Google OAuth token JSON and wrap into antigravity-oauth-token structure.
		_, hasAccess := obj["access_token"]
		_, hasRefresh := obj["refresh_token"]
		if hasAccess || hasRefresh {
			wrapped := map[string]any{
				"token":       obj,
				"auth_method": "oauth",
			}
			if email != "" {
				wrapped["id_token_email"] = email
			}
			out, err := json.MarshalIndent(wrapped, "", "  ")
			if err != nil {
				return nil, "", err
			}
			return append(out, '\n'), email, nil
		}
		return nil, "", errors.New("invalid AGY OAuth JSON: expected antigravity-oauth-token format (with \"token\" or \"access_token\"/\"refresh_token\")")

	case "codex":
		email := ""
		if v, ok := obj["email"].(string); ok {
			email = strings.TrimSpace(v)
		}
		if toks, ok := obj["tokens"].(map[string]any); ok && len(toks) > 0 {
			if email == "" {
				if idt, ok := toks["id_token"].(string); ok {
					email = extractEmailFromJWT(idt)
				}
			}
			return append(trimmed, '\n'), email, nil
		}
		if apiKey, ok := obj["OPENAI_API_KEY"].(string); ok && strings.TrimSpace(apiKey) != "" {
			return append(trimmed, '\n'), email, nil
		}
		// Allow raw Codex tokens object and wrap into auth.json structure.
		_, hasAccess := obj["access_token"]
		_, hasRefresh := obj["refresh_token"]
		_, hasID := obj["id_token"]
		if hasAccess || hasRefresh || hasID {
			if email == "" {
				if idt, ok := obj["id_token"].(string); ok {
					email = extractEmailFromJWT(idt)
				}
			}
			wrapped := map[string]any{
				"auth_mode":      "chatgpt",
				"OPENAI_API_KEY": nil,
				"tokens":         obj,
			}
			out, err := json.MarshalIndent(wrapped, "", "  ")
			if err != nil {
				return nil, "", err
			}
			return append(out, '\n'), email, nil
		}
		return nil, "", errors.New("invalid Codex OAuth JSON: expected auth.json format (with \"tokens\" or \"OPENAI_API_KEY\")")

	default:
		return nil, "", fmt.Errorf("OAuth import is not implemented for harness %q", harness)
	}
}

func writeVaultOAuth(vaultPath, harness string, data []byte) error {
	var dst string
	switch harness {
	case "agy":
		dst = filepath.Join(vaultPath, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	case "codex":
		dst = filepath.Join(vaultPath, ".codex", "auth.json")
	default:
		return fmt.Errorf("unsupported harness %q", harness)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("mkdir oauth dir: %w", err)
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write oauth temp: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save oauth file: %w", err)
	}
	return nil
}

func triggerAccountRefresh(usageURL string) {
	if usageURL == "" {
		return
	}
	sep := "?"
	if strings.Contains(usageURL, "?") {
		sep = "&"
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get(usageURL + sep + "refresh=1")
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

func cmdImport(p Paths, args []string) {
	harnessArg := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		harnessArg = strings.ToLower(strings.TrimSpace(args[0]))
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("import", flag.ExitOnError)
	fileFlag := fs.String("file", "", "path to prepared OAuth JSON file")
	stdinFlag := fs.Bool("stdin", false, "read OAuth JSON from stdin")
	deleteSource := fs.Bool("delete-source", false, "delete source --file after reading")
	labelFlag := fs.String("label", "", "custom account label")
	showUsage := fs.Bool("show-usage", true, "show account in Herdr usage footer")
	allowHerdr := fs.Bool("allow-herdr", true, "allow Herdr orchestrator to use account")
	_ = fs.Parse(flagArgs)

	if harnessArg == "" && fs.NArg() > 0 {
		harnessArg = strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	}
	if harnessArg == "" {
		fatal("usage: herdr-pool import <agy|codex> (--file <path> | --stdin) [--label NAME]")
	}
	meta, _, ok := findHarness(harnessArg)
	if !ok {
		fatal("unsupported harness %q (supported: agy, codex)", harnessArg)
	}

	raw, err := readOAuthPayload(*fileFlag, *stdinFlag, *deleteSource)
	if err != nil {
		fatal("%v", err)
	}
	normalized, email, err := normalizeAndValidateOAuth(meta.ID, raw)
	if err != nil {
		fatal("%v", err)
	}

	var added AccountStatus
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		num := nextAccountNumber(reg.Accounts, meta.ID)
		id := fmt.Sprintf("%s-%d", meta.ID, num)
		label := strings.TrimSpace(*labelFlag)
		if label == "" {
			label = fmt.Sprintf("%s %d", meta.Prefix, num)
		}
		vault := p.VaultPath(id)
		if err := os.MkdirAll(vault, 0o700); err != nil {
			return err
		}
		if err := writeVaultOAuth(vault, meta.ID, normalized); err != nil {
			_ = os.RemoveAll(vault)
			return err
		}
		reg.Accounts = append(reg.Accounts, Account{
			ID:         id,
			Harness:    meta.ID,
			Number:     num,
			Label:      label,
			ShowUsage:  *showUsage,
			AllowHerdr: *allowHerdr,
			CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		})
		if err := saveRegistry(p, reg); err != nil {
			return err
		}
		st, err = reconcile(p, reg)
		if err != nil {
			return err
		}
		for _, a := range st.Accounts {
			if a.ID == id {
				added = a
				break
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	if added.UsageURL != "" {
		triggerAccountRefresh(added.UsageURL)
	}
	printJSON(map[string]any{
		"added":      added,
		"email":      email,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}

func cmdSetAuth(p Paths, args []string) {
	targetID := ""
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		targetID = strings.TrimSpace(args[0])
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("set-auth", flag.ExitOnError)
	fileFlag := fs.String("file", "", "path to prepared OAuth JSON file")
	stdinFlag := fs.Bool("stdin", false, "read OAuth JSON from stdin")
	deleteSource := fs.Bool("delete-source", false, "delete source --file after reading")
	_ = fs.Parse(flagArgs)

	if targetID == "" && fs.NArg() > 0 {
		targetID = strings.TrimSpace(fs.Arg(0))
	}
	if targetID == "" {
		fatal("usage: herdr-pool set-auth <account-id> (--file <path> | --stdin)")
	}

	raw, err := readOAuthPayload(*fileFlag, *stdinFlag, *deleteSource)
	if err != nil {
		fatal("%v", err)
	}

	var updated AccountStatus
	var email string
	var st PoolStatus
	err = p.withLock(func() error {
		reg, err := loadRegistry(p)
		if err != nil {
			return err
		}
		idx := -1
		for i, a := range reg.Accounts {
			if a.ID == targetID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("account %q not found", targetID)
		}
		acc := reg.Accounts[idx]
		normalized, em, err := normalizeAndValidateOAuth(acc.Harness, raw)
		if err != nil {
			return err
		}
		email = em
		vault := p.VaultPath(acc.ID)
		if err := os.MkdirAll(vault, 0o700); err != nil {
			return err
		}
		if err := writeVaultOAuth(vault, acc.Harness, normalized); err != nil {
			return err
		}
		st, err = reconcile(p, reg)
		if err != nil {
			return err
		}
		for _, a := range st.Accounts {
			if a.ID == acc.ID {
				updated = a
				break
			}
		}
		return nil
	})
	if err != nil {
		fatal("%v", err)
	}
	if updated.UsageURL != "" {
		triggerAccountRefresh(updated.UsageURL)
	}
	printJSON(map[string]any{
		"account":    updated,
		"email":      email,
		"harnesses":  st.Harnesses,
		"containers": st.Containers,
		"accounts":   st.Accounts,
		"proxies":    st.Proxies,
	})
}

func usage() {
	fmt.Fprintln(os.Stderr, `herdr-pool - dynamic usage-streamer & account vault manager

Usage:
  herdr-pool status [--reconcile]
  herdr-pool reconcile
  herdr-pool add <agy|codex> [--label NAME] [--show-usage=true] [--allow-herdr=true]
  herdr-pool import <agy|codex> (--file <path> | --stdin) [--label NAME] [--show-usage=true] [--allow-herdr=true]
  herdr-pool set-auth <account-id> (--file <path> | --stdin)
  herdr-pool remove <account-id>
  herdr-pool set <account-id> [--show-usage=true|false] [--allow-herdr=true|false] [--label=NAME] [--proxy=<proxy-id|none>]
  herdr-pool proxy list
  herdr-pool proxy add <socks5://[user:pass@]host:port> [--label NAME] [--no-check]
  herdr-pool proxy remove <proxy-id>
  herdr-pool proxy check [<proxy-id> | --all]
  herdr-pool pick <agy|codex>
  herdr-pool migrate-volume <podman-volume> <agy|codex> [--label NAME]`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	p, err := resolvePaths()
	if err != nil {
		fatal("%v", err)
	}
	switch os.Args[1] {
	case "status":
		cmdStatus(p, os.Args[2:])
	case "reconcile":
		cmdReconcile(p, os.Args[2:])
	case "add":
		cmdAdd(p, os.Args[2:])
	case "import":
		cmdImport(p, os.Args[2:])
	case "set-auth":
		cmdSetAuth(p, os.Args[2:])
	case "remove", "rm", "delete":
		cmdRemove(p, os.Args[2:])
	case "set":
		cmdSet(p, os.Args[2:])
	case "proxy":
		cmdProxy(p, os.Args[2:])
	case "pick":
		cmdPick(p, os.Args[2:])
	case "migrate-volume":
		cmdMigrateVolume(p, os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
}
