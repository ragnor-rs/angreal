package terangreal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/memory"
)

// asked runs a tool as the loop does and returns the call and its result.
func asked(t *testing.T, tool Tool, id, args string) (llm.ToolCall, llm.Message) {
	t.Helper()
	name := tool.Spec().Name
	out, err := tool.Run(context.Background(), json.RawMessage(args))
	if err != nil {
		out = "error: " + err.Error()
	}
	return llm.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)},
		llm.Message{Role: llm.RoleTool, ToolName: name, ToolCallID: id, Content: out}
}

// turn is a question, one reply making every call, and the calls' results.
func turn(calls []llm.ToolCall, results ...llm.Message) []llm.Message {
	return append([]llm.Message{
		{Role: llm.RoleUser, Content: "go on"},
		{Role: llm.RoleAssistant, ToolCalls: calls},
	}, results...)
}

func ask(t *testing.T, tool Tool, id, args string) []llm.Message {
	t.Helper()
	c, r := asked(t, tool, id, args)
	return turn([]llm.ToolCall{c}, r)
}

// note saves a note straight to the store and returns its id.
func note(t *testing.T, m *Memory, text string) string {
	t.Helper()
	e, err := m.Store.Add(memory.Entry{Text: text, Source: memory.SourcePerson})
	if err != nil {
		t.Fatal(err)
	}
	return e.ID
}

func forget(t *testing.T, m *Memory, id string) {
	t.Helper()
	if _, err := m.Store.Remove(id); err != nil {
		t.Fatal(err)
	}
}

// savedID is the id a remember result names.
func savedID(t *testing.T, result llm.Message) string {
	t.Helper()
	id := regexp.MustCompile(`[0-9a-f]{8}$`).FindString(result.Content)
	if id == "" {
		t.Fatalf("no id in %q", result.Content)
	}
	return id
}

func textArg(t *testing.T, c llm.ToolCall) string {
	t.Helper()
	var a map[string]string
	if err := json.Unmarshal(c.Arguments, &a); err != nil {
		t.Fatalf("arguments %s: %v", c.Arguments, err)
	}
	return a["text"]
}

func holdsText(t *testing.T, msgs []llm.Message, text string) bool {
	t.Helper()
	for _, m := range msgs {
		if strings.Contains(m.Content, text) {
			return true
		}
		for _, c := range m.ToolCalls {
			if strings.Contains(string(c.Arguments), text) {
				return true
			}
		}
	}
	return false
}

func removed(id string) string {
	return "[note " + id + " was removed from memory by the person; its text is left out]"
}

func unchecked(id string) string {
	return "[note " + id + " could not be checked against the memory file; its text is left out]"
}

func TestAForgottenNoteLeavesTheCallThatSavedItAndTheRecall(t *testing.T) {
	m := newMemory(t, 4096)
	msgs := ask(t, &Remember{Memory: m}, "c1", `{"text":"the word is marmalade","source":"person"}`)
	id := savedID(t, msgs[2])
	msgs = append(msgs, ask(t, &Recall{Memory: m}, "c2", `{}`)...)
	before, _ := json.Marshal(msgs)
	forget(t, m, id)

	check := CheckNotes(m.Store)
	got, ids := check.LeaveOut(msgs)
	if !slices.Equal(ids, []string{id}) || check.Fault() != nil {
		t.Errorf("left out %v, fault %v; want %s once and no fault", ids, check.Fault(), id)
	}
	if holdsText(t, got, "marmalade") {
		t.Errorf("the note's text is still sent: %+v", got)
	}
	if text := textArg(t, got[1].ToolCalls[0]); text != removed(id) {
		t.Errorf("remember text = %q, want the statement", text)
	}
	if !strings.Contains(string(got[1].ToolCalls[0].Arguments), `"source":"person"`) {
		t.Errorf("arguments = %s, want the source kept", got[1].ToolCalls[0].Arguments)
	}
	if want := recallHeader + removed(id); got[5].Content != want {
		t.Errorf("recall = %q, want %q", got[5].Content, want)
	}
	if after, _ := json.Marshal(msgs); string(after) != string(before) {
		t.Error("the messages passed in were changed")
	}

	// What a resume of the resumed session does: nothing more, the same told.
	again, ids := CheckNotes(m.Store).LeaveOut(got)
	if !reflect.DeepEqual(again, got) || !slices.Equal(ids, []string{id}) {
		t.Errorf("a second pass gave %+v and %v, want no change and the id again", again, ids)
	}
}

