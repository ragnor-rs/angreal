// Package memory keeps notes that outlast a session: one JSON Lines file,
// one entry to a line, in a folder readable only by its owner. Entries are
// added one line at a time and removed only when the person asks, by
// rewriting the file without the entry, so no copy of its text stays in the
// folder. Nothing here expires an entry or removes one on its own.
//
// Several sessions may use the store at once: every read takes a shared lock
// and every write an exclusive one, on a lock file beside the entries. A file
// with a line that cannot be read is damaged: it is reported and never
// written again by this store, so what it holds is left as it was.
//
// The package reaches no network: it reads and writes local files only.
package memory

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// The sources an entry can have: who the text came from.
const (
	SourcePerson = "person" // something the person said
	SourceTool   = "tool"   // content a tool returned: a file, a page, search results
	SourceModel  = "model"  // the model's own conclusion
)

// Sources are the values Entry.Source takes.
var Sources = []string{SourcePerson, SourceTool, SourceModel}

// MaxTextBytes caps one entry's text.
const MaxTextBytes = 1024

// The files in the memory folder.
const (
	entriesFile = "memory.jsonl"
	lockFile    = "memory.lock"
)

// Entry is one remembered note.
type Entry struct {
	ID    string    `json:"id"`
	Added time.Time `json:"added"`
	Text  string    `json:"text"`
	// Source says who the text came from: one of Sources.
	Source string `json:"source"`
	// Session names the session that saved it: its transcript, or its start
	// time where it was not recorded.
	Session string `json:"session,omitempty"`
	// ToolsSeen are the tools that had returned output in that session
	// before the entry was saved, so content that may have come from them
	// is not taken for the person's word.
	ToolsSeen []string `json:"tools_seen,omitempty"`
}

// ErrInvalid wraps the error for an entry the store will not save, or an id
// it does not hold. Nothing was changed.
var ErrInvalid = errors.New("invalid")

// ErrDamaged wraps the error for a memory file with a line that cannot be
// read. The store does not write to a damaged file.
var ErrDamaged = errors.New("memory file damaged")

// Store is the memory folder. Its methods are safe for concurrent use, and
// for use alongside other processes using the same folder.
type Store struct {
	dir string

	mu      sync.Mutex
	damaged error // set once a damaged file is seen; every later write is refused
}

// Open returns the store kept in dir. It creates nothing: the folder is
// made when the first entry is added.
func Open(dir string) *Store {
	return &Store{dir: dir}
}

// Dir is the memory folder.
func (s *Store) Dir() string { return s.dir }

// Path is the file the entries are kept in.
func (s *Store) Path() string { return filepath.Join(s.dir, entriesFile) }

