package terangreal

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// WriteFile creates or overwrites a text file inside the writable roots. It
// never removes a file or a directory: an existing file is replaced whole by
// renaming a fully written copy over it, so a failure leaves it as it was.
type WriteFile struct {
	Roots *Roots
	// MaxBytes caps both the content written and the existing file it
	// replaces, which has to be read to show the diff.
	MaxBytes int64

	mu    sync.Mutex
	shown map[string]targetState // what each previewed call's diff was made against, by its arguments
}

// targetState is what a diff was made against: whether the target existed,
// and a digest of its content.
type targetState struct {
	exists bool
	sum    [sha256.Size]byte
}

func (p *writePlan) state() targetState {
	return targetState{exists: p.exists, sum: sha256.Sum256([]byte(p.old))}
}

// maxShown bounds how many previewed calls are remembered: one is run or
// declined before the next is previewed, so only declined ones pile up.
const maxShown = 64

// recordShown remembers what the diff for these arguments was made against,
// so Run can refuse a write whose target changed while the person read it.
func (t *WriteFile) recordShown(raw json.RawMessage, s targetState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.shown == nil || len(t.shown) >= maxShown {
		t.shown = make(map[string]targetState)
	}
	t.shown[string(raw)] = s
}

// takeShown returns and forgets what the diff for these arguments was made
// against, if one was shown.
func (t *WriteFile) takeShown(raw json.RawMessage) (targetState, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.shown[string(raw)]
	delete(t.shown, string(raw))
	return s, ok
}