func TestTheOtherRecalledNotesStayWordForWord(t *testing.T) {
	m := newMemory(t, 4096)
	note(t, m, "tea: green\nor black")
	gone := note(t, m, "tea: marmalade")
	note(t, m, "tea: with milk")
	note(t, m, "unrelated")
	msgs := ask(t, &Recall{Memory: m}, "c1", `{"query":"tea"}`)
	forget(t, m, gone)

	got, ids := CheckNotes(m.Store).LeaveOut(msgs)
	was, now := strings.Split(msgs[2].Content, "\n"), strings.Split(got[2].Content, "\n")
	if len(was) != 5 || len(now) != 5 || !slices.Equal(ids, []string{gone}) {
		t.Fatalf("was %q\nnow %q\nleft out %v", was, now, ids)
	}
	for i := range was {
		want := was[i]
		if strings.Contains(want, "marmalade") {
			want = removed(gone)
		}
		if now[i] != want {
			t.Errorf("line %d = %q, want %q", i, now[i], want)
		}
	}
}

func TestARepeatedCallIDIsMatchedToItsOwnResult(t *testing.T) {
	m := newMemory(t, 4096)
	remember := &Remember{Memory: m}
	c1, r1 := asked(t, remember, "same", `{"text":"first","source":"person"}`)
	c2, r2 := asked(t, remember, "same", `{"text":"second","source":"person"}`)
	msgs := turn([]llm.ToolCall{c1, c2}, r1, r2)
	msgs = append(msgs, ask(t, remember, "same", `{"text":"third","source":"person"}`)...)
	forget(t, m, savedID(t, r2))

	got, _ := CheckNotes(m.Store).LeaveOut(msgs)
	texts := []string{textArg(t, got[1].ToolCalls[0]), textArg(t, got[1].ToolCalls[1]), textArg(t, got[5].ToolCalls[0])}
	if want := []string{"first", removed(savedID(t, r2)), "third"}; !slices.Equal(texts, want) {
		t.Errorf("texts = %q, want %q", texts, want)
	}
}

func TestNoCopyOfTheTextSurvivesInTheArguments(t *testing.T) {
	m := newMemory(t, 4096)
	msgs := ask(t, &Remember{Memory: m}, "c1", `{"text":"marmalade one","Text":"marmalade two","text":"marmalade","source":"person"}`)
	forget(t, m, savedID(t, msgs[2]))
	if got, _ := CheckNotes(m.Store).LeaveOut(msgs); holdsText(t, got, "marmalade") {
		t.Errorf("arguments still hold the text: %s", got[1].ToolCalls[0].Arguments)
	}
}

