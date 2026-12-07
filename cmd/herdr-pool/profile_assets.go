package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var reMCPServerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type ProfileMCPServer struct {
	Name      string         `json:"name"`
	Transport string         `json:"transport"` // "stdio" | "http" | "custom"
	Summary   string         `json:"summary"`
	Config    map[string]any `json:"config"`
	RawJSON   string         `json:"raw_json"`
}

type ProfileSkill struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path"`
	IsSymlink   bool   `json:"is_symlink,omitempty"`
	Target      string `json:"target,omitempty"`
}

type ProfileInspection struct {
	Profile    ProfileInfo        `json:"profile"`
	MCPFile    string             `json:"mcp_file"`
	MCPFormat  string             `json:"mcp_format"` // "json" | "toml"
	SkillsDir  string             `json:"skills_dir"`
	MCPServers []ProfileMCPServer `json:"mcp_servers"`
	Skills     []ProfileSkill     `json:"skills"`
}

func profileMCPFileSpec(harness, profileDir string) (path string, format string) {
	switch harness {
	case "agy":
		return filepath.Join(profileDir, "config", "mcp_config.json"), "json"
	case "codex":
		return filepath.Join(profileDir, "config.toml"), "toml"
	case "opencode":
		return filepath.Join(profileDir, "opencode.json"), "json"
	case "zcode":
		return filepath.Join(profileDir, "config.json"), "json"
	case "kimi":
		return filepath.Join(profileDir, "mcp.json"), "json"
	default:
		return filepath.Join(profileDir, "mcp.json"), "json"
	}
}

func profileSkillsDir(harness, profileDir string) string {
	switch harness {
	case "agy":
		return filepath.Join(profileDir, "config", "skills")
	default:
		return filepath.Join(profileDir, "skills")
	}
}

func countProfileAssets(harness, profileDir string) (mcpCount int, skillCount int) {
	if servers, err := readProfileMCPServers(harness, profileDir); err == nil {
		mcpCount = len(servers)
	}
	if skills, err := readProfileSkills(harness, profileDir); err == nil {
		skillCount = len(skills)
	}
	return mcpCount, skillCount
}

func summarizeMCPServer(cfg map[string]any) (transport string, summary string) {
	if cfg == nil {
		return "custom", ""
	}
	if u, ok := cfg["url"].(string); ok && strings.TrimSpace(u) != "" {
		return "http", strings.TrimSpace(u)
	}
	if u, ok := cfg["serverUrl"].(string); ok && strings.TrimSpace(u) != "" {
		return "http", strings.TrimSpace(u)
	}
	if u, ok := cfg["httpUrl"].(string); ok && strings.TrimSpace(u) != "" {
		return "http", strings.TrimSpace(u)
	}
	switch cmd := cfg["command"].(type) {
	case string:
		parts := []string{strings.TrimSpace(cmd)}
		if args, ok := cfg["args"].([]any); ok {
			for _, a := range args {
				if s, ok := a.(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, strings.TrimSpace(s))
				}
			}
		}
		return "stdio", strings.Join(parts, " ")
	case []any:
		var parts []string
		for _, a := range cmd {
			if s, ok := a.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return "stdio", strings.Join(parts, " ")
	}
	if t, ok := cfg["type"].(string); ok && strings.TrimSpace(t) != "" {
		return strings.TrimSpace(t), strings.TrimSpace(t)
	}
	return "custom", "configured"
}

func formatMCPServer(name string, cfg map[string]any) ProfileMCPServer {
	if cfg == nil {
		cfg = map[string]any{}
	}
	transport, summary := summarizeMCPServer(cfg)
	rawBytes, err := json.MarshalIndent(cfg, "", "  ")
	rawStr := "{}"
	if err == nil {
		rawStr = string(rawBytes)
	}
	return ProfileMCPServer{
		Name:      name,
		Transport: transport,
		Summary:   summary,
		Config:    cfg,
		RawJSON:   rawStr,
	}
}

