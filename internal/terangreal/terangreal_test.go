package terangreal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sandbox builds:
//
//	<tmp>/root/notes.txt
//	<tmp>/root/sub/
//	<tmp>/root/escape -> <tmp>/secret   (symlink pointing out of the root)
//	<tmp>/secret/key.txt
func sandbox(t *testing.T) (root, secret string) {
	t.Helper()
	tmp := t.TempDir()
	root = filepath.Join(tmp, "root")
	secret = filepath.Join(tmp, "secret")
	for _, d := range []string{root, filepath.Join(root, "sub"), secret} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "notes.txt"), "hello")
	write(t, filepath.Join(secret, "key.txt"), "TOP SECRET")
	if err := os.Symlink(secret, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	return root, secret
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func openRoots(t *testing.T, paths ...string) *Roots {
	t.Helper()
	rs, err := OpenRoots(paths)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	return rs
}

func args(t *testing.T, v map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReadFileStaysInsideRoots(t *testing.T) {
	root, secret := sandbox(t)
	tool := &ReadFile{Roots: openRoots(t, root), MaxBytes: 1 << 20}

	got, err := tool.Run(t.Context(), args(t, map[string]any{"path": "notes.txt"}))
	if err != nil || got != "hello" {
		t.Fatalf("relative read = %q, %v", got, err)
	}
	got, err = tool.Run(t.Context(), args(t, map[string]any{"path": filepath.Join(root, "sub", "..", "notes.txt")}))
	if err != nil || got != "hello" {
		t.Fatalf("absolute read inside root = %q, %v", got, err)
	}

	escapes := map[string]string{
		"dot-dot":          "../secret/key.txt",
		"absolute outside": filepath.Join(secret, "key.txt"),
		"symlink":          "escape/key.txt",
		"symlink trailing": "escape/",
		"absolute via sym": filepath.Join(root, "escape", "key.txt"),
		"system file":      "/etc/passwd",
	}
	for name, path := range escapes {
		t.Run(name, func(t *testing.T) {
			out, err := tool.Run(t.Context(), args(t, map[string]any{"path": path}))
			if err == nil {
				t.Fatalf("read of %q escaped the root and returned %q", path, out)
			}
			if strings.Contains(out, "SECRET") {
				t.Fatalf("secret content leaked: %q", out)
			}
		})
	}
}

func TestReadFileCapsSize(t *testing.T) {
	root, _ := sandbox(t)
	write(t, filepath.Join(root, "big.txt"), strings.Repeat("a", 100))
	tool := &ReadFile{Roots: openRoots(t, root), MaxBytes: 10}

	got, err := tool.Run(t.Context(), args(t, map[string]any{"path": "big.txt"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, strings.Repeat("a", 10)+"\n[truncated") || strings.Contains(got, strings.Repeat("a", 11)) {
		t.Fatalf("cap not applied: %q", got)
	}
}

func TestReadFileCapKeepsUTF8Whole(t *testing.T) {
	root, _ := sandbox(t)
	write(t, filepath.Join(root, "utf.txt"), "ééééé") // 2 bytes per rune
	tool := &ReadFile{Roots: openRoots(t, root), MaxBytes: 3}

	got, err := tool.Run(t.Context(), args(t, map[string]any{"path": "utf.txt"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "é\n[truncated") {
		t.Fatalf("got %q, want one whole rune before the notice", got)
	}
}

func TestReadFileRejectsBadInput(t *testing.T) {
	root, _ := sandbox(t)
	write(t, filepath.Join(root, "bin"), "a\x00b")
	tool := &ReadFile{Roots: openRoots(t, root), MaxBytes: 1 << 20}

	for name, raw := range map[string]string{
		"binary":        `{"path":"bin"}`,
		"directory":     `{"path":"sub"}`,
		"missing path":  `{}`,
		"unknown field": `{"path":"notes.txt","mode":"w"}`,
		"not json":      `notes.txt`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := tool.Run(t.Context(), json.RawMessage(raw)); err == nil {
				t.Fatalf("%s: want an error", raw)
			}
		})
	}
}

func TestListDirStaysInsideRoots(t *testing.T) {
	root, secret := sandbox(t)
	tool := &ListDir{Roots: openRoots(t, root)}

	got, err := tool.Run(t.Context(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got != "escape@\nnotes.txt\nsub/\n" {
		t.Fatalf("listing = %q", got)
	}

	for _, path := range []string{"..", "escape", secret, "/"} {
		if out, err := tool.Run(t.Context(), args(t, map[string]any{"path": path})); err == nil {
			t.Fatalf("listing %q escaped the root: %q", path, out)
		}
	}
}

func TestNoRootsMeansNoAccess(t *testing.T) {
	tool := &ReadFile{Roots: openRoots(t), MaxBytes: 10}
	if _, err := tool.Run(t.Context(), json.RawMessage(`{"path":"x"}`)); err == nil {
		t.Fatal("a tool with no roots must refuse every path")
	}
}

func TestOutsideRootsIsReportedAsSuch(t *testing.T) {
	root, secret := sandbox(t)
	tool := &ReadFile{Roots: openRoots(t, root), MaxBytes: 10}
	_, err := tool.Run(t.Context(), args(t, map[string]any{"path": filepath.Join(secret, "key.txt")}))
	if !errors.Is(err, ErrOutsideRoots) {
		t.Fatalf("err = %v, want ErrOutsideRoots", err)
	}
}

func TestBuildRegistry(t *testing.T) {
	all := Builtins(Env{MaxReadBytes: 1})

	r, err := Build(all, []string{"read_file", "list_dir"}, map[string]string{"list_dir": "deny"})
	if err != nil {
		t.Fatal(err)
	}
	if _, p, _ := r.Lookup("list_dir"); p != Deny {
		t.Errorf("override not applied: %q", p)
	}
	if _, p, _ := r.Lookup("read_file"); p != Auto {
		t.Errorf("default permission lost: %q", p)
	}
	if specs := r.Specs(); len(specs) != 1 || specs[0].Name != "read_file" {
		t.Errorf("a denied tool must not be advertised: %+v", specs)
	}

	for name, c := range map[string]struct {
		enabled   []string
		overrides map[string]string
	}{
		"unknown tool":            {[]string{"rm_rf"}, nil},
		"duplicate":               {[]string{"read_file", "read_file"}, nil},
		"override for disabled":   {[]string{"read_file"}, map[string]string{"list_dir": "auto"}},
		"bad permission spelling": {[]string{"read_file"}, map[string]string{"read_file": "yes"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Build(all, c.enabled, c.overrides); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestCoerceArgs(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{
		"n":{"type":"integer"},"x":{"type":"number"},"b":{"type":"boolean"},
		"list":{"type":"array"},"s":{"type":"string"}}}`)
	for in, want := range map[string]string{
		`{"n":"3","x":"1.5","b":"true","list":"[1,2]","s":"7"}`: `{"b":true,"list":[1,2],"n":3,"s":"7","x":1.5}`,
		`{"n":"three"}`: `{"n":"three"}`, // does not parse: left for the tool to refuse
		`{"n":3}`:       `{"n":3}`,
		`not json`:      `not json`,
		`{"other":"1"}`: `{"other":"1"}`,
	} {
		if got := string(CoerceArgs(schema, json.RawMessage(in))); got != want {
			t.Errorf("CoerceArgs(%s) = %s, want %s", in, got, want)
		}
	}
}
