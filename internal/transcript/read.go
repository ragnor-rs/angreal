package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// ErrNotTranscript is wrapped by Load's error for a file that is not an
// angreal transcript: not a regular file, or one whose first line is not a
// session entry.
var ErrNotTranscript = errors.New("not an angreal transcript")

// MaxEntryBytes caps one line of a transcript. A longer line is read as a
// damaged entry rather than held in memory whole.
const MaxEntryBytes = 16 << 20

// NotRunResult is the tool result Load puts in place of one the transcript
// does not hold, so the model is told the call did not complete and every
// call in the history it is sent is answered.
const NotRunResult = "error: no result for this call was recorded in the transcript this session resumed; it was not run again"

// Session is a transcript read back.
type Session struct {
	Path string
	// ID is the file's name without .jsonl: what `angreal resume` takes.
	ID     string
	Header Header
	// SystemPrompt is the conversation's system message, kept out of
	// Messages: the prompt in force is the settings' own.
	SystemPrompt string
	// Messages is the conversation after the system message, every role as
	// recorded, with a NotRunResult after each call no result was recorded for.
	Messages []llm.Message
	// Unanswered counts the calls given a NotRunResult.
	Unanswered int
	// SummaryTurns is how many turns the summary that opens Messages stands
	// for, where the transcript's last compaction left one there; 0 where
	// Messages opens with no summary.
	SummaryTurns int
	// Replaced is every message this transcript's compactions replaced, in
	// the order they were replaced: what the summary stands for, never sent.
	Replaced []llm.Message
	// Problem is the first damaged entry, where there is one: nothing from
	// it on is in Messages.
	Problem *Problem

	// opening is the first user message the transcript records, a turn a
	// compaction replaced included.
	opening string
	// carried is the summary the session began with, where it carried one
	// over from the transcript it resumed, which holds the turns behind it.
	carried *string
}

// Summarised gives the messages the summary that opens Messages stands for,
// following a summary carried over from an earlier session back through the
// transcripts it was resumed from. Where one of those cannot be read, or does
// not hold the summary, it returns what it gathered with an error naming it.
// It only reads.
func (s *Session) Summarised() ([]llm.Message, error) {
	out := slices.Clone(s.Replaced)
	visited := []string{filepath.Clean(s.Path)}
	for at := s; at.carried != nil; {
		from := at.Header.ResumedFrom
		if from == "" {
			return out, fmt.Errorf("%s does not name the transcript its summary came from", at.Path)
		}
		if slices.Contains(visited, filepath.Clean(from)) {
			return out, fmt.Errorf("%s names a transcript already followed as the one it resumed: %s", at.Path, from)
		}
		visited = append(visited, filepath.Clean(from))
		earlier, err := Load(from)
		if err != nil {
			return out, fmt.Errorf("read %s: %w", from, err)
		}
		// Another summary, or none, means the one carried over cannot be
		// read there: damage before it stops the load short of it.
		if earlier.SummaryTurns == 0 || earlier.Messages[0].Content != *at.carried {
			return out, fmt.Errorf("%s does not hold the summary that can be read in %s", from, at.Path)
		}
		out = append(out, earlier.Replaced...)
		at = earlier
	}
	return out, nil
}

// Problem names a damaged entry.
type Problem struct {
	Line   int    // 1-based line of the entry
	Reason string // what is wrong with it
	// Skipped counts the lines not loaded: the damaged one and every later one.
	Skipped int
}

// RecordedModels is what the transcript says the session ran on: the model
// the settings named, else the one the last reply named, else every model the
// server listed at the start, any of which may have answered.
func (s *Session) RecordedModels() []string {
	if s.Header.Model != "" {
		return []string{s.Header.Model}
	}
	for i := len(s.Messages) - 1; i >= 0; i-- {
		if m := s.Messages[i]; m.Role == llm.RoleAssistant && m.Model != "" {
			return []string{m.Model}
		}
	}
	return s.Header.ServerModels
}

// RecordedModel is RecordedModels written as one name.
func (s *Session) RecordedModel() string {
	return strings.Join(s.RecordedModels(), ", ")
}

// Opening is the first user message the transcript records, one a
// compaction later replaced included, so a session is known by how it began;
// "" where there is none.
func (s *Session) Opening() string {
	if s.opening != "" {
		return s.opening
	}
	for _, m := range s.Messages {
		if m.Role == llm.RoleUser {
			return m.Content
		}
	}
	return ""
}

