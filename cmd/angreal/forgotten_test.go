package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/memory"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

const autoRemember = memoryOn + "[tools.permissions]\nremember = \"auto\"\n"

// noted is a session that saved "the word is marmalade" beside a note about
// tea, recalled both, and repeated nothing: its transcript and the notes' ids.
func noted(t *testing.T, h home) (path, gone, kept string) {
	t.Helper()
	store := memory.Open(h.memoryDir())
	tea, err := store.Add(memory.Entry{Text: "likes tea\nwith milk", Source: memory.SourcePerson})
	if err != nil {
		t.Fatal(err)
	}
	srv := &scripted{replies: []string{
		`tool:remember:{"text":"the word is marmalade","source":"person"}`, "noted",
		`tool:recall:{}`, "recalled",
	}}
	h.session(t, srv.start(t), autoRemember, "keep this", "what do you know?")
	entries, err := store.List()
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries %+v, %v", entries, err)
	}
	return only(t, h.transcripts()), entries[1].ID, tea.ID
}

func (h home) transcripts() string { return filepath.Join(h.state, "angreal", "transcripts") }

func only(t *testing.T, dir string) string {
	t.Helper()
	got := files(t, dir)
	if len(got) != 1 {
		t.Fatalf("transcripts %v, want one", got)
	}
	return got[0]
}

// resumeOn resumes path against srv with the settings extra gives, and
// returns what angreal printed and the new session's transcript.
func (h home) resumeOn(t *testing.T, srv *scripted, extra, path string) (out, next string) {
	t.Helper()
	before := files(t, h.transcripts())
	settings := filepath.Join(h.dir, "config", "angreal", "settings.toml")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(fmt.Sprintf("%s\n[backend]\nurl = %q\n", extra, srv.start(t))), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := resume(t, path, "go on")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files(t, h.transcripts()) {
		if !slices.Contains(before, f) {
			next = f
		}
	}
	if next == "" {
		t.Fatal("the resumed session left no transcript")
	}
	return out, next
}

func (h home) forget(t *testing.T, id string) {
	t.Helper()
	if code, _, msg := memoryCmd("forget", id); code != 0 {
		t.Fatal(msg)
	}
}