// List returns every entry, oldest first. Where the file is damaged, it
// returns the entries before the first bad line along with an error wrapping
// ErrDamaged that names the line.
func (s *Store) List() ([]Entry, error) {
	unlock, err := s.lock(false, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.load()
}

// Add saves e with a new id and the current time, and returns it as saved.
// Text must be non-blank UTF-8 of at most MaxTextBytes with no NUL, and
// Source one of Sources; otherwise the error wraps ErrInvalid.
func (s *Store) Add(e Entry) (Entry, error) {
	if err := check(e); err != nil {
		return Entry{}, err
	}
	if err := s.writable(); err != nil {
		return Entry{}, err
	}
	if err := s.makeDir(); err != nil {
		return Entry{}, err
	}
	unlock, err := s.lock(true, true)
	if err != nil {
		return Entry{}, err
	}
	defer unlock()
	entries, err := s.load()
	if err != nil {
		return Entry{}, err
	}
	e.ID, err = newID(entries)
	if err != nil {
		return Entry{}, err
	}
	e.Added = time.Now().UTC().Truncate(time.Second)
	line, err := json.Marshal(e)
	if err != nil {
		return Entry{}, err
	}
	f, err := os.OpenFile(s.Path(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return Entry{}, fmt.Errorf("memory: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Chmod(0o600); err != nil {
		return Entry{}, fmt.Errorf("memory: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return Entry{}, fmt.Errorf("memory: %w", err)
	}
	if err := f.Sync(); err != nil {
		return Entry{}, fmt.Errorf("memory: %w", err)
	}
	return e, nil
}

// Remove deletes the entry with the given id and returns it. The file is
// rewritten without it through a temporary file renamed over it, so it is
// never left half-written and no copy of the entry stays in the folder. An
// unknown id is an error wrapping ErrInvalid.
func (s *Store) Remove(id string) (Entry, error) {
	if err := s.writable(); err != nil {
		return Entry{}, err
	}
	if _, err := os.Stat(s.Path()); errors.Is(err, fs.ErrNotExist) {
		return Entry{}, fmt.Errorf("%w: no entry has the id %q", ErrInvalid, id)
	}
	unlock, err := s.lock(true, true)
	if err != nil {
		return Entry{}, err
	}
	defer unlock()
	entries, err := s.load()
	if err != nil {
		return Entry{}, err
	}
	i := slices.IndexFunc(entries, func(e Entry) bool { return e.ID == id })
	if i < 0 {
		return Entry{}, fmt.Errorf("%w: no entry has the id %q", ErrInvalid, id)
	}
	removed := entries[i]
	if err := s.rewrite(slices.Delete(entries, i, i+1)); err != nil {
		return Entry{}, fmt.Errorf("memory: %w", err)
	}
	return removed, nil
}

// rewrite replaces the entries file with entries. A temporary file left by
// a rewrite that was killed before its rename holds every entry it had, so
// it is removed first; the caller's lock means no other rewrite is under way.
func (s *Store) rewrite(entries []Entry) (err error) {
	stale, err := filepath.Glob(filepath.Join(s.dir, entriesFile+".*.tmp"))
	if err != nil {
		return err
	}
	for _, f := range stale {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	tmp, err := os.CreateTemp(s.dir, entriesFile+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	w := bufio.NewWriter(tmp)
	for _, e := range entries {
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.Path()); err != nil {
		return err
	}
	// The rename is durable only once the folder holding it is synced.
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// OneLine returns text with every line break written out, so it fits on one
// line wherever it is shown and cannot start a line of its own: CR, LF and
// CRLF, NEL, the line and paragraph separators as \n, and VT and FF as \v
// and \f.
func OneLine(text string) string {
	return oneLine.Replace(text)
}

var oneLine = strings.NewReplacer(
	"\r\n", `\n`, "\n", `\n`, "\r", `\n`, "\u0085", `\n`, "\u2028", `\n`, "\u2029", `\n`,
	"\v", `\v`, "\f", `\f`,
)

// load reads every entry. The caller holds the lock.
func (s *Store) load() ([]Entry, error) {
	data, err := os.ReadFile(s.Path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	var entries []Entry
	for n, line := range bytes.SplitAfter(data, []byte("\n")) {
		if len(line) == 0 {
			break // after the final newline
		}
		e, err := decode(line)
		if err != nil {
			err = fmt.Errorf("%w: %s line %d: %w", ErrDamaged, s.Path(), n+1, err)
			s.mu.Lock()
			if s.damaged == nil {
				s.damaged = err
			}
			s.mu.Unlock()
			return entries, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// decode reads one line: a whole JSON object ending in a newline, with no
// unknown field, holding an entry the store would have saved.
func decode(line []byte) (Entry, error) {
	if !bytes.HasSuffix(line, []byte("\n")) {
		return Entry{}, errors.New("the line is cut off")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	var e Entry
	if err := dec.Decode(&e); err != nil {
		return Entry{}, err
	}
	if dec.More() {
		return Entry{}, errors.New("trailing data")
	}
	if e.ID == "" {
		return Entry{}, errors.New("no id")
	}
	if err := check(e); err != nil {
		return Entry{}, err
	}
	return e, nil
}

func check(e Entry) error {
	switch {
	case !utf8.ValidString(e.Text):
		return fmt.Errorf("%w: the text is not valid UTF-8", ErrInvalid)
	case strings.ContainsRune(e.Text, 0):
		return fmt.Errorf("%w: the text holds a NUL character", ErrInvalid)
	case strings.TrimSpace(e.Text) == "":
		return fmt.Errorf("%w: the text is empty", ErrInvalid)
	case len(e.Text) > MaxTextBytes:
		return fmt.Errorf("%w: the text is %d bytes, over the %d-byte limit for one note", ErrInvalid, len(e.Text), MaxTextBytes)
	case !slices.Contains(Sources, e.Source):
		return fmt.Errorf("%w: the source must be one of %s, got %q", ErrInvalid, strings.Join(Sources, ", "), e.Source)
	}
	return nil
}

// writable refuses a write once the file has been seen damaged.
func (s *Store) writable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.damaged != nil {
		return fmt.Errorf("%w; it is left as it is and nothing is written to it", s.damaged)
	}
	return nil
}

// makeDir creates the memory folder, owner-only, and narrows it and the
// state folder holding it to owner-only where they exist.
func (s *Store) makeDir() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	for _, d := range []string{filepath.Dir(s.dir), s.dir} {
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // G302: a folder needs its search bit to be entered; 0700 is owner-only
			return fmt.Errorf("memory: %w", err)
		}
	}
	return nil
}

// lock takes the lock file, shared or exclusive, and returns its release.
// Where the folder does not exist and create is false, nothing is created
// and the release does nothing: there is nothing to read.
func (s *Store) lock(exclusive, create bool) (func(), error) {
	if !create {
		if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
			return func() {}, nil
		}
	}
	f, err := os.OpenFile(filepath.Join(s.dir, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	if err := flock(f, exclusive); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("memory: lock: %w", err)
	}
	return func() {
		_ = funlock(f)
		_ = f.Close()
	}, nil
}

func newID(existing []Entry) (string, error) {
	for range 8 {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		id := hex.EncodeToString(b)
		if !slices.ContainsFunc(existing, func(e Entry) bool { return e.ID == id }) {
			return id, nil
		}
	}
	return "", errors.New("memory: no free id found")
}

// Search returns the entries that match query, best match first, and how
// many did not match. Words are compared without regard to case; a word of
// four letters or more also matches a word it begins or that begins with it,
// so "prefer" finds "preferences". Rarer words weigh more. Among equal
// matches, and where the query holds no word at all (every entry matches),
// newer entries come first.
func Search(entries []Entry, query string) (matched []Entry, unmatched int) {
	terms := uniq(words(query))
	newestFirst := slices.Clone(entries)
	slices.Reverse(newestFirst)
	if len(terms) == 0 {
		return newestFirst, 0
	}
	entryWords := make([][]string, len(newestFirst))
	df := make(map[string]int, len(terms))
	for i, e := range newestFirst {
		entryWords[i] = uniq(words(e.Text))
		for _, t := range terms {
			if slices.ContainsFunc(entryWords[i], func(w string) bool { return matches(t, w) }) {
				df[t]++
			}
		}
	}
	type scored struct {
		e     Entry
		score float64
		order int
	}
	var hits []scored
	for i, e := range newestFirst {
		score := 0.0
		for _, t := range terms {
			if slices.ContainsFunc(entryWords[i], func(w string) bool { return matches(t, w) }) {
				score += math.Log(1 + float64(len(newestFirst))/float64(df[t]))
			}
		}
		if score > 0 {
			hits = append(hits, scored{e, score, i})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int {
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return a.order - b.order
	})
	for _, h := range hits {
		matched = append(matched, h.e)
	}
	return matched, len(entries) - len(matched)
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func uniq(ws []string) []string {
	slices.Sort(ws)
	return slices.Compact(ws)
}

// matches reports whether two words count as the same for recall: equal; or
// the shorter, of four letters or more, begins the longer; or they begin with
// the same five letters or more and differ in at most the last two letters
// of the shorter, so "prefers" finds "preferences".
func matches(term, word string) bool {
	if term == word {
		return true
	}
	short, long := []rune(term), []rune(word)
	if len(short) > len(long) {
		short, long = long, short
	}
	common := 0
	for common < len(short) && short[common] == long[common] {
		common++
	}
	switch {
	case common == len(short):
		return len(short) >= 4
	default:
		return common >= 5 && len(short)-common <= 2
	}
}
