package terangreal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
)

const (
	jqEditMaxBytes       = 8 << 20
	jqEditMaxOutputBytes = 64 << 20
)

var jqEditLimitMeans = fmt.Sprintf("(%d MB) jq_edit can edit", jqEditMaxBytes>>20)

type JQEdit struct {
	Roots    *Roots
	Readable *Roots
	Binary   string
	Timeout  time.Duration

	mu      sync.Mutex
	pending *jqEditPlan
}

type jqEditPlan struct {
	call    string
	path    string
	target  target
	before  []byte
	after   string
	oneLine bool
	diff    string
}

func (t *JQEdit) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "jq_edit",
		Description: "Change part of an existing JSON file with a jq filter, without sending the file's content. " +
			"The filter must return the whole changed document, e.g. .title = \"New\" or del(.labels[2]), not only " +
			"the changed part. The file keeps its layout. The filter may not start with a comment or a module, " +
			"import or include directive. The user is shown a diff and may decline.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "Path of an existing JSON file, absolute or relative to the first writable root."},
    "filter": {"type": "string", "description": "The jq filter that returns the whole changed document, e.g. .title = \"New title\""}
  },
  "required": ["path", "filter"],
  "additionalProperties": false
}`),
	}
}

func (t *JQEdit) DefaultPermission() Permission { return Confirm }

func (t *JQEdit) Preview(ctx context.Context, raw json.RawMessage) (string, error) {
	p, err := t.plan(ctx, raw)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	t.pending = p
	t.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "jq_edit changes %s (%d bytes now, %d after)\n", p.path, len(p.before), len(p.after))
	if p.oneLine {
		b.WriteString("the file stays on one line; both versions are shown indented here\n")
	}
	b.WriteString(p.diff)
	return strings.TrimSuffix(b.String(), "\n"), nil
}

func (t *JQEdit) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	p := t.takePending(raw)
	if p == nil {
		var err error
		if p, err = t.plan(ctx, raw); err != nil {
			return "", err
		}
	}
	now, mode, err := p.target.read(jqEditMaxBytes, jqEditLimitMeans)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(now, p.before) {
		return "", refuse(fmt.Errorf("%s changed after the edit was worked out; nothing was written", p.path))
	}
	if err := p.target.replace(p.after, mode, true); err != nil {
		return "", err
	}
	return "edited " + p.path, nil
}

func (t *JQEdit) takePending(raw json.RawMessage) *jqEditPlan {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pending
	t.pending = nil
	if p == nil || p.call != string(raw) {
		return nil
	}
	return p
}

func (t *JQEdit) plan(ctx context.Context, raw json.RawMessage) (*jqEditPlan, error) {
	path, filter, err := decodeJQArgs(raw)
	if err != nil {
		return nil, refuse(err)
	}
	tgt, err := openTarget(t.Roots, path)
	if err != nil {
		return nil, err
	}
	before, _, err := tgt.read(jqEditMaxBytes, jqEditLimitMeans)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, refuse(fmt.Errorf("%s does not exist; jq_edit only changes an existing file", path))
	}
	if err != nil {
		return nil, err
	}
	p := &jqEditPlan{call: string(raw), path: filepath.Clean(path), target: tgt, before: before}
	if err := t.work(ctx, p, filter); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, refuse(fmt.Errorf("%s was not changed: %w", p.path, err))
	}
	return p, nil
}

func (t *JQEdit) work(ctx context.Context, p *jqEditPlan, filter string) error {
	bin, err := lookJQ(t.Binary)
	if err != nil {
		return err
	}
	original, err := readJSONText(p.before)
	if err != nil {
		return err
	}
	respelled, err := t.filterToOneValue(ctx, bin, ".", p)
	if err != nil {
		return err
	}
	result, err := t.filterToOneValue(ctx, bin, filter, p)
	if err != nil {
		return err
	}
	if was, is := jsonType(respelled), jsonType(result); was != is {
		return fmt.Errorf("the filter returned %s where the file holds %s; it must return the whole changed document", is, was)
	}

	respelledLines, err := original.layout.linesOf(respelled)
	if err != nil {
		return err
	}
	if len(respelledLines) != len(original.lines) {
		return errors.New("an object in the file has the same key twice, and jq would drop one of them")
	}
	if numbersConfused(original.lines, respelledLines) {
		return errors.New("it holds different numbers that jq reads as the same one, so an edit could change the wrong one")
	}
	resultLines, err := original.layout.linesOf(result)
	if err != nil {
		return err
	}
	ops := keepOriginalSpelling(diffLines(respelledLines, resultLines), original.lines)
	changed := 0
	var after []string
	for _, op := range ops {
		if op.kind != ' ' {
			changed++
		}
		if op.kind != '-' {
			after = append(after, op.line)
		}
	}
	if changed == 0 {
		return errors.New("the filter changes nothing in it")
	}
	if changed > maxDiffEdits {
		return fmt.Errorf("the change is too large to show: it removes and adds more than %d lines, or changes so many places "+
			"among repeated lines that they cannot be matched up; narrow the filter", maxDiffEdits)
	}

	text, err := original.layout.join(after)
	if err != nil {
		return err
	}
	p.after = text + original.trailing
	if len(p.after) > jqEditMaxBytes {
		return fmt.Errorf("the result would be more than the %d bytes %s", jqEditMaxBytes, jqEditLimitMeans)
	}
	p.oneLine = original.layout.oneLine
	p.diff = renderDiff(p.path, p.path, endLines(ops, p.oneLine || strings.Contains(original.trailing, "\n")))
	return nil
}

func (t *JQEdit) filterToOneValue(ctx context.Context, bin, filter string, p *jqEditPlan) ([]byte, error) {
	stdout := &capWriter{max: jqEditMaxOutputBytes}
	if err := runFilter(ctx, jqRun{bin: bin, timeout: t.Timeout, filter: filter, data: p.before, stdout: stdout}); err != nil {
		return nil, t.withoutFileContent(ctx, bin, filter, p, err)
	}
	if stdout.over {
		return nil, fmt.Errorf("jq returned more than %d MB", jqEditMaxOutputBytes>>20)
	}
	out := stdout.buf.Bytes()
	switch bytes.Count(out, []byte("\n")) {
	case 0:
		return nil, errors.New("the filter returned no value; it must return the whole changed document")
	case 1:
		return bytes.TrimSuffix(out, []byte("\n")), nil
	default:
		return nil, errors.New("the filter returned more than one value; it must return one, the whole changed document")
	}
}

func (t *JQEdit) withoutFileContent(ctx context.Context, bin, filter string, p *jqEditPlan, failure error) error {
	if !errors.Is(failure, errJQFailed) || t.mayRead(p) {
		return failure
	}
	onNull := runFilter(ctx, jqRun{bin: bin, timeout: t.Timeout, filter: filter, data: []byte("null"), stdout: &capWriter{}})
	if errors.Is(onNull, errJQFailed) {
		return fmt.Errorf("%w (this is the filter's error on null: the file is not in a readable folder, so its own error is not shown)", onNull)
	}
	return errors.New("jq failed, and its error is not shown because the file is not in a readable folder")
}

func (t *JQEdit) mayRead(p *jqEditPlan) bool {
	for _, d := range t.Roots.dirs {
		if d.root != p.target.root {
			continue
		}
		f, _, err := t.Readable.openRegular(filepath.Join(d.real, p.target.rel))
		if err != nil {
			return false
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(io.LimitReader(f, jqEditMaxBytes+1))
		return err == nil && bytes.Equal(data, p.before)
	}
	return false
}

func jsonType(value []byte) string {
	switch value[0] {
	case '{':
		return "an object"
	case '[':
		return "an array"
	case '"':
		return "a string"
	case 't', 'f':
		return "a boolean"
	case 'n':
		return "null"
	default:
		return "a number"
	}
}

func endLines(ops []diffOp, lastEnds bool) []diffOp {
	lastOld, lastNew := -1, -1
	for i, op := range ops {
		if op.kind != '+' {
			lastOld = i
		}
		if op.kind != '-' {
			lastNew = i
		}
	}
	for i := range ops {
		if lastEnds || (i != lastOld && i != lastNew) {
			ops[i].line += "\n"
		}
	}
	return ops
}
