package terangreal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// ReadFile reads a text file inside the readable roots, up to MaxBytes.
type ReadFile struct {
	Roots    *Roots
	MaxBytes int64
}

// Spec implements Tool.
func (t *ReadFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "read_file",
		Description: "Read a UTF-8 text file. Large files are truncated.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {"path": {"type": "string", "description": "File path, absolute or relative to the first readable root."}},
  "required": ["path"],
  "additionalProperties": false
}`),
	}
}

// DefaultPermission implements Tool.
func (t *ReadFile) DefaultPermission() Permission { return Auto }

// Run implements Tool.
func (t *ReadFile) Run(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if err := requireString("path", args.Path); err != nil {
		return "", err
	}
	root, rel, err := t.Roots.resolve(args.Path)
	if err != nil {
		return "", err
	}
	// Check the type before opening: opening a named pipe or a device can
	// block, and nothing a model asks for should be able to hang the session.
	// The check is repeated on the open file, which is what is read.
	if info, err := root.Stat(rel); err != nil {
		return "", err
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", args.Path)
	}
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", args.Path)
	}

	data, err := io.ReadAll(io.LimitReader(f, t.MaxBytes))
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%s looks like a binary file", args.Path)
	}
	if info.Size() > t.MaxBytes {
		data = trimToRune(data)
		return fmt.Sprintf("%s\n[truncated: the file is %d bytes; only the first %d are shown]", data, info.Size(), len(data)), nil
	}
	return string(data), nil
}

// trimToRune drops a partial UTF-8 sequence a byte cap may have cut in half.
func trimToRune(b []byte) []byte {
	for i := 0; i < utf8.UTFMax && len(b) > 0; i++ {
		if utf8.Valid(b) {
			return b
		}
		b = b[:len(b)-1]
	}
	return b
}