func sortedMCPList(m map[string]map[string]any) []ProfileMCPServer {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]ProfileMCPServer, 0, len(names))
	for _, n := range names {
		out = append(out, formatMCPServer(n, m[n]))
	}
	return out
}

func readJSONMapFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	return obj, nil
}

func writeJSONMapFileAtomic(path string, obj map[string]any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	_ = os.Chmod(tmp, mode)
	return os.Rename(tmp, path)
}

func extractOpencodeMCPMap(root map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	mcpRaw, ok := root["mcp"].(map[string]any)
	if !ok || mcpRaw == nil {
		return out
	}
	// OpenCode v2.3+ native format: mcp.servers.<name>
	if servers, ok := mcpRaw["servers"].(map[string]any); ok {
		for k, v := range servers {
			if cfg, ok := v.(map[string]any); ok {
				out[k] = cfg
			}
		}
	}
	// Also tolerate flat mcp.<name> entries (when value is an MCP server object)
	for k, v := range mcpRaw {
		if k == "servers" {
			continue
		}
		if cfg, ok := v.(map[string]any); ok {
			if _, exists := out[k]; !exists {
				out[k] = cfg
			}
		}
	}
	return out
}

func readProfileMCPServers(harness, profileDir string) ([]ProfileMCPServer, error) {
	filePath, format := profileMCPFileSpec(harness, profileDir)
	if format == "toml" {
		servers, err := parseCodexMCPServersFromFile(filePath)
		if err != nil {
			return nil, err
		}
		return sortedMCPList(servers), nil
	}

	root, err := readJSONMapFile(filePath)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]any{}
	if harness == "opencode" || harness == "zcode" {
		out = extractOpencodeMCPMap(root)
		// Also tolerate legacy mcpServers top-level key for zcode
		if harness == "zcode" {
			if m, ok := root["mcpServers"].(map[string]any); ok {
				for k, v := range m {
					if cfg, ok := v.(map[string]any); ok {
						if _, exists := out[k]; !exists {
							out[k] = cfg
						}
					}
				}
			}
		}
	} else {
		if m, ok := root["mcpServers"].(map[string]any); ok {
			for k, v := range m {
				if cfg, ok := v.(map[string]any); ok {
					out[k] = cfg
				}
			}
		}
	}
	return sortedMCPList(out), nil
}

