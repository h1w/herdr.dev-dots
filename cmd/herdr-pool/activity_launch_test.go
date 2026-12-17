package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"herdr-pool/internal/hindroute"
)

// TestActivityLaunchLifecycle runs cmdRun in a child test process and replaces
// only bwrap. The stub holds the launch open so the parent can exercise the
// same sidebar projection and activity socket used by a live terminal.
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
	configDir, dataDir := filepath.Join(root, "config"), filepath.Join(root, "data")
	t.Setenv("HOME", root)
	t.Setenv("HERDR_POOL_CONFIG_DIR", configDir)
	t.Setenv("HERDR_POOL_DATA_DIR", dataDir)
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
	write := func(path, contents string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(p.ConfigDir, hindroute.ProvidersFile),
		`{"providers":[{"id":"fixture-activity","label":"Fixture Activity","base_url":"http://127.0.0.1:1/v1","models":[{"id":"vendor/model","name":"Fixture Model"}]}]}`, 0o600)
	provider, err := registeredAPIKeyProvider(p, providerID)
	if err != nil {
		t.Fatal(err)
	}
	keyConfig := APIKeyConfig{ShareModels: boolPtr(false), Keys: []APIKeyEntry{{
		ID: "api-fixture-activity-1", Label: "Local fixture", APIKey: "fixture-only-key",
		Enabled: true, AllowHerdr: true, EnabledModels: []string{modelID},
	}}}
	if err := saveAPIKeyConfig(p, provider, keyConfig); err != nil {
		t.Fatal(err)
	}
	reg := Registry{
		Version: 2, Image: "localhost/usage-streamer:latest", BasePort: 18701, PollInterval: "10s",
		Defaults: defaultGlobalDefaults(), Proxies: []ProxyEntry{}, Accounts: []Account{}, Spaces: map[string]SpacePolicy{},
	}
	reg.Defaults.JevAutoSelect = boolPtr(false)

	profileDir := p.ProfileDir("opencode", "default")
	spec, _, _ := findHarnessSpec("opencode")
	if err := spec.InitProfileDir(profileDir); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(profileDir, "profile.json"), `{"enabled":true}`, 0o600)
	write(filepath.Join(profileDir, "opencode.json"), `{"model":"`+modelID+`"}`, 0o600)
	space := filepath.Join(root, "space")
	cwd := filepath.Join(space, "project")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	opencodeBin := filepath.Join(root, "opencode")
	fakeOpenCode := `#!/usr/bin/python3
import http.server, json, sys, threading

if sys.argv[1] == "serve":
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            body = {"data": [{"id": "vendor/model", "providerID": "fixture-activity", "enabled": True, "variants": []}]}
            raw = json.dumps(body).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
        def log_message(self, *_): pass
    server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    print(json.dumps({"url": "http://127.0.0.1:%d" % server.server_port}), flush=True)
    sys.stdin.buffer.read()
    server.shutdown()
    server.server_close()
elif sys.argv[1:3] == ["api", "--standalone"]:
    body = json.loads(sys.argv[sys.argv.index("--data") + 1])
    print(json.dumps({"data": {"id": "ses_activity_fixture", "model": body["model"]}}))
else:
    sys.exit("unexpected fake OpenCode invocation")
`
	if err := os.WriteFile(opencodeBin, []byte(fakeOpenCode), 0o700); err != nil {
		t.Fatal(err)
	}
	reg.OpencodeBin = opencodeBin
	if err := saveRegistry(p, reg); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(root, "bwrap-args")
	readyFile := filepath.Join(root, "bwrap-ready")
	releaseFile := filepath.Join(root, "bwrap-release")
	stub := "#!/bin/bash\nprintf '%s\\000' \"$@\" > \"$HERDR_TEST_BWRAP_ARGS\"\nwhile [ \"$#\" -gt 0 ] && [ \"$1\" != \"--\" ]; do shift; done\nshift\nif [ \"$1\" = \"/usr/bin/python3\" ] || { [ \"$1\" = \"$HERDR_TEST_OPENCODE\" ] && [ \"$2\" = \"api\" ]; }; then exec \"$@\"; fi\n: > \"$HERDR_TEST_BWRAP_READY\"\ndeadline=$((SECONDS + 15))\nwhile [ ! -e \"$HERDR_TEST_BWRAP_RELEASE\" ] && [ \"$SECONDS\" -lt \"$deadline\" ]; do /bin/sleep 0.02; done\n"
	if err := os.WriteFile(filepath.Join(binDir, "bwrap"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestActivityLaunchLifecycle$", "--",
		"--profile", "opencode/default", "--account", "auto", "--space", space,
		"--cwd", cwd, "--session-id", runID, "--task", "exercise activity", "--net", NetModeHost)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = []string{
		"HOME=" + root, "PATH=" + binDir + ":/usr/bin:/bin", "HERDR_TEST_ACTIVITY_LAUNCH=1",
		"HERDR_POOL_CONFIG_DIR=" + p.ConfigDir, "HERDR_POOL_DATA_DIR=" + p.DataDir,
		"HC_TERMINAL_ID=" + terminal, "HERDR_TEST_BWRAP_ARGS=" + argsFile,
		"HERDR_TEST_BWRAP_READY=" + readyFile, "HERDR_TEST_BWRAP_RELEASE=" + releaseFile,
		"HERDR_TEST_OPENCODE=" + opencodeBin,
	}
	outputPath := filepath.Join(root, "cmdRun-output")
	outputFile, err := os.Create(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = outputFile, outputFile
	if err := cmd.Start(); err != nil {
		_ = outputFile.Close()
		t.Fatal(err)
	}
	_ = outputFile.Close()
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	waited := false
	waitChild := func(timeout time.Duration) error {
		t.Helper()
		select {
		case err := <-waitDone:
			waited = true
			return err
		case <-time.After(timeout):
			return os.ErrDeadlineExceeded
		}
	}
	defer func() {
		_ = os.WriteFile(releaseFile, nil, 0o600)
		if !waited {
			if err := waitChild(5 * time.Second); err == os.ErrDeadlineExceeded {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-waitDone
				waited = true
			}
		}
		if t.Failed() {
			if rawOutput, err := os.ReadFile(outputPath); err == nil {
				t.Logf("cmdRun child output: %s", rawOutput)
			}
			if rawArgs, err := os.ReadFile(argsFile); err == nil {
				t.Logf("last bwrap args: %q", strings.Split(strings.TrimSuffix(string(rawArgs), "\x00"), "\x00"))
			}
		}
	}()
	waitForFile := func(path string) {
		t.Helper()
		deadline := time.NewTimer(10 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			select {
			case <-tick.C:
			case err := <-waitDone:
				waited = true
				rawOutput, _ := os.ReadFile(outputPath)
				rawArgs, _ := os.ReadFile(argsFile)
				t.Fatalf("cmdRun child exited before %s: %v: %s; bwrap args %q", path, err, rawOutput, rawArgs)
			case <-deadline.C:
				t.Fatalf("timed out waiting for %s", path)
			}
		}
	}
	waitForFile(readyFile)

	sessionDir := p.SessionDir(runID)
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
	socket := filepath.Join(sessionDir, "activity.sock")
	if info, err := os.Stat(socket); err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("private activity socket = %v, %v", info, err)
	}
	activity := sessionActivity(p, query)
	if activity.State != "live" || len(activity.Accounts) != 1 || activity.Accounts[0].ID != "api-fixture-activity-1" {
		t.Fatalf("live activity query = %+v", activity)
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(rawArgs), "\x00"), "\x00")
	for i, arg := range args {
		if strings.Contains(arg, socket) {
			t.Fatalf("activity socket leaked into sandbox argv: %q", arg)
		}
		if strings.HasPrefix(arg, "--") && strings.Contains(arg, "bind") && i+1 < len(args) {
			source := args[i+1]
			rel, relErr := filepath.Rel(source, socket)
			containsSocket := relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
			if containsSocket {
				t.Fatalf("activity data directory was bound into sandbox: %q %q", arg, source)
			}
		}
	}
	if !strings.Contains(string(rawArgs), filepath.Join(sessionDir, "state")) {
		t.Fatal("stub did not capture the actual harness sandbox binds")
	}

	if err := os.WriteFile(releaseFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := waitChild(5 * time.Second); err != nil {
		rawOutput, _ := os.ReadFile(outputPath)
		t.Fatalf("cmdRun child failed: %v: %s", err, rawOutput)
	}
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
