package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
)

const (
	firstAnswer = "Here is **bold**\n"
	lastAnswer  = "# Done\n- item `x`"
)

// markdownServer is a model server whose first reply is Markdown followed by
// one list_dir call, and whose later replies are Markdown only. It keeps the
// body of every chat request it was sent.
func markdownServer(t *testing.T) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"m"}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		content := func(s string) {
			q, _ := json.Marshal(s)
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", q)
		}
		if n == 1 {
			content("Here is **bo")
			content("ld**\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"list_dir","arguments":"{\"path\":\".\"}"}}]}}]}`+"\n\n")
		} else {
			content("# Done\n- item ")
			content("`x`")
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1", func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

// lastStyle is the last escape sequence in s, or "" if there is none.
func lastStyle(s string) string {
	i := strings.LastIndex(s, "\x1b[")
	if i < 0 {
		return ""
	}
	end := strings.IndexByte(s[i:], 'm')
	return s[i : i+end+1]
}

func TestAnswersAreRenderedOnATerminal(t *testing.T) {
	url, bodies := markdownServer(t)
	out, state := sessionOn(t, url, "", true, "look around")

	if !strings.Contains(out, "markdown: rendered\n") {
		t.Errorf("the banner does not say answers are rendered:\n%s", out)
	}
	if want := "Here is " + bold + "bold" + reset + "\n"; !strings.Contains(out, want) {
		t.Errorf("first answer not rendered; output:\n%q", out)
	}
	tool := "\n[list_dir {\"path\":\".\"}: auto]\n"
	i := strings.Index(out, tool)
	if i < 0 {
		t.Fatalf("tool line %q changed or missing; output:\n%q", tool, out)
	}
	if s := lastStyle(out[:i]); s != reset {
		t.Errorf("styling before the tool line was left as %q", s)
	}
	if want := boldUnd + "Done" + reset + "\n" + "• item " + faint + "x" + reset; !strings.Contains(out, want) {
		t.Errorf("last answer not rendered; output:\n%q", out)
	}
	if s := lastStyle(out); s != reset {
		t.Errorf("the session ended with styling %q left on", s)
	}

	// The model and the transcript get what the model wrote.
	sent := bodies()
	if len(sent) != 2 {
		t.Fatalf("%d requests, want 2", len(sent))
	}
	raw, _ := json.Marshal(firstAnswer)
	if !strings.Contains(sent[1], strings.Trim(string(raw), `"`)) || strings.Contains(sent[1], `\u001b`) {
		t.Errorf("the conversation sent back is not the raw answer:\n%s", sent[1])
	}
	files, err := filepath.Glob(filepath.Join(state, "angreal", "transcripts", "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("transcripts = %v (%v), want one", files, err)
	}
	var replies []any
	for _, e := range jsonLines(t, files[0]) {
		if e["role"] == "assistant" {
			replies = append(replies, e["content"])
		}
	}
	if len(replies) != 2 || replies[0] != firstAnswer || replies[1] != lastAnswer {
		t.Errorf("transcript replies = %q, want %q and %q", replies, firstAnswer, lastAnswer)
	}
}

func TestAnswersAreNotRenderedOffATerminal(t *testing.T) {
	url, _ := markdownServer(t)
	out, _ := sessionOn(t, url, "", false, "look around")
	if !strings.Contains(out, "markdown: not rendered (output is not a terminal)\n") {
		t.Errorf("the banner does not say why answers are not rendered:\n%s", out)
	}
	if !strings.Contains(out, firstAnswer+"\n[list_dir") || !strings.Contains(out, lastAnswer+"\n") {
		t.Errorf("the answers were not printed as written:\n%q", out)
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("output that is not a terminal carries escape sequences:\n%q", out)
	}
}

func TestRenderingTurnedOffPrintsAnswersAsBefore(t *testing.T) {
	url, _ := markdownServer(t)
	out, _ := sessionOn(t, url, "[display]\nmarkdown = false", true, "look around")
	if !strings.Contains(out, "markdown: not rendered (display.markdown = false in the settings)\n") {
		t.Errorf("the banner does not say rendering is off:\n%s", out)
	}
	if !strings.Contains(out, firstAnswer+"\n[list_dir") || !strings.Contains(out, lastAnswer+"\n") {
		t.Errorf("the answers were not printed as written:\n%q", out)
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("with rendering off, answers carry styling:\n%q", out)
	}
}

