package terangreal

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileRefusesAPathThatCouldFakeLinesOfTheDiff(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	before := snapshot(t, out)
	for _, path := range []string{
		"notes.txt (4 bytes)\n--- /dev/null\n+++ notes.txt\n@@ -0,0 +1,1 @@\n+hello\nx/../old.txt",
		"a\rb.txt",
		"a\x1b[1Ab.txt",
		"a\u2028b.txt",
		"a\u202eb.txt",
		"a\u0085b.txt",
	} {
		a := args(t, map[string]any{"path": path, "content": "x"})
		if p, err := tool.Preview(t.Context(), a); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: preview = %q, %v; want a refusal", path, p, err)
		}
		if _, err := tool.Run(t.Context(), a); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: run err = %v, want a refusal", path, err)
		}
	}
	sameTree(t, "unprintable paths", before, snapshot(t, out))
}

func TestWriteFilePreviewNamesTheCleanedPath(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	p, err := tool.Preview(t.Context(), args(t, map[string]any{"path": "dir/../old.txt", "content": "x"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p, "dir/..") || !strings.Contains(p, "--- old.txt\n+++ old.txt") {
		t.Errorf("preview does not name the file written:\n%s", p)
	}
}

func TestWriteFileRefusesAWriteWhoseTargetChangedAfterTheDiff(t *testing.T) {
	for name, c := range map[string]struct {
		path   string
		change func(out string)
	}{
		"edited":  {"old.txt", func(out string) { write(t, filepath.Join(out, "old.txt"), "edited meanwhile\n") }},
		"created": {"new.txt", func(out string) { write(t, filepath.Join(out, "new.txt"), "appeared meanwhile\n") }},
	} {
		t.Run(name, func(t *testing.T) {
			_, out, _ := writeSandbox(t)
			tool := writeTool(t, out)
			a := args(t, map[string]any{"path": c.path, "content": "approved\n"})
			if _, err := tool.Preview(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			c.change(out)
			before := snapshot(t, out)
			if _, err := tool.Run(t.Context(), a); !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want a refusal", err)
			}
			sameTree(t, name, before, snapshot(t, out))
		})
	}

	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	a := args(t, map[string]any{"path": "old.txt", "content": "approved\n"})
	if _, err := tool.Preview(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(t.Context(), a); err != nil {
		t.Fatalf("unchanged since the diff, the write was refused: %v", err)
	}
}

func TestWriteFileRefusesAReadOnlyTarget(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	target := filepath.Join(out, "old.txt")
	if err := os.Chmod(target, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": "old.txt", "content": "x"})); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "one\ntwo\nthree\n" {
		t.Errorf("old.txt = %q", data)
	}
}

func TestWriteFileRefusesContentWithANulByte(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": "a.txt", "content": "a\x00b"})); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if _, err := os.Stat(filepath.Join(out, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a.txt was written: %v", err)
	}
}

func TestWriteFileWithTheLargestCapStillShowsWhatIsRemoved(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := &WriteFile{Roots: openRoots(t, out), MaxBytes: math.MaxInt64}
	p, err := tool.Preview(t.Context(), args(t, map[string]any{"path": "old.txt", "content": "new\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p, "-one\n-two\n-three\n+new") {
		t.Errorf("preview hides the removed lines:\n%s", p)
	}
}

func TestWriteFileWritesATargetWithANameNearTheLimit(t *testing.T) {
	_, out, _ := writeSandbox(t)
	tool := writeTool(t, out)
	name := strings.Repeat("n", 250) + ".txt"
	if _, err := tool.Run(t.Context(), args(t, map[string]any{"path": name, "content": "x"})); err != nil {
		t.Fatalf("a 254-byte name could not be written: %v", err)
	}
}
