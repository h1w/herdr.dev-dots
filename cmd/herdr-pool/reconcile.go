package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	runningHealthGrace = 2 * time.Second
	startupHealthGrace = 4 * time.Second
	healthPollInterval = 120 * time.Millisecond
)

// podmanOutputTimeout bounds Podman CLI calls so a wedged storage/conmon lock
// cannot hang reconciliation indefinitely. Tests may lower these overrides.
var (
	podmanOutputTimeout    = 30 * time.Second
	reconcilePodmanTimeout = podmanOutputTimeout
	podmanCommandTimeout   = podmanOutputTimeout
	podmanTimeout          = podmanOutputTimeout
)

func effectivePodmanTimeout() time.Duration {
	timeout := podmanOutputTimeout
	for _, d := range []time.Duration{reconcilePodmanTimeout, podmanCommandTimeout, podmanTimeout} {
		if d > 0 && (timeout <= 0 || d < timeout) {
			timeout = d
		}
	}
	if timeout <= 0 {
		return 30 * time.Second
	}
	return timeout
}

type podmanPSItem struct {
	Names   []string          `json:"Names"`
	State   string            `json:"State"`
	Labels  map[string]string `json:"Labels"`
	ImageID string            `json:"ImageID"`
	Image   string            `json:"Image"`
}

func envWithout(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		drop := false
		for _, key := range keys {
			if strings.HasPrefix(entry, key+"=") {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, entry)
		}
	}
	return out
}

func podmanOutput(operation string, args ...string) ([]byte, error) {
	timeout := effectivePodmanTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "podman", args...)
	waitDelay := 2 * time.Second
	if timeout < waitDelay {
		waitDelay = timeout
	}
	cmd.WaitDelay = waitDelay
	// Strip hc exec's HC_SCOPE marker so detached containers/conmon/pasta
	// started during remote reconcile are not killed when hc exec exits.
	cmd.Env = envWithout(os.Environ(), "HC_SCOPE")
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("podman %s: timed out after %s: %w", operation, timeout, ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if detail := strings.TrimSpace(string(exitErr.Stderr)); detail != "" {
				return nil, fmt.Errorf("podman %s: %w: %s", operation, err, detail)
			}
		}
		return nil, fmt.Errorf("podman %s: %w", operation, err)
	}
	return out, nil
}

func inspectImageID(image string) (string, error) {
	out, err := podmanOutput("image inspect", "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return "", fmt.Errorf("inspect container image %q (if missing, build with: podman build -t %s .): %w", image, image, err)
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", fmt.Errorf("podman image inspect returned no ID for %q", image)
	}
	return id, nil
}

// Removing a temporary build tag can also untag :latest while every
// streamer still uses its image. Only reuse a unanimous, locally verified
// image from our own streamers. Never guess from dangling images or pull.
func retainedStreamerImage(image string, existing map[string]podmanPSItem) string {
	if image != defaultStreamerImage {
		return ""
	}
	var missing *exec.ExitError
	if _, err := podmanOutput("image exists", "image", "exists", image); !errors.As(err, &missing) || missing.ExitCode() != 1 {
		return ""
	}
	var id string
	for name, item := range existing {
		if !strings.HasPrefix(name, "usage-streamer-") || item.Labels["herdr.pool.managed"] != "true" {
			continue
		}
		if item.Image != image && item.Image != item.ImageID || id != "" && item.ImageID != id {
			return ""
		}
		if raw, err := hex.DecodeString(item.ImageID); err != nil || len(raw) != 32 {
			return ""
		}
		id = item.ImageID
	}
	if id == "" {
		return ""
	}
	out, err := podmanOutput("image inspect", "image", "inspect", id)
	var images []struct {
		ID           string
		NamesHistory []string
		Labels       map[string]string
	}
	if err != nil || json.Unmarshal(out, &images) != nil || len(images) != 1 ||
		images[0].ID != id || images[0].Labels["dev.herdr.usage-streamer.auth-providers"] != "1" {
		return ""
	}
	if slices.Contains(images[0].NamesHistory, image) {
		return id
	}
	return ""
}

