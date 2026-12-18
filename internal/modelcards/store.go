package modelcards

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Dir is shared across Spaces. Keys are deliberately outside the cache,
// separate from the worker/API-key catalogs and machine synchronization.
type Store struct {
	Dir          string
	KeyDir       string
	ChooseLinks  LinkChooser
	LinkRevision int64
	// A provider catalog can change between maintenance and the next selection.
	RedirectCurrent func(Route) bool
	client          *http.Client
	clock           func() time.Time
}

func (s Store) now() time.Time {
	if s.clock != nil {
		return s.clock().UTC()
	}
	return time.Now().UTC()
}

var ErrBusy = errors.New("model card refresh already in progress")

// Selection never takes this lock. Concurrent settings windows must not
// spend the same reserved API budget or write over one another.
func (s Store) acquire() (func(), error) {
	return acquireFile(filepath.Join(s.Dir, ".lock"))
}

func acquireFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
func (s Store) Running() bool {
	f, err := os.Open(filepath.Join(s.Dir, ".lock"))
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

func writePrivate(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

const maxCache = 16 << 20

var errInvalid = errors.New("invalid model card cache")

func (s Store) file() string { return filepath.Join(s.Dir, "cards.json") }

func (s Store) Load() (*Database, error) {
	return s.loadCache()
}

func (s Store) loadCache() (*Database, error) {
	f, err := os.Open(s.file())
	if errors.Is(err, os.ErrNotExist) {
		return newDatabase(), nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCache+1))
	if err != nil {
		return nil, err
	}
	var d Database
	if len(raw) > maxCache || json.Unmarshal(raw, &d) != nil || d.Version != 1 || d.Refs == nil || d.Benchmarks == nil || d.Intelligence == nil || d.States == nil {
		return nil, errInvalid
	}
	now := s.now()
	for i, r := range d.Active {
		if r.Redirect != "" && (!now.Before(r.RedirectUntil) || s.RedirectCurrent != nil && !s.RedirectCurrent(r)) {
			d.Active[i].Redirect = ""
			d.Active[i].RedirectUntil = time.Time{}
		}
	}
	// Legacy overrides and built-ins have no JEV decision. Discard only
	// their cached scores, preserving direct results and request accounting.
	for _, entries := range []map[string]ratingEntry{d.Benchmarks, d.Intelligence} {
		for id, e := range entries {
			if e.Lookup != "" && (!e.JEV || !validSlug(e.Lookup) || normalizeID(e.Lookup) != e.Lookup) {
				delete(entries, id)
			}
		}
	}
	return &d, nil
}

// Writers hold the cache lock. Preserve a damaged snapshot so that a later
// refresh or key removal can proceed without blocking selection.
func (s Store) loadForUpdate() (*Database, error) {
	d, err := s.loadCache()
	if !errors.Is(err, errInvalid) {
		return d, err
	}
	if err := os.Rename(s.file(), s.file()+".invalid"); err != nil {
		return nil, err
	}
	return newDatabase(), nil
}

func (s Store) save(d *Database) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if len(raw) > maxCache {
		return errors.New("model card cache exceeds size limit")
	}
	return writePrivate(s.file(), raw)
}

func (s Store) keyFile(source string) string { return filepath.Join(s.KeyDir, source+".key") }
func (s Store) configured(source string) bool {
	if source == ModelsDev {
		return true
	}
	st, err := os.Lstat(s.keyFile(source))
	return err == nil && st.Mode().IsRegular() && st.Size() > 0 && st.Mode().Perm()&0077 == 0
}
func (s Store) SetKey(source, key string) error {
	if source != Bench && source != AA {
		return errors.New("expected source benchlm or aa")
	}
	if len(key) > 4096 || strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) != -1 {
		return errors.New("invalid API key format")
	}
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	d, err := s.loadForUpdate()
	if err != nil {
		return err
	}
	if key == "" {
		if err = os.Remove(s.keyFile(source)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if source == Bench {
			clear(d.Benchmarks)
		} else {
			clear(d.Intelligence)
		}
	} else if err = writePrivate(s.keyFile(source), []byte(key)); err != nil {
		return err
	}
	// Don't let a cached authentication failure delay a new key, or let
	// replacing a key erase the shared account's usage counter.
	if st := d.States[source]; st != nil {
		if st.Error != errLimit.Error() {
			st.Error = ""
			st.Failures = 0
			st.RetryAt = time.Time{}
		}
		if key == "" {
			st.LastSuccess = time.Time{}
		}
	}
	return s.save(d)
}

