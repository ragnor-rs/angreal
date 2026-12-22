// Package audit writes every tool call and its result, and every compaction
// of the conversation, to a local JSON Lines file, one object per line.
package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Entry is one logged event: a tool call, or, where Event is set, something
// angreal did to the conversation itself.
type Entry struct {
	Time time.Time `json:"time"`
	// Event is empty for a tool call, and EventCompaction for a compaction.
	Event string          `json:"event,omitempty"`
	Tool  string          `json:"tool"`
	Args  json.RawMessage `json:"args,omitempty"`
	// Decision is auto, confirmed, declined, denied, refused, unknown or
	// over_limit for a tool call, and confirmed for a compaction: the
	// person's yes.
	Decision string `json:"decision"`
	Output   string `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
	// Summary, ReplacedMessages and ReplacedTurns describe a compaction:
	// the summary that took the place of the older turns, and how many
	// messages and turns it replaced.
	Summary          string `json:"summary,omitempty"`
	ReplacedMessages int    `json:"replaced_messages,omitempty"`
	ReplacedTurns    int    `json:"replaced_turns,omitempty"`
}

// EventCompaction marks an entry recording that older turns of the
// conversation were replaced by a summary.
const EventCompaction = "compaction"

// Logger appends entries to a file. A nil *Logger discards everything.
type Logger struct {
	mu  sync.Mutex
	f   *os.File
	enc *json.Encoder
}

// Open appends to path, creating it and its directory with owner-only
// permissions.
func Open(path string) (*Logger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // the log path comes from angreal's settings, never from the model
	if err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	return &Logger{f: f, enc: json.NewEncoder(f)}, nil
}

// Log writes one entry, stamping the time if it is unset.
func (l *Logger) Log(e Entry) error {
	if l == nil {
		return nil
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	if len(e.Args) > 0 && !json.Valid(e.Args) {
		// Keep the line valid JSON even when the model sent garbage.
		quoted, _ := json.Marshal(string(e.Args))
		e.Args = quoted
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.enc.Encode(e)
}

// Close closes the file.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	return l.f.Close()
}
