package terangreal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// DefaultJQTimeout bounds one jq run.
const DefaultJQTimeout = 10 * time.Second

const jqMaxInputBytes = 64 << 20

// jqMaxStderrBytes bounds how much of jq's error output is kept for a message.
const jqMaxStderrBytes = 4 << 10

// jqCutNotice ends a result that held more than fits in the output cap. jq is
// stopped at that point, so the total is not known and none is claimed.
const jqCutNotice = "\n[cut short: the output is longer than fits; jq was stopped here. Narrow the filter.]"

// ErrJQDirective is returned for a filter that starts with a module, import or
// include directive, or with a comment that could hide where one starts.
var ErrJQDirective = errors.New("the filter may not start with a comment or a module, import or include directive, " +
	"since those can load files other than the one named")

// JQRead runs a jq filter on one JSON file inside the readable roots.
//
// jq never opens a path itself. The file is opened here through os.Root and
// handed to jq on standard input, so ".." and symlinks are stopped exactly as
// for read_file. jq runs with no environment but a HOME, a working directory
// and a module search path that are all one empty temporary directory, and a
// filter that starts with a directive is refused: a directive's "search" key
// would otherwise reach any directory on the machine, whatever -L says.
type JQRead struct {
	Roots *Roots
	// MaxOutputBytes caps the result, notice included; jq is stopped once its
	// output passes it.
	MaxOutputBytes int
	// Binary is the jq program to run, looked up on PATH; empty means "jq".
	Binary string
	// Timeout bounds one run; zero means DefaultJQTimeout.
	Timeout time.Duration
}

// Spec implements Tool.
func (t *JQRead) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "jq_read",
		Description: "Run a jq filter on a JSON file and return what it outputs, one compact JSON value per " +
			"line, to get only the part of a file you need. input and inputs read the file's later values. " +
			"The filter may not start with a comment or a module, import or include directive.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "JSON file path, absolute or relative to the first readable root."},
    "filter": {"type": "string", "description": "The jq filter, e.g. .items[] | {name, id}"}
  },
  "required": ["path", "filter"],
  "additionalProperties": false
}`),
	}
}

// DefaultPermission implements Tool.
func (t *JQRead) DefaultPermission() Permission { return Auto }

// Run implements Tool.
func (t *JQRead) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	path, filter, err := decodeJQArgs(raw)
	if err != nil {
		return "", err
	}
	bin, err := lookJQ(t.Binary)
	if err != nil {
		return "", err
	}
	data, err := t.readInput(path)
	if err != nil {
		return "", err
	}
	stdout := &capWriter{max: max(t.MaxOutputBytes-len(jqCutNotice), 0)}
	err = runFilter(ctx, jqRun{bin: bin, timeout: t.Timeout, filter: filter, data: data, stdout: stdout, stopAtCap: true})
	if stdout.over {
		return string(trimToRune(stdout.buf.Bytes())) + jqCutNotice, nil
	}
	if err != nil {
		return "", err
	}
	if stdout.buf.Len() == 0 {
		return "(no output: the filter produced no values)", nil
	}
	return stdout.buf.String(), nil
}

func decodeJQArgs(raw json.RawMessage) (path, filter string, err error) {
	var args struct {
		Path   string `json:"path"`
		Filter string `json:"filter"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", "", err
	}
	if err := requireString("path", args.Path); err != nil {
		return "", "", err
	}
	if err := requireString("filter", args.Filter); err != nil {
		return "", "", err
	}
	if startsWithDirective(args.Filter) {
		return "", "", ErrJQDirective
	}
	return args.Path, args.Filter, nil
}

func lookJQ(bin string) (string, error) {
	if bin == "" {
		bin = "jq"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("jq (%s) is not available: %w", bin, err)
	}
	return path, nil
}

func jqTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultJQTimeout
	}
	return d
}

var errJQFailed = errors.New("jq failed")

type jqRun struct {
	bin       string
	timeout   time.Duration
	filter    string
	data      []byte
	stdout    *capWriter
	stopAtCap bool
}

