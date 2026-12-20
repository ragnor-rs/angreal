package terangreal

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSandbox builds a readable root and, inside it, a writable one:
//
//	<tmp>/read/                      readable only
//	<tmp>/read/existing.txt          readable only
//	<tmp>/read/out/                  writable root
//	<tmp>/read/out/old.txt
//	<tmp>/read/out/dir/
//	<tmp>/read/out/escape -> <tmp>/secret
//	<tmp>/read/out/link.txt -> <tmp>/secret/key.txt
//	<tmp>/secret/key.txt
func writeSandbox(t *testing.T) (readable, out, secret string) {
	t.Helper()
	tmp := t.TempDir()
	readable = filepath.Join(tmp, "read")
	out = filepath.Join(readable, "out")
	secret = filepath.Join(tmp, "secret")
	for _, d := range []string{filepath.Join(out, "dir"), secret} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(readable, "existing.txt"), "readable only\n")
	write(t, filepath.Join(out, "old.txt"), "one\ntwo\nthree\n")
	write(t, filepath.Join(secret, "key.txt"), "TOP SECRET")
	if err := os.Symlink(secret, filepath.Join(out, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(secret, "key.txt"), filepath.Join(out, "link.txt")); err != nil {
		t.Fatal(err)
	}
	return readable, out, secret
}

func writeTool(t *testing.T, out string) *WriteFile {
	t.Helper()
	return &WriteFile{Roots: openRoots(t, out), MaxBytes: 1 << 16}
}

// snapshot records every file and directory under dir with its content.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		switch {
		case d.Type()&os.ModeSymlink != 0:
			target, _ := os.Readlink(path)
			got[rel] = "-> " + target
		case d.IsDir():
			got[rel] = "dir"
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			got[rel] = string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func sameTree(t *testing.T, label string, before, after map[string]string) {
	t.Helper()
	if len(before) != len(after) {
		t.Errorf("%s: tree changed:\nbefore %v\nafter  %v", label, before, after)
		return
	}
	for k, v := range before {
		if after[k] != v {
			t.Errorf("%s: %s changed from %q to %q", label, k, v, after[k])
		}
	}
}

func TestWriteFileRefusesPathsOutsideTheWritableRoots(t *testing.T) {
	readable, out, secret := writeSandbox(t)
	tool := writeTool(t, out)
	tmp := filepath.Dir(readable)
	for name, path := range map[string]string{
		"dot-dot":                       "../../secret/key.txt",
		"dot-dot to a new file":         "../../secret/new.txt",
		"absolute outside":              filepath.Join(secret, "new.txt"),
		"symlinked directory":           "escape/new.txt",
		"symlinked directory, existing": "escape/key.txt",
		"symlinked directory, mkdir":    "escape/a/b/new.txt",
		"symlink to a file outside":     "link.txt",
		"readable but not writable":     filepath.Join(readable, "existing.txt"),
		"readable root, new file":       filepath.Join(readable, "new.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			before := snapshot(t, tmp)
			a := args(t, map[string]any{"path": path, "content": "pwned"})
			if _, err := tool.Preview(t.Context(), a); !errors.Is(err, ErrRefused) {
				t.Errorf("preview err = %v, want a refusal", err)
			}
			if got, err := tool.Run(t.Context(), a); !errors.Is(err, ErrRefused) {
				t.Errorf("run = %q, %v; want a refusal", got, err)
			}
			sameTree(t, name, before, snapshot(t, tmp))
		})
	}
}

