package terangreal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// maxListEntries bounds how many entries one listing returns.
const maxListEntries = 1000

// ListDir lists one directory inside the readable roots.
type ListDir struct {
	Roots *Roots
}

// Spec implements Tool.
func (t *ListDir) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "list_dir",
		Description: "List a directory. Directories end in '/', symlinks in '@'.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {"path": {"type": "string", "description": "Directory path, absolute or relative to the first readable root. Defaults to that root."}},
  "additionalProperties": false
}`),
	}
}

// DefaultPermission implements Tool.
func (t *ListDir) DefaultPermission() Permission { return Auto }

// Run implements Tool.
func (t *ListDir) Run(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	root, rel, err := t.Roots.resolve(args.Path)
	if err != nil {
		return "", err
	}
	// Check the type before opening: opening a named pipe can block.
	if info, err := root.Stat(rel); err != nil {
		return "", err
	} else if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", args.Path)
	}
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	// ReadDir(n) reports io.EOF for a directory with no entries; that is an
	// empty listing, not a failure.
	entries, err := f.ReadDir(maxListEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) && len(entries) == 0 {
		return "", err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var b strings.Builder
	for i, e := range entries {
		if i == maxListEntries {
			fmt.Fprintf(&b, "[truncated after %d entries]\n", maxListEntries)
			break
		}
		b.WriteString(e.Name())
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			b.WriteByte('@')
		case e.IsDir():
			b.WriteByte('/')
		}
		b.WriteByte('\n')
	}
	if b.Len() == 0 {
		return "(empty directory)", nil
	}
	return b.String(), nil
}