func upsertProfileMCPServer(harness, profileDir, name string, cfg map[string]any) error {
	name = strings.TrimSpace(name)
	if !reMCPServerName.MatchString(name) {
		return fmt.Errorf("invalid MCP server name %q (use letters, digits, ., -, _)", name)
	}
	if cfg == nil {
		return errors.New("MCP server config must be a JSON object")
	}

	filePath, format := profileMCPFileSpec(harness, profileDir)
	if format == "toml" {
		return upsertCodexMCPServerInFile(filePath, name, cfg)
	}

	root, err := readJSONMapFile(filePath)
	if err != nil {
		return err
	}
	if harness == "opencode" || harness == "zcode" {
		mcpObj, _ := root["mcp"].(map[string]any)
		if mcpObj == nil {
			mcpObj = map[string]any{}
		}
		servers, _ := mcpObj["servers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		servers[name] = cfg
		delete(mcpObj, name) // migrate flat entry into mcp.servers cleanly
		mcpObj["servers"] = servers
		root["mcp"] = mcpObj
		if harness == "zcode" {
			if legacy, ok := root["mcpServers"].(map[string]any); ok {
				delete(legacy, name)
				if len(legacy) == 0 {
					delete(root, "mcpServers")
				} else {
					root["mcpServers"] = legacy
				}
			}
		}
	} else {
		servers, _ := root["mcpServers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		servers[name] = cfg
		root["mcpServers"] = servers
	}
	return writeJSONMapFileAtomic(filePath, root, 0o600)
}

func removeProfileMCPServer(harness, profileDir, name string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, errors.New("MCP server name is required")
	}
	filePath, format := profileMCPFileSpec(harness, profileDir)
	if format == "toml" {
		return removeCodexMCPServerFromFile(filePath, name)
	}

	root, err := readJSONMapFile(filePath)
	if err != nil {
		return false, err
	}
	removed := false
	if harness == "opencode" || harness == "zcode" {
		if mcpObj, ok := root["mcp"].(map[string]any); ok {
			if servers, ok := mcpObj["servers"].(map[string]any); ok {
				if _, exists := servers[name]; exists {
					delete(servers, name)
					removed = true
				}
				mcpObj["servers"] = servers
			}
			if _, exists := mcpObj[name]; exists && name != "servers" {
				delete(mcpObj, name)
				removed = true
			}
			root["mcp"] = mcpObj
		}
		if harness == "zcode" {
			if legacy, ok := root["mcpServers"].(map[string]any); ok {
				if _, exists := legacy[name]; exists {
					delete(legacy, name)
					removed = true
				}
				if len(legacy) == 0 {
					delete(root, "mcpServers")
				} else {
					root["mcpServers"] = legacy
				}
			}
		}
	} else {
		if servers, ok := root["mcpServers"].(map[string]any); ok {
			if _, exists := servers[name]; exists {
				delete(servers, name)
				removed = true
			}
			root["mcpServers"] = servers
		}
	}
	if !removed {
		return false, nil
	}
	return true, writeJSONMapFileAtomic(filePath, root, 0o600)
}

// --- Codex TOML [mcp_servers.*] parser & writer (pure Go stdlib) ---

func splitTOMLSectionPath(header string) ([]string, bool) {
	h := strings.TrimSpace(header)
	if !strings.HasPrefix(h, "[") || !strings.HasSuffix(h, "]") || strings.HasPrefix(h, "[[") {
		return nil, false
	}
	inner := strings.TrimSpace(h[1 : len(h)-1])
	if inner == "" {
		return nil, false
	}
	var parts []string
	var cur strings.Builder
	inQuote := byte(0)
	escaped := false
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if inQuote != 0 {
			if escaped {
				cur.WriteByte(c)
				escaped = false
				continue
			}
			if c == '\\' && inQuote == '"' {
				escaped = true
				continue
			}
			if c == inQuote {
				inQuote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			continue
		}
		if c == '.' {
			parts = append(parts, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if inQuote != 0 {
		return nil, false
	}
	parts = append(parts, strings.TrimSpace(cur.String()))
	return parts, true
}

func stripTOMLInlineComment(raw string) string {
	inQuote := byte(0)
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inQuote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && inQuote == '"' {
				escaped = true
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			continue
		}
		if c == '#' {
			return strings.TrimSpace(raw[:i])
		}
	}
	return strings.TrimSpace(raw)
}

func parseTOMLValue(raw string) any {
	v := stripTOMLInlineComment(raw)
	if v == "" {
		return ""
	}
	// JSON-compatible literals: quoted string, array, bool, number
	if strings.HasPrefix(v, "\"") {
		var s string
		if err := json.Unmarshal([]byte(v), &s); err == nil {
			return s
		}
		return strings.Trim(v, "\"")
	}
	if strings.HasPrefix(v, "'") && strings.HasSuffix(v, "'") && len(v) >= 2 {
		return v[1 : len(v)-1]
	}
	if v == "true" {
		return true
	}
	if v == "false" {
		return false
	}
	if strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]") {
		var arr []any
		if err := json.Unmarshal([]byte(v), &arr); err == nil {
			return arr
		}
		// Fallback for single-quoted strings or trailing commas inside TOML array
		inner := strings.TrimSpace(v[1 : len(v)-1])
		if inner == "" {
			return []any{}
		}
		var out []any
		var cur strings.Builder
		inQuote := byte(0)
		escaped := false
		flush := func() {
			tok := strings.TrimSpace(cur.String())
			cur.Reset()
			if tok != "" {
				out = append(out, parseTOMLValue(tok))
			}
		}
		for i := 0; i < len(inner); i++ {
			c := inner[i]
			if inQuote != 0 {
				cur.WriteByte(c)
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' && inQuote == '"' {
					escaped = true
					continue
				}
				if c == inQuote {
					inQuote = 0
				}
				continue
			}
			if c == '"' || c == '\'' {
				inQuote = c
				cur.WriteByte(c)
				continue
			}
			if c == ',' {
				flush()
				continue
			}
			cur.WriteByte(c)
		}
		flush()
		return out
	}
	if strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") {
		m := map[string]any{}
		inner := strings.TrimSpace(v[1 : len(v)-1])
		if inner == "" {
			return m
		}
		var items []string
		var cur strings.Builder
		inQuote := byte(0)
		escaped := false
		for i := 0; i < len(inner); i++ {
			c := inner[i]
			if inQuote != 0 {
				cur.WriteByte(c)
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' && inQuote == '"' {
					escaped = true
					continue
				}
				if c == inQuote {
					inQuote = 0
				}
				continue
			}
			if c == '"' || c == '\'' {
				inQuote = c
				cur.WriteByte(c)
				continue
			}
			if c == ',' {
				items = append(items, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteByte(c)
		}
		items = append(items, cur.String())
		for _, it := range items {
			eq := strings.IndexByte(it, '=')
			if eq <= 0 {
				continue
			}
			k := strings.Trim(strings.TrimSpace(it[:eq]), `"'`)
			val := parseTOMLValue(it[eq+1:])
			if k != "" {
				m[k] = val
			}
		}
		return m
	}
	if iv, err := strconv.ParseInt(v, 10, 64); err == nil {
		return float64(iv)
	}
	if fv, err := strconv.ParseFloat(v, 64); err == nil {
		return fv
	}
	return v
}

