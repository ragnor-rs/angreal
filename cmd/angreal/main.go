// Command angreal runs a local model with tools in a terminal session.
//
// It reads its settings from settings.toml in angreal's folder of the XDG
// config home, or runs on built-in defaults when there is no such file.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ragnor-rs/angreal/internal/audit"
	"github.com/ragnor-rs/angreal/internal/config"
	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/llm/openai"
	"github.com/ragnor-rs/angreal/internal/loop"
	"github.com/ragnor-rs/angreal/internal/memory"
	"github.com/ragnor-rs/angreal/internal/terangreal"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

func main() {
	err := run(os.Args[1:], os.Stdin, os.Stdout, isTerminal(os.Stdout))
	var bad usageError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
	case errors.As(err, &bad):
		fmt.Fprintf(os.Stderr, "angreal: %s\nangreal's settings live in %s\n", bad, settingsHint())
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "angreal:", err)
		os.Exit(1)
	}
}

// run takes the command line after the program's name: nothing starts a new
// session, "sessions" lists the saved ones, "resume" carries one on. terminal
// says whether stdout is a terminal, which decides whether reasoning is
// dimmed and answers are rendered.
func run(args []string, stdin io.Reader, stdout io.Writer, terminal bool) error {
	if len(args) == 0 {
		return runSession(stdin, stdout, "", terminal)
	}
	switch args[0] {
	case "sessions":
		rest, err := subcommand("sessions", args[1:], stdout)
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return usageError{"sessions takes no arguments"}
		}
		return listSessions(stdout)
	case "resume":
		rest, err := subcommand("resume", args[1:], stdout)
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return usageError{"resume takes one session id or transcript location"}
		}
		return runSession(stdin, stdout, rest[0], terminal)
	case "memory":
		return memoryCommand(args[1:], stdout)
	case "-h", "-help", "--help", "help":
		_, _ = io.WriteString(stdout, usage)
		return nil
	default:
		return usageError{fmt.Sprintf("unknown command %q", visible(args[0]))}
	}
}

func settingsHint() string {
	env, err := config.ProcessEnv()
	if err != nil {
		return "angreal/settings.toml in the XDG config home"
	}
	return config.Path(env)
}

