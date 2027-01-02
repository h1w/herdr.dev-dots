package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestPoolReconcileCommandHelper(t *testing.T) {
	if os.Getenv("HERDR_POOL_TEST_RECONCILE") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append(os.Args[:1], os.Args[i+1:]...)
			main()
			os.Exit(0)
		}
	}
	t.Fatal("missing pool command")
}

func TestPoolReconcileRepair(t *testing.T) {
	const one, two, three = "usage-streamer-1", "usage-streamer-2", "usage-streamer-3"
	for _, tt := range []struct {
		name       string
		args       []string
		state      []string
		surplus    bool
		actions    []string
		probed     []bool
		wantErrors []string
	}{
		{
			name: "healthy and unauthenticated slots are left alone",
			args: []string{"reconcile"}, state: []string{"ready", "oauth"},
			probed: []bool{true, true},
		},
		{
			name: "transient endpoint failure does not restart healthy streamer",
			args: []string{"reconcile"}, state: []string{"slow"},
			probed: []bool{true},
		},
		{
			name: "status reconcile restarts broken streamer only",
			args: []string{"status", "--reconcile"}, state: []string{"ready", "restart-recovers"},
			actions: []string{"restart " + two}, probed: []bool{true, true},
		},
		{
			name:  "targeted repair recreates on restart failure and skips neighbors and surplus",
			args:  []string{"reconcile", "--container", two},
			state: []string{"restart-recovers", "restart-fails"}, surplus: true,
			actions: []string{"restart " + two, "rm -f --ignore " + two, "run " + two},
			probed:  []bool{false, true},
		},
		{
			name: "restart command success without HTTP recovery also recreates",
			args: []string{"reconcile"}, state: []string{"restart-unresponsive"},
			actions: []string{"restart " + one, "rm -f --ignore " + one, "run " + one},
			probed:  []bool{true},
		},
		{
			name:  "reports several independent failures and still repairs next plan",
			args:  []string{"reconcile"},
			state: []string{"remove-fails", "recreate-unresponsive", "restart-recovers"},
			actions: []string{
				"restart " + one, "rm -f --ignore " + one,
				"restart " + two, "rm -f --ignore " + two, "run " + two, "restart " + three,
			},
			probed: []bool{true, true, true},
			wantErrors: []string{
				one, two, "OCI runtime container is not running", "storage is busy",
				"verify after recreation", "/health", "503 Service Unavailable",
			},
		},
		{
			name: "invalid target fails without side effects",
			args: []string{"reconcile", "--container", two}, state: []string{"ready"},
			surplus: true, probed: []bool{false}, wantErrors: []string{two, "no configured usage-streamer"},
		},
		{
			name: "empty target does not turn into all containers",
			args: []string{"reconcile", "--container="}, state: []string{"restart-recovers"},
			surplus: true, probed: []bool{false}, wantErrors: []string{"--container requires"},
		},
		{
			name: "plain status does not probe or repair",
			args: []string{"status"}, state: []string{"restart-recovers"},
			probed: []bool{false},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, reg, root, probes := setupPoolReconcileTest(t, tt.state, tt.surplus)
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestPoolReconcileCommandHelper$", "--"}, tt.args...)...)
			out, err := cmd.CombinedOutput()
			if len(tt.wantErrors) != 0 {
				if err == nil {
					t.Errorf("expected nonzero exit, got %s", out)
				}
				for _, want := range tt.wantErrors {
					if !strings.Contains(string(out), want) {
						t.Errorf("output missing %q: %s", want, out)
					}
				}
			} else {
				var status PoolStatus
				if err != nil || json.Unmarshal(out, &status) != nil || len(status.Containers) != len(tt.state) {
					t.Fatalf("expected full pool status, got %v: %s", err, out)
				}
			}

			actions, err := os.ReadFile(filepath.Join(root, "actions"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if got, want := strings.TrimSpace(string(actions)), strings.Join(tt.actions, "\n"); got != want {
				t.Errorf("Podman mutations = %q, want %q", got, want)
			}
			for i, want := range tt.probed {
				if got := probes[i].Load(); (got > 0) != want || (tt.state[i] == "slow" && got < 2) {
					t.Errorf("probe count for streamer %d = %d, want probed %t", i+1, got, want)
				}
			}
			for _, a := range reg.Accounts {
				got, err := os.ReadFile(filepath.Join(p.VaultPath(a.ID), "fixture"))
				if err != nil || string(got) != a.ID {
					t.Errorf("vault for %s changed: %q, %v", a.ID, got, err)
				}
			}
			for _, action := range tt.actions {
				if name, ok := strings.CutPrefix(action, "run "); ok {
					args, err := os.ReadFile(filepath.Join(root, name+".args"))
					if err != nil {
						t.Error(err)
						continue
					}
					plans, _ := computePlans(p, reg, "test-image")
					var mounts []string
					hasLabelDisable := false
					splitArgs := strings.Split(string(args), "\n")
					for idx, arg := range splitArgs {
						if strings.Contains(arg, ":/vaults/") {
							mounts = append(mounts, arg)
						}
						if arg == "--security-opt" && idx+1 < len(splitArgs) && splitArgs[idx+1] == "label=disable" {
							hasLabelDisable = true
						}
					}
					if !hasLabelDisable {
						t.Errorf("recreated %s missing --security-opt label=disable: %q", name, string(args))
					}
					var want []string
					for _, plan := range plans {
						if plan.Name == name {
							for to, from := range plan.VaultMaps {
								want = append(want, from+":"+to+":rw")
							}
						}
					}
					if !reflect.DeepEqual(mounts, want) {
						t.Errorf("recreated %s with mounts %q, want %q", name, mounts, want)
					}
				}
			}
		})
	}
}

func TestWaitHealthyReportsClosedPort(t *testing.T) {
	listener := reconcileTestListeners(t, 1)[0]
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	plan := ContainerPlan{Name: "usage-streamer-1", Port: port}
	err := waitHealthy(newStreamerHealthClient(), plan, 150*time.Millisecond)
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	if !errors.Is(err, syscall.ECONNREFUSED) || !strings.Contains(err.Error(), url) {
		t.Fatalf("want actionable connection refusal for %s, got %v", url, err)
	}
}

func setupPoolReconcileTest(t *testing.T, states []string, surplus bool) (Paths, Registry, string, []atomic.Int32) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HERDR_POOL_TEST_RECONCILE", "1")
	t.Setenv("HERDR_POOL_TEST_PODMAN_DIR", root)
	t.Setenv("HERDR_POOL_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("HERDR_POOL_DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("HC_SCOPE", "test-hc-exec-scope")
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	write := func(name, contents string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(name, []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
	}
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	listeners := reconcileTestListeners(t, len(states))
	reg := defaultRegistry()
	reg.AgyBin = filepath.Join(root, "unused-agy")
	reg.BasePort = listeners[0].Addr().(*net.TCPAddr).Port
	for i := range states {
		id := fmt.Sprintf("codex-%d", i+1)
		reg.Accounts = append(reg.Accounts, Account{ID: id, Harness: "codex", Number: i + 1, ShowUsage: true})
		if err := os.MkdirAll(p.VaultPath(id), 0o700); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(p.VaultPath(id), "fixture"), id, 0o600)
	}
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	plans, _ := computePlans(p, reg, "test-image")
	probes := make([]atomic.Int32, len(states))
	var items []podmanPSItem
	for i, pl := range plans {
		statePath := filepath.Join(root, pl.Name)
		write(statePath, states[i], 0o600)
		items = append(items, podmanPSItem{Names: []string{pl.Name}, State: "running",
			Labels: map[string]string{"herdr.pool.spec_hash": pl.SpecHash}})
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/health" {
				http.NotFound(w, r)
				return
			}
			n := probes[i].Add(1)
			state, err := os.ReadFile(statePath)
			if err != nil {
				t.Error(err)
			}
			slotStatus := "ok"
			switch string(state) {
			case "ready":
			case "slow":
				if n == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			case "oauth":
				slotStatus = "unauthenticated"
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `{"ok":true,"container":%q,"slots":[{"status":%q}]}`, pl.Name, slotStatus)
		})}
		t.Cleanup(func() { _ = srv.Close() })
		go func() { _ = srv.Serve(listeners[i]) }()
	}
	if surplus {
		items = append(items, podmanPSItem{Names: []string{"usage-streamer-99"}, State: "running"})
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "ps.json"), string(raw), 0o600)
	write(filepath.Join(root, "podman"), `#!/bin/sh
set -eu
if [ -n "${HC_SCOPE:-}" ]; then
  echo "HC_SCOPE leaked into podman: $HC_SCOPE" >&2
  exit 125
fi
cd "$HERDR_POOL_TEST_PODMAN_DIR"
case "$1" in
  image) printf 'test-image\n' ;;
  ps) cat ps.json ;;
  restart)
    printf '%s\n' "$*" >> actions
    case "$(cat "$2")" in
      restart-recovers) printf ready > "$2" ;;
      restart-fails|remove-fails) echo 'OCI runtime container is not running' >&2; exit 125 ;;
    esac ;;
  rm)
    printf '%s\n' "$*" >> actions
    for name; do :; done
    if [ "$(cat "$name")" = remove-fails ]; then
      echo 'storage is busy' >&2; exit 125
    fi ;;
  run)
    name="$4"
    printf 'run %s\n' "$name" >> actions
    printf '%s\n' "$@" > "$name.args"
    if [ "$(cat "$name")" != recreate-unresponsive ]; then printf ready > "$name"; fi ;;
  *) echo "unexpected Podman operation: $1" >&2; exit 125 ;;
esac
`, 0o700)
	return p, reg, root, probes
}

