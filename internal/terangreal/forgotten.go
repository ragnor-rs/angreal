package terangreal

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/memory"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

// UnidentifiedNote stands for the id of a note the conversation does not
// give one for, so it cannot be looked up in the memory file.
const UnidentifiedNote = "unidentified"

// NoteCheck leaves out of a recorded conversation the notes that are not in
// the memory file now. A note is sent again only where its id is found there;
// the model is told of each one left out.
type NoteCheck struct {
	store *memory.Store
	read  bool
	held  map[string]bool // ids in the memory file
	texts map[string]bool // and the texts under them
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

func (c *NoteCheck) load() {
	if c.read {
		return
	}
	c.read = true
	var entries []memory.Entry
	entries, c.fault = c.store.List()
	c.held, c.texts = make(map[string]bool, len(entries)), make(map[string]bool, len(entries))
	for _, e := range entries {
		c.held[e.ID], c.texts[e.Text] = true, true
	}
}

func (c *NoteCheck) holds(id string) bool {
	c.load()
	return c.held[id]
}

// gone gives the id of the note a remember call saved, where that note is not
// in the memory file. A session killed between saving a note and recording
// the result leaves a call that may have saved one, with no id: its note is
// there only if its text is. Any other result with no id means nothing was
// saved.
func (c *NoteCheck) gone(args json.RawMessage, result string) (string, bool) {
	if saved := savedForm.FindStringSubmatch(result); saved != nil {
		return saved[1], !c.holds(saved[1])
	}
	var a rememberArgs
	if result != transcript.NotRunResult || decodeArgs(args, &a) != nil {
		return "", false
	}
	c.load()
	return UnidentifiedNote, !c.texts[a.Text]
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
	closingForm   = anyOf(recallEmpty, recallNoMatch, recallFirstTooLong, recallMore, recallUnmatched,
		"[truncated: showing the first %d of %d bytes]") // the loop's notice on a result it cut
)

// anyOf matches a whole line written with any of formats, whose only verb is %d.
func anyOf(formats ...string) *regexp.Regexp {
	for i, f := range formats {
		formats[i] = strings.ReplaceAll(regexp.QuoteMeta(f), "%d", `\d+`)
	}
	return regexp.MustCompile(`^(?:` + strings.Join(formats, `|`) + `)$`)
}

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
				id, gone := c.gone(call.Arguments, m.Content)
				if !gone {
					continue
				}
				leave(id)
				calls := slices.Clone(out[reply].ToolCalls)
				calls[n].Arguments = c.withoutText(call.Arguments, id)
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