func listManagedContainers() (map[string]podmanPSItem, error) {
	out, err := podmanOutput("ps", "ps", "-a", "--filter", "label=herdr.pool.managed=true", "--format", "json")
	if err != nil {
		return nil, err
	}
	res := map[string]podmanPSItem{}
	if len(bytes.TrimSpace(out)) == 0 {
		return res, nil
	}
	var items []podmanPSItem
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("parse podman ps JSON: %w", err)
	}
	for _, it := range items {
		if len(it.Names) > 0 {
			res[it.Names[0]] = it
		}
	}
	return res, nil
}

func newStreamerHealthClient() *http.Client {
	return &http.Client{
		Timeout:   600 * time.Millisecond,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func probeStreamerHealth(client *http.Client, req *http.Request, name string) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}

	// The daemon reports OAuth and provider problems inside slots, independently
	// of its own health. Only validate the daemon's liveness and identity.
	var health struct {
		OK        bool   `json:"ok"`
		Container string `json:"container"`
	}
	const maxHealthBody = 256 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHealthBody+1))
	if err != nil {
		return fmt.Errorf("read health response: %w", err)
	}
	if len(body) > maxHealthBody {
		return errors.New("health response too large")
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return fmt.Errorf("invalid health JSON: %w", err)
	}
	if health.Container != name {
		return fmt.Errorf("health response does not identify %s", name)
	}
	if !health.OK {
		return errors.New("health response did not report ok")
	}
	return nil
}

func waitHealthy(client *http.Client, plan ContainerPlan, grace time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d/health", plan.Port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	var lastErr error
	for {
		err := probeStreamerHealth(client, req, plan.Name)
		if err == nil {
			return nil
		}
		if lastErr == nil || ctx.Err() == nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s not healthy after %s: %w", url, grace, lastErr)
		case <-time.After(healthPollInterval):
		}
	}
}

type reconcileOptions struct {
	repairRunning bool
	target        string
}

// Registry mutations reconcile specs but do not repair unrelated running containers.
func reconcile(p Paths, reg Registry) (PoolStatus, error) {
	return reconcilePool(p, reg, reconcileOptions{})
}

func reconcilePool(p Paths, reg Registry, opts reconcileOptions) (PoolStatus, error) {
	existing, err := listManagedContainers()
	if err != nil {
		return PoolStatus{}, err
	}
	var imageID string
	runImage := reg.Image
	if slices.ContainsFunc(reg.Accounts, Account.IsActive) {
		imageID, err = inspectImageID(reg.Image)
		if err != nil {
			imageID = retainedStreamerImage(reg.Image, existing)
			if imageID == "" {
				return PoolStatus{}, err
			}
			runImage = imageID
		}
	}
	plans, byAccount := computePlans(p, reg, imageID)
	// Keep the configured name in the plan hash. Pin a retained image by
	// ID for the run only, without modifying tags or saved settings.
	reg.Image = runImage
	desired := make(map[string]ContainerPlan, len(plans))
	for _, plan := range plans {
		desired[plan.Name] = plan
	}
	selected := plans
	if opts.target != "" {
		plan, ok := desired[opts.target]
		if !ok {
			return PoolStatus{}, fmt.Errorf("no configured usage-streamer named %q; run herdr-pool status to list them", opts.target)
		}
		selected = []ContainerPlan{plan}
	}
	var failures []error
	if opts.target == "" {
		var surplus []string
		for name := range existing {
			if _, wanted := desired[name]; !wanted {
				surplus = append(surplus, name)
			}
		}
		sort.Strings(surplus)
		for _, name := range surplus {
			if err := removeStreamer(name); err != nil {
				failures = append(failures, fmt.Errorf("%s: remove surplus container: %w", name, err))
			}
		}
	}

	client := newStreamerHealthClient()
	for _, plan := range selected {
		if err := reconcileStreamer(client, reg, plan, existing[plan.Name], opts.repairRunning); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", plan.Name, err))
		}
	}
	if err := errors.Join(failures...); err != nil {
		return PoolStatus{}, err
	}
	existing, err = listManagedContainers()
	if err != nil {
		return PoolStatus{}, fmt.Errorf("read status after reconciliation: %w", err)
	}
	return assemblePoolStatus(p, reg, plans, byAccount, existing), nil
}

