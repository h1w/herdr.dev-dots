package main

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"herdr-pool/internal/hindroute"
)

// TestActivityLaunchLifecycle runs cmdRun in a child test process and replaces
// only bwrap. The stub answers OpenCode's two preflight calls, then holds the
// launch open while the parent exercises its sidebar descriptor and socket.
func TestActivityLaunchLifecycle(t *testing.T) {
	if os.Getenv("HERDR_TEST_ACTIVITY_LAUNCH") == "1" {
		p, err := resolvePaths()
		if err != nil {
			t.Fatal(err)
		}
		cmdRun(p, os.Args[3:])
		return
	}

	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HERDR_POOL_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("HERDR_POOL_DATA_DIR", filepath.Join(root, "data"))
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}

	const (
		providerID = "fixture-activity"
		modelID    = providerID + "/vendor/model"
		runID      = "activity-launch"
		terminal   = "terminal-activity-launch"
	)
	write := func(path, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(p.ConfigDir, hindroute.ProvidersFile),
		`{"providers":[{"id":"fixture-activity","label":"Fixture Activity","base_url":"http://127.0.0.1:1/v1","models":[{"id":"vendor/model","name":"Fixture Model"}]}]}`)
	provider, err := registeredAPIKeyProvider(p, providerID)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, provider, APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{
		ID: "api-fixture-activity-1", Label: "Local fixture", APIKey: "fixture-only-key",
		Enabled: true, AllowHerdr: true, EnabledModels: []string{modelID},
	}}}); err != nil {
		t.Fatal(err)
	}
	reg := Registry{
		Version: 2, Image: "localhost/usage-streamer:latest", BasePort: 18701, PollInterval: "10s",
		Defaults: defaultGlobalDefaults(), Proxies: []ProxyEntry{}, Accounts: []Account{}, Spaces: map[string]SpacePolicy{},
	}
	reg.Defaults.JevAutoSelect = boolPtr(false)
	reg.OpencodeBin = "/bin/true"
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}
	profileDir := p.ProfileDir("opencode", "default")
	spec, _, _ := findHarnessSpec("opencode")
	if err := spec.InitProfileDir(profileDir); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(profileDir, "profile.json"), `{"enabled":true}`)
	write(filepath.Join(profileDir, "opencode.json"), `{"model":"`+modelID+`"}`)
	space := filepath.Join(root, "space")
	cwd := filepath.Join(space, "project")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}

	sessionDir := p.SessionDir(runID)
	socket := filepath.Join(sessionDir, "activity.sock")
	sessionState := filepath.Join(sessionDir, "state")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/bash