type Report struct {
	Enabled int            `json:"enabled_models"`
	Running bool           `json:"running"`
	Sources []SourceReport `json:"sources"`
}
type SourceReport struct {
	ID          string `json:"id"`
	Configured  bool   `json:"configured"`
	Full        int    `json:"full"`
	Partial     int    `json:"partial"`
	Missing     int    `json:"missing"`
	Pending     int    `json:"pending"`
	LastSuccess string `json:"last_success,omitempty"`
	NextCheck   string `json:"next_check,omitempty"`
	Error       string `json:"error,omitempty"`
	Used        int    `json:"used,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	ResetAt     string `json:"reset_at,omitempty"`
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (db *Database) ratings(source string) map[string]ratingEntry {
	if source == Bench {
		return db.Benchmarks
	}
	return db.Intelligence
}

func (s Store) Status() Report {
	now := s.now()
	d, err := s.Load()
	if err != nil {
		d = newDatabase()
	}
	rep := Report{Enabled: len(d.Active), Running: s.Running()}
	for _, source := range sources {
		row := SourceReport{ID: source, Configured: s.configured(source)}
		var next time.Time
		add := func(c completeness, checked time.Time) {
			if !checked.IsZero() && !fresh(checked, now) {
				c = pending
			}
			switch c {
			case pending:
				row.Pending++
			case missing:
				row.Missing++
			case incomplete:
				row.Partial++
			case full:
				row.Full++
			}
			at := c.due(checked)
			if at.Before(now) {
				at = now
			}
			if next.IsZero() || at.Before(next) {
				next = at
			}
		}
		if source == ModelsDev {
			for _, route := range d.Active {
				key := d.referenceKey(route)
				if link, ok := d.Links[linkKey(route)]; ok && d.canLink(route) && !link.Next.IsZero() && (next.IsZero() || link.Next.Before(next)) {
					next = link.Next
				}
				ref := d.Refs[key]
				if key == "" {
					row.Missing++
					continue
				}
				add(ref.coverage(), ref.Checked)
			}
		} else {
			for id, t := range d.targets(source, now) {
				e := d.ratings(source)[id]
				c := e.coverage(source, t.Levels)
				if !e.MatchNext.IsZero() && (next.IsZero() || e.MatchNext.Before(next)) {
					next = e.MatchNext
				}
				if e.needsEffortUpdate(source, t.Levels) && (next.IsZero() || now.Before(next)) {
					next = now
				}
				if newLevels(e.Levels, t.Levels) {
					c = pending
				}
				add(c, e.Checked)
			}
		}
		if st := d.States[source]; st != nil {
			row.Error = st.Error
			row.LastSuccess = stamp(st.LastSuccess)
			if !next.IsZero() && st.RetryAt.After(next) && !(row.Pending > 0 && st.Error == errReserve.Error()) {
				next = st.RetryAt
			}
			if st.Reset.After(now) {
				row.Used = st.Used
				row.Limit = st.Limit
				row.ResetAt = stamp(st.Reset)
				if st.RetryAt.IsZero() && !next.IsZero() && st.Limit > 0 && st.Used*10 >= st.Limit*8 && row.Pending == 0 {
					check := balanceCheck(source, st.Reset, now)
					if check.After(next) {
						next = check
					}
				}
			}
		}
		if row.Configured {
			row.NextCheck = stamp(next)
		}
		if err != nil {
			row.Error = errInvalid.Error()
		}
		rep.Sources = append(rep.Sources, row)
	}
	return rep
}
