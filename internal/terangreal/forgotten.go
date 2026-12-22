package terangreal

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/memory"
)

// UnidentifiedNote stands for the id of a note in a recall result that
// cannot be told, so it cannot be looked up in the memory file.
const UnidentifiedNote = "unidentified"

// NoteCheck leaves out of a recorded conversation the notes that are not in
// the memory file now. A note is sent again only where its id is found there;
// the model is told of each one left out.
type NoteCheck struct {
	store *memory.Store
	read  bool
	held  map[string]bool
	fault error
}

// CheckNotes returns a check against store, which is read once, when the
// first note is met: a conversation with no notes reads nothing.
func CheckNotes(store *memory.Store) *NoteCheck {
	return &NoteCheck{store: store}
}

// Fault says why the memory file could not be read whole, or nil where it was
// or no note needed it. Notes before a damaged line are still found.
func (c *NoteCheck) Fault() error { return c.fault }

func (c *NoteCheck) holds(id string) bool {
	if !c.read {
		c.read = true
		var entries []memory.Entry
		entries, c.fault = c.store.List()
		c.held = make(map[string]bool, len(entries))
		for _, e := range entries {
			c.held[e.ID] = true
		}
	}
	return c.held[id]
}

const (
	removedStatement   = "[note %s was removed from memory by the person; its text is left out]"
	uncheckedStatement = "[note %s could not be checked against the memory file; its text is left out]"
)

// statement is what the model is given in place of a note's text.
func (c *NoteCheck) statement(id string) string {
	if c.fault != nil || id == UnidentifiedNote {
		return fmt.Sprintf(uncheckedStatement, id)
	}
	return fmt.Sprintf(removedStatement, id)
}

// The forms remember and recall results are recorded in.
var (
	savedForm     = regexp.MustCompile(`^` + savedResult + `(\S+)$`)
	noteForm      = regexp.MustCompile(`^\[note (.+?), saved \d{4}-\d{2}-\d{2}, `)
	statementForm = regexp.MustCompile(`^\[note ([^\s,]+) (?:was removed from memory by the person|could not be checked against the memory file); its text is left out\]$`)
	closingForm   = regexp.MustCompile(`^(?:` + strings.Join([]string{
		`\(nothing is remembered yet\)`,
		`\(no note matches the query\)`,
		`\(\d+ matching notes not shown: the first is longer than the \d+-byte recall limit, which the settings' memory\.max_recall_bytes raises\)`,
		`\(\d+ more matching notes not shown: over the \d+-byte recall limit; a narrower query finds them\)`,
		`\(\d+ notes did not match the query\)`,
		`\[truncated: showing the first \d+ of \d+ bytes\]`,
	}, `|`) + `)$`)
)

// LeaveOut returns the conversation without the text of notes that are not in
// the memory file: a remember call's text and a recall result's line are each
// replaced by a statement saying so. Everything else, a call that saved
// nothing included, is as it was, and msgs is not changed. The ids left out
// are returned in the order met, each once, those an earlier resume left out
// included.
func (c *NoteCheck) LeaveOut(msgs []llm.Message) ([]llm.Message, []string) {
	out := slices.Clone(msgs)
	var ids []string
	leave := func(id string) {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	reply := -1    // the latest assistant message
	var open []int // its calls still awaiting a result
	for i, m := range out {
		switch m.Role {
		case llm.RoleAssistant:
			reply, open = i, nil
			for n := range m.ToolCalls {
				open = append(open, n)
			}
		case llm.RoleTool:
			// Ids may repeat: a result answers the first open call with its
			// id, as a transcript is read.
			at := slices.IndexFunc(open, func(n int) bool { return out[reply].ToolCalls[n].ID == m.ToolCallID })
			if at < 0 {
				continue
			}
			n := open[at]
			open = slices.Delete(open, at, at+1)
			switch call := out[reply].ToolCalls[n]; call.Name {
			case "remember":
				saved := savedForm.FindStringSubmatch(m.Content)
				if saved == nil || c.holds(saved[1]) {
					continue
				}
				leave(saved[1])
				calls := slices.Clone(out[reply].ToolCalls)
				calls[n].Arguments = c.withoutText(call.Arguments, saved[1])
				out[reply].ToolCalls = calls
			case "recall":
				out[i].Content = c.recalled(m.Content, leave)
			}
		}
	}
	return out, ids
}

// withoutText is a remember call's arguments with the statement for its text.
// They are built anew: the recorded ones may hold the text under a repeated
// or differently cased key as well.
func (c *NoteCheck) withoutText(args json.RawMessage, id string) json.RawMessage {
	var a rememberArgs
	_ = json.Unmarshal(args, &a) // unreadable arguments leave no source to keep
	// A statement from an earlier resume stays as it was sent then.
	if m := statementForm.FindStringSubmatch(a.Text); m == nil || m[1] != id {
		a.Text = c.statement(id)
	}
	if !slices.Contains(memory.Sources, a.Source) {
		a.Source = memory.SourceModel
	}
	built, _ := json.Marshal(a) // two strings always marshal
	return built
}

// recalled is a recall result without the notes that are not in the memory
// file, each told to leave. A line that belongs to no note that can be named
// is left out too, since its note cannot be looked up.
func (c *NoteCheck) recalled(result string, leave func(string)) string {
	if strings.HasPrefix(result, "error: ") {
		return result
	}
	var kept []string
	// What the latest note line decided: a line of no known form is the rest
	// of that note, and goes with it.
	const (
		none = iota
		keep
		drop
	)
	note := none
	leaveOut := func(id string) {
		note = drop
		leave(id)
		kept = append(kept, c.statement(id))
	}
	for i, line := range strings.Split(result, "\n") {
		if i == 0 && line+"\n" == recallHeader {
			kept = append(kept, line)
			continue
		}
		// Before the statement: a note whose text imitates one is a note.
		if m := noteForm.FindStringSubmatch(line); m != nil {
			// holds first: statement depends on what reading the file gave.
			if c.holds(m[1]) {
				note = keep
				kept = append(kept, line)
			} else {
				leaveOut(m[1])
			}
			continue
		}
		if m := statementForm.FindStringSubmatch(line); m != nil {
			note = none
			if m[1] == UnidentifiedNote || !c.holds(m[1]) {
				leave(m[1])
			}
			kept = append(kept, line)
			continue
		}
		switch {
		case closingForm.MatchString(line):
			note = none
			kept = append(kept, line)
		case note == none || strings.HasPrefix(line, "[note "):
			leaveOut(UnidentifiedNote)
		case note == keep:
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}