func runFilter(ctx context.Context, r jqRun) error {
	// An empty directory is jq's HOME, so no ~/.jq is sourced (jq loads it
	// through a search key of its own, which -L does not confine), its
	// working directory and its module search path, which confines what
	// modulemeta can look up by name: modulemeta is a builtin, not a
	// directive, so decodeJQArgs never sees it. The filter is written
	// beside that directory and read with -f, so no model text is an
	// argument at all; "--" before the program is refused by jq before 1.7.1.
	work, err := os.MkdirTemp("", "angreal-jq-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	empty := filepath.Join(work, "empty")
	program := filepath.Join(work, "filter.jq")
	if err := os.Mkdir(empty, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(program, []byte(r.filter), 0o600); err != nil {
		return err
	}

	timeout := jqTimeout(r.timeout)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if r.stopAtCap {
		r.stdout.full = cancel
	}

	// jq writes its error last, after any debug or stderr output the filter
	// made, so the end of what it wrote is kept.
	stderr := &tailBuffer{max: jqMaxStderrBytes}
	// -c keeps each value on one line, so more fit in the cap.
	cmd := exec.CommandContext(runCtx, r.bin, "-c", "-L", empty, "-f", program) //nolint:gosec // an argument list with no shell and no model text: the filter is read from a file angreal wrote
	cmd.Env = []string{"HOME=" + empty}
	cmd.Dir = empty
	cmd.Stdin = bytes.NewReader(r.data)
	cmd.Stdout, cmd.Stderr = r.stdout, stderr
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()

	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("jq was stopped after the %s time limit; simplify the filter", timeout)
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return fmt.Errorf("running jq: %w", runErr)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = fmt.Sprintf("exit status %d and no error output", exitErr.ExitCode())
		}
		return fmt.Errorf("%w: %s", errJQFailed, msg)
	}
	return nil
}

// readInput reads the named file through the roots, refusing one over the
// 64 MB ceiling rather than handing jq a cut, and so invalid, document.
func (t *JQRead) readInput(name string) ([]byte, error) {
	f, info, err := t.Roots.openRegular(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	tooBig := fmt.Errorf("%s is over %d MB, the largest file jq is run on, so jq was not run on it", name, jqMaxInputBytes>>20)
	if info.Size() > jqMaxInputBytes {
		return nil, tooBig
	}
	// Read one byte past the ceiling, in case the file grew since the stat.
	data, err := io.ReadAll(io.LimitReader(f, jqMaxInputBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > jqMaxInputBytes {
		return nil, tooBig
	}
	return data, nil
}

// startsWithDirective reports whether a filter opens with a module, import or
// include directive, or with a comment. jq accepts directives only at the very
// start of a program, so only the start is read. A leading comment is refused
// too: whether a comment line ending in a backslash runs on to the next line
// differs between jq versions, so a directive behind one cannot be ruled out.
// Every leading character jq could skip as space, and more, is skipped here
// first, so a directive is never hidden behind one.
func startsWithDirective(filter string) bool {
	s := strings.TrimLeftFunc(filter, func(r rune) bool { return r <= ' ' || r >= 0x7f })
	if strings.HasPrefix(s, "#") {
		return true
	}
	for _, kw := range []string{"module", "import", "include"} {
		if rest, ok := strings.CutPrefix(s, kw); ok && (rest == "" || !isIdentByte(rest[0])) {
			return true
		}
	}
	return false
}

func isIdentByte(c byte) bool {
	return c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	buf  []byte
	max  int
	over bool
}

func (w *tailBuffer) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if extra := len(w.buf) - w.max; extra > 0 {
		w.buf = append(w.buf[:0], w.buf[extra:]...)
		w.over = true
	}
	return len(p), nil
}

// String returns what was kept, starting at a whole line where the start was
// dropped.
func (w *tailBuffer) String() string {
	if !w.over {
		return string(w.buf)
	}
	s := string(w.buf)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return "[earlier error output dropped]\n" + s
}