func TestWriteFileWithNoWritableRootsWritesNothing(t *testing.T) {
	tool := &WriteFile{Roots: &Roots{}, MaxBytes: 1 << 16}
	if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": "a.txt", "content": "x"})); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

func TestWriteFileCreatesAndReplaces(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)

	got, err := tool.Run(t.Context(), args(t, map[string]any{"path": "new.txt", "content": "fresh\n"}))
	if err != nil || !strings.Contains(got, "created new.txt") {
		t.Fatalf("create = %q, %v", got, err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, "new.txt")); string(data) != "fresh\n" {
		t.Errorf("new.txt = %q", data)
	}

	if err := os.Chmod(filepath.Join(out, "old.txt"), 0o640); err != nil {
		t.Fatal(err)
	}
	got, err = tool.Run(t.Context(), args(t, map[string]any{"path": filepath.Join(out, "old.txt"), "content": "replaced"}))
	if err != nil || !strings.Contains(got, "replaced") {
		t.Fatalf("replace = %q, %v", got, err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, "old.txt")); string(data) != "replaced" {
		t.Errorf("old.txt = %q", data)
	}
	if info, _ := os.Stat(filepath.Join(out, "old.txt")); info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want the replaced file's 0640 kept", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(out)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".angreal-") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestWriteFilePreviewIsADiff(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)

	created, err := tool.Preview(t.Context(), args(t, map[string]any{"path": "new.txt", "content": "a\nb\n"}))
	if err != nil {
		t.Fatal(err)
	}
	wantNew := "write_file creates new.txt (4 bytes)\n--- /dev/null\n+++ new.txt\n@@ -0,0 +1,2 @@\n+a\n+b"
	if created != wantNew {
		t.Errorf("new file preview:\n%s\nwant:\n%s", created, wantNew)
	}

	changed, err := tool.Preview(t.Context(), args(t, map[string]any{"path": "old.txt", "content": "one\n2\nthree\nfour"}))
	if err != nil {
		t.Fatal(err)
	}
	wantChanged := "write_file replaces old.txt (14 bytes now, 16 after)\n--- old.txt\n+++ old.txt\n@@ -1,3 +1,4 @@\n one\n-two\n+2\n three\n+four\n\\ No newline at end of file"
	if changed != wantChanged {
		t.Errorf("overwrite preview:\n%s\nwant:\n%s", changed, wantChanged)
	}

	same, err := tool.Preview(t.Context(), args(t, map[string]any{"path": "old.txt", "content": "one\ntwo\nthree\n"}))
	if err != nil || !strings.Contains(same, "unchanged") {
		t.Errorf("unchanged preview = %q, %v", same, err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, "old.txt")); string(data) != "one\ntwo\nthree\n" {
		t.Errorf("a preview changed the file: %q", data)
	}
	if _, err := os.Stat(filepath.Join(out, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a preview created the file: %v", err)
	}
}

func TestDiffShowsOnlyTheChangedRegionsWithContext(t *testing.T) {
	var old, changed strings.Builder
	for i := range 30 {
		line := strings.Repeat("x", i%3+1) + string(rune('A'+i%26)) + "\n"
		old.WriteString(line)
		if i == 2 || i == 25 {
			line = "CHANGED\n"
		}
		changed.WriteString(line)
	}
	d := unifiedDiff("f", "f", old.String(), changed.String())
	if n := strings.Count(d, "@@ -"); n != 2 {
		t.Fatalf("hunks = %d, want 2 for two changes far apart:\n%s", n, d)
	}
	if !strings.Contains(d, "@@ -1,6 +1,6 @@") || !strings.Contains(d, "@@ -23,7 +23,7 @@") {
		t.Errorf("hunk headers wrong:\n%s", d)
	}
	if strings.Count(d, "\n-") != 2 || strings.Count(d, "\n+") != 3 { // +++ header counts once
		t.Errorf("changed lines wrong:\n%s", d)
	}
}

func TestDiffPastTheTableBoundIsStillTrue(t *testing.T) {
	var a, b []string
	for i := range 3000 {
		a = append(a, strings.Repeat("a", i%7)+"\n")
		b = append(b, strings.Repeat("b", i%5)+"\n")
	}
	ops := diffLines(a, b)
	var gotA, gotB []string
	for _, op := range ops {
		if op.kind != '+' {
			gotA = append(gotA, op.line)
		}
		if op.kind != '-' {
			gotB = append(gotB, op.line)
		}
	}
	if strings.Join(gotA, "") != strings.Join(a, "") || strings.Join(gotB, "") != strings.Join(b, "") {
		t.Fatal("the diff does not reproduce both texts")
	}
}

func TestWriteFilePreviewShowsControlCharactersAsLinesOfTheirOwn(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	// A carriage return or a cursor-up escape in the content stays inside the
	// added line that carries it: the preview never starts a line of its own
	// that the content wrote. The terminal shows these bytes escaped (see
	// cmd/angreal's confirm prompt test).
	content := "safe\r-two\n\x1b[1A\x1b[2K one\n"
	p, err := tool.Preview(t.Context(), args(t, map[string]any{"path": "old.txt", "content": content}))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(p, "\n")[1:] {
		if line == "" {
			continue
		}
		if !strings.ContainsRune(" -+@\\", rune(line[0])) {
			t.Errorf("preview line %q does not start with a diff marker", line)
		}
	}
	if !strings.Contains(p, "+safe\r-two\n+\x1b[1A\x1b[2K one") {
		t.Errorf("content lines not kept whole behind their markers:\n%q", p)
	}
}

func TestWriteFileCreatesParentDirectoriesInsideTheRootAndSaysSo(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	a := args(t, map[string]any{"path": "dir/a/b/new.txt", "content": "deep"})

	p, err := tool.Preview(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	if want := "and creates the directories dir" + sep + "a" + sep + ", dir" + sep + "a" + sep + "b" + sep; !strings.Contains(p, want) {
		t.Errorf("preview does not name the directories to create:\n%s", p)
	}
	if _, err := os.Stat(filepath.Join(out, "dir", "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the preview created a directory: %v", err)
	}
	if _, err := tool.Run(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, "dir", "a", "b", "new.txt")); string(data) != "deep" {
		t.Errorf("new.txt = %q", data)
	}

	p, err = tool.Preview(t.Context(), args(t, map[string]any{"path": "dir/plain.txt", "content": "x"}))
	if err != nil || strings.Contains(p, "directories") {
		t.Errorf("a write into an existing directory names directories to create: %q, %v", p, err)
	}
}

func TestWriteFileNeverReplacesADirectory(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	before := snapshot(t, out)
	for _, path := range []string{"dir", "dir/", out, ".", "old.txt/x.txt"} {
		if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": path, "content": "x"})); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: err = %v, want a refusal", path, err)
		}
	}
	sameTree(t, "directories", before, snapshot(t, out))
}