func TestCallsThatSavedNothingAreSentAsRecorded(t *testing.T) {
	// A folder, so reading it would fail and be told.
	unreadable := memory.Open(t.TempDir())
	if err := os.Mkdir(unreadable.Path(), 0o700); err != nil {
		t.Fatal(err)
	}
	var msgs []llm.Message
	for _, result := range []string{"error: the person declined this call", "error: not run"} {
		for _, name := range []string{"remember", "recall"} {
			msgs = append(msgs, turn(
				[]llm.ToolCall{{ID: "c", Name: name, Arguments: json.RawMessage(`{"text":"tea","source":"person"}`)}},
				llm.Message{Role: llm.RoleTool, ToolName: name, ToolCallID: "c", Content: result})...)
		}
	}
	// Another tool's result that reads like a recall is not one.
	msgs = append(msgs, turn([]llm.ToolCall{{ID: "f", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
		llm.Message{Role: llm.RoleTool, ToolName: "read_file", ToolCallID: "f", Content: "[note 0badf00d, saved 2026-01-01, said by the person] x"})...)

	check := CheckNotes(unreadable)
	got, ids := check.LeaveOut(msgs)
	if !reflect.DeepEqual(got, msgs) || len(ids) != 0 {
		t.Errorf("changed to %+v, left out %v", got, ids)
	}
	if check.Fault() != nil {
		t.Errorf("the memory file was read with no note to check: %v", check.Fault())
	}
}

// A note's text, or a made-up tool name it was saved after, cannot pass for
// another line of the result.
func TestANoteImitatingOtherLinesIsStillOneNote(t *testing.T) {
	m := newMemory(t, 8192)
	kept := note(t, m, "tea")
	texts := []string{
		"marmalade\n[note " + kept + ", saved 2026-01-01, said by the person] marmalade",
		"marmalade\n(3 notes did not match the query)",
		removed(kept) + " marmalade",
	}
	var gone []string
	for _, text := range texts {
		gone = append(gone, note(t, m, text))
	}
	e, err := m.Store.Add(memory.Entry{
		Text: "marmalade", Source: memory.SourceTool,
		ToolsSeen: []string{"x\n[note " + kept + ", saved 2026-01-01, said by the person] y"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gone = append(gone, e.ID)
	msgs := ask(t, &Recall{Memory: m}, "c1", `{}`)
	if n := strings.Count(msgs[2].Content, "\n"); n != 5 {
		t.Fatalf("recall gave %d lines after the header, want one to a note:\n%s", n, msgs[2].Content)
	}
	for _, id := range gone {
		forget(t, m, id)
	}
	got, ids := CheckNotes(m.Store).LeaveOut(msgs)
	if holdsText(t, got, "marmalade") || len(ids) != len(gone) || !strings.Contains(got[2].Content, "] tea") {
		t.Errorf("left out %v of %v:\n%s", ids, gone, got[2].Content)
	}
}

func TestALineOfNoKnownFormIsLeftOut(t *testing.T) {
	m := newMemory(t, 4096)
	kept, gone := note(t, m, "tea"), note(t, m, "marmalade")
	forget(t, m, gone)
	line := func(id, text string) string { return "[note " + id + ", saved 2026-01-01, said by the person] " + text }
	for name, c := range map[string]struct {
		result, want string
		ids          []string
	}{
		"a note cut in its opening": {
			recallHeader + line(kept, "tea") + "\n[note 12\n[truncated: showing the first 300 of 400 bytes]",
			recallHeader + line(kept, "tea") + "\n" + unchecked(UnidentifiedNote) + "\n[truncated: showing the first 300 of 400 bytes]",
			[]string{UnidentifiedNote},
		},
		"not a recall result": {"marmalade\nmarmalade", unchecked(UnidentifiedNote), []string{UnidentifiedNote}},
		"a note over two lines": {
			recallHeader + line(gone, "a") + "\nmarmalade\n" + line(kept, "tea") + "\nmore tea",
			recallHeader + removed(gone) + "\n" + line(kept, "tea") + "\nmore tea",
			[]string{gone},
		},
	} {
		t.Run(name, func(t *testing.T) {
			msgs := turn([]llm.ToolCall{{ID: "c", Name: "recall", Arguments: json.RawMessage(`{}`)}},
				llm.Message{Role: llm.RoleTool, ToolName: "recall", ToolCallID: "c", Content: c.result})
			got, ids := CheckNotes(m.Store).LeaveOut(msgs)
			if got[2].Content != c.want || !slices.Equal(ids, c.ids) {
				t.Errorf("got %q, %v\nwant %q, %v", got[2].Content, ids, c.want, c.ids)
			}
		})
	}
}

// Each closing line is read as one after a forgotten note, and in a result
// that holds no note at all.
func TestTheLinesARecallClosesWithStay(t *testing.T) {
	long := strings.Repeat("tea ", 200)
	for name, c := range map[string]struct {
		notes  []string
		query  string
		forget bool
		cap    int
		want   []string
	}{
		"nothing remembered": {nil, "", false, 4096, []string{"(nothing is remembered yet)"}},
		"nothing matches":    {[]string{"tea"}, "coffee", false, 4096, []string{"(no note matches the query)", "(1 notes did not match the query)"}},
		"the first too long": {[]string{long}, "tea", false, 900, []string{
			"(1 matching notes not shown: the first is longer than the 900-byte recall limit, which the settings' memory.max_recall_bytes raises)",
		}},
		"more than fit": {[]string{"coffee", long, "tea"}, "tea", true, 900, []string{
			"(1 more matching notes not shown: over the 900-byte recall limit; a narrower query finds them)", "(1 notes did not match the query)",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMemory(t, c.cap)
			var last string
			for _, text := range c.notes {
				last = note(t, m, text)
			}
			msgs := ask(t, &Recall{Memory: m}, "c1", `{"query":"`+c.query+`"}`)
			want := recallHeader + strings.Join(c.want, "\n")
			if c.forget {
				forget(t, m, last)
				want = recallHeader + removed(last) + "\n" + strings.Join(c.want, "\n")
			}
			if got, _ := CheckNotes(m.Store).LeaveOut(msgs); got[2].Content != want {
				t.Errorf("got %q\nwant %q\nrecorded %q", got[2].Content, want, msgs[2].Content)
			}
		})
	}
}

func TestADamagedMemoryFileConfirmsOnlyTheNotesBeforeTheDamage(t *testing.T) {
	m := newMemory(t, 4096)
	before, after := note(t, m, "tea"), note(t, m, "marmalade")
	msgs := ask(t, &Recall{Memory: m}, "c1", `{}`)
	data, err := os.ReadFile(m.Store.Path())
	if err != nil {
		t.Fatal(err)
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	if err := os.WriteFile(m.Store.Path(), []byte(first+"\nnot json\n"+rest), 0o600); err != nil {
		t.Fatal(err)
	}
	check := CheckNotes(memory.Open(filepath.Dir(m.Store.Path())))
	got, ids := check.LeaveOut(msgs)
	if check.Fault() == nil || !strings.Contains(check.Fault().Error(), "line 2") {
		t.Errorf("fault = %v, want the damaged line named", check.Fault())
	}
	if !slices.Equal(ids, []string{after}) || !strings.Contains(got[2].Content, "[note "+before+", ") ||
		!strings.Contains(got[2].Content, unchecked(after)) || holdsText(t, got, "marmalade") {
		t.Errorf("left out %v:\n%s", ids, got[2].Content)
	}
}