func reconcileTestListeners(t *testing.T, n int) []net.Listener {
	t.Helper()
	for range 30 {
		first, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		base := first.Addr().(*net.TCPAddr).Port
		listeners := []net.Listener{first}
		for i := 1; i < n; i++ {
			l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", base+i))
			if err != nil {
				break
			}
			listeners = append(listeners, l)
		}
		if len(listeners) == n {
			for _, l := range listeners {
				t.Cleanup(func() { _ = l.Close() })
			}
			return listeners
		}
		for _, l := range listeners {
			_ = l.Close()
		}
	}
	t.Fatal("could not reserve consecutive loopback test ports")
	return nil
}

func TestSetActiveSlotDoesNotNeedImage(t *testing.T) {
	_, _, root, _ := setupPoolReconcileTest(t, []string{"ready"}, false)
	// A missing build tag must not turn a successfully stored switch
	// change into an error response after the registry write.
	if err := os.WriteFile(filepath.Join(root, "podman"), []byte(`#!/bin/sh
cd "$HERDR_POOL_TEST_PODMAN_DIR"
if [ "$1" = ps ]; then cat ps.json; exit 0; fi
echo "$*" >> actions; exit 125
`), 0700); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--allow-herdr=true", "--show-usage=false", "--enable-model=abc", "--disable-effort=abc:low"} {
		out, err := exec.Command(os.Args[0], "-test.run=^TestPoolReconcileCommandHelper$", "--", "set", "codex-1", flag).CombinedOutput()
		var status PoolStatus
		if err != nil || json.Unmarshal(out, &status) != nil || len(status.Accounts) != 1 || !status.Accounts[0].AllowHerdr || !status.Accounts[0].Active || status.Accounts[0].ShowUsage != (flag == "--allow-herdr=true") {
			t.Fatalf("%s: %v %s", flag, err, out)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "actions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unnecessary podman actions %s: %v", b, err)
	}
}