// entryIn is any transcript line, read with the fields every type may carry.
type entryIn struct {
	Type         string      `json:"type"`
	Role         string      `json:"role"`
	Started      time.Time   `json:"started"`
	Model        string      `json:"model"`
	ServerModels []string    `json:"server_models"`
	Backend      string      `json:"backend"`
	ResumedFrom  string      `json:"resumed_from"`
	Content      string      `json:"content"`
	ToolCalls    []callEntry `json:"tool_calls"`
	Tool         string      `json:"tool"`
	ToolCallID   string      `json:"tool_call_id"`
	Truncated    bool        `json:"truncated"`
	// A compaction entry's own fields.
	ReplacedMessages *int     `json:"replaced_messages"`
	ReplacedTurns    *int     `json:"replaced_turns"`
	SummaryRole      llm.Role `json:"summary_role"`
}

// Load reads the transcript at path. It only reads: the file and its folder
// are left as they were. A file that does not exist or cannot be opened gives
// an error fs.ErrNotExist or fs.ErrPermission still match; a file that is not
// a transcript gives one wrapping ErrNotTranscript. A damaged entry is not an
// error: the entries before it are returned, with the Problem named.
func Load(path string) (*Session, error) {
	// Non-blocking, so a named pipe at the path cannot hang the read.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: the path is the person's own argument or angreal's transcript folder, never model input
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", ErrNotTranscript)
	}

	r := bufio.NewReader(f)
	first, complete, tooLong, err := readLine(r)
	if err != nil {
		return nil, err
	}
	var head entryIn
	switch {
	case tooLong || len(first) == 0 && !complete:
		return nil, fmt.Errorf("%w: its first line is not a session entry", ErrNotTranscript)
	case json.Unmarshal(first, &head) != nil || head.Type != TypeSession || head.Role != RoleAngreal:
		return nil, fmt.Errorf("%w: its first line is not a session entry", ErrNotTranscript)
	case !complete:
		return nil, fmt.Errorf("%w: its session entry is cut off", ErrNotTranscript)
	}

	s := &Session{
		Path: path,
		ID:   strings.TrimSuffix(filepath.Base(path), ".jsonl"),
		Header: Header{
			Model: head.Model, ServerModels: head.ServerModels, Backend: head.Backend,
			Started: head.Started, ResumedFrom: head.ResumedFrom,
		},
	}
	b := builder{s: s}
	for line := 2; ; line++ {
		raw, complete, tooLong, err := readLine(r)
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 && !complete && !tooLong {
			break // end of file
		}
		reason := ""
		switch {
		case tooLong:
			reason = fmt.Sprintf("longer than the %d-byte limit for an entry", MaxEntryBytes)
		case !complete:
			reason = "cut off: the line has no line end"
		default:
			reason = b.add(raw)
		}
		if reason != "" {
			skipped, err := countLines(r)
			if err != nil {
				return nil, err
			}
			s.Problem = &Problem{Line: line, Reason: reason, Skipped: skipped + 1}
			break
		}
	}
	b.answerOpen()
	return s, nil
}

// builder turns entries into the conversation, checking each one.
type builder struct {
	s *Session
	// open is the latest reply's calls still awaiting a result.
	open []llm.ToolCall
}

// add takes one entry, or returns why it is damaged.
func (b *builder) add(raw []byte) string {
	var e entryIn
	if err := json.Unmarshal(raw, &e); err != nil {
		return "not a valid entry: " + err.Error()
	}
	switch e.Type {
	case TypeToolCall:
		return "" // a decision: the message after it carries the result
	case TypeSession:
		return "a second session entry"
	case TypeCompaction:
		return b.compact(e)
	case TypeMessage:
	default:
		return fmt.Sprintf("an entry of unknown type %q", e.Type)
	}

	m := llm.Message{Role: llm.Role(e.Role), Content: e.Content}
	switch m.Role {
	case llm.RoleSystem:
		if len(b.s.Messages) > 0 || b.s.SystemPrompt != "" {
			return "a system message after the conversation began"
		}
		b.s.SystemPrompt = e.Content
		return ""
	case llm.RoleUser:
		b.answerOpen()
		if b.s.opening == "" {
			b.s.opening = e.Content
		}
	case llm.RoleAssistant:
		b.answerOpen()
		m.Truncated, m.Model = e.Truncated, e.Model
		// A call is kept as the server sent it: an empty name, or an id a
		// reply repeats, is what the loop answered and recorded at the time.
		for _, c := range e.ToolCalls {
			if c.ID == "" {
				return "a tool call with no id"
			}
			m.ToolCalls = append(m.ToolCalls, llm.ToolCall{ID: c.ID, Name: c.Name, Arguments: object(c.Arguments)})
		}
		b.open = m.ToolCalls
	case llm.RoleTool:
		if e.ToolCallID == "" {
			return "a tool result with no tool_call_id"
		}
		// The first call still awaiting a result under this id, so a
		// repeated id is answered once per call, in order.
		i := slices.IndexFunc(b.open, func(c llm.ToolCall) bool { return c.ID == e.ToolCallID })
		if i < 0 {
			return fmt.Sprintf("a tool result for call %q, which no reply before it awaits", e.ToolCallID)
		}
		b.open = slices.Delete(slices.Clone(b.open), i, i+1)
		m.ToolName, m.ToolCallID = e.Tool, e.ToolCallID
	default:
		return fmt.Sprintf("a message with unknown role %q", e.Role)
	}
	b.s.Messages = append(b.s.Messages, m)
	return ""
}

