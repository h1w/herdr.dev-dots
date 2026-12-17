package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const workerHistoryDefaultLimit = 50
const workerHistoryMaxLimit = 200
const workerHistoryTextLimit = 24000

type workerHistoryEntry struct {
	RunID     string `json:"run_id"`
	Harness   string `json:"harness"`
	Profile   string `json:"profile"`
	Model     string `json:"model,omitempty"`
	Title     string `json:"title"`
	StartedAt string `json:"started_at"`
	Active    bool   `json:"active"`
	Worktree  string `json:"worktree"`
	Branch    string `json:"branch,omitempty"`
	CanResume bool   `json:"can_resume"`
	Reason    string `json:"reason,omitempty"`
}

type workerHistoryCatalog struct {
	Sessions []workerHistoryEntry `json:"sessions"`
	Total    int                  `json:"total"`
	Profiles []string             `json:"profiles"`
}

type workerHistorySelection struct {
	Sessions []SessionMeta
	Profiles []string
}

func cmdWorkerHistory(p Paths, args []string, inspect func(SessionMeta) (status, branch string)) {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	space := fs.String("space", "", "Space folder")
	spaceID := fs.String("space-id", "", "Herdr Space ID")
	profile := fs.String("profile", "", "full profile ID")
	harness := fs.String("harness", "", "harness name")
	limit := fs.Int("limit", workerHistoryDefaultLimit, "maximum sessions to list")
	offset := fs.Int("offset", 0, "number of sessions to skip")
	sessionID := fs.String("session-id", "", "show task and summary for one session")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fatal("%v", err)
	}
	if fs.NArg() != 0 {
		fatal("unexpected history argument %q", fs.Arg(0))
	}
	if strings.TrimSpace(*space) == "" {
		*space = os.Getenv("HERDR_POOL_SPACE")
	}
	if strings.TrimSpace(*spaceID) == "" {
		*spaceID = os.Getenv("HERDR_POOL_SPACE_ID")
	}
	spaceKey := canonicalPath(*space)
	if spaceKey == "" {
		fatal("history requires --space or HERDR_POOL_SPACE")
	}
	if *limit < 0 || *offset < 0 {
		fatal("history limit and offset must be non-negative")
	}
	if *limit == 0 {
		*limit = workerHistoryDefaultLimit
	}
	if *limit > workerHistoryMaxLimit {
		*limit = workerHistoryMaxLimit
	}
	if strings.TrimSpace(*profile) != "" {
		profileHarness, _, err := parseProfileID(*profile)
		if err != nil {
			fatal("invalid --profile: %v", err)
		}
		if *harness != "" && *harness != profileHarness {
			fatal("--profile harness does not match --harness")
		}
	}
	if strings.TrimSpace(*harness) != "" {
		if _, _, ok := findHarnessSpec(*harness); !ok {
			fatal("unknown harness %q", *harness)
		}
	}
	if *sessionID != "" {
		printJSON(workerHistoryDetails(p, *sessionID, spaceKey, strings.TrimSpace(*spaceID)))
		return
	}
	selection := collectWorkerHistory(p, spaceKey, strings.TrimSpace(*spaceID), *profile, *harness)
	total := len(selection.Sessions)
	start := min(*offset, total)
	end := min(start+*limit, total)
	result := workerHistoryCatalog{Sessions: []workerHistoryEntry{}, Total: total, Profiles: selection.Profiles}
	for _, meta := range selection.Sessions[start:end] {
		result.Sessions = append(result.Sessions, makeWorkerHistoryEntry(p.SessionDir(meta.RunID), meta, inspect))
	}
	printJSON(result)
}

func collectWorkerHistory(p Paths, spaceKey, spaceID, profile, harness string) workerHistorySelection {
	result := workerHistorySelection{Sessions: []SessionMeta{}, Profiles: []string{}}
	entries, err := os.ReadDir(p.SessionsDir)
	if err != nil {
		return result
	}
	profiles := map[string]bool{}
	for _, entry := range entries {
		if !entry.IsDir() || !validRunID(entry.Name()) {
			continue
		}
		dir := filepath.Join(p.SessionsDir, entry.Name())
		meta, err := loadSessionMeta(dir)
		if err != nil || !historyMetaInScope(entry.Name(), meta, spaceKey, spaceID) {
			continue
		}
		profiles[meta.Profile] = true
		if profile != "" && meta.Profile != profile || harness != "" && meta.Harness != harness {
			continue
		}
		result.Sessions = append(result.Sessions, meta)
	}
	sort.Slice(result.Sessions, func(i, j int) bool {
		if result.Sessions[i].StartedAt == result.Sessions[j].StartedAt {
			return result.Sessions[i].RunID < result.Sessions[j].RunID
		}
		return result.Sessions[i].StartedAt > result.Sessions[j].StartedAt
	})
	for id := range profiles {
		result.Profiles = append(result.Profiles, id)
	}
	sort.Strings(result.Profiles)
	return result
}

