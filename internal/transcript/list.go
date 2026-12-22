package transcript

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Summary describes one file in the transcript folder.
type Summary struct {
	ID   string
	Path string
	// Started is the session's start; zero where the file could not be read.
	Started  time.Time
	Model    string
	Opening  string
	Messages int
	// SummaryTurns is how many turns the summary a compaction left stands
	// for; 0 for a session never compacted.
	SummaryTurns int
	// Problem is the transcript's first damaged entry, where it has one.
	Problem *Problem
	// Err is why the file could not be read as a transcript at all.
	Err error

	// sortTime is Started, or the file's modification time without one.
	sortTime time.Time
}

// List reads every file in dir, newest session first. It only reads: a
// folder that does not exist gives an empty list and is not created. A file
// that is not a readable transcript is listed with Err set, never left out.
func List(dir string) ([]Summary, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Summary
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		sum := Summary{ID: strings.TrimSuffix(e.Name(), ".jsonl"), Path: path}
		if info, err := e.Info(); err == nil {
			sum.sortTime = info.ModTime()
		}
		s, err := Load(path)
		if err != nil {
			sum.Err = err
			out = append(out, sum)
			continue
		}
		sum.Started, sum.Model, sum.Opening = s.Header.Started, s.RecordedModel(), s.Opening()
		sum.Messages, sum.SummaryTurns, sum.Problem = len(s.Messages)-s.Unanswered, s.SummaryTurns, s.Problem
		if !s.Header.Started.IsZero() {
			sum.sortTime = s.Header.Started
		}
		out = append(out, sum)
	}
	slices.SortStableFunc(out, func(a, b Summary) int {
		if c := b.sortTime.Compare(a.sortTime); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
	return out, nil
}

// Resolve turns what the person gave `angreal resume` into a file: an
// argument with a path separator or ending in .jsonl is a location, taken as
// given; anything else is a session id in dir.
func Resolve(dir, arg string) (string, error) {
	if strings.ContainsRune(arg, filepath.Separator) || strings.ContainsRune(arg, '/') || strings.HasSuffix(arg, ".jsonl") {
		return arg, nil
	}
	switch {
	case arg == "":
		return "", errors.New("no session id given")
	case strings.HasPrefix(arg, "."):
		return "", errors.New("a session id does not start with a dot")
	}
	return filepath.Join(dir, arg+".jsonl"), nil
}
