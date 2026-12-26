package terangreal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	target  target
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
	tgt, err := openTarget(t.Roots, args.Path)
	if err != nil {
		return nil, err
	}
	// The prompt names the path cleaned, which is the file that is written.
	p := &writePlan{path: filepath.Clean(args.Path), target: tgt, content: *args.Content, mode: 0o666}

	// Parent directories: each is followed through os.Root, so one that is a
	// symlink leading out of the root is refused, and the first missing one is
	// where creation starts.
	var prefix string
	for _, part := range strings.Split(filepath.Dir(tgt.rel), string(filepath.Separator)) {
		if part == "." {
			break
		}
		prefix = filepath.Join(prefix, part)
		if len(p.mkdirs) > 0 {
			p.mkdirs = append(p.mkdirs, prefix)
			continue
		}
		info, err := tgt.root.Stat(prefix)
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

	data, mode, err := tgt.read(t.MaxBytes, "that can be shown in a diff")
	if errors.Is(err, fs.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, refuse(fmt.Errorf("%s looks like a binary file", args.Path))
	}
	p.exists, p.old, p.mode = true, string(data), mode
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

// Run implements Tool.
func (t *WriteFile) Run(_ context.Context, raw json.RawMessage) (string, error) {
	p, err := t.plan(raw)
	if err != nil {
		return "", err
	}
	if seen, ok := t.takeShown(raw); ok && seen != p.state() {
		return "", refuse(fmt.Errorf("%s changed after the diff was shown; nothing was written", p.path))
	}
	if len(p.mkdirs) > 0 {
		if err := p.target.root.MkdirAll(filepath.Dir(p.target.rel), 0o777); err != nil {
			return "", err
		}
	}
	if err := p.target.replace(p.content, p.mode, p.exists); err != nil {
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