func splitTOMLKeyValue(line string) (string, string, bool) {
	inQuote := byte(0)
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inQuote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && inQuote == '"' {
				escaped = true
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			continue
		}
		if c == '=' {
			k := strings.Trim(strings.TrimSpace(line[:i]), `"'`)
			return k, strings.TrimSpace(line[i+1:]), k != ""
		}
	}
	return "", "", false
}

func parseCodexMCPServersFromContent(content string) map[string]map[string]any {
	servers := map[string]map[string]any{}
	var curServer string
	var curSubTable string

	for _, line := range strings.Split(content, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "[") {
			curServer = ""
			curSubTable = ""
			parts, ok := splitTOMLSectionPath(t)
			if ok && len(parts) >= 2 && parts[0] == "mcp_servers" && parts[1] != "" {
				curServer = parts[1]
				if _, exists := servers[curServer]; !exists {
					servers[curServer] = map[string]any{}
				}
				if len(parts) >= 3 {
					curSubTable = parts[2]
				}
			}
			continue
		}
		if curServer == "" {
			continue
		}
		k, rawVal, ok := splitTOMLKeyValue(t)
		if !ok {
			continue
		}
		val := parseTOMLValue(rawVal)
		if curSubTable != "" {
			sub, _ := servers[curServer][curSubTable].(map[string]any)
			if sub == nil {
				sub = map[string]any{}
			}
			sub[k] = val
			servers[curServer][curSubTable] = sub
		} else {
			servers[curServer][k] = val
		}
	}
	return servers
}

func parseCodexMCPServersFromFile(path string) (map[string]map[string]any, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseCodexMCPServersFromContent(string(raw)), nil
}

func formatTOMLKey(k string) string {
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return encodeTOMLBasicString(k)
		}
	}
	if k == "" {
		return `""`
	}
	return k
}

