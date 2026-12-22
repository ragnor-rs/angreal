// Package transcript saves a session as a JSON Lines file, one object per
// line: a session entry first, then every message of the conversation, every
// tool call's decision and every compaction, in the order they happened. A transcript holds
// enough to rebuild the conversation, and can be read without angreal.
//
// Each session gets a file of its own, readable only by its owner. Entries
// are written whole as they happen, so a session that is killed leaves every
// entry completed before it stopped. Nothing here truncates, rewrites or
// removes a transcript.
//
// Load reads one back so a session can carry on from it, and List reads the
// folder of them; both only read.
package transcript

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// Header describes the session a transcript records.
type Header struct {
	// Model is the model the settings name; empty when the server uses the
	// model it has loaded. Each reply records the model the server named.
	Model string
	// ServerModels is what the server listed as its models at the start, so
	// a session with no settings model and no reply still says what ran.
	ServerModels []string
	// Backend is the model server's base URL.
	Backend string
	Started time.Time
	// ResumedFrom is the transcript this session carried on, or "" for a
	// session started fresh.
	ResumedFrom string
}

// Writer appends entries to one session's transcript. A nil *Writer
// discards everything.
type Writer struct {
	mu   sync.Mutex
	f    *os.File
	path string
	err  error
}

// The entry types a transcript holds.
const (
	TypeSession    = "session"
	TypeMessage    = "message"
	TypeToolCall   = "tool_call"
	TypeCompaction = "compaction"
)

// RoleAngreal is the role of the session entry: angreal itself, not a
// participant in the conversation.
const RoleAngreal = "angreal"

type sessionEntry struct {
	Time         time.Time `json:"time"`
	Type         string    `json:"type"`
	Role         string    `json:"role"`
	Started      time.Time `json:"started"`
	Model        string    `json:"model"`
	ServerModels []string  `json:"server_models"`
	Backend      string    `json:"backend"`
	ResumedFrom  string    `json:"resumed_from,omitempty"`
}

type messageEntry struct {
	Time       time.Time   `json:"time"`
	Type       string      `json:"type"`
	Role       llm.Role    `json:"role"`
	Content    string      `json:"content"`
	ToolCalls  []callEntry `json:"tool_calls,omitempty"`
	Tool       string      `json:"tool,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	Truncated  bool        `json:"truncated,omitempty"`
	Model      string      `json:"model,omitempty"`
}

type callEntry struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolCallEntry struct {
	Time       time.Time       `json:"time"`
	Type       string          `json:"type"`
	Tool       string          `json:"tool"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Arguments  json.RawMessage `json:"arguments"`
	Decision   string          `json:"decision"`
	Error      string          `json:"error,omitempty"`
}

// compactionEntry records that the oldest messages after the system prompt
// were replaced by a summary. The messages it replaced stay in the
// transcript above it, so both the original and the compacted conversation
// can be rebuilt. The compacted one is rebuilt by applying each compaction
// in order to the conversation as rebuilt up to it: the system prompt, the
// summary (role SummaryRole, text Content), then every message after the
// first ReplacedMessages that followed the system prompt. After an earlier
// compaction, those first messages begin with that compaction's summary.
type compactionEntry struct {
	Time             time.Time `json:"time"`
	Type             string    `json:"type"`
	Role             string    `json:"role"`
	ReplacedMessages int       `json:"replaced_messages"`
	ReplacedTurns    int       `json:"replaced_turns"`
	SummaryRole      llm.Role  `json:"summary_role"`
	Content          string    `json:"content"`
}

// Open starts a new transcript in dir. dir and the folder holding it
// (angreal's state folder) are created owner-only, or narrowed to owner-only
// where they exist. The file is always new: an earlier session's transcript,
// or one another session is writing, is never opened.
func Open(dir string, h Header) (*Writer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil { //nolint:gosec // G703: the folder comes from angreal's settings, never from the model
		return nil, fmt.Errorf("transcript: %w", err)
	}
	// MkdirAll leaves an existing folder's mode alone.
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // G302: a folder needs its search bit to be entered; 0700 is owner-only
			return nil, fmt.Errorf("transcript: %w", err)
		}
	}
	f, path, err := create(dir, h.Started)
	if err != nil {
		return nil, fmt.Errorf("transcript: %w", err)
	}
	w := &Writer{f: f, path: path}
	if err := w.write(sessionEntry{
		Time: time.Now().UTC(), Type: TypeSession, Role: RoleAngreal,
		Started: h.Started.UTC(), Model: h.Model, ServerModels: h.ServerModels, Backend: h.Backend,
		ResumedFrom: h.ResumedFrom,
	}); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("transcript %s: %w", path, err)
	}
	return w, nil
}

// create makes a file named for the session's start, the process and a
// random suffix, failing rather than opening a file that exists.
func create(dir string, started time.Time) (*os.File, string, error) {
	for range 5 {
		var suffix [4]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, "", err
		}
		name := fmt.Sprintf("%s-%d-%s.jsonl", started.UTC().Format("20060102T150405Z"), os.Getpid(), hex.EncodeToString(suffix[:]))
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600) //nolint:gosec // the folder comes from angreal's settings, the name from the clock and a random suffix, never from the model
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, path, err
	}
	return nil, "", errors.New("could not find an unused transcript name")
}

// Path is the transcript's file, or "" for a nil Writer.
func (w *Writer) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

// Message records one message of the conversation as the model sees it.
func (w *Writer) Message(m llm.Message) {
	if w == nil {
		return
	}
	e := messageEntry{
		Time: time.Now().UTC(), Type: TypeMessage, Role: m.Role, Content: m.Content,
		Tool: m.ToolName, ToolCallID: m.ToolCallID, Truncated: m.Truncated, Model: m.Model,
	}
	for _, c := range m.ToolCalls {
		e.ToolCalls = append(e.ToolCalls, callEntry{ID: c.ID, Name: c.Name, Arguments: validJSON(c.Arguments)})
	}
	_ = w.write(e)
}

// ToolCall records the decision taken on a tool call, with the arguments it
// ran with, and the error it ended in, if any.
func (w *Writer) ToolCall(call llm.ToolCall, decision string, callErr error) {
	if w == nil {
		return
	}
	e := toolCallEntry{
		Time: time.Now().UTC(), Type: TypeToolCall, Tool: call.Name, ToolCallID: call.ID,
		Arguments: validJSON(call.Arguments), Decision: decision,
	}
	if callErr != nil {
		e.Error = callErr.Error()
	}
	_ = w.write(e)
}

// Compaction records that the replaced messages, the oldest after the system
// prompt and making up the given number of turns, were replaced by summary,
// the message the model is sent in their place.
func (w *Writer) Compaction(replacedMessages, replacedTurns int, summary llm.Message) {
	if w == nil {
		return
	}
	_ = w.write(compactionEntry{
		Time: time.Now().UTC(), Type: TypeCompaction, Role: RoleAngreal,
		ReplacedMessages: replacedMessages, ReplacedTurns: replacedTurns,
		SummaryRole: summary.Role, Content: summary.Content,
	})
}

// Err is the first write that failed. Once one has, nothing more is written.
func (w *Writer) Err() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Close closes the file.
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}

// write appends one entry as one line in a single write, so a process killed
// at any point leaves whole lines only.
func (w *Writer) write(e any) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if _, err := w.f.Write(line); err != nil {
		w.err = err
		return err
	}
	return nil
}

// validJSON keeps a line valid JSON when the model sent arguments that are
// not: they are recorded as a string.
func validJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	if json.Valid(raw) {
		return raw
	}
	quoted, _ := json.Marshal(string(raw))
	return quoted
}
