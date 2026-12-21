package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ragnor-rs/angreal/internal/config"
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

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
