package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultHindsightBaseURL = "http://127.0.0.1:8888"

const disableHindsightEnv = "HERDR_POOL_DISABLE_HINDSIGHT"

// Pool's own hidden verification directories are disposable launch targets,
// even when their HOME, Pool data/config roots, or TMPDIR are redirected.
func isPoolVerificationScratchPath(path string) bool {
	if path == "" {
		return false
	}
	path, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		base := filepath.Base(dir)
		parent := filepath.Dir(dir)
		if parent != dir && filepath.Base(parent) == "herdr-pool" &&
			(strings.HasPrefix(base, ".verify-cache.") || strings.HasPrefix(base, ".zcode-qa.")) {
			return true
		}
		if parent == dir {
			break
		}
	}
	return false
}

func hindsightDisabledForRun(cwd string) bool {
	return os.Getenv(disableHindsightEnv) == "1" || isPoolVerificationScratchPath(cwd)
}

func removeHindsightServers(groups []map[string]any) bool {
	removed := false
	for _, servers := range groups {
		for name, entry := range servers {
			server, _ := entry.(map[string]any)
			isHindsight := strings.EqualFold(name, "hindsight")
			for _, field := range []string{"url", "serverUrl", "httpUrl"} {
				raw, _ := server[field].(string)
				if _, _, matched := rewriteHindsightMCPURL(raw, "probe", NetModeHost, false); matched {
					isHindsight = true
				}
			}
			if isHindsight {
				delete(servers, name)
				removed = true
			}
		}
	}
	return removed
}

func mcpServerDisabled(server map[string]any) bool {
	if enabled, ok := server["enabled"].(bool); ok && !enabled {
		return true
	}
	disabled, _ := server["disabled"].(bool)
	return disabled
}

// rewriteHindsightMCPURL upgrades a Hindsight root multi-bank MCP URL (e.g. http://127.0.0.1:8888/mcp/)
// into a project-scoped single-bank MCP URL (http://127.0.0.1:8888/mcp/<bankID>/), and maps loopback
// to pasta's host gateway (169.254.1.2) when running in isolated network mode.
// A previously scoped URL in a shared profile must also follow the current project.
func rewriteHindsightMCPURL(rawURL, bankID, netMode string, isNamedHindsight bool) (newURL string, baseHTTP string, matched bool) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || strings.TrimSpace(bankID) == "" {
		return rawURL, "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return rawURL, "", false
	}

	port := u.Port()
	trimmedPath := strings.TrimRight(u.Path, "/")
	isRootMCP := trimmedPath == "/mcp"
	isBankMCP := strings.HasPrefix(trimmedPath, "/mcp/") && len(trimmedPath) > len("/mcp/")

	if !isRootMCP && !isBankMCP {
		return rawURL, "", false
	}
	if !isNamedHindsight && port != "8888" {
		return rawURL, "", false
	}

	// Host-reachable base URL (before pasta loopback rewrite) for ensureHindsightBank
	baseU := *u
	baseU.Path = ""
	baseU.RawPath = ""
	baseU.RawQuery = ""
	baseU.Fragment = ""
	baseHTTP = strings.TrimRight(baseU.String(), "/")

	outU := *u
	outU.Path = "/mcp/" + bankID + "/"
	outU.RawPath = ""
	if netMode == NetModeIsolated {
		host := strings.ToLower(outU.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			if port != "" {
				outU.Host = "169.254.1.2:" + port
			} else {
				outU.Host = "169.254.1.2"
			}
		}
	}
	return outU.String(), baseHTTP, true
}

