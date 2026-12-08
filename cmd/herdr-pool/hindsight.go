package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// spaceHindsightBankID derives a deterministic, URL-safe, human-readable Hindsight bank ID
// for a Herdr Space root (shared across all git worktrees and harnesses in that Space).
func spaceHindsightBankID(spaceKey string) string {
	cleaned := filepath.Clean(strings.TrimSpace(spaceKey))
	if cleaned == "" || cleaned == "." || cleaned == string(filepath.Separator) {
		return "workspace-default"
	}
	base := strings.ToLower(filepath.Base(cleaned))
	var slug strings.Builder
	prevDash := false
	for _, r := range base {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			slug.WriteRune(r)
			prevDash = false
		} else if !prevDash && slug.Len() > 0 {
			slug.WriteByte('-')
			prevDash = true
		}
		if slug.Len() >= 36 {
			break
		}
	}
	s := strings.Trim(slug.String(), "-")
	if s == "" {
		s = "workspace"
	}
	sum := sha256.Sum256([]byte(cleaned))
	return s + "-" + hex.EncodeToString(sum[:4])
}

// rewriteHindsightMCPURL upgrades a Hindsight root multi-bank MCP URL (e.g. http://127.0.0.1:8888/mcp/)
// into a Space-scoped single-bank MCP URL (http://127.0.0.1:8888/mcp/<bankID>/), and maps loopback
// to pasta's host gateway (169.254.1.2) when running in isolated network mode.
// If the URL already specifies a bank path (e.g. /mcp/custom-bank/), it keeps that bank path.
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

	// Only rewrite path when pointing at multi-bank root /mcp[/]; preserve explicit bank paths
	outU := *u
	if isRootMCP {
		outU.Path = "/mcp/" + url.PathEscape(bankID) + "/"
		outU.RawPath = ""
	}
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
func ensureHindsightBank(ctx context.Context, baseHTTP, bankID, spaceKey string) error {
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

	spaceName := filepath.Base(filepath.Clean(strings.TrimSpace(spaceKey)))
	if spaceName == "" || spaceName == "." || spaceName == string(filepath.Separator) {
		spaceName = bankID
	}
	payload := map[string]any{
		"name": spaceName,
		"retain_mission": fmt.Sprintf(
			"Durable project memory for %s (%s): architecture decisions, invariants, conventions, root causes of bugs, verified APIs, build/test commands, and subsystem findings.",
			spaceName, spaceKey,
		),
		"reflect_mission": fmt.Sprintf(
			"Provide concise, accurate, evidence-backed recall of architecture, past decisions, conventions, and gotchas for %s.",
			spaceName,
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

// scopeHindsightInJSONMCPConfig rewrites a Hindsight MCP URL inside a staged JSON config file
// (AGY mcp_config.json, OpenCode opencode.json, ZCode cli/config.json, Kimi mcp.json)
// from root /mcp/ to Space-scoped /mcp/<bankID>/.
func scopeHindsightInJSONMCPConfig(path, bankID, netMode string, containerPaths ...[]string) (baseHTTP string, scoped bool) {
	if strings.TrimSpace(bankID) == "" {
		return "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return "", false
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return "", false
	}

	changed := false
	for _, containerKeys := range containerPaths {
		cur := root
		valid := true
		for _, k := range containerKeys {
			next, ok := cur[k].(map[string]any)
			if !ok || next == nil {
				valid = false
				break
			}
			cur = next
		}
		if !valid {
			continue
		}
		for name, entry := range cur {
			em, ok := entry.(map[string]any)
			if !ok || em == nil {
				continue
			}
			isHindsight := strings.EqualFold(name, "hindsight")
			for _, field := range []string{"url", "serverUrl"} {
				rawURL, ok := em[field].(string)
				if !ok || strings.TrimSpace(rawURL) == "" {
					continue
				}
				newURL, bHTTP, matched := rewriteHindsightMCPURL(rawURL, bankID, netMode, isHindsight)
				if matched {
					scoped = true
					if baseHTTP == "" {
						baseHTTP = bHTTP
					}
					if newURL != rawURL {
						em[field] = newURL
						changed = true
					}
				}
			}
		}
	}

	if changed {
		if b, err := json.MarshalIndent(root, "", "  "); err == nil {
			_ = os.WriteFile(path, append(b, '\n'), 0o600)
		}
	}
	return baseHTTP, scoped
}

// scopeHindsightInCodexTOML rewrites Hindsight's URL inside a staged Codex config.toml
// from root /mcp/ to Space-scoped /mcp/<bankID>/ while preserving all other TOML content.
func scopeHindsightInCodexTOML(path, bankID, netMode string) (baseHTTP string, scoped bool) {
	if strings.TrimSpace(bankID) == "" {
		return "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return "", false
	}
	lines := strings.Split(string(raw), "\n")
	inMCPServer := false
	isHindsightSection := false
	changed := false

	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") && !strings.HasPrefix(t, "[[") {
			sec := strings.TrimSpace(t[1 : len(t)-1])
			inMCPServer = strings.HasPrefix(sec, "mcp_servers.")
			if inMCPServer {
				rest := strings.TrimPrefix(sec, "mcp_servers.")
				rest = strings.Trim(rest, `"'`)
				isHindsightSection = strings.EqualFold(rest, "hindsight")
			} else {
				isHindsightSection = false
			}
			continue
		}
		if !inMCPServer || t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key != "url" {
			continue
		}
		rhs := strings.TrimSpace(line[eq+1:])
		// Split optional trailing comment outside quotes
		valPart := rhs
		commentPart := ""
		if len(valPart) >= 2 && (valPart[0] == '"' || valPart[0] == '\'') {
			q := valPart[0]
			endIdx := -1
			for j := 1; j < len(valPart); j++ {
				if valPart[j] == '\\' && q == '"' {
					j++
					continue
				}
				if valPart[j] == q {
					endIdx = j
					break
				}
			}
			if endIdx > 0 {
				commentPart = valPart[endIdx+1:]
				valPart = valPart[:endIdx+1]
			}
		}
		unquoted := strings.Trim(valPart, `"'`)
		newURL, bHTTP, matched := rewriteHindsightMCPURL(unquoted, bankID, netMode, isHindsightSection)
		if matched {
			scoped = true
			if baseHTTP == "" {
				baseHTTP = bHTTP
			}
			if newURL != unquoted {
				indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
				lines[i] = indent + "url = " + encodeTOMLBasicString(newURL) + commentPart
				changed = true
			}
		}
	}

	if changed {
		_ = os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600)
	}
	return baseHTTP, scoped
}

// appendHindsightPromptHint appends a concise runtime instruction so agents know Hindsight
// is already pre-scoped to this Space's dedicated bank and never skip it looking for banks.
func appendHindsightPromptHint(basePrompt, bankID string) string {
	bankID = strings.TrimSpace(bankID)
	if bankID == "" {
		return basePrompt
	}
	note := fmt.Sprintf(
		"Hindsight Memory Bank: Your `hindsight` MCP server is ALREADY pre-scoped to this Space's dedicated bank (%q) in single-bank mode. Call `recall` before non-trivial work to retrieve prior project decisions/findings, and call `retain` (when your role allows writing memory) to save durable architectural decisions, root causes, invariants, and verified discoveries. Every Hindsight tool automatically targets this bank with no `bank_id` argument — never look for, create, or skip Hindsight due to missing banks.",
		bankID,
	)
	base := strings.TrimSpace(basePrompt)
	if base == "" {
		return note
	}
	return base + "\n\n" + note
}

// profileHasHindsightMCP reports whether a profile's MCP config includes a Hindsight server.
func profileHasHindsightMCP(harness, profileDir string) (baseHTTP string, ok bool) {
	servers, err := readProfileMCPServers(harness, profileDir)
	if err != nil {
		return "", false
	}
	for _, s := range servers {
		isNamed := strings.EqualFold(s.Name, "hindsight")
		for _, field := range []string{"url", "serverUrl"} {
			if rawURL, ok := s.Config[field].(string); ok && strings.TrimSpace(rawURL) != "" {
				if _, bHTTP, matched := rewriteHindsightMCPURL(rawURL, "probe", NetModeHost, isNamed); matched {
					return bHTTP, true
				}
			}
		}
	}
	return "", false
}

func cmdHindsight(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool hindsight <bank|ensure> [--cwd <path>] [--space <path>] [--url <base-url>]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("hindsight "+sub, flag.ExitOnError)
	cwdFlag := fs.String("cwd", "", "working directory or worktree path")
	spaceFlag := fs.String("space", "", "explicit space folder path")
	urlFlag := fs.String("url", defaultHindsightBaseURL, "Hindsight HTTP base URL")
	_ = fs.Parse(args[1:])

	ws, err := resolveWorkspace(*cwdFlag, *spaceFlag)
	if err != nil {
		fatal("%v", err)
	}
	bankID := spaceHindsightBankID(ws.SpaceKey)
	baseHTTP := strings.TrimRight(strings.TrimSpace(*urlFlag), "/")
	if baseHTTP == "" {
		baseHTTP = defaultHindsightBaseURL
	}
	mcpURL := baseHTTP + "/mcp/" + url.PathEscape(bankID) + "/"

	switch sub {
	case "bank":
		printJSON(map[string]any{
			"space_key": ws.SpaceKey,
			"bank_id":   bankID,
			"mcp_url":   mcpURL,
		})
	case "ensure":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ensureHindsightBank(ctx, baseHTTP, bankID, ws.SpaceKey); err != nil {
			fatal("ensure hindsight bank %q failed: %v", bankID, err)
		}
		printJSON(map[string]any{
			"ok":        true,
			"space_key": ws.SpaceKey,
			"bank_id":   bankID,
			"mcp_url":   mcpURL,
		})
	default:
		fatal("unknown hindsight subcommand %q (expected: bank, ensure)", sub)
	}
}
