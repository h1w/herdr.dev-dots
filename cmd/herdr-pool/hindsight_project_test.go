package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHindsightFollowsProjectAcrossSpacesAndWorktrees(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "first", "demo")
	other := filepath.Join(root, "second", "demo")
	sub := filepath.Join(repo, "src")
	tree := filepath.Join(root, "worker")
	alias := filepath.Join(root, "linked")
	plain := filepath.Join(root, "проект без git")
	for _, dir := range []string{sub, other, plain} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "root", "--allow-empty")
	runGit(t, repo, "worktree", "add", "--detach", tree)
	runGit(t, other, "init", "-q")
	if err := os.Symlink(sub, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_POOL_ORCHESTRATOR", "1")
	t.Setenv("HERDR_POOL_SPACE", root)
	t.Setenv("HERDR_HINDSIGHT_BANK", "stale")
	for _, tc := range []struct{ cwd, space, want string }{
		{repo, root, repo}, {repo, other, repo}, {sub, root, repo},
		{alias, other, repo}, {tree, "", repo}, {tree, other, repo},
		{other, root, other}, {other, repo, other}, {plain, repo, plain},
	} {
		ws, err := resolveRoutingWorkspace(tc.cwd, tc.space)
		if err != nil {
			t.Fatal(err)
		}
		wantSpace := tc.space
		if wantSpace == "" {
			wantSpace = root
		}
		if ws.SpaceKey != canonicalPath(wantSpace) || ws.hindsightProjectDir() != canonicalPath(tc.want) {
			t.Errorf("cwd %q, space %q: policy=%q, project=%q, want %q, %q",
				tc.cwd, tc.space, ws.SpaceKey, ws.hindsightProjectDir(), wantSpace, tc.want)
		}
	}
}

func TestHindsightCommand(t *testing.T) {
	t.Setenv(disableHindsightEnv, "1")
	project, space := t.TempDir(), t.TempDir()
	project = canonicalPath(project)
	bankFile := filepath.Join(project, ".herdr-hindsight-bank")
	var wantID string
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method == "GET" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil ||
			payload["name"] != filepath.Base(project) || !strings.Contains(payload["retain_mission"], project) ||
			strings.Contains(payload["retain_mission"], space) {
			t.Errorf("wrong project metadata: %v (%v)", payload, err)
		}
	}))
	defer srv.Close()
	for _, op := range []string{"bank", "ensure"} {
		raw, err := runHindsightCLI(op, "--cwd", project, "--space", space, "--url", srv.URL)
		if err != nil {
			t.Fatalf("%s: %v: %s", op, err, raw)
		}
		if op == "bank" {
			wantID, err = readHindsightBankFile(bankFile)
			if err != nil {
				t.Fatal(err)
			}
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil || result["space_key"] != canonicalPath(space) ||
			result["project_dir"] != project || result["bank_id"] != wantID || result["bank_file"] != bankFile ||
			result["mcp_url"] != srv.URL+"/mcp/"+wantID+"/" || (op == "ensure" && result["ok"] != true) {
			t.Fatalf("%s disagrees with project scope: %s (%v)", op, raw, err)
		}
	}
	srv.Close()
	endpoint := "/v1/default/banks/" + wantID
	if len(requests) != 2 || requests[0] != "GET "+endpoint+"/config" || requests[1] != "PUT "+endpoint {
		t.Errorf("unexpected bank requests: %v", requests)
	}
	boundProject := t.TempDir()
	if raw, err := runHindsightCLI("bind", "--cwd", boundProject, "--bank-id", wantID); err != nil {
		t.Fatalf("bind with run opt-out: %v: %s", err, raw)
	}
	if got, err := readHindsightBankFile(filepath.Join(boundProject, ".herdr-hindsight-bank")); err != nil || got != wantID {
		t.Errorf("explicit bind was suppressed: bank = %q, err = %v", got, err)
	}
}

func TestHindsightCheckFailureNeverReconfiguresBank(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected mutation after an unsuccessful bank check: %s", r.Method)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if err := ensureHindsightBank(context.Background(), srv.URL, "project", "/path/to/project"); err == nil {
		t.Fatal("bank check unexpectedly succeeded")
	}
}

