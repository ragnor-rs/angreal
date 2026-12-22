package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ragnor-rs/angreal/internal/config"
	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/terangreal"
)

func confirmer(input string, out io.Writer) *terminalConfirmer {
	return &terminalConfirmer{in: newLineReader(strings.NewReader(input)), out: out}
}

func TestConfirmerAllowsOnlyAnExplicitYes(t *testing.T) {
	for input, want := range map[string]bool{
		"y\n":    true,
		"YES\n":  true,
		"n\n":    false,
		"\n":     false,
		"sure\n": false,
		"":       false, // end of input
		"y":      false, // end of input before the newline
	} {
		got, err := confirmer(input, io.Discard).Confirm(t.Context(), "write_file", json.RawMessage(`{}`), "")
		if err != nil || got != want {
			t.Errorf("answer %q: allowed = %v, %v; want %v", input, got, err, want)
		}
	}
}

func TestConfirmPromptShowsEscapesVisibly(t *testing.T) {
	args := json.RawMessage("{\"path\":\"a\x1b[2K\rsafe.txt\"}")
	for preview, want := range map[string]string{
		"":                  `\x1b[2K\x0dsafe.txt`, // no preview: the arguments are shown
		"preview\x1b[1A":    `preview\x1b[1A`,      // a preview is shown in their place
		"+line\r-forged\n+": `+line\x0d-forged`,
	} {
		var out strings.Builder
		if _, err := confirmer("n\n", &out).Confirm(t.Context(), "write\x1b[1Afile", args, preview); err != nil {
			t.Fatal(err)
		}
		if strings.ContainsRune(out.String(), 0x1b) || strings.ContainsRune(out.String(), '\r') {
			t.Fatalf("raw control characters reached the terminal: %q", out.String())
		}
		if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), `write\x1b[1Afile`) {
			t.Errorf("preview %q: escapes not shown: %q", preview, out.String())
		}
	}
}

// The diff write_file shows reaches the terminal with every control character
// in the content escaped, so the content cannot rewrite the lines approved.
func TestWriteDiffReachesThePromptEscaped(t *testing.T) {
	dir := t.TempDir()
	roots, err := terangreal.OpenRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roots.Close() })
	tool := &terangreal.WriteFile{Roots: roots, MaxBytes: 1 << 16}
	args := json.RawMessage(`{"path":"a.txt","content":"ok\r\u001b[2K\u001b[1A+harmless\n\u009b2J\u202eevil"}`)
	preview, err := tool.Preview(t.Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := confirmer("n\n", &out).Confirm(t.Context(), "write_file", args, preview); err != nil {
		t.Fatal(err)
	}
	shown := out.String()
	if strings.ContainsAny(shown, "\r\x1b\u009b\u202e") {
		t.Fatalf("raw control characters reached the terminal: %q", shown)
	}
	for _, want := range []string{`+ok\x0d\x1b[2K\x1b[1A+harmless`, `+\x9b2J` + "\\u202e" + `evil`} {
		if !strings.Contains(shown, want) {
			t.Errorf("missing %q in:\n%s", want, shown)
		}
	}
}

func TestToolLineShowsEscapesVisibly(t *testing.T) {
	line := toolLine(llm.ToolCall{Name: "x\x1b[2J\r[read_file {}: auto]", Arguments: json.RawMessage("{\"p\":\"\x1b]0;t\x07\"}")}, "unknown")
	if strings.ContainsAny(line, "\x1b\r\x07") {
		t.Fatalf("raw control characters in the tool line: %q", line)
	}
}

