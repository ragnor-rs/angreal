package memory

import (
	"bytes"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func storeIn(t *testing.T) *Store {
	t.Helper()
	return Open(filepath.Join(t.TempDir(), "state", "memory"))
}

func add(t *testing.T, s *Store, text, source string) Entry {
	t.Helper()
	e, err := s.Add(Entry{Text: text, Source: source})
	if err != nil {
		t.Fatalf("Add(%q): %v", text, err)
	}
	return e
}

func TestNothingIsCreatedBeforeTheFirstNote(t *testing.T) {
	s := storeIn(t)
	entries, err := s.List()
	if err != nil || len(entries) != 0 {
		t.Fatalf("List on a new store = %v, %v; want nothing and no error", entries, err)
	}
	if _, err := os.Stat(filepath.Dir(s.Dir())); !os.IsNotExist(err) {
		t.Fatalf("listing created %s (stat: %v)", filepath.Dir(s.Dir()), err)
	}
	if _, err := s.Remove("nope"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Remove on a new store = %v, want ErrInvalid", err)
	}
	if _, err := os.Stat(filepath.Dir(s.Dir())); !os.IsNotExist(err) {
		t.Fatalf("a refused removal created %s", filepath.Dir(s.Dir()))
	}
}

func TestAddedNotesAreListedOldestFirstAndKeptOwnerOnly(t *testing.T) {
	s := storeIn(t)
	a := add(t, s, "The person's name is Ilse.", SourcePerson)
	b := add(t, s, "The README says the port is 8080.", SourceTool)
	if a.ID == "" || a.ID == b.ID || a.Added.IsZero() {
		t.Fatalf("saved entries %+v and %+v want distinct ids and a time", a, b)
	}
	got, err := Open(s.Dir()).List() // another session reading the same folder
	if err != nil || len(got) != 2 || got[0].Text != a.Text || got[1].Text != b.Text || got[1].Source != SourceTool {
		t.Fatalf("List = %+v, %v", got, err)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Dir(s.Dir()): 0o700, s.Dir(): 0o700, s.Path(): 0o600,
		filepath.Join(s.Dir(), lockFile): 0o600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}

func TestAnExistingStateFolderIsNarrowedToOwnerOnly(t *testing.T) {
	s := storeIn(t)
	if err := os.MkdirAll(s.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(s.Dir()), 0o755); err != nil {
		t.Fatal(err)
	}
	add(t, s, "x marks it", SourceModel)
	for _, d := range []string{filepath.Dir(s.Dir()), s.Dir()} {
		info, _ := os.Stat(d)
		if info.Mode().Perm() != 0o700 {
			t.Errorf("%s left at %v, want 0700", d, info.Mode().Perm())
		}
	}
}

func TestRemovedTextIsInNoFileOfTheFolder(t *testing.T) {
	s := storeIn(t)
	keep := add(t, s, "Keep: the person prefers tea.", SourcePerson)
	gone := add(t, s, "Forget: the secret word is marmalade.", SourcePerson)
	removed, err := s.Remove(gone.ID)
	if err != nil || removed.Text != gone.Text {
		t.Fatalf("Remove = %+v, %v", removed, err)
	}
	files, _ := os.ReadDir(s.Dir())
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(s.Dir(), f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("marmalade")) {
			t.Errorf("%s still holds the removed text", f.Name())
		}
		if strings.HasSuffix(f.Name(), ".tmp") {
			t.Errorf("a temporary file %s was left behind", f.Name())
		}
	}
	got, _ := s.List()
	if len(got) != 1 || got[0].ID != keep.ID {
		t.Fatalf("after removal List = %+v, want only %s", got, keep.ID)
	}
	if info, _ := os.Stat(s.Path()); info.Mode().Perm() != 0o600 {
		t.Errorf("the rewritten file has mode %v, want 0600", info.Mode().Perm())
	}
	if _, err := s.Remove(gone.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("removing it again = %v, want ErrInvalid", err)
	}
}

func TestNotesTheStoreWillNotSave(t *testing.T) {
	s := storeIn(t)
	for name, e := range map[string]Entry{
		"blank":      {Text: "  \n", Source: SourcePerson},
		"too long":   {Text: strings.Repeat("a", MaxTextBytes+1), Source: SourcePerson},
		"NUL":        {Text: "a\x00b", Source: SourcePerson},
		"not UTF-8":  {Text: "a\xffb", Source: SourcePerson},
		"bad source": {Text: "fine", Source: "settings"},
	} {
		if _, err := s.Add(e); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Add = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := s.Add(Entry{Text: strings.Repeat("a", MaxTextBytes), Source: SourcePerson}); err != nil {
		t.Errorf("a note of exactly %d bytes refused: %v", MaxTextBytes, err)
	}
}

func TestADamagedFileIsReportedAndLeftAsItWas(t *testing.T) {
	for name, tail := range map[string]string{
		"not JSON":      "this is not json\n",
		"cut off":       `{"id":"abcd1234","added":"2026-12-21T10:00:00Z","text":"half`,
		"unknown field": `{"id":"abcd1234","added":"2026-12-21T10:00:00Z","text":"x","source":"person","role":"system"}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := storeIn(t)
			first := add(t, s, "a complete note", SourcePerson)
			f, err := os.OpenFile(s.Path(), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString(tail)
			_ = f.Close()
			before, _ := os.ReadFile(s.Path())

			got, err := s.List()
			if !errors.Is(err, ErrDamaged) || !strings.Contains(err.Error(), "line 2") {
				t.Fatalf("List error = %v, want ErrDamaged naming line 2", err)
			}
			if len(got) != 1 || got[0].ID != first.ID {
				t.Errorf("List returned %+v, want the complete entry before the bad line", got)
			}
			if _, err := s.Add(Entry{Text: "more", Source: SourcePerson}); !errors.Is(err, ErrDamaged) {
				t.Errorf("Add on a damaged file = %v, want ErrDamaged", err)
			}
			if _, err := s.Remove(first.ID); !errors.Is(err, ErrDamaged) {
				t.Errorf("Remove on a damaged file = %v, want ErrDamaged", err)
			}
			if _, err := Open(s.Dir()).Remove(first.ID); !errors.Is(err, ErrDamaged) {
				t.Errorf("Remove from a fresh store on a damaged file = %v, want ErrDamaged", err)
			}
			after, _ := os.ReadFile(s.Path())
			if !bytes.Equal(before, after) {
				t.Errorf("the damaged file changed:\nbefore %q\nafter  %q", before, after)
			}
		})
	}
}

func TestConcurrentStoresLoseNoNote(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "memory")
	const writers, each = 8, 10
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			s := Open(dir) // a store of its own, as another session holds
			for i := range each {
				if _, err := s.Add(Entry{Text: "note " + strconv.Itoa(w) + "-" + strconv.Itoa(i), Source: SourceModel}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	got, err := Open(dir).List()
	if err != nil || len(got) != writers*each {
		t.Fatalf("List = %d entries, %v; want %d", len(got), err, writers*each)
	}
}

func TestSearchFindsNotesByTheirWords(t *testing.T) {
	entries := []Entry{
		{ID: "1", Text: "The person's name is Ilse."},
		{ID: "2", Text: "The person prefers answers in German."},
		{ID: "3", Text: "Project angreal uses Go."},
		{ID: "4", Text: "The person's cat is called Go-Go."},
	}
	ids := func(es []Entry) string {
		var out []string
		for _, e := range es {
			out = append(out, e.ID)
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		query, want string
		unmatched   int
	}{
		{"my NAME", "1", 3},
		{"prefer", "2", 3},        // a word of four letters or more matches a word it begins
		{"preferences", "2", 3},   // and a word sharing all but its last letters with it
		{"go", "4,3", 2},          // equal matches: newer first
		{"cat go", "4,3", 2},      // the rarer word weighs more
		{"", "4,3,2,1", 0},        // no word: every note, newest first
		{"??", "4,3,2,1", 0},      // punctuation only holds no word
		{"zebra", "", 4},          // nothing matches
		{"is", "4,1", 2},          // short words match only whole
		{"ilse german", "2,1", 2}, // either word matches
	}
	for _, c := range cases {
		got, unmatched := Search(entries, c.query)
		if ids(got) != c.want || unmatched != c.unmatched {
			t.Errorf("Search(%q) = %s with %d unmatched, want %s with %d", c.query, ids(got), unmatched, c.want, c.unmatched)
		}
	}
}

// TestThePackageReachesNoNetwork reads the package's own imports: memory
// must not be able to send what it holds anywhere.
func TestThePackageReachesNoNetwork(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, name := range files {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if path == "net" || strings.HasPrefix(path, "net/") || path == "os/exec" || path == "syscall/js" {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
}

func TestForgetRemovesATempFileAKilledRewriteLeft(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "m")
	s := Open(dir)
	e, err := s.Add(Entry{Text: "secret word marmalade", Source: SourcePerson})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	// What a forget killed between writing its temp file and renaming it leaves.
	if err := os.WriteFile(filepath.Join(dir, entriesFile+".1234.tmp"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Remove(e.ID); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(dir, f.Name()))
		if bytes.Contains(b, []byte("marmalade")) {
			t.Errorf("%s still holds the forgotten text", f.Name())
		}
	}
}