// Exercise the real launch pipeline up to the sandbox boundary. The stub
// captures bwrap's argv without requiring a namespace or a running harness.
func TestHindsightLaunch(t *testing.T) {
	if os.Getenv("HERDR_TEST_HINDSIGHT_LAUNCH") == "1" {
		p, err := resolvePaths()
		if err != nil {
			t.Fatal(err)
		}
		cmdRun(p, os.Args[3:])
		os.Exit(0)
	}
	p, _ := testOrchestratorPaths(t)
	profile, err := ensureOrchestratorDir(p, "codex")
	if err != nil {
		t.Fatal(err)
	}
	home, space := t.TempDir(), t.TempDir()
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "bwrap"), "#!/bin/sh\nprintf '%s\\0' \"$@\"\n")
	runWithEnv := func(id, cwd string, envExtra []string, flags ...string) (string, error) {
		args := []string{"-test.run=^TestHindsightLaunch$", "--", "--account", "codex-1",
			"--space", space, "--session-id", id, "--cwd", cwd}
		cmd := exec.Command(os.Args[0], append(args, flags...)...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + home, "HERDR_TEST_HINDSIGHT_LAUNCH=1",
			"HERDR_POOL_CONFIG_DIR=" + p.ConfigDir, "HERDR_POOL_DATA_DIR=" + p.DataDir, "HERDR_HINDSIGHT_BANK=stale"}
		cmd.Env = append(cmd.Env, envExtra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	run := func(id, cwd string, flags ...string) (string, error) {
		return runWithEnv(id, cwd, nil, flags...)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/usage" {
			_, _ = w.Write([]byte(`{"accounts":{"codex-1":{"status":"ok","harness":"codex","models":[{"id":"fixture","is_free":true}]}}}`))
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("unexpected bank mutation: %s", r.Method)
		}
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	port := strings.TrimPrefix(server.URL, "http://127.0.0.1:")
	write(p.RegistryFile, `{"version":2,"codex_bin":"/bin/true","base_port":`+port+`,
		"defaults":{"jev_auto_select":false},
		"accounts":[{"id":"codex-1","harness":"codex","number":1,"allow_herdr":true,"enabled_models":["fixture"]}]}`)
	configPath := filepath.Join(profile, "config.toml")
	worker := p.ProfileDir("codex", "example")
	if err := initCodexProfileDir(worker); err != nil {
		t.Fatal(err)
	}
	workerPath := filepath.Join(worker, "config.toml")
	config := "[mcp_servers.hindsight]\nurl = '" + server.URL + "/mcp/stale/'\n[mcp_servers.docs]\nurl = 'https://docs.test/mcp/'\n[projects.'/existing']\ntrust_level = 'untrusted'\n"
	write(configPath, config)
	write(workerPath, config)
	for i, id := range []string{"offline-worker", "degraded", "online"} {
		cwd := filepath.Join(t.TempDir(), []string{"space", "work", "project"}[i])
		if err := os.MkdirAll(cwd, 0o700); err != nil {
			t.Fatal(err)
		}
		cwd = canonicalPath(cwd)
		state := orchestratorStateRoot(p, "unchanged", space, "codex")
		flags := []string{"--orchestrator", "codex", "--space-id", "unchanged"}
		if id == "offline-worker" {
			state = filepath.Join(p.SessionDir(id), "state")
			flags = []string{"--profile", "codex/example", "--net", NetModeOffline}
		}
		out, err := run(id, cwd, append(flags, "--task", "Check <project> & report")...)
		if err != nil {
			t.Fatalf("launch %d: %v: %s", i, err, out)
		}
		bank, err := readHindsightBankFile(filepath.Join(cwd, ".herdr-hindsight-bank"))
		if err != nil {
			t.Fatal(err)
		}
		if got := int(requests.Load()); got != i {
			t.Errorf("launch %d: total bank checks = %d, want %d", i, got, i)
		}
		if strings.Contains(out, "Hindsight Memory Bank:") != (id == "online") {
			t.Errorf("launch %d: Hindsight hint should only be supplied after a successful check", i)
		}
		if !strings.Contains(out, "HERDR_HINDSIGHT_BANK\x00"+bank+"\x00") || !strings.Contains(out, "\x00Check <project> & report\x00") {
			t.Errorf("launch %d: unexpected environment or task, argv tail: %q", i, out[max(0, len(out)-180):])
		}
		meta, err := loadSessionMeta(p.SessionDir(id))
		if err != nil || meta.HindsightBank != bank || meta.HindsightDir != cwd || meta.SpaceKey != canonicalPath(space) {
			t.Errorf("launch %d metadata: %+v (%v)", i, meta, err)
		}
		cfg := readOrchestratorConfig(state, "codex")
		servers, _ := cfg["mcp_servers"].(map[string]any)
		projects, _ := cfg["projects"].(map[string]any)
		if stringValue(servers, "hindsight.url") != server.URL+"/mcp/"+bank+"/" ||
			stringValue(projects, "/existing.trust_level") != "untrusted" || projects[cwd] == nil ||
			(id == "online" && cfg["model"] != "saved") {
			t.Fatalf("launch %d used the wrong staged config: %v", i, cfg)
		}
		if id == "degraded" {
			cfg["model"] = "saved"
			if err := writeModelConfig(filepath.Join(state, "codex/config.toml"), cfg); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		id      string
		cwd     string
		disable bool
	}{
		{id: "disabled-env", cwd: canonicalPath(t.TempDir()), disable: true},
		{id: "disabled-scratch", cwd: filepath.Join(t.TempDir(), "override", "herdr-pool", ".verify-cache.fixture", "tmp", "space")},
	} {
		if err := os.MkdirAll(tc.cwd, 0o700); err != nil {
			t.Fatal(err)
		}
		env := []string(nil)
		if tc.disable {
			env = []string{disableHindsightEnv + "=1"}
		}
		out, err := runWithEnv(tc.id, tc.cwd, env, "--orchestrator", "codex", "--space-id", tc.id, "--task", "Check disabled Hindsight")
		if err != nil {
			t.Fatalf("disabled launch %s: %v: %s", tc.id, err, out)
		}
		if got := int(requests.Load()); got != 2 {
			t.Errorf("disabled launch %s made a Hindsight request, total = %d", tc.id, got)
		}
		if _, err := os.Stat(filepath.Join(tc.cwd, ".herdr-hindsight-bank")); !os.IsNotExist(err) {
			t.Errorf("disabled launch %s created bank marker: %v", tc.id, err)
		}
		if strings.Contains(out, "Hindsight Memory Bank:") || strings.Contains(out, "HERDR_HINDSIGHT_BANK\x00") || strings.Contains(out, "stale") {
			t.Errorf("disabled launch %s inherited Hindsight prompt or environment: %q", tc.id, out)
		}
		meta, err := loadSessionMeta(p.SessionDir(tc.id))
		if err != nil || meta.HindsightBank != "" || meta.HindsightDir != "" {
			t.Errorf("disabled launch %s metadata retained Hindsight: %+v (%v)", tc.id, meta, err)
		}
		cfg := readOrchestratorConfig(orchestratorStateRoot(p, tc.id, space, "codex"), "codex")
		servers, _ := cfg["mcp_servers"].(map[string]any)
		if _, ok := servers["hindsight"]; ok || stringValue(servers, "docs.url") != "https://docs.test/mcp/" {
			t.Errorf("disabled launch %s staged wrong MCP servers: %v", tc.id, servers)
		}
	}
	disabledProfileConfig := "[mcp_servers.hindsight]\nurl = '" + server.URL + "/mcp/stale/'\nenabled = false\n[mcp_servers.docs]\nurl = 'https://docs.test/mcp/'\n"
	write(workerPath, disabledProfileConfig)
	disabledProfileCwd := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(disabledProfileCwd, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := run("disabled-profile", disabledProfileCwd, "--profile", "codex/example", "--net", NetModeHost,
		"--task", "Check disabled profile MCP")
	if err != nil {
		t.Fatalf("disabled profile launch: %v: %s", err, out)
	}
	if got := int(requests.Load()); got != 2 {
		t.Errorf("disabled profile made a Hindsight request, total = %d", got)
	}
	if _, err := os.Stat(filepath.Join(disabledProfileCwd, ".herdr-hindsight-bank")); !os.IsNotExist(err) {
		t.Errorf("disabled profile created bank marker: %v", err)
	}
	if strings.Contains(out, "Hindsight Memory Bank:") || strings.Contains(out, "HERDR_HINDSIGHT_BANK\x00") {
		t.Errorf("disabled profile launch supplied Hindsight prompt or environment: %q", out)
	}
	if raw, err := os.ReadFile(workerPath); err != nil || string(raw) != disabledProfileConfig {
		t.Errorf("disabled profile launch rewrote live profile: %v", err)
	}
	disabledAlias := server.URL + "/mcp/disabled/"
	mixedProfileConfig := "[mcp_servers.hindsight]\nurl = '" + server.URL + "/mcp/stale/'\n[mcp_servers.legacy-memory]\nurl = '" + disabledAlias + "'\ndisabled = true\n"
	write(workerPath, mixedProfileConfig)
	mixedProfileCwd := filepath.Join(t.TempDir(), "space")
	if err := os.MkdirAll(mixedProfileCwd, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err = run("mixed-profile", mixedProfileCwd, "--profile", "codex/example", "--net", NetModeHost,
		"--task", "Check mixed profile MCP")
	if err != nil {
		t.Fatalf("mixed profile launch: %v: %s", err, out)
	}
	if got := int(requests.Load()); got != 3 {
		t.Errorf("mixed profile bank checks = %d, want 3", got)
	}
	if !strings.Contains(out, "HERDR_HINDSIGHT_BANK\x00") || !strings.Contains(out, "Hindsight Memory Bank:") {
		t.Errorf("enabled Hindsight entry was not used for mixed profile: %q", out)
	}
	staged, err := readModelConfig(filepath.Join(p.SessionDir("mixed-profile"), "state", "codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	stagedServers, _ := staged["mcp_servers"].(map[string]any)
	if got := stringValue(stagedServers, "hindsight.url"); !strings.HasPrefix(got, server.URL+"/mcp/") || strings.Contains(got, "stale") {
		t.Errorf("enabled Hindsight entry was not scoped: %q", got)
	}
	legacy, _ := stagedServers["legacy-memory"].(map[string]any)
	if legacy["url"] != disabledAlias || legacy["disabled"] != true {
		t.Errorf("disabled entry was changed while staging mixed profile: %v", legacy)
	}
	if raw, err := os.ReadFile(workerPath); err != nil || string(raw) != mixedProfileConfig {
		t.Errorf("mixed profile launch rewrote live profile: %v", err)
	}
	write(workerPath, "[mcp_servers.hindsight\n")
	if out, err := run("broken", space, "--profile", "codex/example"); err == nil || !strings.Contains(out, "read codex MCP config") {
		t.Fatalf("malformed MCP config was not rejected: %v: %s", err, out)
	}
	if out, err := run("edit", space, "--profile", "codex/example", "--edit-profile"); err != nil || strings.Contains(out, "HERDR_HINDSIGHT_BANK") {
		t.Fatalf("malformed profile should remain editable: %v: %s", err, out)
	}
}

func TestHindsightRestagesSharedProfiles(t *testing.T) {
	for _, tc := range []struct{ harness, file, field string }{
		{"agy", "state/agy-config/mcp_config.json", "serverUrl"},
		{"codex", "codex/config.toml", "url"},
		{"kimi", "kimi-code/mcp.json", "url"},
		{"opencode", "state/opencode-cfg/opencode.json", "url"},
		{"zcode", "zcode/cli/config.json", "url"},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			tmp := t.TempDir()
			spec, _, _ := findHarnessSpec(tc.harness)
			ctx := SandboxBuildCtx{
				RealHome: filepath.Join(tmp, "home"), ProfileDir: filepath.Join(tmp, "profile"),
				VaultPath: filepath.Join(tmp, "account"), BinPath: "/bin/true",
				OrchestratorStateRoot: filepath.Join(tmp, "shared"), NetworkMode: NetModeHost,
			}
			if err := spec.InitProfileDir(ctx.ProfileDir); err != nil {
				t.Fatal(err)
			}
			const base = "http://localhost:9090"
			path, _ := profileMCPFileSpec(tc.harness, ctx.ProfileDir)
			if err := upsertProfileMCPServer(tc.harness, ctx.ProfileDir, "hindsight", map[string]any{
				tc.field: base + "/mcp/stale/?key=test",
			}); err != nil {
				t.Fatal(err)
			}
			profile, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := profileHindsightBaseURL(tc.harness, ctx.ProfileDir); err != nil || got != base {
				t.Fatalf("profile endpoint = %q, %v", got, err)
			}
			for _, name := range []string{"alpha", "beta"} {
				ctx.SessionDir = filepath.Join(tmp, name)
				ctx.HindsightBankID, err = newHindsightBankID(ctx.SessionDir)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := spec.BuildSandboxLayout(ctx); err != nil {
					t.Fatal(err)
				}
				root := ctx.OrchestratorStateRoot
				if strings.HasPrefix(tc.file, "state/") {
					root = ctx.SessionDir
				}
				raw, err := os.ReadFile(filepath.Join(root, tc.file))
				want := base + "/mcp/" + ctx.HindsightBankID + "/?key=test"
				if err != nil || !bytes.Contains(raw, []byte(want)) || bytes.Contains(raw, []byte("/mcp/stale/")) {
					t.Fatalf("missing project endpoint %q: %v", want, err)
				}
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, profile) {
				t.Fatalf("shared profile was modified: %v", err)
			}
		})
	}
}

func TestHindsightCodexInlineProfile(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.toml")
	const profile = `mcp_servers.hindsight = { url = "https://memory.test/mcp/stale/" }
[mcp_servers.docs]
url = "https://docs.test/mcp/"
[projects.'/project']
trust_level = 'trusted'
`
	if err := os.WriteFile(path, []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureOrchestratorHindsight("codex", tmp); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != profile {
		t.Fatalf("initialization changed existing Hindsight config: %v", err)
	}
	ctx := SandboxBuildCtx{
		RealHome: filepath.Join(tmp, "home"), ProfileDir: tmp, VaultPath: filepath.Join(tmp, "vault"),
		SessionDir: filepath.Join(tmp, "session"), BinPath: "/bin/true", TrustedPaths: []string{"/project"},
		HindsightBankID: "project", NetworkMode: NetModeHost,
	}
	layout, err := buildCodexSandboxLayout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := readModelConfig(filepath.Join(layout.StateDir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	servers := staged["mcp_servers"].(map[string]any)
	if stringValue(servers, "docs.url") != "https://docs.test/mcp/" || stringValue(servers, "hindsight.url") != "https://memory.test/mcp/project/" {
		t.Fatalf("unexpected staged servers: %v", servers)
	}
}

func TestHindsightStagingRequiresScopedCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	ctx := SandboxBuildCtx{HindsightBankID: "project"}
	if err := ctx.stageMCPConfig("kimi", path); err == nil {
		t.Fatal("missing Hindsight config was accepted")
	}
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"hindsight":{"url":"http://localhost:8888/mcp/old/"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ctx.stageMCPConfig("kimi", path); err == nil {
		t.Fatal("failed writes must not silently launch against the original bank")
	}
	ctx.EditProfile = true
	if err := ctx.stageMCPConfig("kimi", path); err != nil {
		t.Fatalf("profile editor must keep its original URL: %v", err)
	}
}

func TestStageMCPConfigRewritesIsolatedLoopbackServers(t *testing.T) {
	cases := []struct {
		harness string
		file    string
		raw     string
		path    []string
		wantIso string
		wantLoc string
	}{
		{
			harness: "agy",
			file:    "mcp_config.json",
			raw:     `{"mcpServers":{"unreal-mcp":{"serverUrl":"http://127.0.0.1:8000/mcp"},"remote":{"serverUrl":"https://docs.test/mcp"}}}`,
			path:    []string{"mcpServers", "unreal-mcp", "serverUrl"},
			wantIso: "http://169.254.1.2:8000/mcp",
			wantLoc: "http://127.0.0.1:8000/mcp",
		},
		{
			harness: "codex",
			file:    "config.toml",
			raw:     "[mcp_servers.unreal-mcp]\nurl = \"http://localhost:8000/mcp\"\n",
			path:    []string{"mcp_servers", "unreal-mcp", "url"},
			wantIso: "http://169.254.1.2:8000/mcp",
			wantLoc: "http://localhost:8000/mcp",
		},
		{
			harness: "opencode",
			file:    "opencode.json",
			raw:     `{"mcp":{"servers":{"unreal-mcp":{"type":"remote","url":"http://127.0.0.1:8000/mcp","oauth":false,"codemode":false}}}}`,
			path:    []string{"mcp", "servers", "unreal-mcp", "url"},
			wantIso: "http://169.254.1.2:8000/mcp",
			wantLoc: "http://127.0.0.1:8000/mcp",
		},
	}

	nested := func(m map[string]any, keys []string) string {
		var cur any = m
		for _, k := range keys {
			mm, ok := cur.(map[string]any)
			if !ok {
				return ""
			}
			cur = mm[k]
		}
		s, _ := cur.(string)
		return s
	}

	for _, tc := range cases {
		t.Run(tc.harness+"/isolated", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := SandboxBuildCtx{NetworkMode: NetModeIsolated}
			if err := ctx.stageMCPConfig(tc.harness, path); err != nil {
				t.Fatal(err)
			}
			got, err := readModelConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if v := nested(got, tc.path); v != tc.wantIso {
				t.Fatalf("staged %v = %q, want %q", tc.path, v, tc.wantIso)
			}
		})
		t.Run(tc.harness+"/host", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := SandboxBuildCtx{NetworkMode: NetModeHost}
			if err := ctx.stageMCPConfig(tc.harness, path); err != nil {
				t.Fatal(err)
			}
			got, err := readModelConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if v := nested(got, tc.path); v != tc.wantLoc {
				t.Fatalf("staged %v = %q, want %q", tc.path, v, tc.wantLoc)
			}
		})
	}
}