// Ctrl-C at the confirm prompt cancels the turn's context; the question must
// stop waiting and decline, and the line typed afterwards must go to the next
// prompt rather than be swallowed.
func TestCancelledPromptStopsWaitingAndKeepsTheNextLine(t *testing.T) {
	pr, pw := io.Pipe()
	c := &terminalConfirmer{in: newLineReader(pr), out: io.Discard}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	var allowed bool
	go func() {
		var err error
		allowed, err = c.Confirm(ctx, "write_file", json.RawMessage(`{}`), "")
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if allowed || !errors.Is(err, context.Canceled) {
			t.Fatalf("allowed = %v, err = %v; want declined with the cancellation", allowed, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the prompt kept waiting after the turn was cancelled")
	}

	go func() { _, _ = io.WriteString(pw, "next question\n") }()
	line, err := c.in.next(t.Context())
	if err != nil || line != "next question\n" {
		t.Fatalf("next line = %q, %v; it was swallowed by the cancelled prompt", line, err)
	}
}

func TestBannerNamesWhereTheSystemPromptCameFrom(t *testing.T) {
	for want, s := range map[string]config.Settings{
		"system prompt: /home/u/prompts/critic.md\n":    {SystemPromptFile: "/home/u/prompts/critic.md", SystemPrompt: "critic"},
		"system prompt: inline, in the settings file\n": {SystemPrompt: "my own prompt"},
		"system prompt: built-in default\n":             {SystemPrompt: config.DefaultSystemPrompt},
	} {
		var out strings.Builder
		banner(&out, &s, "/cfg/angreal/settings.toml", "off", "off", false)
		if !strings.Contains(out.String(), want) {
			t.Errorf("banner %q does not say %q", out.String(), want)
		}
	}
}

func TestReasoningIsPrintedApartFromTheAnswer(t *testing.T) {
	var out strings.Builder
	p := &chunkPrinter{w: &out}
	p.Print(llm.Chunk{Text: "hmm", Reasoning: true})
	p.Print(llm.Chunk{Text: "answer"})
	p.Print(llm.Chunk{Text: "again", Reasoning: true})
	p.End()
	if want := "[thinking]\nhmm\n[/thinking]\nanswer[thinking]\nagain\n[/thinking]\n"; out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}

	out.Reset()
	p = &chunkPrinter{w: &out, terminal: true}
	p.Print(llm.Chunk{Text: "hmm\x1b[31m", Reasoning: true})
	p.End()
	if got := out.String(); !strings.HasPrefix(got, "\x1b[2m") || !strings.HasSuffix(got, "\x1b[0m\n") || strings.Contains(got, "\x1b[31m") {
		t.Errorf("printed %q, want dimmed reasoning with the model's own escape made visible", got)
	}
}

func TestHiddenReasoningShowsOnlyASign(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		var out strings.Builder
		p := &chunkPrinter{w: &out, terminal: terminal, hide: true}
		p.Print(llm.Chunk{Text: "secret plan", Reasoning: true})
		p.Print(llm.Chunk{Text: " more", Reasoning: true})
		p.Print(llm.Chunk{Text: "answer"})
		p.Print(llm.Chunk{Text: "second thought", Reasoning: true})
		p.End()
		got := out.String()
		if strings.Contains(got, "secret") || strings.Contains(got, "more") || strings.Contains(got, "second") {
			t.Errorf("terminal %v: hidden reasoning was printed: %q", terminal, got)
		}
		if strings.Count(got, thinkingSign) != 2 || !strings.Contains(got, "answer") {
			t.Errorf("terminal %v: printed %q, want one thinking sign per stretch of reasoning, and the answer", terminal, got)
		}
		if terminal && (strings.Count(got, "\x1b[2m") != strings.Count(got, "\x1b[0m") || !strings.HasSuffix(got, "\x1b[0m\n")) {
			t.Errorf("printed %q, want the dim styling ended before the answer and at the end", got)
		}
	}
}

func TestBannerSaysWhereWebSearchGoes(t *testing.T) {
	for _, c := range []struct {
		enabled []string
		perms   map[string]string
		want    string
	}{
		{[]string{"read_file"}, nil, "web search: off\n"},
		{[]string{"web_search"}, nil, "web search: through http://127.0.0.1:8888\n"},
		{[]string{"web_search"}, map[string]string{"web_search": "deny"}, "web search: off (denied in tools.permissions)\n"},
	} {
		s := config.Defaults()
		s.Tools.Enabled, s.Tools.Permissions = c.enabled, c.perms
		s.WebSearch.URL = "http://127.0.0.1:8888"
		var out strings.Builder
		banner(&out, &s, "", "off", "off", false)
		if !strings.Contains(out.String(), c.want) {
			t.Errorf("tools %v, permissions %v: banner lacks %q:\n%s", c.enabled, c.perms, c.want, out.String())
		}
	}
}