// compact applies a compaction entry: the conversation becomes the summary
// followed by every message after the first ReplacedMessages, so a resumed
// session carries on the conversation the model was last sent. The replaced
// messages are still in the transcript above the entry.
func (b *builder) compact(e entryIn) string {
	msgs := b.s.Messages
	switch {
	case len(b.open) > 0:
		// angreal compacts only between turns, when every call has its result.
		return "a compaction while tool calls still await their results"
	case e.ReplacedMessages == nil || e.ReplacedTurns == nil:
		return "a compaction with no replaced_messages or replaced_turns"
	case e.SummaryRole != llm.RoleAssistant:
		return fmt.Sprintf("a compaction whose summary has role %q, not assistant", e.SummaryRole)
	case *e.ReplacedTurns <= 0:
		return fmt.Sprintf("a compaction standing for %d turns", *e.ReplacedTurns)
	case *e.ReplacedMessages < 0 || *e.ReplacedMessages > len(msgs):
		return fmt.Sprintf("a compaction replacing %d messages of the %d before it", *e.ReplacedMessages, len(msgs))
	case *e.ReplacedMessages < len(msgs) && msgs[*e.ReplacedMessages].Role != llm.RoleUser:
		return "a compaction whose cut does not fall just before a user message"
	}
	if *e.ReplacedMessages == 0 {
		b.s.carried = &e.Content // only a resumed session records one
	}
	b.s.Replaced = append(b.s.Replaced, msgs[:*e.ReplacedMessages]...)
	kept := msgs[*e.ReplacedMessages:]
	b.s.Messages = append([]llm.Message{{Role: llm.RoleAssistant, Content: e.Content}}, kept...)
	b.s.SummaryTurns = *e.ReplacedTurns
	return ""
}

// answerOpen gives every call still awaiting a result the NotRunResult, right
// after the results that were recorded for its reply.
func (b *builder) answerOpen() {
	for _, c := range b.open {
		b.s.Messages = append(b.s.Messages, llm.Message{
			Role: llm.RoleTool, ToolName: c.Name, ToolCallID: c.ID, Content: NotRunResult,
		})
		b.s.Unanswered++
	}
	b.open = nil
}

// object keeps recorded arguments that are a JSON object, and gives anything
// else as an empty one, as the model server was sent at the time.
func object(raw json.RawMessage) json.RawMessage {
	if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '{' && json.Valid(t) {
		return raw
	}
	return json.RawMessage("{}")
}

// readLine reads one line without its line end. complete is false for a last
// line with no line end, and for end of file, where line is empty too. A line
// longer than MaxEntryBytes is read past and reported tooLong, not kept.
func readLine(r *bufio.Reader) (line []byte, complete, tooLong bool, err error) {
	for {
		frag, err := r.ReadSlice('\n')
		if !tooLong && len(line)+len(frag) > MaxEntryBytes+1 {
			tooLong, line = true, nil
		}
		if !tooLong {
			line = append(line, frag...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if tooLong {
				return nil, false, true, nil
			}
			return line, false, false, nil
		case err != nil:
			return nil, false, false, err
		}
		if tooLong {
			return nil, true, true, nil
		}
		return line[:len(line)-1], true, false, nil
	}
}

// countLines counts the lines left in r, a last one with no line end included.
func countLines(r *bufio.Reader) (int, error) {
	n := 0
	for {
		line, complete, tooLong, err := readLine(r)
		if err != nil {
			return 0, err
		}
		if len(line) == 0 && !complete && !tooLong {
			return n, nil
		}
		n++
	}
}