func reconcileStreamer(client *http.Client, reg Registry, plan ContainerPlan, current podmanPSItem, repairRunning bool) error {
	if !strings.EqualFold(current.State, "running") || current.Labels["herdr.pool.spec_hash"] != plan.SpecHash {
		return recreateStreamer(client, reg, plan)
	}
	if !repairRunning {
		return nil
	}
	healthErr := waitHealthy(client, plan, runningHealthGrace)
	if healthErr == nil {
		return nil
	}

	_, restartErr := podmanOutput("restart", "restart", plan.Name)
	if restartErr == nil {
		if err := waitHealthy(client, plan, startupHealthGrace); err != nil {
			restartErr = fmt.Errorf("verify after restart: %w", err)
		} else {
			return nil
		}
	}
	if err := recreateStreamer(client, reg, plan); err != nil {
		return errors.Join(fmt.Errorf("unhealthy before restart: %w", healthErr), restartErr, err)
	}
	return nil
}

func removeStreamer(name string) error {
	// Force also handles stale OCI state. Do not remove any volumes or vaults.
	_, err := podmanOutput("rm", "rm", "-f", "--ignore", name)
	return err
}

func recreateStreamer(client *http.Client, reg Registry, plan ContainerPlan) error {
	for _, hostDir := range plan.VaultMaps {
		if err := os.MkdirAll(hostDir, 0o700); err != nil {
			return fmt.Errorf("mkdir vault %s: %w", hostDir, err)
		}
	}
	// This also replaces legacy podman-compose containers with this name.
	if err := removeStreamer(plan.Name); err != nil {
		return fmt.Errorf("remove before recreation: %w", err)
	}

	args := []string{
		"run", "-d",
		"--name", plan.Name,
		"--label", "herdr.pool.managed=true",
		"--label", "herdr.pool.index=" + strconv.Itoa(plan.Index),
		"--label", "herdr.pool.spec_hash=" + plan.SpecHash,
		"--restart", "unless-stopped",
		"--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=32m",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		// Disable SELinux process labeling so bind-mounted host vaults and
		// ~/.local/bin/agy stay readable/executable on SELinux-enforcing hosts
		// (e.g. Fedora) without relabeling host files or breaking overlapping mounts.
		"--security-opt", "label=disable",
		"--memory", "512m",
		"--pids-limit", "128",
		"-p", fmt.Sprintf("127.0.0.1:%d:8080", plan.Port),
		"-e", "CONTAINER_NAME=" + plan.Name,
		"-e", "POLL_INTERVAL=" + reg.PollInterval,
		"-e", "UNAUTH_POLL_INTERVAL=" + reg.PollInterval,
		"-e", "SLOTS_JSON=" + plan.SlotsJSON,
	}
	if plan.NeedsHostLoopback {
		args = append(args, "--network", "pasta:--map-host-loopback,169.254.1.2")
	}
	if reg.AgyBin != "" {
		if _, err := os.Stat(reg.AgyBin); err == nil {
			args = append(args, "-v", reg.AgyBin+":/usr/local/bin/agy:ro")
		}
	}

	var mountKeys []string
	for path := range plan.VaultMaps {
		mountKeys = append(mountKeys, path)
	}
	sort.Strings(mountKeys)
	for _, containerPath := range mountKeys {
		args = append(args, "-v", plan.VaultMaps[containerPath]+":"+containerPath+":rw")
	}

	if _, err := podmanOutput("run", append(args, reg.Image)...); err != nil {
		return fmt.Errorf("start replacement: %w", err)
	}
	if err := waitHealthy(client, plan, startupHealthGrace); err != nil {
		return fmt.Errorf("verify after recreation (see podman logs %s): %w", plan.Name, err)
	}
	return nil
}
