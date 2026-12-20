package terangreal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// DefaultSearchTimeout bounds one search_files run.
const DefaultSearchTimeout = 10 * time.Second

// maxStderrBytes bounds how much of rg's error output is kept for a message.
const maxStderrBytes = 4 << 10

// cutNotice ends a result that held more than fits in the output cap. rg is
// stopped at that point, so the total is not known and none is claimed.
const cutNotice = "\n[cut short: there are more results than fit; narrow the pattern or the path]"

// SearchFiles searches file contents, or file names, inside the readable
// roots with ripgrep.
type SearchFiles struct {
	Roots *Roots
	// MaxOutputBytes caps the result, notice included; rg is stopped once its
	// output passes it.
	MaxOutputBytes int
	// Binary is the rg program to run, looked up on PATH; empty means "rg".
	Binary string
	// Timeout bounds one run; zero means DefaultSearchTimeout.
	Timeout time.Duration
}

// Spec implements Tool.
func (t *SearchFiles) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "search_files",
		Description: "Search inside the readable roots with ripgrep. By default, finds lines containing the " +
			"pattern as literal text and returns them as path:line:text. With mode \"names\", the pattern " +
			"is a glob such as *.go matched against file names, and matching paths are returned. Hidden " +
			"files, git-ignored files and symbolic links are skipped.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {"type": "string", "description": "Text to find in file contents, or with mode \"names\" a glob matched against file names."},
    "path": {"type": "string", "description": "File or directory to search, absolute or relative to the first readable root. Defaults to that root."},
    "mode": {"type": "string", "enum": ["contents", "names"], "description": "What to search: file contents (the default) or file names."},
    "regex": {"type": "boolean", "description": "Treat the pattern as a regular expression (Rust regex syntax) instead of literal text. Contents searches only."},
    "ignore_case": {"type": "boolean", "description": "Match regardless of letter case."}
  },
  "required": ["pattern"],
  "additionalProperties": false
}`),
	}
}

// DefaultPermission implements Tool.
func (t *SearchFiles) DefaultPermission() Permission { return Auto }

// Run implements Tool.
func (t *SearchFiles) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Mode       string `json:"mode"`
		Regex      bool   `json:"regex"`
		IgnoreCase bool   `json:"ignore_case"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if err := requireString("pattern", args.Pattern); err != nil {
		return "", err
	}
	names := false
	switch args.Mode {
	case "", "contents":
	case "names":
		names = true
		if args.Regex {
			return "", errors.New(`invalid arguments: "regex" applies to contents searches, not to mode "names"`)
		}
	default:
		return "", fmt.Errorf(`invalid arguments: "mode" must be "contents" or "names", got %q`, args.Mode)
	}

	loc, err := t.Roots.locate(args.Path)
	if err != nil {
		return "", err
	}
	// Only files and directories: rg reading a named pipe or a device could
	// block until the time limit.
	if info, err := loc.root.Stat(loc.rel); err != nil {
		return "", err
	} else if !info.IsDir() && !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file or a directory", args.Path)
	}
	// rg resolves a relative path against the first root, matching the file
	// tools, so its output can be passed back to them; a path in another root
	// is given absolute, so the output names files unambiguously.
	target := loc.rel
	if !loc.first {
		target = filepath.Join(loc.dir, loc.rel)
	}

	bin := t.Binary
	if bin == "" {
		bin = "rg"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("ripgrep (%s) is not available: %w", bin, err)
	}

	// --no-config: a config file named by RIPGREP_CONFIG_PATH could add
	// --follow, or --pre and -z, which run other programs. The pattern is
	// attached to its flag and the path follows "--", so neither can be read
	// as an option whatever it starts with.
	argv := []string{"--no-config", "--no-follow", "--color=never"}
	if names {
		glob := "--glob="
		if args.IgnoreCase {
			glob = "--iglob="
		}
		argv = append(argv, "--files", glob+args.Pattern)
	} else {
		argv = append(argv, "--no-heading", "--with-filename", "--line-number",
			"--max-columns=500", "--max-columns-preview")
		if !args.Regex {
			argv = append(argv, "--fixed-strings")
		}
		if args.IgnoreCase {
			argv = append(argv, "--ignore-case")
		}
		argv = append(argv, "--regexp="+args.Pattern)
	}
	argv = append(argv, "--", target)

	timeout := t.Timeout
	if timeout <= 0 {
		timeout = DefaultSearchTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	budget := max(t.MaxOutputBytes-len(cutNotice), 0)
	stdout := &capWriter{max: budget, full: cancel}
	stderr := &capWriter{max: maxStderrBytes}
	cmd := exec.CommandContext(runCtx, path, argv...) //nolint:gosec // an argument list with no shell; model input is confined to --regexp=/--glob= values and the path after "--"
	cmd.Dir = t.Roots.dirs[0].real
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()

	out := stdout.buf.String()
	if target == "." {
		// rg names files under "." as "./x"; the file tools read "x" the same.
		out = strings.ReplaceAll(strings.TrimPrefix(out, "./"), "\n./", "\n")
	}
	switch {
	case stdout.over:
		return cutToLine(out) + cutNotice, nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("the search was stopped after the %s time limit; narrow the pattern or the path", timeout)
	}
	code := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return "", fmt.Errorf("running ripgrep: %w", runErr)
		}
		code = exitErr.ExitCode()
	}
	switch {
	case code == 0:
		return out, nil
	case code == 1 && names:
		return "No file names match.", nil
	case code == 1:
		return "No matches.", nil
	case out != "":
		return out + "\n[some files could not be searched: " + firstLine(stderr.buf.String()) + "]", nil
	default:
		return "", fmt.Errorf("ripgrep failed: %s", firstLine(stderr.buf.String()))
	}
}

// capWriter keeps the first max bytes written to it. Past that it records
// that more came, calls full once, and drops the rest.
type capWriter struct {
	buf  bytes.Buffer
	max  int
	over bool
	full func()
}

func (w *capWriter) Write(p []byte) (int, error) {
	room := w.max - w.buf.Len()
	if len(p) > room {
		w.buf.Write(p[:max(room, 0)])
		if !w.over && w.full != nil {
			w.full()
		}
		w.over = true
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

// cutToLine drops a partial last line, so a cut result holds whole lines.
func cutToLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[:i+1]
	}
	return ""
}

// firstLine returns the first non-empty line of rg's error output.
func firstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return "no error output"
}