func contents(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const repeats = "messages that repeat a note's words may still carry it"

func gone(id string) string {
	return "[note " + id + " was removed from memory by the person; its text is left out]"
}

func TestAForgottenNoteIsNotSentWhenItsSessionIsResumed(t *testing.T) {
	for name, extra := range map[string]string{"memory on": autoRemember, "memory off": ""} {
		t.Run(name, func(t *testing.T) {
			h := newHome(t)
			path, id, kept := noted(t, h)
			before := contents(t, path)
			if !strings.Contains(before, "marmalade") {
				t.Fatal("the note is not in the transcript to begin with")
			}
			h.forget(t, id)

			srv := &scripted{replies: []string{"carrying on"}}
			out, next := h.resumeOn(t, srv, extra, path)

			if len(srv.requests) != 1 || !strings.Contains(out, "carrying on") {
				t.Fatalf("%d requests; the model did not answer the next prompt:\n%s", len(srv.requests), out)
			}
			req := srv.requests[0]
			if strings.Contains(asJSON(t, req), "marmalade") {
				t.Errorf("the forgotten text reached the model:\n%s", asJSON(t, req))
			}
			// The statement stands in both places, and every call has its result.
			var asked, answered []string
			var args string
			for _, m := range req["messages"].([]any) {
				msg := m.(map[string]any)
				calls, _ := msg["tool_calls"].([]any)
				for _, c := range calls {
					call := c.(map[string]any)
					asked = append(asked, fmt.Sprint(call["id"]))
					if fn := call["function"].(map[string]any); fn["name"] == "remember" {
						args = fmt.Sprint(fn["arguments"])
					}
				}
				if msg["role"] == "tool" {
					answered = append(answered, fmt.Sprint(msg["tool_call_id"]))
				}
			}
			if !strings.Contains(args, gone(id)) {
				t.Errorf("remember arguments = %s, want the statement", args)
			}
			if len(asked) != 2 || !slices.Equal(asked, answered) {
				t.Errorf("calls %v, results %v; want each call answered once", asked, answered)
			}
			results := toolMessages(req)
			teaLine := regexp.MustCompile(`(?m)^\[note ` + kept + `, saved .*$`)
			was := teaLine.FindString(recordedRecall(t, path))
			if last := results[len(results)-1]; !strings.Contains(last, gone(id)) || was == "" || !strings.Contains(last, was) {
				t.Errorf("recall = %q, want the statement and %q", last, was)
			}

			if !strings.Contains(out, "[left out 1 note not in the memory file: "+id+";") || !strings.Contains(out, repeats) {
				t.Errorf("the note left out is not told:\n%s", out)
			}
			if contents(t, path) != before {
				t.Error("the transcript resumed from was changed")
			}
			if now := contents(t, next); strings.Contains(now, "marmalade") || strings.Count(now, gone(id)) != 2 {
				t.Errorf("the new transcript does not hold the conversation as sent:\n%s", now)
			}

			// Resuming the resumed session sends the statements as they are.
			again := &scripted{}
			out, _ = h.resumeOn(t, again, extra, next)
			first, second := req["messages"].([]any), again.requests[0]["messages"].([]any)
			if asJSON(t, second[:len(first)]) != asJSON(t, first) {
				t.Errorf("the second resume sent\n%s\nwant it to begin with\n%s", asJSON(t, second), asJSON(t, first))
			}
			if !strings.Contains(out, id) {
				t.Errorf("the note is not told again:\n%s", out)
			}
		})
	}
}

// recordedRecall is the recall result a transcript holds.
func recordedRecall(t *testing.T, path string) string {
	t.Helper()
	s, err := transcript.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range s.Messages {
		if m.ToolName == "recall" {
			return m.Content
		}
	}
	t.Fatal("no recall result")
	return ""
}

func TestNothingIsSaidWhereNoNoteWasForgotten(t *testing.T) {
	h := newHome(t)
	path, _, _ := noted(t, h)
	srv := &scripted{}
	out, _ := h.resumeOn(t, srv, autoRemember, path)
	if !strings.Contains(asJSON(t, srv.requests[0]), "the word is marmalade") {
		t.Error("a note still in memory was not sent")
	}
	for _, s := range []string{"left out", "memory file", "summary"} {
		if strings.Contains(out, s) {
			t.Errorf("output says %q with nothing forgotten:\n%s", s, out)
		}
	}
}

func TestAMemoryFileThatCannotBeCheckedKeepsUnconfirmedNotesOut(t *testing.T) {
	for name, c := range map[string]struct {
		breakIt func(t *testing.T, file string)
		why     string
		tea     bool // the note before the damage is still confirmed
	}{
		"damaged": {func(t *testing.T, file string) {
			first, rest, _ := strings.Cut(contents(t, file), "\n")
			if err := os.WriteFile(file, []byte(first+"\n{broken\n"+rest), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "line 2", true},
		"unreadable": {func(t *testing.T, file string) {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(file, 0o700); err != nil {
				t.Fatal(err)
			}
		}, "is a directory", false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHome(t)
			path, id, kept := noted(t, h)
			c.breakIt(t, filepath.Join(h.memoryDir(), "memory.jsonl"))
			srv := &scripted{}
			out, _ := h.resumeOn(t, srv, "", path)
			body := asJSON(t, srv.requests[0])
			if strings.Contains(body, "marmalade") || strings.Contains(body, "likes tea") != c.tea {
				t.Errorf("sent the wrong notes (tea wanted: %v):\n%s", c.tea, body)
			}
			if !strings.Contains(body, "[note "+id+" could not be checked against the memory file") {
				t.Errorf("the model is not told the note could not be checked:\n%s", body)
			}
			told := regexp.MustCompile(`(?m)^\[the memory file could not be checked: .*$`).FindString(out)
			if !strings.Contains(told, c.why) {
				t.Errorf("notice %q does not say why (%q):\n%s", told, c.why, out)
			}
			if !strings.Contains(out, id) || strings.Contains(out, kept) == c.tea {
				t.Errorf("the notes left out are not told as they are:\n%s", out)
			}
		})
	}
}

// summarised writes a session that saved a note in a turn since replaced by a
// summary repeating it.
func summarised(t *testing.T, h home) (path, id string) {
	t.Helper()
	e, err := memory.Open(h.memoryDir()).Add(memory.Entry{Text: "the word is marmalade", Source: memory.SourcePerson})
	if err != nil {
		t.Fatal(err)
	}
	w, err := transcript.Open(h.transcripts(), transcript.Header{Started: time.Now().Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCall{ID: "c1", Name: "remember", Arguments: json.RawMessage(`{"text":"the word is marmalade","source":"person"}`)}
	for _, m := range []llm.Message{
		{Role: llm.RoleSystem, Content: "p"},
		{Role: llm.RoleUser, Content: "keep this"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		{Role: llm.RoleTool, ToolName: "remember", ToolCallID: "c1", Content: "saved to memory as entry " + e.ID},
		{Role: llm.RoleAssistant, Content: "ok"},
		{Role: llm.RoleUser, Content: "thanks"},
		{Role: llm.RoleAssistant, Content: "welcome"},
	} {
		w.Message(m)
	}
	w.Compaction(4, 1, llm.Message{Role: llm.RoleAssistant, Content: "Earlier: the word is marmalade."})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.Path(), e.ID
}

func TestASummaryThatMayHoldAForgottenNoteIsSentAndTold(t *testing.T) {
	h := newHome(t)
	path, id := summarised(t, h)
	told := "[the summary of earlier turns is sent as recorded and may still carry 1 note not in the memory file: " + id + "]"

	out, next := h.resumeOn(t, &scripted{}, "", path)
	if strings.Contains(out, "may still carry") {
		t.Errorf("a note still in memory is told as forgotten:\n%s", out)
	}
	h.forget(t, id)
	// The session that was compacted, then the one that carried its summary.
	for _, p := range []string{path, next} {
		srv := &scripted{}
		out, _ := h.resumeOn(t, srv, "", p)
		if !strings.Contains(out, told) || !strings.Contains(out, repeats) || strings.Contains(out, "[left out") {
			t.Errorf("resuming %s: want %q and the caveat on messages told, and nothing left out:\n%s", p, told, out)
		}
		if !strings.Contains(asJSON(t, srv.requests[0]), "Earlier: the word is marmalade.") {
			t.Error("the summary was not sent as recorded")
		}
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	out, _ = h.resumeOn(t, &scripted{}, "", next)
	if !strings.Contains(out, "whether it carries a forgotten note is not known") || !strings.Contains(out, path) {
		t.Errorf("the missing earlier transcript is not told:\n%s", out)
	}
}

func TestWordsRepeatingAForgottenNoteAreSentWithTheCaveat(t *testing.T) {
	h := newHome(t)
	srv := &scripted{replies: []string{
		`tool:remember:{"text":"the word is marmalade","source":"person"}`, "I noted that the word is marmalade.",
	}}
	h.session(t, srv.start(t), autoRemember, "keep this")
	entries, err := memory.Open(h.memoryDir()).List()
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries %+v, %v", entries, err)
	}
	h.forget(t, entries[0].ID)
	next := &scripted{}
	out, _ := h.resumeOn(t, next, "", only(t, h.transcripts()))
	if n := strings.Count(asJSON(t, next.requests[0]), "marmalade"); n != 1 {
		t.Errorf("the word reached the model %d times, want once, in the model's own reply", n)
	}
	if !strings.Contains(out, repeats) {
		t.Errorf("the caveat is not told:\n%s", out)
	}
}

// A session killed between saving a note and recording the result leaves the
// call with no id to look up.
func TestANoteSavedAsTheSessionWasKilledIsSentOnlyWhileInMemory(t *testing.T) {
	h := newHome(t)
	e, err := memory.Open(h.memoryDir()).Add(memory.Entry{Text: "the word is marmalade", Source: memory.SourcePerson})
	if err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCall{ID: "c1", Name: "remember", Arguments: json.RawMessage(`{"text":"the word is marmalade","source":"person"}`)}
	path := saved(t, h.transcripts(), transcript.Header{},
		llm.Message{Role: llm.RoleUser, Content: "keep this"},
		llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}})

	srv := &scripted{}
	out, _ := h.resumeOn(t, srv, "", path)
	if !strings.Contains(asJSON(t, srv.requests[0]), "marmalade") || strings.Contains(out, "left out") {
		t.Errorf("a note still in memory was left out:\n%s", out)
	}
	h.forget(t, e.ID)
	srv = &scripted{}
	out, next := h.resumeOn(t, srv, "", path)
	if strings.Contains(asJSON(t, srv.requests[0]), "marmalade") || strings.Contains(contents(t, next), "marmalade") {
		t.Error("the forgotten text was sent or recorded again")
	}
	if !strings.Contains(out, "[left out 1 note not in the memory file: unidentified;") {
		t.Errorf("the note left out is not told:\n%s", out)
	}
}