func historyMetaInScope(dirName string, meta SessionMeta, spaceKey, spaceID string) bool {
	if !validHistoryMeta(dirName, meta) || canonicalPath(meta.SpaceKey) != spaceKey {
		return false
	}
	if spaceID == "" {
		return meta.SpaceID == ""
	}
	return meta.SpaceID == "" || meta.SpaceID == spaceID
}

func validHistoryMeta(dirName string, meta SessionMeta) bool {
	if meta.RunID != dirName || meta.Orchestrator || meta.EditProfile || meta.SpaceKey == "" || meta.Cwd == "" || meta.Harness == "" || meta.Profile == "" {
		return false
	}
	if _, err := time.Parse(time.RFC3339, meta.StartedAt); err != nil {
		return false
	}
	if _, _, ok := findHarnessSpec(meta.Harness); !ok {
		return false
	}
	h, _, err := parseProfileID(meta.Profile)
	if err != nil || h != meta.Harness {
		return false
	}
	return true
}

func makeWorkerHistoryEntry(dir string, meta SessionMeta, inspect func(SessionMeta) (status, branch string)) workerHistoryEntry {
	entry := workerHistoryEntry{RunID: meta.RunID, Harness: meta.Harness, Profile: meta.Profile, Model: meta.Model, Title: historyPlainText(meta.Task, 160), StartedAt: meta.StartedAt}
	entry.Active = workerHistoryActive(dir)
	stateInfo, stateErr := os.Stat(filepath.Join(dir, "state"))
	cwdInfo, cwdErr := os.Stat(meta.Cwd)
	statePresent := stateErr == nil && stateInfo.IsDir()
	switch {
	case !statePresent:
		entry.Worktree = "missing"
	case cwdErr == nil && cwdInfo.IsDir():
		entry.Worktree = "present"
	default:
		entry.Worktree = "restorable"
	}
	if inspect != nil {
		status, branch := inspect(meta)
		if status == "present" || status == "restorable" || status == "missing" {
			entry.Worktree = status
		}
		entry.Branch = branch
	}
	entry.CanResume, entry.Reason = historyResumeEligibility(meta, entry.Active, entry.Worktree, statePresent)
	return entry
}

func historyResumeEligibility(meta SessionMeta, active bool, worktree string, statePresent bool) (bool, string) {
	switch {
	case active:
		return false, "worker is still running"
	case !statePresent:
		return false, "session state is missing"
	case worktree == "missing":
		return false, "worktree is unavailable"
	case meta.Harness == "zcode":
		return false, "ZCode requires handoff"
	case meta.Harness == "opencode" && meta.NativeSessionID == "":
		return false, "native session ID is unavailable"
	default:
		return true, ""
	}
}

func workerHistoryActive(dir string) bool {
	f, err := os.Open(filepath.Join(dir, ".lock"))
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func workerHistoryDetails(p Paths, id, spaceKey, spaceID string) map[string]string {
	if !validRunID(id) {
		fatal("invalid worker run ID")
	}
	dir, meta, err := loadWorkerHistoryDetailsMeta(p, id, spaceKey, spaceID)
	if err != nil {
		fatal("session is not available in this Space")
	}
	task := historyPlainText(meta.Task, workerHistoryTextLimit)
	summary := ""
	if spec, _, ok := findHarnessSpec(meta.Harness); ok && spec.ExtractHandoffSummary != nil {
		budget := workerHistoryTextLimit - len(task)
		if budget <= 0 {
			budget = 1
		}
		summary, _ = spec.ExtractHandoffSummary(filepath.Join(dir, "state"), budget)
	}
	return map[string]string{"task": task, "summary": historyPlainText(summary, workerHistoryTextLimit-len(task))}
}

func loadWorkerHistoryDetailsMeta(p Paths, id, spaceKey, spaceID string) (string, SessionMeta, error) {
	if !validRunID(id) {
		return "", SessionMeta{}, errors.New("invalid run ID")
	}
	dir := p.SessionDir(id)
	info, err := os.Lstat(dir)
	if err != nil {
		return "", SessionMeta{}, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", SessionMeta{}, errors.New("session directory is not a real directory")
	}
	meta, err := loadSessionMeta(dir)
	if err != nil {
		return "", SessionMeta{}, err
	}
	if !historyMetaInScope(filepath.Base(dir), meta, spaceKey, spaceID) {
		return "", SessionMeta{}, errors.New("session is outside requested Space")
	}
	return dir, meta, nil
}

func historyPlainText(value string, maxChars int) string {
	value = strings.ToValidUTF8(value, "")
	var b strings.Builder
	for _, r := range value {
		if r == '\n' || r == '\r' || r == '\t' || r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
		if maxChars > 0 && b.Len() >= maxChars {
			break
		}
	}
	clean := strings.TrimSpace(b.String())
	clean = strings.Join(strings.Fields(clean), " ")
	if maxChars <= 0 {
		return ""
	}
	if len(clean) <= maxChars {
		return clean
	}
	for len(clean) > maxChars {
		_, size := utf8.DecodeLastRuneInString(clean)
		clean = clean[:len(clean)-size]
	}
	return clean
}
