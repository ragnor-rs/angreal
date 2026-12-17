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
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/ragnor-rs/angreal/internal/audit"
	"github.com/ragnor-rs/angreal/internal/config"
	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/llm/ollama"
	"github.com/ragnor-rs/angreal/internal/loop"
	"github.com/ragnor-rs/angreal/internal/terangreal"
)

func main() {
	if len(os.Args) > 1 {
		fmt.Fprintln(os.Stderr, "angreal takes no arguments; its settings live in", settingsHint())
		os.Exit(2)
	}
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "angreal:", err)
		os.Exit(1)
	}
}

func settingsHint() string {
	env, err := config.ProcessEnv()
	if err != nil {
		return "angreal/settings.toml in the XDG config home"
	}
	return config.Path(env)
}

func run(stdin io.Reader, stdout io.Writer) error {
	env, err := config.ProcessEnv()
	if err != nil {
		return err
	}
	settings, from, err := config.Load(env)
	if err != nil {
		return err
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

	tools, err := terangreal.Build(
		terangreal.Builtins(terangreal.Env{Readable: readable, Writable: writable, MaxReadBytes: settings.Limits.MaxReadBytes}),
		settings.Tools.Enabled, settings.Tools.Permissions)
	if err != nil {
		return fmt.Errorf("tools: %w", err)
	}

	log, err := audit.Open(settings.LogFile)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()

	client := ollama.New(settings.Backend.URL)
	checkCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = client.CheckModel(checkCtx, settings.Model)
	cancel()
	if err != nil {
		return err
	}

	in := bufio.NewReader(stdin)
	agent := &loop.Agent{
		Backend: client,
		Model:   settings.Model,
		Tools:   tools,
		Confirm: &terminalConfirmer{in: in, out: stdout},
		Log:     log,
		Limits: loop.Limits{
			MaxSteps:           settings.Limits.MaxSteps,
			MaxToolCalls:       settings.Limits.MaxToolCallsPerTurn,
			MaxToolOutputBytes: settings.Limits.MaxToolOutputBytes,
		},
		OnText: func(s string) { _, _ = io.WriteString(stdout, visible(s)) },
		OnTool: func(call llm.ToolCall, decision string) {
			_, _ = fmt.Fprintf(stdout, "\n[%s %s: %s]\n", call.Name, visible(string(call.Arguments)), decision)
		},
	}
	agent.SetSystemPrompt(settings.SystemPrompt)

	banner(stdout, settings, from)
	for {
		_, _ = fmt.Fprint(stdout, "\n> ")
		line, err := in.ReadString('\n')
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
		_, _ = fmt.Fprintln(stdout)
		switch {
		case turnErr == nil:
		case errors.Is(turnErr, loop.ErrStepLimit):
			_, _ = fmt.Fprintf(stdout, "[turn ended: the limit of %d steps was reached before the model answered]\n", settings.Limits.MaxSteps)
		case errors.Is(turnErr, context.Canceled):
			_, _ = fmt.Fprintln(stdout, "[turn cancelled]")
		default:
			_, _ = fmt.Fprintf(stdout, "[error: %s]\n", visible(turnErr.Error()))
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

func banner(w io.Writer, s *config.Settings, from string) {
	source := "built-in defaults (no settings file)"
	if from != "" {
		source = from
	}
	_, _ = fmt.Fprintf(w, "angreal — model %s\nsettings: %s\nreadable: %s\nwritable: %s\naudit log: %s\nCtrl-C cancels a turn, Ctrl-D quits.\n",
		s.Model, source, listOrNone(s.Paths.Readable), listOrNone(s.Paths.Writable), s.LogFile)
}

func listOrNone(paths []string) string {
	if len(paths) == 0 {
		return "none"
	}
	return strings.Join(paths, ", ")
}

// terminalConfirmer asks on the terminal. Only "y" or "yes" allows the call;
// anything else, end of input included, declines it.
type terminalConfirmer struct {
	in  *bufio.Reader
	out io.Writer
}

func (c *terminalConfirmer) Confirm(_ context.Context, tool string, args json.RawMessage, preview string) (bool, error) {
	_, _ = fmt.Fprintf(c.out, "\n%s wants to run with arguments:\n  %s\n", visible(tool), visible(string(args)))
	if preview != "" {
		_, _ = fmt.Fprintf(c.out, "%s\n", visible(preview))
	}
	_, _ = fmt.Fprint(c.out, "Allow? [y/N] ")
	answer, err := c.in.ReadString('\n')
	if errors.Is(err, io.EOF) {
		// End of input is not a yes.
		_, _ = fmt.Fprintln(c.out)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}
