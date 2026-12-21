package transcript

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
)

func session(t *testing.T, dir string, at time.Time, first string) string {
	t.Helper()
	w, err := Open(dir, Header{Model: "m", Started: at})
	if err != nil {
		t.Fatal(err)
	}
	w.Message(llm.Message{Role: llm.RoleUser, Content: first})
	_ = w.Close()
	return w.Path()
}

func TestListIsNewestFirst(t *testing.T) {
	dir := t.TempDir()
	session(t, dir, started.Add(-2*time.Hour), "oldest")
	session(t, dir, started, "newest")
	session(t, dir, started.Add(-time.Hour), "middle")

	got, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, s := range got {
		order = append(order, s.Opening)
	}
	if strings.Join(order, " ") != "newest middle oldest" {
		t.Errorf("order = %v", order)
	}
	if s := got[0]; s.Model != "m" || !s.Started.Equal(started) || s.Messages != 1 || s.ID == "" || s.Err != nil {
		t.Errorf("summary = %+v", s)
	}
}

func TestListShowsWhatItCannotReadRatherThanFailing(t *testing.T) {
	dir := t.TempDir()
	good := session(t, dir, started, "fine")
	write(t, filepath.Join(dir, "notes.txt"), "not a transcript\n")
	damaged := session(t, dir, started.Add(-time.Hour), "partly")
	f, err := os.OpenFile(damaged, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{broken\n")
	_ = f.Close()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := List(dir)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	byID := map[string]Summary{}
	for _, s := range got {
		byID[s.ID] = s
	}
	if len(got) != 4 {
		t.Fatalf("listed %d files, want 4: %+v", len(got), got)
	}
	if byID["notes.txt"].Err == nil || byID["pipe"].Err == nil {
		t.Errorf("unreadable files not marked: %+v / %+v", byID["notes.txt"], byID["pipe"])
	}
	if d := byID[strings.TrimSuffix(filepath.Base(damaged), ".jsonl")]; d.Problem == nil || d.Problem.Line != 3 {
		t.Errorf("damaged transcript = %+v", d)
	}
	if g := byID[strings.TrimSuffix(filepath.Base(good), ".jsonl")]; g.Err != nil || g.Problem != nil {
		t.Errorf("good transcript = %+v", g)
	}
}

func TestListingChangesNothing(t *testing.T) {
	dir := t.TempDir()
	path := session(t, dir, started, "keep me")
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	fileBefore, _ := os.Stat(path)
	dirBefore, _ := os.Stat(dir)

	if _, err := List(dir); err != nil {
		t.Fatal(err)
	}

	after, _ := os.ReadFile(path)
	fileAfter, _ := os.Stat(path)
	dirAfter, _ := os.Stat(dir)
	entries, _ := os.ReadDir(dir)
	if !bytes.Equal(before, after) || fileBefore.Mode() != fileAfter.Mode() || !fileBefore.ModTime().Equal(fileAfter.ModTime()) ||
		dirBefore.Mode() != dirAfter.Mode() || len(entries) != 1 {
		t.Errorf("List changed something: file mode %v→%v, mtime %v→%v, folder mode %v→%v, %d entries",
			fileBefore.Mode(), fileAfter.Mode(), fileBefore.ModTime(), fileAfter.ModTime(), dirBefore.Mode(), dirAfter.Mode(), len(entries))
	}

	missing := filepath.Join(t.TempDir(), "transcripts")
	got, err := List(missing)
	if err != nil || len(got) != 0 {
		t.Errorf("missing folder: %v, %v", got, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("List created the missing folder (stat: %v)", err)
	}
}

func TestResolve(t *testing.T) {
	dir := "/state/transcripts"
	for arg, want := range map[string]string{
		"20261221T153000Z-1-abcd": "/state/transcripts/20261221T153000Z-1-abcd.jsonl",
		"./x.jsonl":               "./x.jsonl",
		"/tmp/y":                  "/tmp/y",
		"z.jsonl":                 "z.jsonl",
		"../elsewhere/s.jsonl":    "../elsewhere/s.jsonl",
	} {
		if got, err := Resolve(dir, arg); err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", arg, got, err, want)
		}
	}
	for _, arg := range []string{"", ".hidden", ".."} {
		if got, err := Resolve(dir, arg); err == nil {
			t.Errorf("Resolve(%q) = %q, want an error", arg, got)
		}
	}
}
