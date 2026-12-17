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
	RunID       string `json:"run_id"`
	SpaceKey    string `json:"space_key"`
	SpaceID     string `json:"space_id,omitempty"`
	Harness     string `json:"harness"`
	Profile     string `json:"profile"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	JevSelected bool   `json:"jev_selected,omitempty"`
	Title       string `json:"title"`
	StartedAt   string `json:"started_at"`
	Active      bool   `json:"active"`
	Worktree    string `json:"worktree"`
	Branch      string `json:"branch,omitempty"`
	CanResume   bool   `json:"can_resume"`
	Reason      string `json:"reason,omitempty"`
}

type workerHistoryCatalog struct {
	Sessions        []workerHistoryEntry `json:"sessions"`
	Total           int                  `json:"total"`
	Profiles        []string             `json:"profiles"`
	UnassignedTotal int                  `json:"unassigned_total"`
}

type workerHistorySelection struct {
	Sessions        []SessionMeta
	Profiles        []string
	UnassignedTotal int
}

func cmdWorkerHistory(p Paths, args []string, inspect func(SessionMeta) (status, branch string)) {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	space := fs.String("space", "", "Space folder")
	spaceID := fs.String("space-id", "", "Herdr Space ID")
	unassigned := fs.Bool("unassigned", false, "show only workers saved without a Space ID in this folder")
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
	*spaceID, *space, _ = spaceCommandContext(p, *space, *spaceID)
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
	// A folder can belong to several Spaces. Old runs with no Space ID
	// have their own view, including when inspecting a single transcript.
	selectedID := strings.TrimSpace(*spaceID)
	if *unassigned {
		selectedID = ""
	}
	if *sessionID != "" {
		printJSON(workerHistoryDetails(p, *sessionID, spaceKey, selectedID))
		return
	}
	selection := collectWorkerHistory(p, spaceKey, selectedID, *profile, *harness)
	total := len(selection.Sessions)
	start := min(*offset, total)
	end := min(start+*limit, total)
	result := workerHistoryCatalog{Sessions: []workerHistoryEntry{}, Total: total, Profiles: selection.Profiles}
	if strings.TrimSpace(*spaceID) != "" {
		result.UnassignedTotal = selection.UnassignedTotal
	}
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
		if err != nil || !validHistoryMeta(entry.Name(), meta) {
			continue
		}
		if meta.SpaceID == "" {
			if canonicalPath(meta.SpaceKey) == spaceKey {
				result.UnassignedTotal++
			}
		}
		if spaceID == "" {
			if meta.SpaceID != "" || canonicalPath(meta.SpaceKey) != spaceKey {
				continue
			}
		} else if meta.SpaceID != spaceID {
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

func historyMetaInFolder(dirName string, meta SessionMeta, spaceKey string) bool {
	return validHistoryMeta(dirName, meta) && canonicalPath(meta.SpaceKey) == spaceKey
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
	entry := workerHistoryEntry{
		RunID: meta.RunID, SpaceKey: meta.SpaceKey, SpaceID: meta.SpaceID,
		Harness: meta.Harness, Profile: meta.Profile, Model: meta.Model,
		Effort: meta.Effort, JevSelected: meta.JevSelected,
		Title: historyPlainText(meta.Task, 160), StartedAt: meta.StartedAt,
	}
	entry.Active = workerHistoryActive(dir)
	entry.Worktree, entry.Branch = inspect(meta)
	stateInfo, stateErr := os.Lstat(filepath.Join(dir, "state"))
	statePresent := stateErr == nil && stateInfo.IsDir()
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
	case meta.Harness == "zcode" && (!meta.NativeSessionVerified || !zcodeSessionIDPattern.MatchString(meta.NativeSessionID)):
		return false, "ZCode native session ID is unverified; use handoff"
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
	task := historyDetailText(meta.Task, workerHistoryTextLimit)
	budget := workerHistoryTextLimit - utf8.RuneCountInString(task)
	state := filepath.Join(dir, "state")
	summary := ""
	spec, _, _ := findHarnessSpec(meta.Harness)
	if info, err := os.Lstat(state); err == nil && info.IsDir() && budget > 0 && spec.ExtractHandoffSummary != nil {
		summary, _ = spec.ExtractHandoffSummary(state, budget)
	}
	return map[string]string{"task": task, "summary": historyDetailText(summary, budget)}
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
	if spaceID == "" {
		if meta.SpaceID != "" || !historyMetaInFolder(filepath.Base(dir), meta, spaceKey) {
			return "", SessionMeta{}, errors.New("session is outside requested Space")
		}
	} else if meta.SpaceID != spaceID {
		return "", SessionMeta{}, errors.New("session is outside requested Space")
	}
	return dir, meta, nil
}

func historyPlainText(value string, maxChars int) string {
	clean := historyDetailText(value, maxChars)
	return strings.Join(strings.Fields(clean), " ")
}

func historyDetailText(value string, maxChars int) string {
	value = strings.ToValidUTF8(value, "")
	var b strings.Builder
	count := 0
	for _, r := range value {
		if r == '\r' {
			continue
		}
		if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f) {
			r = ' '
		}
		if maxChars <= 0 || count >= maxChars {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}