func TestReconcileRetainsVerifiedStreamerWithoutLatestTag(t *testing.T) {
	p, reg, root, _ := setupPoolReconcileTest(t, []string{"ready"}, false)
	id := strings.Repeat("a", 64)
	t.Setenv("TEST_IMAGE_ID", id)
	if err := os.WriteFile(filepath.Join(root, "podman"), []byte(`#!/bin/sh
set -eu
cd "$HERDR_POOL_TEST_PODMAN_DIR"
case "$1" in
 ps) cat ps.json ;;
 image)
    case "$2" in
     exists) exit 1 ;;
     inspect)
        if [ "$3" = --format ]; then echo "image not known" >&2; exit 125; fi
        test "$3" = "$TEST_IMAGE_ID"
        cat inspect.json ;;
    esac ;;
 run) for last; do :; done; echo "$last" >> run-image ;;
 rm) echo "$*" >> removals ;;
 *) exit 126 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(file string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(root, file), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	plans, _ := computePlans(p, reg, id)
	item := podmanPSItem{Names: []string{plans[0].Name}, Image: reg.Image, ImageID: id, State: "running", Labels: map[string]string{"herdr.pool.managed": "true", "herdr.pool.spec_hash": plans[0].SpecHash}}
	write("ps.json", []podmanPSItem{item})
	write("inspect.json", []map[string]any{{"Id": id, "NamesHistory": []string{reg.Image}, "Labels": map[string]string{"dev.herdr.usage-streamer.auth-providers": "1"}}})
	if _, err := reconcile(p, reg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "removals")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("healthy streamer was removed")
	}
	reg.Accounts[0].Label = "renamed"
	if _, err := reconcile(p, reg); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "run-image")); err != nil || string(b) != id+"\n" {
		t.Fatalf("unexpected run image: %s %v", b, err)
	}
	conflict := item
	conflict.Names = []string{"usage-streamer-2"}
	conflict.ImageID = strings.Repeat("b", 64)
	write("ps.json", []podmanPSItem{item, conflict})
	if _, err := reconcile(p, reg); err == nil {
		t.Fatal("used conflicting images")
	}
	write("ps.json", []podmanPSItem{item})
	write("inspect.json", []map[string]any{{"Id": id, "NamesHistory": []string{"other:latest"}, "Labels": map[string]string{"dev.herdr.usage-streamer.auth-providers": "1"}}})
	if _, err := reconcile(p, reg); err == nil {
		t.Fatal("used unverified image")
	}
	if b, err := os.ReadFile(filepath.Join(root, "run-image")); err != nil || string(b) != id+"\n" {
		t.Fatalf("unverified image was started: %s %v", b, err)
	}
}

func TestPodmanOutputTimeoutIsBounded(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "podman")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldOutput, oldReconcile, oldPodman := podmanOutputTimeout, reconcilePodmanTimeout, podmanTimeout
	podmanOutputTimeout = 120 * time.Millisecond
	defer func() {
		podmanOutputTimeout, reconcilePodmanTimeout, podmanTimeout = oldOutput, oldReconcile, oldPodman
	}()
	start := time.Now()
	_, err := podmanOutput("ps", "ps", "-a")
	elapsed := time.Since(start)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected bounded timeout error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("podmanOutput was not bounded: %s", elapsed)
	}
}