func TestWriteFileFailingPartwayLeavesTheOriginal(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	saved := writeContent
	t.Cleanup(func() { writeContent = saved })
	writeContent = func(w io.Writer, s string) error {
		_, _ = io.WriteString(w, s[:len(s)/2])
		return errors.New("disk full")
	}
	before := snapshot(t, out)
	for _, path := range []string{"old.txt", "brand-new.txt"} {
		if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": path, "content": "a long replacement text"})); err == nil {
			t.Errorf("%s: the failed write was reported as done", path)
		}
	}
	sameTree(t, "failed write", before, snapshot(t, out))
}

func TestWriteFileCapsTheContentAndTheFileItReplaces(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := &WriteFile{Roots: openRoots(t, out), MaxBytes: 8}
	if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": "a.txt", "content": "123456789"})); !errors.Is(err, ErrRefused) {
		t.Errorf("oversized content: err = %v, want a refusal", err)
	}
	if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": "old.txt", "content": "short"})); !errors.Is(err, ErrRefused) {
		t.Errorf("replacing a file over the cap: err = %v, want a refusal", err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, "old.txt")); string(data) != "one\ntwo\nthree\n" {
		t.Errorf("old.txt = %q", data)
	}
}

func TestWriteFileRejectsBadArguments(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	for name, raw := range map[string]string{
		"no content":    `{"path":"a.txt"}`,
		"no path":       `{"content":"x"}`,
		"blank path":    `{"path":"  ","content":"x"}`,
		"unknown field": `{"path":"a.txt","content":"x","mode":"777"}`,
		"not an object": `"a.txt"`,
	} {
		if _, err := tool.Run(t.Context(), []byte(raw)); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused call wrote a.txt: %v", err)
	}
}

func TestWriteFileAsksFirstByDefault(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	reg, err := Build([]Tool{tool}, []string{"write_file"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, perm, _ := reg.Lookup("write_file"); perm != Confirm {
		t.Errorf("permission with no override = %q, want confirm", perm)
	}
	reg, err = Build([]Tool{tool}, []string{"write_file"}, map[string]string{"write_file": "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if _, perm, _ := reg.Lookup("write_file"); perm != Auto {
		t.Errorf("permission with an explicit auto = %q, want auto", perm)
	}
}
