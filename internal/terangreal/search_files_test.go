package terangreal

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newSearch returns a search_files tool over roots, using the real rg. The
// tests fail rather than skip without it, so a CI run where rg is missing
// cannot pass with these boundaries unchecked.
func newSearch(t *testing.T, roots ...string) *SearchFiles {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Fatalf("these tests need ripgrep (rg) on PATH: %v", err)
	}
	return &SearchFiles{Roots: openRoots(t, roots...), MaxOutputBytes: 32 << 10}
}

func search(t *testing.T, tool *SearchFiles, v map[string]any) (string, error) {
	t.Helper()
	return tool.Run(t.Context(), args(t, v))
}

func TestSearchFilesFindsContentsAndNames(t *testing.T) {
	root, _ := sandbox(t)
	write(t, filepath.Join(root, "sub", "deep.go"), "package sub\n// Hello there\n")
	tool := newSearch(t, root)

	got, err := search(t, tool, map[string]any{"pattern": "hello"})
	if err != nil || got != "notes.txt:1:hello\n" {
		t.Fatalf("contents search = %q, %v; want notes.txt:1:hello", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "hello", "ignore_case": true})
	if err != nil || !strings.Contains(got, "notes.txt:1:hello") || !strings.Contains(got, filepath.Join("sub", "deep.go")+":2:// Hello there") {
		t.Fatalf("case-insensitive search = %q, %v", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": `^package \w+$`, "regex": true})
	if err != nil || !strings.Contains(got, "deep.go:1:package sub") {
		t.Fatalf("regex search = %q, %v", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "Hello", "path": "sub"})
	if err != nil || got != filepath.Join("sub", "deep.go")+":2:// Hello there\n" {
		t.Fatalf("search under a subdirectory = %q, %v", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "hello", "path": "notes.txt"})
	if err != nil || got != "notes.txt:1:hello\n" {
		t.Fatalf("search of one file = %q, %v; want the file named", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "*.go", "mode": "names"})
	if err != nil || got != filepath.Join("sub", "deep.go")+"\n" {
		t.Fatalf("names search = %q, %v", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "NOTES.*", "mode": "names", "ignore_case": true})
	if err != nil || got != "notes.txt\n" {
		t.Fatalf("case-insensitive names search = %q, %v", got, err)
	}
}

func TestSearchFilesNamesSkipsHiddenAndIgnoredFiles(t *testing.T) {
	root, _ := sandbox(t)
	write(t, filepath.Join(root, ".env"), "TOKEN=x\n")
	write(t, filepath.Join(root, ".ignore"), "skipped.log\n")
	write(t, filepath.Join(root, "skipped.log"), "log\n")
	tool := newSearch(t, root)

	// A glob that names a hidden or ignored file must not bring it back: the
	// description promises those files are skipped.
	for _, pattern := range []string{"*", ".env", ".*", "skipped.log", "*.log"} {
		got, err := search(t, tool, map[string]any{"pattern": pattern, "mode": "names"})
		if err != nil {
			t.Errorf("names %q: %v", pattern, err)
			continue
		}
		if strings.Contains(got, ".env") || strings.Contains(got, "skipped.log") || strings.Contains(got, ".ignore") {
			t.Errorf("names %q = %q; want hidden and ignored files skipped", pattern, got)
		}
	}
	got, err := search(t, tool, map[string]any{"pattern": "TOKEN"})
	if err != nil || got != "No matches." {
		t.Errorf("contents search for a hidden file's text = %q, %v; want no matches", got, err)
	}
}

func TestSearchFilesNamesAppliesTheGlobToAFilePath(t *testing.T) {
	root, _ := sandbox(t)
	tool := newSearch(t, root)
	got, err := search(t, tool, map[string]any{"pattern": "*.absent", "path": "notes.txt", "mode": "names"})
	if err != nil || got != "No file names match." {
		t.Errorf("names *.absent on notes.txt = %q, %v; want no match", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "*.txt", "path": "notes.txt", "mode": "names"})
	if err != nil || got != "notes.txt\n" {
		t.Errorf("names *.txt on notes.txt = %q, %v; want the file", got, err)
	}
}

func TestSearchFilesInASecondRootNamesFilesAbsolutely(t *testing.T) {
	root, _ := sandbox(t)
	other := t.TempDir()
	write(t, filepath.Join(other, "other.txt"), "needle\n")
	tool := newSearch(t, root, other)

	got, err := search(t, tool, map[string]any{"pattern": "needle", "path": other})
	if err != nil {
		t.Fatal(err)
	}
	name, _, _ := strings.Cut(got, ":")
	if !filepath.IsAbs(name) || filepath.Base(name) != "other.txt" {
		t.Fatalf("second-root result = %q; want an absolute path to other.txt", got)
	}
	// The path in the result can be passed back to the file tools.
	read := &ReadFile{Roots: tool.Roots, MaxBytes: 1 << 10}
	if body, err := read.Run(t.Context(), args(t, map[string]any{"path": name})); err != nil || body != "needle\n" {
		t.Fatalf("reading the result's path = %q, %v", body, err)
	}
}

func TestSearchFilesStaysInsideRoots(t *testing.T) {
	root, secret := sandbox(t)
	if err := os.Symlink(filepath.Join(secret, "key.txt"), filepath.Join(root, "keylink")); err != nil {
		t.Fatal(err)
	}
	tool := newSearch(t, root)

	escapes := map[string]string{
		"dot-dot":                 "../secret",
		"dot-dot file":            "../secret/key.txt",
		"dot-dot inside":          "sub/../../secret",
		"absolute outside":        secret,
		"directory symlink":       "escape",
		"through a symlink":       "escape/key.txt",
		"file symlink":            "keylink",
		"absolute via symlink":    filepath.Join(root, "escape"),
		"absolute via sym, file":  filepath.Join(root, "escape", "key.txt"),
		"directory symlink slash": "escape/",
	}
	for name, path := range escapes {
		for _, mode := range []string{"contents", "names"} {
			pattern := "SECRET"
			if mode == "names" {
				pattern = "*"
			}
			got, err := search(t, tool, map[string]any{"pattern": pattern, "path": path, "mode": mode})
			if err == nil {
				t.Errorf("%s (%s): search of %q = %q, want a refusal", name, mode, path, got)
				continue
			}
			if !errors.Is(err, ErrOutsideRoots) && !errors.Is(err, ErrSymlinkInPath) {
				t.Errorf("%s (%s): err = %v, want it refused as outside the roots or through a symlink", name, mode, err)
			}
			if strings.Contains(got+err.Error(), "TOP SECRET") || strings.Contains(got, "key.txt") {
				t.Errorf("%s (%s): outside content reached the result: %q, %v", name, mode, got, err)
			}
		}
	}
}

func TestSearchFilesDoesNotFollowSymlinksInsideARoot(t *testing.T) {
	root, secret := sandbox(t)
	if err := os.Symlink(filepath.Join(secret, "key.txt"), filepath.Join(root, "keylink")); err != nil {
		t.Fatal(err)
	}
	tool := newSearch(t, root)

	got, err := search(t, tool, map[string]any{"pattern": "SECRET"})
	if err != nil || got != "No matches." {
		t.Fatalf("walk of a root holding symlinks out = %q, %v; want no matches", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "*", "mode": "names"})
	if err != nil || strings.Contains(got, "key.txt") || strings.Contains(got, "keylink") || strings.Contains(got, "escape") {
		t.Fatalf("names walk = %q, %v; want no file reached through a symlink", got, err)
	}
}

func TestSearchFilesIgnoresARipgrepConfigFile(t *testing.T) {
	root, _ := sandbox(t)
	dir := t.TempDir()
	// A config file can name a preprocessor, a program rg runs on every file.
	marker := filepath.Join(dir, "ran")
	pre := filepath.Join(dir, "pre")
	write(t, pre, "#!/bin/sh\ntouch '"+marker+"'\ncat \"$1\"\n")
	if err := os.Chmod(pre, 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "ripgreprc")
	write(t, config, "--pre="+pre+"\n")
	t.Setenv("RIPGREP_CONFIG_PATH", config)
	tool := newSearch(t, root)

	got, err := search(t, tool, map[string]any{"pattern": "hello"})
	if err != nil || got != "notes.txt:1:hello\n" {
		t.Fatalf("search = %q, %v", got, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the preprocessor named in RIPGREP_CONFIG_PATH ran")
	}
}

func TestSearchFilesReadsDashesAsPatternsAndPaths(t *testing.T) {
	root, _ := sandbox(t)
	write(t, filepath.Join(root, "opts.txt"), "use --follow or -L\n")
	if err := os.Mkdir(filepath.Join(root, "-L"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "-L", "inner.txt"), "dash-dir content\n")
	tool := newSearch(t, root)

	// Read as rg options, these would follow the escape symlink, list every
	// file, or run a preprocessor. Read as patterns, they match text or
	// nothing.
	for _, pattern := range []string{"--follow", "-L", "--files", "--pre=cat", "-e"} {
		got, err := search(t, tool, map[string]any{"pattern": pattern})
		if err != nil {
			t.Errorf("pattern %q: %v", pattern, err)
			continue
		}
		if strings.Contains(got, "TOP SECRET") || strings.Contains(got, "notes.txt") {
			t.Errorf("pattern %q was read as an option: %q", pattern, got)
		}
	}
	got, err := search(t, tool, map[string]any{"pattern": "--follow"})
	if err != nil || got != "opts.txt:1:use --follow or -L\n" {
		t.Errorf("pattern --follow = %q, %v; want it found as text", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "content", "path": "-L"})
	if err != nil || got != filepath.Join("-L", "inner.txt")+":1:dash-dir content\n" {
		t.Errorf("path -L = %q, %v; want the directory named -L searched", got, err)
	}
	got, err = search(t, tool, map[string]any{"pattern": "--follow", "mode": "names"})
	if err != nil || got != "No file names match." {
		t.Errorf("names glob --follow = %q, %v; want it read as a glob that matches nothing", got, err)
	}
}

func TestSearchFilesRunsNoShell(t *testing.T) {
	root, _ := sandbox(t)
	line := "x $(touch pwned1) `touch pwned2`; touch pwned3 | touch pwned4 && touch pwned5"
	write(t, filepath.Join(root, "shell.txt"), line+"\n")
	write(t, filepath.Join(root, "alt.txt"), "a\n")
	tool := newSearch(t, root)

	for _, pattern := range []string{"$(touch pwned1)", "`touch pwned2`", "; touch pwned3 |", "&& touch pwned5", line} {
		got, err := search(t, tool, map[string]any{"pattern": pattern})
		if err != nil || got != "shell.txt:1:"+line+"\n" {
			t.Errorf("pattern %q = %q, %v; want it found literally", pattern, got, err)
		}
	}
	// "|" is not alternation unless regex is asked for.
	if got, err := search(t, tool, map[string]any{"pattern": "a|zzz"}); err != nil || got != "No matches." {
		t.Errorf("literal a|zzz = %q, %v; want no matches", got, err)
	}
	for i := 1; i <= 5; i++ {
		for _, dir := range []string{root, "."} {
			if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("pwned%d", i))); err == nil {
				t.Errorf("pwned%d was created in %s: a shell ran", i, dir)
			}
		}
	}
}

func TestSearchFilesCutsAtTheOutputCap(t *testing.T) {
	root, _ := sandbox(t)
	var b strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&b, "match line %d\n", i)
	}
	write(t, filepath.Join(root, "many.txt"), b.String())
	tool := newSearch(t, root)
	tool.MaxOutputBytes = 1024

	got, err := search(t, tool, map[string]any{"pattern": "match"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > tool.MaxOutputBytes {
		t.Errorf("result is %d bytes, over the %d-byte cap", len(got), tool.MaxOutputBytes)
	}
	body, ok := strings.CutSuffix(got, cutNotice)
	if !ok || !strings.Contains(cutNotice, "cut short") {
		t.Fatalf("result does not end with the notice that it was cut short: %q", got)
	}
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(lines) < 10 {
		t.Errorf("only %d lines kept under a 1024-byte cap", len(lines))
	}
	for i, l := range lines {
		if l != fmt.Sprintf("many.txt:%d:match line %d", i+1, i) {
			t.Fatalf("line %d = %q: the cut left a partial or wrong line", i, l)
		}
	}

	tool.MaxOutputBytes = 32 << 10
	got, err = search(t, tool, map[string]any{"pattern": "match line 4999"})
	if err != nil || strings.Contains(got, "cut short") {
		t.Errorf("a result under the cap = %q, %v; want no notice", got, err)
	}
}

func TestSearchFilesStopsAtTheTimeLimit(t *testing.T) {
	root, _ := sandbox(t)
	// A stand-in for an rg that never finishes.
	slow := filepath.Join(t.TempDir(), "slow-rg")
	write(t, slow, "#!/bin/sh\nexec sleep 30\n")
	if err := os.Chmod(slow, 0o700); err != nil {
		t.Fatal(err)
	}
	tool := &SearchFiles{Roots: openRoots(t, root), MaxOutputBytes: 1 << 10, Binary: slow, Timeout: 200 * time.Millisecond}

	start := time.Now()
	got, err := search(t, tool, map[string]any{"pattern": "x"})
	if err == nil || !strings.Contains(err.Error(), "time limit") {
		t.Fatalf("slow search = %q, %v; want an error about the time limit", got, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the search took %s to stop", took)
	}
}

func TestSearchFilesWithoutRipgrepIsAToolError(t *testing.T) {
	root, _ := sandbox(t)
	tool := &SearchFiles{Roots: openRoots(t, root), MaxOutputBytes: 1 << 10, Binary: "angreal-no-such-rg"}
	got, err := search(t, tool, map[string]any{"pattern": "x"})
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("missing rg = %q, %v; want an error saying ripgrep is not available", got, err)
	}
}

func TestSearchFilesSaysWhenNothingMatches(t *testing.T) {
	root, _ := sandbox(t)
	tool := newSearch(t, root)
	if got, err := search(t, tool, map[string]any{"pattern": "absent-text"}); err != nil || got != "No matches." {
		t.Errorf("contents with no match = %q, %v", got, err)
	}
	if got, err := search(t, tool, map[string]any{"pattern": "*.absent", "mode": "names"}); err != nil || got != "No file names match." {
		t.Errorf("names with no match = %q, %v", got, err)
	}
	empty := filepath.Join(root, "sub")
	if got, err := search(t, tool, map[string]any{"pattern": "x", "path": empty}); err != nil || got != "No matches." {
		t.Errorf("empty directory = %q, %v", got, err)
	}
}

func TestSearchFilesRejectsBadInput(t *testing.T) {
	root, _ := sandbox(t)
	tool := newSearch(t, root)
	bad := map[string]map[string]any{
		"no pattern":      {"path": "."},
		"blank pattern":   {"pattern": "  "},
		"unknown mode":    {"pattern": "x", "mode": "both"},
		"regex on names":  {"pattern": "x", "mode": "names", "regex": true},
		"invalid glob":    {"pattern": "[", "mode": "names"},
		"unknown field":   {"pattern": "x", "follow": true},
		"missing path":    {"pattern": "x", "path": "nope"},
		"pattern as list": {"pattern": []string{"x"}},
	}
	for name, v := range bad {
		if got, err := search(t, tool, v); err == nil {
			t.Errorf("%s: = %q, want an error", name, got)
		}
	}
}
