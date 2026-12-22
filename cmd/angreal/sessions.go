package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/ragnor-rs/angreal/internal/config"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

const usage = `usage:
  angreal                  start a new session
  angreal sessions         list the saved sessions, newest first
  angreal resume ID|PATH   carry on a saved session, named by its id or its transcript's location
  angreal memory list      show the notes memory holds
  angreal memory forget ID remove the note with that id
`

// usageError is a command line angreal does not take; main exits 2 on it.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg + "\n" + usage }

// subcommand parses a subcommand's arguments: it takes no flags, and
// positional arguments are returned. A request for help is reported as
// flag.ErrHelp.
func subcommand(name string, args []string, out io.Writer) ([]string, error) {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(out, usage)
			return nil, err
		}
		return nil, usageError{fmt.Sprintf("%s: %v", name, err)}
	}
	return set.Args(), nil
}

// listSessions prints the saved sessions in the transcript folder, newest
// first. It reads the folder only, so it needs neither the settings file nor
// the model server, and it leaves every transcript as it was. Everything it
// prints from a transcript, or from a file's name, is made visible.
func listSessions(stdout io.Writer) error {
	env, err := config.ProcessEnv()
	if err != nil {
		return err
	}
	dir := config.TranscriptDir(env)
	sums, err := transcript.List(dir)
	if err != nil {
		return fmt.Errorf("listing %s: %w", dir, err)
	}
	if len(sums) == 0 {
		_, _ = fmt.Fprintf(stdout, "no saved sessions in %s\n", dir)
		return nil
	}
	_, _ = fmt.Fprintf(stdout, "saved sessions in %s, newest first:\n", dir)
	for _, s := range sums {
		_, _ = io.WriteString(stdout, sessionLine(s))
	}
	_, _ = io.WriteString(stdout, "resume one with: angreal resume ID\n")
	return nil
}

// sessionLine is one session in the list: id, start in local time, model,
// the opening of the first user message, and how many messages a resume
// loads, with the turns a compaction's summary stands for, or why it could
// not be read.
func sessionLine(s transcript.Summary) string {
	id := oneLine(s.ID)
	if s.Err != nil {
		return fmt.Sprintf("  %s  unreadable: %s\n", id, oneLine(loadFailure(s.Err)))
	}
	model := s.Model
	if model == "" {
		model = "model not recorded"
	}
	opening := "(no message yet)"
	if s.Opening != "" {
		opening = "“" + oneLine(cut(s.Opening, 60)) + "”"
	}
	line := fmt.Sprintf("  %s  %s  %s  %s  %d %s", id, s.Started.Local().Format("2006-01-02 15:04"), oneLine(model), opening,
		s.Messages, plural(s.Messages, "message", "messages"))
	if s.SummaryTurns > 0 {
		line += fmt.Sprintf(" (compacted: a summary stands for its first %d %s)", s.SummaryTurns, plural(s.SummaryTurns, "turn", "turns"))
	}
	if s.Problem != nil {
		line += fmt.Sprintf("  damaged at line %d: %s", s.Problem.Line, oneLine(s.Problem.Reason))
	}
	if !strings.HasSuffix(s.Path, ".jsonl") {
		// Resume takes an id as a .jsonl file's name: this one only by its location.
		line += "  resume by location: angreal resume " + oneLine(s.Path)
	}
	return line + "\n"
}

// oneLine makes s visible and keeps it on one line.
func oneLine(s string) string {
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(visible(s))
}

// cut shortens s to n characters, marking where it was cut.
func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// loadFailure says why a transcript could not be read: it does not exist,
// cannot be read, or is not an angreal transcript.
func loadFailure(err error) string {
	var pe *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "does not exist"
	case errors.Is(err, transcript.ErrNotTranscript):
		return err.Error()
	case errors.As(err, &pe):
		return "cannot be read: " + pe.Err.Error()
	default:
		return "cannot be read: " + err.Error()
	}
}