// ensureHindsightBank ensures the Hindsight memory bank for bankID exists on baseHTTP.
// It checks GET /v1/default/banks/{bank_id}/config first so existing user-customized bank
// settings are never overwritten, and creates the bank with PUT if missing.
func ensureHindsightBank(ctx context.Context, baseHTTP, bankID, projectDir string) error {
	baseHTTP = strings.TrimRight(strings.TrimSpace(baseHTTP), "/")
	bankID = strings.TrimSpace(bankID)
	if baseHTTP == "" || bankID == "" {
		return nil
	}
	client := &http.Client{
		Timeout: 2500 * time.Millisecond,
		Transport: &http.Transport{
			Proxy: nil, // never route local Hindsight calls through SOCKS/HTTP proxy
		},
	}

	defer client.CloseIdleConnections()
	escapedBank := url.PathEscape(bankID)
	checkURL := baseHTTP + "/v1/default/banks/" + escapedBank + "/config"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checkURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("check Hindsight bank %q: HTTP %d", bankID, resp.StatusCode)
	}

	projectName := filepath.Base(projectDir)
	if projectName == "" || projectName == "." || projectName == string(filepath.Separator) {
		projectName = bankID
	}
	payload := map[string]any{
		"name": projectName,
		"retain_mission": fmt.Sprintf(
			"Durable project memory for %s (initial location %s). Remember architecture decisions, invariants, conventions, root causes of bugs, verified APIs, build/test commands, and subsystem findings.",
			projectName, projectDir,
		),
		"reflect_mission": fmt.Sprintf(
			"Provide concise, accurate, evidence-backed recall of architecture, past decisions, conventions, and gotchas for %s.",
			projectName,
		),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	putURL := baseHTTP + "/v1/default/banks/" + escapedBank
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := client.Do(putReq)
	if err != nil {
		return err
	}
	respBody, _ := io.ReadAll(io.LimitReader(putResp.Body, 512))
	putResp.Body.Close()
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		return fmt.Errorf("hindsight PUT %s returned HTTP %d: %s", putURL, putResp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

// Use the same parser and server locations for discovery and staging. In
// particular, TOML allows quoted keys, dotted keys and inline server tables.
func mcpServerGroups(config map[string]any, harness string) []map[string]any {
	var containers []map[string]any
	add := func(value any) {
		if m, ok := value.(map[string]any); ok {
			containers = append(containers, m)
		}
	}
	switch harness {
	case "codex":
		add(config["mcp_servers"])
	case "opencode", "zcode":
		mcp, _ := config["mcp"].(map[string]any)
		add(mcp["servers"])
		add(mcp)
		if harness == "zcode" {
			add(config["mcpServers"])
		}
	default:
		add(config["mcpServers"])
	}
	return containers
}

func profileMCPGroups(harness, profileDir string) ([]map[string]any, error) {
	path, _ := profileMCPFileSpec(harness, profileDir)
	config, err := readModelConfig(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return mcpServerGroups(config, harness), nil
}

func rewriteHindsightServers(groups []map[string]any, bankID, netMode string) (baseHTTP string, changed bool) {
	for _, servers := range groups {
		for name, entry := range servers {
			server, _ := entry.(map[string]any)
			if mcpServerDisabled(server) {
				continue
			}
			named := strings.EqualFold(name, "hindsight")
			for _, field := range []string{"url", "serverUrl", "httpUrl"} {
				raw, _ := server[field].(string)
				scoped, base, matched := rewriteHindsightMCPURL(raw, bankID, netMode, named)
				if !matched {
					continue
				}
				if baseHTTP == "" || named {
					baseHTTP = base
				}
				if scoped != raw {
					server[field] = scoped
					changed = true
				}
			}
		}
	}
	return baseHTTP, changed
}

func profileHindsightBaseURL(harness, profileDir string) (string, error) {
	groups, err := profileMCPGroups(harness, profileDir)
	if err != nil {
		return "", err
	}
	// Probe a private in-memory copy. Never write the project URL to a profile.
	base, _ := rewriteHindsightServers(groups, "probe", NetModeHost)
	return base, nil
}

// rewriteIsolatedLoopbackMCPServers maps host loopback HTTP MCP URLs
// (e.g. Unreal Engine MCP at http://127.0.0.1:8000/mcp) to pasta's host
// loopback gateway (169.254.1.2) when running in isolated network mode.
func rewriteIsolatedLoopbackMCPServers(groups []map[string]any, netMode string) bool {
	if netMode != NetModeIsolated {
		return false
	}
	changed := false
	for _, servers := range groups {
		for _, entry := range servers {
			server, _ := entry.(map[string]any)
			if mcpServerDisabled(server) {
				continue
			}
			for _, field := range []string{"url", "serverUrl", "httpUrl"} {
				raw, _ := server[field].(string)
				trimmed := strings.TrimSpace(raw)
				if trimmed == "" {
					continue
				}
				u, err := url.Parse(trimmed)
				if err != nil {
					continue
				}
				scheme := strings.ToLower(u.Scheme)
				if (scheme != "http" && scheme != "https") || !isLoopbackHost(u.Hostname()) {
					continue
				}
				if port := u.Port(); port != "" {
					u.Host = "169.254.1.2:" + port
				} else {
					u.Host = "169.254.1.2"
				}
				if next := u.String(); next != raw {
					server[field] = next
					changed = true
				}
			}
		}
	}
	return changed
}

// Enabled launches require their staged server to match the bank advertised
// in the prompt and environment. Disabled launches remove Hindsight outright.
func (ctx SandboxBuildCtx) stageMCPConfig(harness, path string) error {
	if ctx.EditProfile || (!ctx.DisableHindsight && ctx.HindsightBankID == "" && ctx.NetworkMode != NetModeIsolated && harness != "codex") {
		return nil
	}
	config, err := readModelConfig(path)
	if err != nil {
		return fmt.Errorf("read staged %s MCP config: %w", harness, err)
	}
	changed := false
	groups := mcpServerGroups(config, harness)
	if ctx.DisableHindsight {
		changed = removeHindsightServers(groups)
	} else if ctx.HindsightBankID != "" {
		var base string
		base, changed = rewriteHindsightServers(groups, ctx.HindsightBankID, ctx.NetworkMode)
		if base == "" {
			return fmt.Errorf("Hindsight MCP missing from staged %s config", harness)
		}
	}
	if rewriteIsolatedLoopbackMCPServers(groups, ctx.NetworkMode) {
		changed = true
	}
	if harness == "codex" && injectCodexTrustedProjects(config, ctx.TrustedPaths) {
		changed = true
	}
	if !changed {
		return nil
	}
	return writeModelConfig(path, config)
}

// appendHindsightPromptHint appends a concise runtime instruction so agents know Hindsight
// is already scoped to this project and never skip it looking for banks.
func appendHindsightPromptHint(basePrompt, bankID string) string {
	bankID = strings.TrimSpace(bankID)
	if bankID == "" {
		return basePrompt
	}
	note := fmt.Sprintf(
		"Hindsight Memory Bank: Your `hindsight` MCP server is ALREADY pre-scoped to this project's dedicated bank (%q) in single-bank mode. Call `recall` before non-trivial work to retrieve prior project decisions/findings, and call `retain` (when your role allows writing memory) to save durable architectural decisions, root causes, invariants, and verified discoveries. Every Hindsight tool automatically targets this bank with no `bank_id` argument — never look for, create, or skip Hindsight due to missing banks.",
		bankID,
	)
	base := strings.TrimSpace(basePrompt)
	if base == "" {
		return note
	}
	return base + "\n\n" + note
}

func cmdHindsight(p Paths, args []string) {
	if len(args) < 1 || (args[0] != "bank" && args[0] != "ensure" && args[0] != "bind") {
		fatal("usage: herdr-pool hindsight <bank|ensure|bind --bank-id ID> [--cwd <path>] [--space <path>] [--url <base-url>]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("hindsight "+sub, flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	urlFlag := fs.String("url", defaultHindsightBaseURL, "Hindsight HTTP base URL")
	var bindID string
	if sub == "bind" {
		fs.StringVar(&bindID, "bank-id", "", "existing project bank ID to save locally without replacing another binding")
	}
	_ = fs.Parse(args[1:])
	if fs.NArg() != 0 {
		fatal("unexpected argument %q", fs.Arg(0))
	}
	if sub == "bind" && bindID == "" {
		fatal("hindsight bind requires --bank-id ID")
	}

	ws, err := resolveRoutingWorkspace(*cwdFlag, *spaceFlag)
	if err != nil {
		fatal("%v", err)
	}
	projectDir := ws.hindsightProjectDir()
	bankID, err := ws.resolveHindsightBank(bindID)
	if err != nil {
		fatal("resolve Hindsight bank: %v", err)
	}
	baseHTTP := strings.TrimRight(strings.TrimSpace(*urlFlag), "/")
	if baseHTTP == "" {
		baseHTTP = defaultHindsightBaseURL
	}
	mcpURL := baseHTTP + "/mcp/" + url.PathEscape(bankID) + "/"

	result := map[string]any{
		"space_key":   ws.SpaceKey,
		"project_dir": projectDir,
		"bank_file":   ws.hindsightBankFile(),
		"bank_id":     bankID,
		"mcp_url":     mcpURL,
	}
	if sub == "ensure" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ensureHindsightBank(ctx, baseHTTP, bankID, projectDir); err != nil {
			fatal("ensure hindsight bank %q failed: %v", bankID, err)
		}
		result["ok"] = true
	}
	printJSON(result)
}
