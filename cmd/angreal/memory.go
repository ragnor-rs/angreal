package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ragnor-rs/angreal/internal/config"
	"github.com/ragnor-rs/angreal/internal/memory"
	"github.com/ragnor-rs/angreal/internal/terangreal"
)

// memoryCommand runs "angreal memory ...": listing and removing remembered
// notes. It reads no settings and contacts no model server, so it works
// whatever the settings say and with no server running. Errors carry their
// text made visible, since a note's id or text may be in them.
func memoryCommand(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageError{"memory takes list, or forget and an id"}
	}
	// gosec's G602 reads these as out of range whatever the check above.
	command, after := args[0], args[1:] //nolint:gosec // G602: len(args) is checked just above
	switch command {
	case "list":
		rest, err := subcommand("memory list", after, stdout)
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return usageError{"memory list takes no arguments"}
		}
		store, err := memoryStore()
		if err != nil {
			return err
		}
		return listMemory(store, stdout)
	case "forget":
		rest, err := subcommand("memory forget", after, stdout)
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return usageError{"memory forget takes one id"}
		}
		store, err := memoryStore()
		if err != nil {
			return err
		}
		e, err := store.Remove(rest[0])
		if err != nil {
			return errors.New(visible(err.Error()))
		}
		_, _ = fmt.Fprintf(stdout, "forgot %s: %s\n", e.ID, indent(visible(e.Text)))
		_, _ = io.WriteString(stdout, "No later session recalls it. Resuming a session that saved or recalled it leaves it out and tells the model it was removed; "+
			"a summary of turns that held it, and messages that repeat it, are still sent. "+
			"The transcript and the audit log on disk still hold its text.\n")
		return nil
	default:
		return usageError{fmt.Sprintf("unknown memory command %q", visible(command))}
	}
}

// memoryStore opens the memory store in angreal's state folder.
func memoryStore() (*memory.Store, error) {
	env, err := config.ProcessEnv()
	if err != nil {
		return nil, err
	}
	return memory.Open(config.MemoryDir(env)), nil
}

func listMemory(store *memory.Store, stdout io.Writer) error {
	entries, err := store.List()
	switch {
	case len(entries) == 0 && err == nil:
		_, _ = fmt.Fprintf(stdout, "nothing is remembered (%s)\n", store.Path())
	case len(entries) > 0:
		_, _ = fmt.Fprintf(stdout, "%d remembered in %s, oldest first:\n", len(entries), store.Path())
	}
	for _, e := range entries {
		_, _ = fmt.Fprintf(stdout, "\n%s  %s  %s", e.ID, e.Added.Local().Format("2006-01-02 15:04"), sourceWords(e))
		if e.Session != "" {
			_, _ = fmt.Fprintf(stdout, "  session %s", visible(e.Session))
		}
		_, _ = fmt.Fprintf(stdout, "\n    %s\n", indent(visible(e.Text)))
	}
	if err != nil {
		return errors.New(visible(err.Error()) + "; it is left as it is")
	}
	return nil
}

// sourceWords says briefly who an entry's text came from.
func sourceWords(e memory.Entry) string {
	var s string
	switch e.Source {
	case memory.SourcePerson:
		s = "said by you"
	case memory.SourceTool:
		s = "from a tool result"
	default:
		s = "the model's conclusion"
	}
	if len(e.ToolsSeen) > 0 {
		s += " (after " + visible(strings.Join(e.ToolsSeen, ", ")) + ")"
	}
	return s
}

// indent keeps the later lines of a multi-line note under its first.
func indent(s string) string {
	return strings.ReplaceAll(s, "\n", "\n    ")
}

// openMemory sets up a session's memory, when the settings turn it on, and
// returns it with the banner line saying what state it is in. The store is
// read once here, so a damaged file is told before the first prompt.
func openMemory(s *config.Settings) (*terangreal.Memory, string) {
	if !s.Memory.Enabled {
		return nil, "off (memory.enabled is not set in the settings)"
	}
	m := &terangreal.Memory{Store: memory.Open(s.MemoryDir), MaxRecallBytes: s.Memory.MaxRecallBytes}
	entries, err := m.Store.List()
	if err != nil {
		m.Fail(err)
		return m, "NOT IN USE — " + visible(err.Error()) + "; this session runs without memory and the file is left as it is"
	}
	return m, fmt.Sprintf("on, %d notes in %s (shared by every session; `angreal memory list` shows them)", len(entries), s.MemoryDir)
}

// wireMemory connects a session's memory to the terminal: each note saved is
// shown, and a failure is told once.
func wireMemory(m *terangreal.Memory, w io.Writer, printer *chunkPrinter, session string) {
	if m == nil {
		return
	}
	m.Session = session
	m.OnAdd = func(e memory.Entry) {
		printer.End()
		_, _ = fmt.Fprintf(w, "\n[memory: saved note %s: %s]\n", e.ID, visible(memory.OneLine(e.Text)))
	}
	m.OnFault = func(err error) {
		printer.End()
		_, _ = fmt.Fprintf(w, "\n[memory: %s; the rest of this session runs without memory, and the memory file is left as it was]\n",
			visible(err.Error()))
	}
}

// resumedSummary stands in the tools seen for the summary a resumed
// conversation opens with: it may restate any tool result of the turns it
// replaced, whose tool messages are no longer there to name.
const resumedSummary = "summary of earlier turns"

// sessionName names a session in the notes it saves: its transcript, or its
// start time where it is not recorded.
func sessionName(transcriptPath string, started time.Time) string {
	if transcriptPath != "" {
		return transcriptPath
	}
	return "unrecorded, started " + started.Format(time.RFC3339)
}