// unprintableInPath reports a character the terminal would escape or that
// could start a line or reorder text where the path is printed.
func unprintableInPath(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
		r == 0x2028 || r == 0x2029 || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

// Spec implements Tool.
func (t *WriteFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "write_file",
		Description: "Create a UTF-8 text file, or replace an existing one with the given content. Missing parent directories are created. The user is shown a diff and may decline.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "File path, absolute or relative to the first writable root."},
    "content": {"type": "string", "description": "The whole new content of the file."}
  },
  "required": ["path", "content"],
  "additionalProperties": false
}`),
	}
}

// DefaultPermission implements Tool: every write is confirmed unless the
// settings explicitly set write_file to auto.
func (t *WriteFile) DefaultPermission() Permission { return Confirm }

// writePlan is what a call would do, worked out without changing anything.
type writePlan struct {
	path    string // as the model gave it, cleaned
	root    *os.Root
	rel     string
	content string
	exists  bool
	old     string
	mode    fs.FileMode
	mkdirs  []string // parent directories to create, outermost first, relative to the root
}

// plan checks a call and reads what it would replace. Every reason not to
// write is wrapped in ErrRefused.
func (t *WriteFile) plan(raw json.RawMessage) (*writePlan, error) {
	var args struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, refuse(err)
	}
	if err := requireString("path", args.Path); err != nil {
		return nil, refuse(err)
	}
	if args.Content == nil {
		return nil, refuse(errors.New(`invalid arguments: "content" is required`))
	}
	if int64(len(*args.Content)) > t.MaxBytes {
		return nil, refuse(fmt.Errorf("the content is %d bytes; the limit is %d", len(*args.Content), t.MaxBytes))
	}
	if strings.IndexByte(*args.Content, 0) >= 0 {
		return nil, refuse(errors.New("the content contains a NUL byte; write_file writes text only"))
	}
	// The path is printed in the prompt's header lines, so a character that
	// could start a line or reorder text there is refused outright rather than
	// left to the escaping: no path a model sends may stand in for a diff line.
	if strings.IndexFunc(args.Path, unprintableInPath) >= 0 {
		return nil, refuse(fmt.Errorf("the path %q contains a control or formatting character", args.Path))
	}
	if strings.HasSuffix(args.Path, "/") || strings.HasSuffix(args.Path, string(filepath.Separator)) {
		return nil, refuse(fmt.Errorf("%s names a directory, not a file", args.Path))
	}
	root, rel, err := t.Roots.resolve(args.Path)
	if err != nil {
		return nil, refuse(err)
	}
	if rel == "." {
		return nil, refuse(fmt.Errorf("%s names a directory, not a file", args.Path))
	}
	// The prompt names the path cleaned, which is the file that is written.
	p := &writePlan{path: filepath.Clean(args.Path), root: root, rel: rel, content: *args.Content, mode: 0o666}

	// Parent directories: each is followed through os.Root, so one that is a
	// symlink leading out of the root is refused, and the first missing one is
	// where creation starts.
	var prefix string
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if part == "." {
			break
		}
		prefix = filepath.Join(prefix, part)
		if len(p.mkdirs) > 0 {
			p.mkdirs = append(p.mkdirs, prefix)
			continue
		}
		info, err := root.Stat(prefix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			p.mkdirs = append(p.mkdirs, prefix)
		case err != nil:
			return nil, refuse(err)
		case !info.IsDir():
			return nil, refuse(fmt.Errorf("%s is not a directory", prefix))
		}
	}
	if len(p.mkdirs) > 0 {
		return p, nil // nothing beneath a missing directory exists
	}

	info, err := root.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return p, nil
	case err != nil:
		return nil, refuse(err)
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, refuse(fmt.Errorf("%s is a symlink; write_file does not write through links", args.Path))
	case info.IsDir():
		return nil, refuse(fmt.Errorf("%s is a directory; write_file never replaces one", args.Path))
	case !info.Mode().IsRegular():
		return nil, refuse(fmt.Errorf("%s is not a regular file", args.Path))
	case info.Mode().Perm()&0o200 == 0:
		// Renaming over it would succeed where writing to it would not, and
		// the copy would come back read-only, hiding that it changed.
		return nil, refuse(fmt.Errorf("%s is read-only", args.Path))
	case info.Size() > t.MaxBytes:
		return nil, refuse(fmt.Errorf("%s is %d bytes, more than the %d that can be shown in a diff", args.Path, info.Size(), t.MaxBytes))
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, refuse(err)
	}
	defer func() { _ = f.Close() }()
	limit := t.MaxBytes
	if limit < math.MaxInt64 {
		limit++ // one byte past the cap shows the file grew past it since the stat
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, refuse(err)
	}
	if int64(len(data)) > t.MaxBytes {
		return nil, refuse(fmt.Errorf("%s is more than the %d bytes that can be shown in a diff", args.Path, t.MaxBytes))
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, refuse(fmt.Errorf("%s looks like a binary file", args.Path))
	}
	p.exists, p.old, p.mode = true, string(data), info.Mode().Perm()
	return p, nil
}

// Preview implements Previewer: the change as a diff, and the directories
// the write would create.
func (t *WriteFile) Preview(_ context.Context, raw json.RawMessage) (string, error) {
	p, err := t.plan(raw)
	if err != nil {
		return "", err
	}
	t.recordShown(raw, p.state())
	var b strings.Builder
	if p.exists {
		fmt.Fprintf(&b, "write_file replaces %s (%d bytes now, %d after)\n", p.path, len(p.old), len(p.content))
	} else {
		fmt.Fprintf(&b, "write_file creates %s (%d bytes)\n", p.path, len(p.content))
	}
	if len(p.mkdirs) > 0 {
		dirs := make([]string, len(p.mkdirs))
		for i, d := range p.mkdirs {
			dirs[i] = d + string(filepath.Separator)
		}
		fmt.Fprintf(&b, "and creates the directories %s\n", strings.Join(dirs, ", "))
	}
	switch {
	case p.exists && p.old == p.content:
		b.WriteString("(the content is unchanged)\n")
	case p.content == "" && !p.exists:
		b.WriteString("(an empty file)\n")
	case p.exists:
		b.WriteString(unifiedDiff(p.path, p.path, p.old, p.content))
	default:
		b.WriteString(unifiedDiff("/dev/null", p.path, "", p.content))
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// writeContent writes the new content to the temporary file. It is a variable
// so a test can make a write fail partway.
var writeContent = func(w io.Writer, s string) error {
	_, err := io.WriteString(w, s)
	return err
}

// Run implements Tool.
func (t *WriteFile) Run(_ context.Context, raw json.RawMessage) (string, error) {
	p, err := t.plan(raw)
	if err != nil {
		return "", err
	}
	if seen, ok := t.takeShown(raw); ok && seen != p.state() {
		return "", refuse(fmt.Errorf("%s changed after the diff was shown; nothing was written", p.path))
	}
	dir := filepath.Dir(p.rel)
	if len(p.mkdirs) > 0 {
		if err := p.root.MkdirAll(dir, 0o777); err != nil {
			return "", err
		}
	}
	var suffix [8]byte
	_, _ = rand.Read(suffix[:]) // crypto/rand.Read never fails
	// A fixed-length name, so a target whose own name is near the length limit
	// can still be written.
	tmp := filepath.Join(dir, ".angreal-"+hex.EncodeToString(suffix[:]))
	f, err := p.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, p.mode)
	if err != nil {
		return "", err
	}
	// From here on, a failure removes the temporary file this call created,
	// and only that: the target is untouched until the rename.
	err = writeContent(f, p.content)
	if err == nil && p.exists {
		err = f.Chmod(p.mode) // keep the replaced file's mode whatever the umask
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = p.root.Rename(tmp, p.rel)
	}
	if err != nil {
		_ = p.root.Remove(tmp)
		return "", err
	}
	verb := "created"
	if p.exists {
		verb = "replaced"
	}
	msg := fmt.Sprintf("%s %s (%d bytes)", verb, p.path, len(p.content))
	if len(p.mkdirs) > 0 {
		msg += ", creating the directories " + strings.Join(p.mkdirs, ", ")
	}
	return msg, nil
}