func formatTOMLScalarOrArray(val any) (string, bool) {
	switch tv := val.(type) {
	case string:
		return encodeTOMLBasicString(tv), true
	case bool:
		if tv {
			return "true", true
		}
		return "false", true
	case float64:
		if tv == float64(int64(tv)) {
			return strconv.FormatInt(int64(tv), 10), true
		}
		return strconv.FormatFloat(tv, 'f', -1, 64), true
	case int:
		return strconv.Itoa(tv), true
	case int64:
		return strconv.FormatInt(tv, 10), true
	case []any:
		parts := make([]string, 0, len(tv))
		for _, item := range tv {
			if s, ok := formatTOMLScalarOrArray(item); ok {
				parts = append(parts, s)
			}
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	case []string:
		parts := make([]string, 0, len(tv))
		for _, item := range tv {
			parts = append(parts, encodeTOMLBasicString(item))
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	default:
		return "", false
	}
}

func renderCodexMCPBlock(name string, cfg map[string]any) string {
	var b strings.Builder
	b.WriteString("[mcp_servers.")
	b.WriteString(formatTOMLKey(name))
	b.WriteString("]\n")

	// Emit common scalar keys in deterministic preferred order first, then remaining keys alphabetically.
	priority := []string{"command", "args", "url", "bearer_token_env_var", "cwd", "enabled", "startup_timeout_sec", "tool_timeout_sec"}
	emitted := map[string]bool{}
	var subTables []string

	emitScalar := func(k string, v any) {
		if _, isMap := v.(map[string]any); isMap {
			subTables = append(subTables, k)
			return
		}
		if formatted, ok := formatTOMLScalarOrArray(v); ok {
			b.WriteString(formatTOMLKey(k))
			b.WriteString(" = ")
			b.WriteString(formatted)
			b.WriteString("\n")
		}
	}

	for _, pk := range priority {
		if v, exists := cfg[pk]; exists && v != nil {
			emitted[pk] = true
			emitScalar(pk, v)
		}
	}
	var rest []string
	for k := range cfg {
		if !emitted[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		if cfg[k] != nil {
			emitScalar(k, cfg[k])
		}
	}

	sort.Strings(subTables)
	for _, st := range subTables {
		sub, ok := cfg[st].(map[string]any)
		if !ok || len(sub) == 0 {
			continue
		}
		b.WriteString("\n[mcp_servers.")
		b.WriteString(formatTOMLKey(name))
		b.WriteString(".")
		b.WriteString(formatTOMLKey(st))
		b.WriteString("]\n")
		subKeys := make([]string, 0, len(sub))
		for sk := range sub {
			subKeys = append(subKeys, sk)
		}
		sort.Strings(subKeys)
		for _, sk := range subKeys {
			if formatted, ok := formatTOMLScalarOrArray(sub[sk]); ok {
				b.WriteString(formatTOMLKey(sk))
				b.WriteString(" = ")
				b.WriteString(formatted)
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

func stripCodexMCPServerFromContent(content, targetName string) (string, bool) {
	lines := strings.Split(content, "\n")
	var kept []string
	skipping := false
	removed := false

	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			parts, ok := splitTOMLSectionPath(t)
			if ok && len(parts) >= 2 && parts[0] == "mcp_servers" && parts[1] == targetName {
				skipping = true
				removed = true
				continue
			}
			skipping = false
		}
		if !skipping {
			kept = append(kept, line)
		}
	}
	joined := strings.TrimRight(strings.Join(kept, "\n"), "\n")
	if joined != "" {
		joined += "\n"
	}
	return joined, removed
}

func writeTextFileAtomic(path, content string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), mode); err != nil {
		return err
	}
	_ = os.Chmod(tmp, mode)
	return os.Rename(tmp, path)
}

func upsertCodexMCPServerInFile(path, name string, cfg map[string]any) error {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cleaned, _ := stripCodexMCPServerFromContent(string(raw), name)
	block := renderCodexMCPBlock(name, cfg)
	if strings.TrimSpace(cleaned) == "" {
		cleaned = block
	} else {
		cleaned = strings.TrimRight(cleaned, "\n") + "\n\n" + block
	}
	return writeTextFileAtomic(path, cleaned, 0o600)
}

func removeCodexMCPServerFromFile(path, name string) (bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cleaned, removed := stripCodexMCPServerFromContent(string(raw), name)
	if !removed {
		return false, nil
	}
	return true, writeTextFileAtomic(path, cleaned, 0o600)
}

// --- Profile Skills inspection & management ---

func extractSkillDescription(skillPath string) string {
	cand := skillPath
	if info, err := os.Stat(skillPath); err == nil && info.IsDir() {
		cand = filepath.Join(skillPath, "SKILL.md")
	}
	raw, err := os.ReadFile(cand)
	if err != nil {
		return ""
	}
	text := string(raw)
	if strings.HasPrefix(text, "---\n") || strings.HasPrefix(text, "---\r\n") {
		lines := strings.Split(text, "\n")
		for i := 1; i < len(lines); i++ {
			t := strings.TrimSpace(lines[i])
			if t == "---" {
				break
			}
			if strings.HasPrefix(strings.ToLower(t), "description:") {
				desc := strings.TrimSpace(t[len("description:"):])
				desc = strings.Trim(desc, `"'`)
				if desc != "" {
					return desc
				}
			}
		}
	}
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") || t == "---" {
			continue
		}
		if len(t) > 160 {
			return t[:157] + "..."
		}
		return t
	}
	return ""
}

func readProfileSkills(harness, profileDir string) ([]ProfileSkill, error) {
	dir := profileSkillsDir(harness, profileDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []ProfileSkill{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]ProfileSkill, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(dir, name)
		linfo, lerr := os.Lstat(full)
		if lerr != nil {
			continue
		}
		isSym := linfo.Mode()&os.ModeSymlink != 0
		target := ""
		if isSym {
			if t, rerr := os.Readlink(full); rerr == nil {
				target = t
			}
		}
		out = append(out, ProfileSkill{
			Name:        name,
			Description: extractSkillDescription(full),
			Path:        full,
			IsSymlink:   isSym,
			Target:      target,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func removeProfileSkill(harness, profileDir, skillName string) (bool, error) {
	skillName = strings.TrimSpace(skillName)
	if skillName == "" || skillName == "." || skillName == ".." || strings.ContainsAny(skillName, `/\`) {
		return false, fmt.Errorf("invalid skill name %q", skillName)
	}
	dir := profileSkillsDir(harness, profileDir)
	target := filepath.Join(dir, skillName)
	cleanDir := filepath.Clean(dir)
	cleanTarget := filepath.Clean(target)
	if !strings.HasPrefix(cleanTarget, cleanDir+string(os.PathSeparator)) {
		return false, errors.New("refusing to remove skill outside profile skills directory")
	}
	linfo, err := os.Lstat(cleanTarget)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// If symlink, remove only the link so shared-skills targets stay intact
	if linfo.Mode()&os.ModeSymlink != 0 {
		return true, os.Remove(cleanTarget)
	}
	return true, os.RemoveAll(cleanTarget)
}

func linkProfileSkill(harness, profileDir, srcPath, aliasName string) error {
	srcPath = canonicalPath(srcPath)
	if srcPath == "" {
		return errors.New("source skill path is required")
	}
	if _, err := os.Stat(srcPath); err != nil {
		return fmt.Errorf("skill source not found: %w", err)
	}
	name := strings.TrimSpace(aliasName)
	if name == "" {
		name = filepath.Base(srcPath)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("invalid skill name %q", name)
	}
	dir := profileSkillsDir(harness, profileDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(dir, name)
	if linfo, err := os.Lstat(dst); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(dst)
		} else {
			return fmt.Errorf("skill %q already exists as a local entry in %s", name, dir)
		}
	}
	return os.Symlink(srcPath, dst)
}

func buildProfileInspection(p Paths, harness, name string) (ProfileInspection, error) {
	info, err := loadProfileInfo(p, harness, name)
	if err != nil {
		return ProfileInspection{}, err
	}
	mcpFile, mcpFmt := profileMCPFileSpec(harness, info.Path)
	skillsDir := profileSkillsDir(harness, info.Path)
	servers, err := readProfileMCPServers(harness, info.Path)
	if err != nil {
		return ProfileInspection{}, err
	}
	skills, err := readProfileSkills(harness, info.Path)
	if err != nil {
		return ProfileInspection{}, err
	}
	return ProfileInspection{
		Profile:    info,
		MCPFile:    mcpFile,
		MCPFormat:  mcpFmt,
		SkillsDir:  skillsDir,
		MCPServers: servers,
		Skills:     skills,
	}, nil
}

// --- CLI handlers ---

func cmdProfileInspect(p Paths, args []string) {
	if len(args) < 1 {
		fatal("usage: herdr-pool profile inspect <harness/name>")
	}
	harness, name, err := parseProfileID(args[0])
	if err != nil {
		fatal("%v", err)
	}
	insp, err := buildProfileInspection(p, harness, name)
	if err != nil {
		fatal("%v", err)
	}
	printJSON(insp)
}

func cmdProfileMCP(p Paths, args []string) {
	if len(args) < 2 {
		fatal("usage: herdr-pool profile mcp <list|set|remove> <harness/name> ...")
	}
	sub := args[0]
	harness, name, err := parseProfileID(args[1])
	if err != nil {
		fatal("%v", err)
	}
	switch sub {
	case "list", "ls":
		insp, err := buildProfileInspection(p, harness, name)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"profile_id":  insp.Profile.ID,
			"mcp_file":    insp.MCPFile,
			"mcp_format":  insp.MCPFormat,
			"mcp_servers": insp.MCPServers,
		})
	case "set", "add", "update":
		if len(args) < 3 {
			fatal("usage: herdr-pool profile mcp set <harness/name> <server-name> (--json '<json>' | --json-file <path>)")
		}
		serverName := strings.TrimSpace(args[2])
		fs := flag.NewFlagSet("profile mcp set", flag.ExitOnError)
		jsonStr := fs.String("json", "", "JSON object for MCP server configuration (or '-' for stdin)")
		jsonFile := fs.String("json-file", "", "path to file containing JSON object for MCP server configuration")
		_ = fs.Parse(args[3:])

		var rawBytes []byte
		if strings.TrimSpace(*jsonFile) != "" {
			rawBytes, err = os.ReadFile(expandHomePath(*jsonFile))
			if err != nil {
				fatal("read --json-file: %v", err)
			}
		} else if strings.TrimSpace(*jsonStr) == "-" {
			rawBytes, err = io.ReadAll(os.Stdin)
			if err != nil {
				fatal("read stdin: %v", err)
			}
		} else if strings.TrimSpace(*jsonStr) != "" {
			rawBytes = []byte(*jsonStr)
		} else {
			fatal("expected --json '<json>' or --json-file <path>")
		}

		var cfg map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(rawBytes), &cfg); err != nil || cfg == nil {
			fatal("invalid MCP server JSON object: %v", err)
		}

		var insp ProfileInspection
		var st PoolStatus
		err = p.withLock(func() error {
			info, lerr := loadProfileInfo(p, harness, name)
			if lerr != nil {
				return lerr
			}
			if uerr := upsertProfileMCPServer(harness, info.Path, serverName, cfg); uerr != nil {
				return uerr
			}
			insp, lerr = buildProfileInspection(p, harness, name)
			if lerr != nil {
				return lerr
			}
			reg, rerr := loadRegistry(p)
			if rerr != nil {
				return rerr
			}
			st, rerr = computeCurrentStatus(p, reg)
			return rerr
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"inspection": insp,
			"profiles":   st.Profiles,
		})
	case "remove", "rm", "delete":
		if len(args) < 3 {
			fatal("usage: herdr-pool profile mcp remove <harness/name> <server-name>")
		}
		serverName := strings.TrimSpace(args[2])
		var insp ProfileInspection
		var st PoolStatus
		var removed bool
		err = p.withLock(func() error {
			info, lerr := loadProfileInfo(p, harness, name)
			if lerr != nil {
				return lerr
			}
			removed, lerr = removeProfileMCPServer(harness, info.Path, serverName)
			if lerr != nil {
				return lerr
			}
			if !removed {
				return fmt.Errorf("MCP server %q not found in %s", serverName, info.ID)
			}
			insp, lerr = buildProfileInspection(p, harness, name)
			if lerr != nil {
				return lerr
			}
			reg, rerr := loadRegistry(p)
			if rerr != nil {
				return rerr
			}
			st, rerr = computeCurrentStatus(p, reg)
			return rerr
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"removed":    serverName,
			"inspection": insp,
			"profiles":   st.Profiles,
		})
	default:
		fatal("unknown profile mcp subcommand %q (expected: list, set, remove)", sub)
	}
}

func cmdProfileSkill(p Paths, args []string) {
	if len(args) < 2 {
		fatal("usage: herdr-pool profile skill <list|link|remove> <harness/name> ...")
	}
	sub := args[0]
	harness, name, err := parseProfileID(args[1])
	if err != nil {
		fatal("%v", err)
	}
	switch sub {
	case "list", "ls":
		insp, err := buildProfileInspection(p, harness, name)
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"profile_id": insp.Profile.ID,
			"skills_dir": insp.SkillsDir,
			"skills":     insp.Skills,
		})
	case "link", "add":
		if len(args) < 3 {
			fatal("usage: herdr-pool profile skill link <harness/name> <source-skill-path> [--name <alias>]")
		}
		src := args[2]
		fs := flag.NewFlagSet("profile skill link", flag.ExitOnError)
		aliasFlag := fs.String("name", "", "optional skill name inside profile")
		_ = fs.Parse(args[3:])

		var insp ProfileInspection
		var st PoolStatus
		err = p.withLock(func() error {
			info, lerr := loadProfileInfo(p, harness, name)
			if lerr != nil {
				return lerr
			}
			if lerr := linkProfileSkill(harness, info.Path, src, *aliasFlag); lerr != nil {
				return lerr
			}
			insp, lerr = buildProfileInspection(p, harness, name)
			if lerr != nil {
				return lerr
			}
			reg, rerr := loadRegistry(p)
			if rerr != nil {
				return rerr
			}
			st, rerr = computeCurrentStatus(p, reg)
			return rerr
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"inspection": insp,
			"profiles":   st.Profiles,
		})
	case "remove", "rm", "delete":
		if len(args) < 3 {
			fatal("usage: herdr-pool profile skill remove <harness/name> <skill-name>")
		}
		skillName := strings.TrimSpace(args[2])
		var insp ProfileInspection
		var st PoolStatus
		err = p.withLock(func() error {
			info, lerr := loadProfileInfo(p, harness, name)
			if lerr != nil {
				return lerr
			}
			removed, rerr := removeProfileSkill(harness, info.Path, skillName)
			if rerr != nil {
				return rerr
			}
			if !removed {
				return fmt.Errorf("skill %q not found in %s", skillName, info.ID)
			}
			insp, lerr = buildProfileInspection(p, harness, name)
			if lerr != nil {
				return lerr
			}
			reg, rerr := loadRegistry(p)
			if rerr != nil {
				return rerr
			}
			st, rerr = computeCurrentStatus(p, reg)
			return rerr
		})
		if err != nil {
			fatal("%v", err)
		}
		printJSON(map[string]any{
			"removed":    skillName,
			"inspection": insp,
			"profiles":   st.Profiles,
		})
	default:
		fatal("unknown profile skill subcommand %q (expected: list, link, remove)", sub)
	}
}