// runSession runs one conversation on the terminal: a new one, or, with resume
// naming a saved session, that session carried on. What the session may do
// (tools, permissions, roots, limits, the system prompt) always comes from
// the settings, never from a transcript.
func runSession(stdin io.Reader, stdout io.Writer, resume string, terminal bool) error {
	env, err := config.ProcessEnv()
	if err != nil {
		return err
	}
	settings, from, err := config.Load(env)
	if err != nil {
		return err
	}
	// Before anything starts, so a transcript that cannot be resumed is
	// refused with nothing begun and no new transcript left behind.
	var resumed *transcript.Session
	if resume != "" {
		if resumed, err = loadResumed(env, settings.TranscriptDir, resume); err != nil {
			return err
		}
	}
	// Before the backend check, so the warning is seen even when the server
	// failed because of the cap.
	if notice := gpuCapNotice(context.Background(), runtime.GOOS, settings.Backend.MinGPUWiredLimitMB, readWiredLimit); notice != "" {
		_, _ = fmt.Fprintln(stdout, notice)
	}

	readable, err := terangreal.OpenRoots(settings.Paths.Readable)
	if err != nil {
		return fmt.Errorf("paths.readable: %w", err)
	}
	defer func() { _ = readable.Close() }()
	writable, err := terangreal.OpenRoots(settings.Paths.Writable)
	if err != nil {
		return fmt.Errorf("paths.writable: %w", err)
	}
	defer func() { _ = writable.Close() }()

	mem, memoryLine := openMemory(settings)
	tools, err := terangreal.Build(
		terangreal.Builtins(terangreal.Env{
			Readable: readable, Writable: writable,
			MaxReadBytes: settings.Limits.MaxReadBytes, MaxWriteBytes: settings.Limits.MaxWriteBytes,
			MaxOutputBytes: settings.Limits.MaxToolOutputBytes,
			SearXNGURL:     settings.WebSearch.URL,
			MaxFetchBytes:  settings.Limits.MaxFetchBytes,
			Memory:         mem,
		}),
		settings.Tools.Enabled, settings.Tools.Permissions)
	if err != nil {
		return fmt.Errorf("tools: %w", err)
	}

	log, err := audit.Open(settings.LogFile)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()

	b := settings.Backend
	client := openai.New(b.URL, openai.Sampling{
		MaxTokens: b.MaxTokens, Temperature: b.Temperature, TopP: b.TopP, TopK: b.TopK,
		ReasoningEffort: b.ReasoningEffort,
	})
	checkCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = client.Check(checkCtx)
	cancel()
	if err != nil {
		return err
	}

	// After the server check, so a session that never starts leaves no
	// transcript behind.
	var record *transcript.Writer
	started := time.Now()
	transcriptLine := "off (transcripts.enabled = false in the settings)"
	if settings.Transcripts.Enabled {
		// A resumed session is recorded in a new transcript naming the one it
		// carries on, which is only ever read.
		header := transcript.Header{
			Model: settings.Model, ServerModels: client.Models(), Backend: b.URL, Started: started,
		}
		if resumed != nil {
			header.ResumedFrom = resumed.Path
		}
		record, err = transcript.Open(settings.TranscriptDir, header)
		if err != nil {
			transcriptLine = "NOT RECORDED — " + err.Error()
			_, _ = fmt.Fprintf(stdout, "[%s; this session is not being recorded]\n", err)
		} else {
			transcriptLine = record.Path()
			defer func() { _ = record.Close() }()
		}
	}
	transcriptFailed := false

	in := newLineReader(stdin)
	printer := &chunkPrinter{w: stdout, terminal: terminal, hide: settings.Display.Reasoning == "hidden"}
	if terminal && settings.Display.Markdown {
		printer.md = &mdRenderer{w: stdout}
	}
	confirmer := &terminalConfirmer{in: in, out: stdout}
	if printer.md != nil {
		// A rendered line is held until it ends; the question must not wait
		// behind it. Unrendered output is left exactly as it always was.
		confirmer.flush = printer.End
	}
	agent := &loop.Agent{
		Backend:    client,
		Model:      settings.Model,
		Tools:      tools,
		Confirm:    confirmer,
		Log:        log,
		Transcript: record,
		Limits: loop.Limits{
			MaxSteps:           settings.Limits.MaxSteps,
			MaxToolCalls:       settings.Limits.MaxToolCallsPerTurn,
			MaxToolOutputBytes: settings.Limits.MaxToolOutputBytes,
		},
		OnChunk: printer.Print,
		OnTool: func(call llm.ToolCall, decision string) {
			printer.End()
			_, _ = io.WriteString(stdout, toolLine(call, decision))
			if mem != nil && (decision == string(terangreal.Auto) || decision == "confirmed") {
				mem.SawTool(call.Name)
			}
		},
	}
	var recordPath string
	if record != nil {
		recordPath = record.Path()
	}
	wireMemory(mem, stdout, printer, sessionName(recordPath, started))
	agent.SetSystemPrompt(settings.SystemPrompt)
	var forgotten leftOut
	if resumed != nil {
		// Before Load, which records what it is given: the new transcript
		// holds the conversation as it is sent.
		forgotten = leaveOutForgotten(resumed, memory.Open(settings.MemoryDir))
		agent.Load(resumed.Messages, resumed.SummaryTurns)
		// The resumed conversation's tool results are in this session too, so
		// a note saved from them names the tools they came from.
		for _, m := range resumed.Messages {
			if mem != nil && m.Role == llm.RoleTool {
				mem.SawTool(m.ToolName)
			}
		}
		if mem != nil && resumed.SummaryTurns > 0 {
			mem.SawTool(resumedSummary)
		}
	}

	banner(stdout, settings, from, transcriptLine, memoryLine, terminal)
	if resumed != nil {
		resumeNotices(stdout, resumed, settings, client.Models())
		forgottenNotices(stdout, forgotten)
	}
	// The system prompt is the transcript's first message: a failure on it
	// is told before the first prompt.
	transcriptFailed = transcriptNotice(stdout, record, transcriptFailed)
	for {
		_, _ = fmt.Fprint(stdout, "\n> ")
		line, err := in.next(context.Background())
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		input := strings.TrimSpace(line)
		if input == "" {
			if errors.Is(err, io.EOF) {
				_, _ = fmt.Fprintln(stdout)
				return nil
			}
			continue
		}

		turnCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		_, turnErr := agent.Turn(turnCtx, input)
		stop()
		printer.End()
		_, _ = fmt.Fprintln(stdout)
		switch {
		case turnErr == nil:
		case errors.Is(turnErr, loop.ErrTruncated):
			_, _ = fmt.Fprintf(stdout, "[reply cut off: the server stopped it at max_tokens (%d); tool calls in it did not run]\n", settings.Backend.MaxTokens)
		case errors.Is(turnErr, loop.ErrStepLimit):
			_, _ = fmt.Fprintf(stdout, "[turn ended: the limit of %d steps was reached before the model answered]\n", settings.Limits.MaxSteps)
		case errors.Is(turnErr, context.Canceled):
			_, _ = fmt.Fprintln(stdout, "[turn cancelled]")
		case errors.Is(turnErr, loop.ErrAudit):
			return turnErr // nothing more may run unlogged
		default:
			_, _ = fmt.Fprintf(stdout, "[error: %s]\n", visible(turnErr.Error()))
		}
		if size, ok := agent.Size(); ok {
			if warning := budgetWarning(size, settings.Limits.TokenBudget); warning != "" {
				_, _ = io.WriteString(stdout, warning)
				if err := offerCompaction(in, stdout, agent, printer, settings.Compaction.KeepTurns); err != nil {
					return err // the compaction could not be logged: nothing more may run unlogged
				}
			}
		}
		transcriptFailed = transcriptNotice(stdout, record, transcriptFailed)
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

// transcriptNotice tells the person, once, that the transcript stopped being
// written, so they do not go on believing the session is recorded. It
// returns whether the failure has been told.
func transcriptNotice(w io.Writer, record *transcript.Writer, told bool) bool {
	if told {
		return true
	}
	err := record.Err()
	if err == nil {
		return false
	}
	_, _ = fmt.Fprintf(w, "[transcript: writing %s failed: %s; the rest of this session is not being recorded]\n", record.Path(), err)
	return true
}

func banner(w io.Writer, s *config.Settings, from, transcriptLine, memoryLine string, terminal bool) {
	source := "built-in defaults (no settings file)"
	if from != "" {
		source = from
	}
	model := s.Model
	if model == "" {
		model = "whatever the server has loaded"
	}
	effort := s.Backend.ReasoningEffort
	if effort == "" {
		effort = "the server's default"
	}
	search := "off"
	switch {
	case !slices.Contains(s.Tools.Enabled, "web_search"):
	case s.Tools.Permissions["web_search"] == "deny":
		search = "off (denied in tools.permissions)"
	default:
		search = "through " + s.WebSearch.URL
	}
	_, _ = fmt.Fprintf(w, "angreal — %s at %s\nsettings: %s\nsystem prompt: %s\nreadable: %s\nwritable: %s\nweb search: %s\naudit log: %s\ntranscript: %s\nmemory: %s\nreasoning: %s, %s\nmarkdown: %s\ntoken budget: %d\nCtrl-C cancels a turn, Ctrl-D quits.\n",
		model, s.Backend.URL, source, promptSource(s), listOrNone(s.Paths.Readable), listOrNone(s.Paths.Writable), search, s.LogFile,
		transcriptLine, memoryLine, effort, s.Display.Reasoning, markdownLine(s, terminal), s.Limits.TokenBudget)
}

// markdownLine says whether answers are rendered, and if not, why not.
func markdownLine(s *config.Settings, terminal bool) string {
	switch {
	case !s.Display.Markdown:
		return "not rendered (display.markdown = false in the settings)"
	case !terminal:
		return "not rendered (output is not a terminal)"
	default:
		return "rendered"
	}
}

// promptSource says where the system prompt in force came from.
func promptSource(s *config.Settings) string {
	switch {
	case s.SystemPromptFile != "":
		return s.SystemPromptFile
	case s.SystemPrompt == config.DefaultSystemPrompt:
		return "built-in default"
	default:
		return "inline, in the settings file"
	}
}

// budgetWarning is the line printed after a reply that leaves the
// conversation past its token budget, or "" while it is within it. The
// conversation is never cut to fit: the person decides whether to compact it
// or start over.
func budgetWarning(size loop.Size, budget int) string {
	if size.Tokens <= budget {
		return ""
	}
	measured := fmt.Sprintf("%d tokens", size.Tokens)
	if size.Estimated {
		measured = fmt.Sprintf("about %d tokens (an estimate: the server reported no usage)", size.Tokens)
	}
	return fmt.Sprintf("[this conversation is %s, past its budget of %d (limits.token_budget): replies may slow down "+
		"and the model server may run out of memory; to start a fresh conversation, press Ctrl-D and start angreal again]\n",
		measured, budget)
}

// offerCompaction is made with every budget warning: it asks whether to
// replace the turns older than the last keep with a summary the model
// writes, and compacts only on a yes. Any other answer, end of input or
// Ctrl-C leaves the conversation as it is. The error returned is the audit
// log's alone.
func offerCompaction(in *lineReader, out io.Writer, agent *loop.Agent, printer *chunkPrinter, keep int) error {
	older := agent.Older(keep)
	if older == 0 {
		_, _ = fmt.Fprintf(out, "[nothing to compact: no turn is older than the last %d, which are kept as they are (compaction.keep_turns)]\n", keep)
		return nil
	}
	_, _ = fmt.Fprintf(out, "Replace the %s before the last %d with a summary the model writes? [y/N] ", loop.Turns(older, "older"), keep)
	askCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	yes, answer, _ := ask(askCtx, in, out)
	stop()
	if !yes {
		// A line typed ahead of the question is taken as its answer; say
		// which, so a message meant for the model can be typed again.
		if answer != "" {
			_, _ = fmt.Fprintf(out, "[not compacted: %q was taken as the answer, and is not yes; the conversation is unchanged]\n", visible(answer))
		} else {
			_, _ = fmt.Fprintln(out, "[not compacted: the conversation is unchanged]")
		}
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	c, err := agent.Compact(ctx, keep)
	stop()
	printer.End()
	_, _ = fmt.Fprintln(out)
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(out, "[compacted: the %s (%d messages) replaced by a summary the model wrote; "+
			"the conversation went from %s to %s]\n", loop.Turns(c.Turns, "oldest"), c.Messages, sizeText(c.Before), sizeText(c.After))
	case errors.Is(err, loop.ErrAudit):
		return err
	case errors.Is(err, context.Canceled):
		_, _ = fmt.Fprintln(out, "[compaction did not happen: cancelled; the conversation is unchanged]")
	default:
		_, _ = fmt.Fprintf(out, "[compaction did not happen: %s; the conversation is unchanged]\n", visible(err.Error()))
	}
	return nil
}

// sizeText gives a conversation size in words, saying where it is an estimate.
func sizeText(size loop.Size) string {
	if size.Estimated {
		return fmt.Sprintf("about %d tokens (an estimate)", size.Tokens)
	}
	return fmt.Sprintf("%d tokens", size.Tokens)
}

func listOrNone(paths []string) string {
	if len(paths) == 0 {
		return "none"
	}
	return strings.Join(paths, ", ")
}

// chunkPrinter prints a streaming reply. Reasoning is set apart from the
// answer: dimmed on a terminal, between markers otherwise. With hide set, the
// reasoning itself is not printed, only a sign that the model is thinking, so
// a long silence is not taken for a hang. Only chunks the backend marks as
// reasoning are set apart: reasoning streamed with no opening tag is not known
// for reasoning until its closing tag, so it reaches here as answer text.
// Everything printed came from the model, so all of it is made visible. With
// md set, answer text is rendered as Markdown; reasoning never is.
type chunkPrinter struct {
	w           io.Writer
	terminal    bool
	hide        bool
	md          *mdRenderer
	inReasoning bool
}

func (p *chunkPrinter) Print(c llm.Chunk) {
	if c.Reasoning != p.inReasoning {
		p.inReasoning = c.Reasoning
		if p.inReasoning && p.md != nil {
			p.md.end()
		}
		switch {
		case p.inReasoning && p.terminal && p.hide:
			_, _ = io.WriteString(p.w, "\x1b[2m"+thinkingSign)
		case p.inReasoning && p.terminal:
			_, _ = io.WriteString(p.w, "\x1b[2m")
		case p.inReasoning && p.hide:
			_, _ = io.WriteString(p.w, thinkingSign)
		case p.inReasoning:
			_, _ = io.WriteString(p.w, "[thinking]\n")
		case p.terminal:
			_, _ = io.WriteString(p.w, "\x1b[0m\n")
		case p.hide:
			_, _ = io.WriteString(p.w, "\n")
		default:
			_, _ = io.WriteString(p.w, "\n[/thinking]\n")
		}
	}
	if p.inReasoning && p.hide {
		return
	}
	if !p.inReasoning && p.md != nil {
		if c.ReasoningEnded {
			// What was rendered so far was reasoning: nothing it opened
			// carries into the answer.
			p.md.end()
		}
		p.md.write(c.Text)
		return
	}
	_, _ = io.WriteString(p.w, visible(c.Text))
}

// thinkingSign stands in for hidden reasoning.
const thinkingSign = "[thinking…]"

// End closes reasoning a reply stopped in, so nothing after it is dimmed, and
// shows the rest of a rendered answer with every style and block closed.
func (p *chunkPrinter) End() {
	if p.inReasoning {
		p.Print(llm.Chunk{})
	}
	if p.md != nil {
		p.md.end()
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// toolLine is what the terminal shows for a handled tool call. Everything in
// it but the decision came from the model, so all of it is made visible.
func toolLine(call llm.ToolCall, decision string) string {
	return fmt.Sprintf("\n[%s %s: %s]\n", visible(call.Name), visible(string(call.Arguments)), decision)
}

// lineReader reads stdin on one goroutine for the whole session, so that a
// prompt can stop waiting (on Ctrl-C) without leaving a reader behind that
// would swallow the next line typed.
type lineReader struct {
	lines chan lineResult
}

type lineResult struct {
	line string
	err  error
}

func newLineReader(r io.Reader) *lineReader {
	lr := &lineReader{lines: make(chan lineResult)}
	go func() {
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			lr.lines <- lineResult{line, err}
			if err != nil {
				close(lr.lines)
				return
			}
		}
	}()
	return lr
}

// next returns the next line, or ctx's error if ctx ends first. After end of
// input it keeps returning io.EOF.
func (lr *lineReader) next(ctx context.Context) (string, error) {
	select {
	case res, ok := <-lr.lines:
		if !ok {
			return "", io.EOF
		}
		return res.line, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// terminalConfirmer asks on the terminal. Only "y" or "yes" allows the call;
// anything else, end of input included, declines it, and a cancelled turn
// stops the question. flush, when set, finishes what the reply printed before
// the question, so the question is not dimmed or styled.
type terminalConfirmer struct {
	in    *lineReader
	out   io.Writer
	flush func()
}

func (c *terminalConfirmer) Confirm(ctx context.Context, tool string, args json.RawMessage, preview string) (bool, error) {
	if c.flush != nil {
		c.flush()
	}
	// A tool's preview says what the call would do, in place of the raw
	// arguments: for a write, a diff rather than the content twice over.
	if preview != "" {
		_, _ = fmt.Fprintf(c.out, "\n%s wants to run:\n%s\n", visible(tool), visible(preview))
	} else {
		_, _ = fmt.Fprintf(c.out, "\n%s wants to run with arguments:\n  %s\n", visible(tool), visible(string(args)))
	}
	_, _ = fmt.Fprint(c.out, "Allow? [y/N] ")
	yes, _, err := ask(ctx, c.in, c.out)
	return yes, err
}

// ask reads the answer to a yes-or-no question already printed, and returns
// it trimmed beside the verdict. Only "y" or "yes" is a yes; anything else,
// end of input included, is a no, and a cancelled ctx stops the question with
// its error.
func ask(ctx context.Context, in *lineReader, out io.Writer) (bool, string, error) {
	line, err := in.next(ctx)
	answer := strings.TrimSpace(line)
	if errors.Is(err, io.EOF) {
		// End of input is not a yes, even after a "y" with no newline.
		_, _ = fmt.Fprintln(out)
		return false, answer, nil
	}
	if err != nil {
		_, _ = fmt.Fprintln(out)
		return false, "", err
	}
	switch strings.ToLower(answer) {
	case "y", "yes":
		return true, answer, nil
	default:
		return false, answer, nil
	}
}