// reasoningServer is a model server whose first reply is reasoning followed
// directly by one list_dir call, with no answer text between them, and whose
// later replies are Markdown.
func reasoningServer(t *testing.T) string {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"m"}]}`)
			return
		}
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"reasoning":"hmm **r**"}}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"list_dir","arguments":"{\"path\":\".\"}"}}]}}]}`+"\n\n")
		} else {
			q, _ := json.Marshal(lastAnswer)
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", q)
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// The conversation printed by a session with reasoningServer, from the start
// of the reasoning to the end of the last answer, exactly as angreal printed
// it before answers were rendered: unchanged wherever rendering is not on.
const (
	question      = "list_dir wants to run with arguments:\n  {\"path\":\".\"}\nAllow? [y/N] "
	toolConfirmed = "\n[list_dir {\"path\":\".\"}: confirmed]\n"
	goldenPiped   = "[thinking]\nhmm **r**\n" + question + "\n[/thinking]\n" + toolConfirmed + lastAnswer + "\n"
	goldenTermRaw = "\x1b[2mhmm **r**\n" + question + "\x1b[0m\n" + toolConfirmed + lastAnswer + "\n"
)

func TestOutputIsAsBeforeWhereverRenderingIsNotOn(t *testing.T) {
	const confirmList = "[tools.permissions]\nlist_dir = \"confirm\""
	for _, c := range []struct {
		name     string
		extra    string
		terminal bool
		want     string
	}{
		{"not a terminal", confirmList, false, goldenPiped},
		{"not a terminal, setting off", "[display]\nmarkdown = false\n" + confirmList, false, goldenPiped},
		{"terminal, setting off", "[display]\nmarkdown = false\n" + confirmList, true, goldenTermRaw},
	} {
		out, _ := sessionOn(t, reasoningServer(t), c.extra, c.terminal, "look around", "y")
		start := strings.Index(out, "\n> ")
		if start < 0 {
			t.Fatalf("%s: no prompt in %q", c.name, out)
		}
		// The conversation follows the first prompt; the next prompt ends it.
		conv := out[start+len("\n> "):]
		if end := strings.Index(conv, "\n\n> "); end >= 0 {
			conv = conv[:end+1]
		}
		if conv != c.want {
			t.Errorf("%s: printed\n%q\nwant\n%q", c.name, conv, c.want)
		}
	}
}

func TestRenderedSessionEndsReasoningBeforeTheQuestion(t *testing.T) {
	out, _ := sessionOn(t, reasoningServer(t), "[tools.permissions]\nlist_dir = \"confirm\"", true, "look around", "y")
	want := "\x1b[2mhmm **r**\x1b[0m\n\n" + question
	if !strings.Contains(out, want) {
		t.Errorf("printed %q, want reasoning ended before the question: %q", out, want)
	}
	if want := boldUnd + "Done" + reset + "\n" + "• item " + faint + "x" + reset; !strings.Contains(out, want) {
		t.Errorf("answer not rendered; output:\n%q", out)
	}
}

func TestUntaggedReasoningCarriesNoBlockIntoTheAnswer(t *testing.T) {
	var out strings.Builder
	p := renderingPrinter(&out)
	p.Print(llm.Chunk{Text: "```thinking"})
	p.Print(llm.Chunk{Text: "\n", ReasoningEnded: true})
	p.Print(llm.Chunk{Text: "*a*\n"})
	p.End()
	want := faint + "```thinking" + reset + "\n" + italic + "a" + reset + "\n"
	if out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}
}

func renderingPrinter(out io.Writer) *chunkPrinter {
	return &chunkPrinter{w: out, terminal: true, md: &mdRenderer{w: out}}
}

func TestReasoningIsNotRendered(t *testing.T) {
	var out strings.Builder
	p := renderingPrinter(&out)
	p.Print(llm.Chunk{Text: "**bold** # h\n- x", Reasoning: true})
	p.Print(llm.Chunk{Text: "*a*\n"})
	p.End()
	want := "\x1b[2m**bold** # h\n- x\x1b[0m\n" + italic + "a" + reset + "\n"
	if out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}
}

func TestACutReplyCarriesNothingIntoTheNext(t *testing.T) {
	var out strings.Builder
	p := renderingPrinter(&out)
	p.Print(llm.Chunk{Text: "**open"})
	p.End()
	p.Print(llm.Chunk{Text: "```\ncode"})
	p.End()
	p.Print(llm.Chunk{Text: "plain *x*\n"})
	p.End()
	want := "**open" + faint + "```" + reset + "\n" + faint + "code" + reset + "plain " + italic + "x" + reset + "\n"
	if out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}
}

func TestAnswerBeforeAQuestionIsFinishedFirst(t *testing.T) {
	var out strings.Builder
	p := renderingPrinter(&out)
	p.Print(llm.Chunk{Text: "partial **b**"})
	c := &terminalConfirmer{in: newLineReader(strings.NewReader("n\n")), out: &out, flush: p.End}
	if _, err := c.Confirm(t.Context(), "write_file", nil, "the diff"); err != nil {
		t.Fatal(err)
	}
	if want := "partial " + bold + "b" + reset + "\nwrite_file wants to run:\nthe diff\nAllow? [y/N] "; out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}

	// Dimmed reasoning is ended before the question too.
	out.Reset()
	p = renderingPrinter(&out)
	p.Print(llm.Chunk{Text: "hmm", Reasoning: true})
	c = &terminalConfirmer{in: newLineReader(strings.NewReader("n\n")), out: &out, flush: p.End}
	if _, err := c.Confirm(t.Context(), "write_file", nil, "the diff"); err != nil {
		t.Fatal(err)
	}
	i := strings.Index(out.String(), "write_file wants")
	if s := lastStyle(out.String()[:i]); s != "\x1b[0m" {
		t.Errorf("printed %q: the question is asked with styling %q on", out.String(), s)
	}
}
