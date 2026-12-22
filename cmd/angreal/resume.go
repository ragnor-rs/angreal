package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ragnor-rs/angreal/internal/config"
	"github.com/ragnor-rs/angreal/internal/memory"
	"github.com/ragnor-rs/angreal/internal/terangreal"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

// loadResumed reads the transcript a resumed session carries on: arg is a
// session id in the transcript folder or the location of a transcript, a
// relative one taken from where angreal was started. A transcript that does
// not exist, cannot be read or is not angreal's is refused, saying which.
func loadResumed(env config.Env, dir, arg string) (*transcript.Session, error) {
	path, err := transcript.Resolve(dir, arg)
	if err != nil {
		return nil, errors.New(oneLine(fmt.Sprintf("cannot resume %q: %v", arg, err)))
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(env.Dir, path)
	}
	s, err := transcript.Load(path)
	if err != nil {
		return nil, errors.New(oneLine(fmt.Sprintf("cannot resume %s: %s", path, loadFailure(err))))
	}
	return s, nil
}

// resumeNotices tells the person, before the first prompt, what was carried
// over from the transcript and what was not. served is the models the server
// lists, which say what answers where the settings name no model. Each notice
// is one line, everything taken from the transcript made visible, so saved
// text cannot print a line that reads as a notice of angreal's.
func resumeNotices(w io.Writer, s *transcript.Session, settings *config.Settings, served []string) {
	say := func(format string, a ...any) {
		_, _ = fmt.Fprintf(w, "[%s]\n", oneLine(fmt.Sprintf(format, a...)))
	}
	if p := s.Problem; p != nil {
		say("%s line %d is damaged (%s): loaded only the entries before it; %d %s not loaded from there on",
			s.Path, p.Line, p.Reason, p.Skipped, plural(p.Skipped, "line was", "lines were"))
	}
	say("resuming %s: loaded %d %s", s.Path, len(s.Messages)-s.Unanswered, plural(len(s.Messages)-s.Unanswered, "message", "messages"))
	if s.Unanswered > 0 {
		say("%d tool %s in it %s no recorded result: none was run again, and the model is told so",
			s.Unanswered, plural(s.Unanswered, "call", "calls"), plural(s.Unanswered, "has", "have"))
	}
	if recorded := s.RecordedModels(); len(recorded) > 0 {
		switch {
		case settings.Model != "":
			if !slices.Contains(recorded, settings.Model) {
				say("the transcript was recorded with %s; the settings now name %s: continuing with %s", s.RecordedModel(), settings.Model, settings.Model)
			}
		case len(served) != 1 || !slices.Contains(recorded, served[0]):
			// Only a server listing one model, one the transcript names,
			// shows the same model answers now.
			now := "lists no models"
			if len(served) > 0 {
				now = "lists " + strings.Join(served, ", ")
			}
			say("the transcript was recorded with %s; the settings name no model and the server %s: continuing with whichever model the server has loaded", s.RecordedModel(), now)
		}
	}
	if s.SystemPrompt != settings.SystemPrompt {
		say("the transcript's system prompt differs from the settings': using the one from %s", promptSource(settings))
	}
}

// leftOut is what a resume did about the notes its conversation held.
type leftOut struct {
	notes      []string // ids of the notes whose text the model is not sent
	summarised []string // ids not in the memory file whose text the turns behind the summary held
	fault      error    // why the memory file could not be read whole
	unread     error    // why not every turn behind the summary could be read
}

// leaveOutForgotten takes the text of every note that is not in store out of
// the loaded conversation, whether memory is on or off. The transcript is not
// touched. The summary an earlier compaction left cannot be searched for a
// note, so it stays, and the notes its turns held are reported.
func leaveOutForgotten(s *transcript.Session, store *memory.Store) leftOut {
	var r leftOut
	check := terangreal.CheckNotes(store)
	s.Messages, r.notes = check.LeaveOut(s.Messages)
	if s.SummaryTurns > 0 {
		behind, err := s.Summarised()
		_, r.summarised = check.LeaveOut(behind)
		r.unread = err
	}
	r.fault = check.Fault()
	return r
}

// forgottenNotices tells the person which notes the model is not sent and
// where a note may still be, each on one line; nothing where there is nothing
// to tell.
func forgottenNotices(w io.Writer, r leftOut) {
	say := func(format string, a ...any) {
		_, _ = fmt.Fprintf(w, "[%s]\n", oneLine(fmt.Sprintf(format, a...)))
	}
	if r.fault != nil {
		say("the memory file could not be checked: %s; notes not found in it are left out", r.fault)
	}
	if n := len(r.notes); n > 0 {
		say("left out %d %s not in the memory file: %s; the model is told so",
			n, plural(n, "note", "notes"), strings.Join(r.notes, ", "))
	}
	if n := len(r.summarised); n > 0 {
		say("the summary of earlier turns is sent as recorded and may still carry %d %s not in the memory file: %s",
			n, plural(n, "note", "notes"), strings.Join(r.summarised, ", "))
	}
	if len(r.notes)+len(r.summarised) > 0 {
		say("the rest is sent as recorded: messages that repeat a note's words may still carry it")
	}
	if r.unread != nil {
		say("the summary of earlier turns is sent as recorded; whether it carries a forgotten note is not known, since not all the turns it stands for could be read: %s", r.unread)
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