args=("$@")
launch=()
after_separator=0
socket_bind=no
state_bind=no
for ((i = 0; i < ${#args[@]}; i++)); do
	arg=${args[i]}
	if (( after_separator )); then
		launch+=("$arg")
		continue
	fi
	if [[ $arg == -- ]]; then
		after_separator=1
		continue
	fi
	case $arg in
	--bind|--bind-try|--ro-bind|--ro-bind-try|--dev-bind|--dev-bind-try)
		source=${args[i+1]}
		if [[ $HERDR_TEST_ACTIVITY_SOCKET == "$source" || $HERDR_TEST_ACTIVITY_SOCKET == "$source/"* || $source == / ]]; then
			socket_bind=yes
		fi
		if [[ $source == "$HERDR_TEST_SESSION_STATE" || $source == "$HERDR_TEST_SESSION_STATE/"* ]]; then
			state_bind=yes
		fi
		;;
	esac
done

# OpenCode catalog probe: /usr/bin/python3 -I -c <probe> <binary> <model>
if [[ ${launch[0]} == /usr/bin/python3 && ${launch[1]} == -I && ${launch[2]} == -c ]]; then
	printf '%s\n' '{"data":[{"id":"vendor/model","providerID":"fixture-activity","enabled":true,"variants":[]}]}'
	exit 0
fi

# OpenCode session.create preflight. The resolved binary may be /bin/true or
# its host symlink target, so identify this call by its command arguments.
if [[ ${launch[1]} == api ]]; then
	if [[ ${launch[2]} != --standalone || ${launch[3]} != session.create ]]; then
		printf 'unexpected OpenCode API preflight\n' >&2
		exit 97
	fi
	printf '%s\n' '{"data":{"id":"ses_activity_fixture","model":{"providerID":"fixture-activity","id":"vendor/model"}}}'
	exit 0
fi

if [[ ${launch[1]} != run || ${launch[2]} != --standalone ]]; then
	printf 'unexpected bwrap preflight command\n' >&2
	exit 98
fi

printf 'ACTIVITY_READY socket_bind=%s state_bind=%s\n' "$socket_bind" "$state_bind"
IFS= read -r -t 10 release || :
`
	if err := os.WriteFile(filepath.Join(binDir, "bwrap"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestActivityLaunchLifecycle$", "--",
		"--profile", "opencode/default", "--account", "auto", "--space", space,
		"--cwd", cwd, "--session-id", runID, "--task", "exercise activity", "--net", NetModeHost)
	cmd.Env = []string{
		"HOME=" + root, "PATH=" + binDir + ":/usr/bin:/bin", "HERDR_TEST_ACTIVITY_LAUNCH=1",
		"HERDR_POOL_CONFIG_DIR=" + p.ConfigDir, "HERDR_POOL_DATA_DIR=" + p.DataDir,
		disableHindsightEnv + "=1",
		"HC_TERMINAL_ID=" + terminal, "HERDR_TEST_ACTIVITY_SOCKET=" + socket,
		"HERDR_TEST_SESSION_STATE=" + sessionState,
	}
	var childStderr bytes.Buffer
	cmd.Stderr = &childStderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		_ = stdin.Close()
		if !waited {
			if err := cmd.Wait(); err != nil && !t.Failed() {
				t.Errorf("cmdRun child: %v", err)
			}
			waited = true
		}
		if t.Failed() && childStderr.Len() > 0 {
			t.Logf("cmdRun child stderr: %s", strings.TrimSpace(childStderr.String()))
		}
	}()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("waiting for bwrap launch signal: %v", err)
	}
	if strings.TrimSpace(line) != "ACTIVITY_READY socket_bind=no state_bind=yes" {
		t.Fatalf("bwrap launch signal = %q", line)
	}
	meta, err := loadSessionMeta(sessionDir)
	if err != nil {
		t.Fatalf("load launch metadata: %v", err)
	}
	if meta.APIActivityProvider != providerID || meta.TerminalID != terminal || meta.APIPoolProvider != providerID || meta.EndedAt != "" {
		t.Fatalf("launch metadata did not mark live unpinned API activity: %+v", meta)
	}
	created, err := time.Parse(time.RFC3339, meta.StartedAt)
	if err != nil {
		t.Fatal(err)
	}
	query := activityQuery{RunID: runID, StartedAt: meta.StartedAt, ID: terminal, CreatedMS: created.UnixMilli()}
	sidebar := collectSidebarSessions(p, []sidebarTerminal{{ID: terminal, CreatedMS: query.CreatedMS}})[terminal]
	if sidebar.Activity == nil || sidebar.Activity.RunID != runID || sidebar.Activity.Provider != "Fixture Activity" || sidebar.Activity.Pinned {
		t.Fatalf("sidebar activity descriptor = %+v", sidebar.Activity)
	}
	if info, err := os.Stat(socket); err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("private activity socket = %v, %v", info, err)
	}
	activity := sessionActivity(p, query)
	if activity.State != "live" || len(activity.Accounts) != 1 || activity.Accounts[0].ID != "api-fixture-activity-1" {
		t.Fatalf("live activity query = %+v", activity)
	}

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		waited = true
		t.Fatalf("cmdRun child: %v", err)
	}
	waited = true
	meta, err = loadSessionMeta(sessionDir)
	if err != nil || meta.EndedAt == "" {
		t.Fatalf("launch exit metadata = %+v, %v", meta, err)
	}
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Fatalf("activity socket after cmdRun exit = %v", err)
	}
	if ended := sessionActivity(p, query); ended.State != "ended" {
		t.Fatalf("activity after cmdRun exit = %+v", ended)
	}
}
