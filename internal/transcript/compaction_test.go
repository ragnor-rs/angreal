package transcript

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
)

var summary = llm.Message{Role: llm.RoleAssistant, Content: "[angreal: a summary] the gist"}

// turns writes n question-and-answer turns, numbered from first.
func turns(w *Writer, first, n int) []llm.Message {
	var out []llm.Message
	for i := first; i < first+n; i++ {
		for _, m := range []llm.Message{
			{Role: llm.RoleUser, Content: "q" + string(rune('0'+i))},
			{Role: llm.RoleAssistant, Content: "a" + string(rune('0'+i))},
		} {
			w.Message(m)
			out = append(out, m)
		}
	}
	return out
}

func TestACompactedSessionLoadsAsTheModelWasLastSentIt(t *testing.T) {
	w := open(t, t.TempDir())
	w.Message(llm.Message{Role: llm.RoleSystem, Content: "be brief"})
	turns(w, 1, 2) // replaced: q1 a1 q2 a2
	kept := turns(w, 3, 1)
	w.Compaction(4, 2, summary)
	kept = append(kept, turns(w, 4, 1)...)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	s := load(t, w.Path())
	if s.Problem != nil {
		t.Fatalf("problem: %+v", s.Problem)
	}
	want := append([]llm.Message{summary}, kept...)
	if !reflect.DeepEqual(s.Messages, want) {
		t.Errorf("messages =\n%+v\nwant\n%+v", s.Messages, want)
	}
	if s.SummaryTurns != 2 || s.SystemPrompt != "be brief" {
		t.Errorf("SummaryTurns, SystemPrompt = %d, %q; want 2 and the prompt", s.SummaryTurns, s.SystemPrompt)
	}
	if s.Opening() != "q1" {
		t.Errorf("Opening() = %q, want the first user message the transcript records", s.Opening())
	}
}

func TestACompactedSessionIsListedByHowItBeganAndSaysItWasCompacted(t *testing.T) {
	dir := t.TempDir()
	w := open(t, dir)
	w.Message(llm.Message{Role: llm.RoleSystem, Content: "be brief"})
	turns(w, 1, 3)
	w.Compaction(4, 2, summary)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	sums, err := List(dir)
	if err != nil || len(sums) != 1 {
		t.Fatalf("List = %+v, %v", sums, err)
	}
	if s := sums[0]; s.Opening != "q1" || s.SummaryTurns != 2 || s.Messages != 3 {
		t.Errorf("listed as opening %q, %d summary turns, %d messages; want q1, 2, and the 3 a resume loads", s.Opening, s.SummaryTurns, s.Messages)
	}
}

func TestASummaryCarriedIntoAResumedSessionLoadsWithItsTurns(t *testing.T) {
	// A resumed session records the summary it carried over as a compaction
	// replacing no messages, then the rest of the loaded conversation.
	w := open(t, t.TempDir())
	w.Message(llm.Message{Role: llm.RoleSystem, Content: "be brief"})
	w.Compaction(0, 3, summary)
	kept := turns(w, 4, 1)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	s := load(t, w.Path())
	want := append([]llm.Message{summary}, kept...)
	if s.Problem != nil || !reflect.DeepEqual(s.Messages, want) || s.SummaryTurns != 3 {
		t.Errorf("messages %+v, summary turns %d, problem %+v; want the summary then q4 a4, 3 turns", s.Messages, s.SummaryTurns, s.Problem)
	}
}

func TestADamagedCompactionIsNamedAndNothingFromItLoads(t *testing.T) {
	for name, c := range map[string]struct {
		replaced, turns int
		role            llm.Role
		why             string
	}{
		"more than there are": {9, 2, llm.RoleAssistant, "a compaction replacing 9 messages of the 4 before it"},
		"cut before a reply":  {1, 1, llm.RoleAssistant, "does not fall just before a user message"},
		"summary as the user": {2, 1, llm.RoleUser, `summary has role "user", not assistant`},
		"no turns":            {2, 0, llm.RoleAssistant, "a compaction standing for 0 turns"},
	} {
		t.Run(name, func(t *testing.T) {
			w := open(t, t.TempDir())
			w.Message(llm.Message{Role: llm.RoleSystem, Content: "be brief"})
			before := turns(w, 1, 2)
			w.Compaction(c.replaced, c.turns, llm.Message{Role: c.role, Content: "gist"})
			turns(w, 3, 1)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			s := load(t, w.Path())
			if s.Problem == nil || !strings.Contains(s.Problem.Reason, c.why) || s.Problem.Line != 7 || s.Problem.Skipped != 3 {
				t.Fatalf("problem = %+v, want line 7 named for %q and three lines skipped", s.Problem, c.why)
			}
			if !reflect.DeepEqual(s.Messages, before) || s.SummaryTurns != 0 {
				t.Errorf("messages = %+v, want only the entries before the damaged one", s.Messages)
			}
		})
	}
}

func TestACompactionWhileACallAwaitsItsResultIsDamaged(t *testing.T) {
	w := open(t, t.TempDir())
	w.Message(llm.Message{Role: llm.RoleSystem, Content: "be brief"})
	turns(w, 1, 1)
	w.Message(llm.Message{Role: llm.RoleUser, Content: "q2"})
	w.Message(llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: []byte(`{}`)}}})
	w.Compaction(2, 1, summary)
	turns(w, 3, 1)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	s := load(t, w.Path())
	if s.Problem == nil || s.Problem.Line != 7 || !strings.Contains(s.Problem.Reason, "a compaction while tool calls still await their results") {
		t.Fatalf("problem = %+v, want line 7 named as a compaction while a call is open", s.Problem)
	}
	// q1, a1, q2, the call, and the call's not-run result: the entries
	// before the damaged one, the open call answered as for any cut-off end.
	if s.SummaryTurns != 0 || len(s.Messages) != 5 || s.Unanswered != 1 {
		t.Errorf("loaded %d messages, %d unanswered, %d summary turns; want 5, 1 and 0", len(s.Messages), s.Unanswered, s.SummaryTurns)
	}
}

// resumedFrom writes a session resumed from the transcript at from: the
// summary it carried over, then turns of its own.
func resumedFrom(t *testing.T, from string, first int) (*Writer, []llm.Message) {
	t.Helper()
	w, err := Open(t.TempDir(), Header{Started: started, ResumedFrom: from})
	if err != nil {
		t.Fatal(err)
	}
	w.Compaction(0, 2, summary)
	return w, turns(w, first, 1)
}

func closed(t *testing.T, w *Writer) string {
	t.Helper()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.Path()
}

func TestSummarisedGivesEveryMessageASummaryStandsFor(t *testing.T) {
	w := open(t, t.TempDir())
	w.Message(llm.Message{Role: llm.RoleSystem, Content: "be brief"})
	want := turns(w, 1, 1)
	second := turns(w, 2, 1)
	w.Compaction(2, 1, summary)
	turns(w, 3, 1)
	w.Compaction(3, 2, summary) // the first summary, q2 and a2
	want = append(append(want, summary), second...)

	s := load(t, closed(t, w))
	got, err := s.Summarised()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Summarised = %+v, %v; want %+v", got, err, want)
	}
}

func TestSummarisedFollowsACarriedSummaryBackToItsTurns(t *testing.T) {
	first := open(t, t.TempDir())
	replaced := turns(first, 1, 2)
	first.Compaction(4, 2, summary)
	second, _ := resumedFrom(t, closed(t, first), 3)
	third, own := resumedFrom(t, closed(t, second), 4)
	third.Compaction(3, 3, summary) // the carried summary, q4 and a4
	want := append(append([]llm.Message{summary}, own...), replaced...)

	got, err := load(t, closed(t, third)).Summarised()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Summarised = %+v, %v; want %+v", got, err, want)
	}
}

func TestSummarisedSaysWhereTheTurnsCannotBeRead(t *testing.T) {
	noSummary := open(t, t.TempDir())
	turns(noSummary, 1, 1)
	for name, from := range map[string]string{
		"gone":       filepath.Join(t.TempDir(), "gone.jsonl"),
		"no summary": closed(t, noSummary),
		"not named":  "",
	} {
		t.Run(name, func(t *testing.T) {
			w, own := resumedFrom(t, from, 3)
			w.Compaction(3, 3, summary)
			got, err := load(t, closed(t, w)).Summarised()
			if err == nil || !strings.Contains(err.Error(), from) {
				t.Errorf("error = %v, want one naming %q", err, from)
			}
			if want := append([]llm.Message{summary}, own...); !reflect.DeepEqual(got, want) {
				t.Errorf("Summarised = %+v, want what could be read: %+v", got, want)
			}
		})
	}
}

// A transcript cut before its last compaction still loads an earlier summary,
// which is not the one that was carried over.
func TestSummarisedDoesNotTakeAnotherSummaryForTheCarriedOne(t *testing.T) {
	first := open(t, t.TempDir())
	turns(first, 1, 1)
	first.Compaction(2, 1, llm.Message{Role: llm.RoleAssistant, Content: "an earlier gist"})
	turns(first, 2, 2)
	first.Compaction(3, 2, summary)
	from := closed(t, first)
	second, _ := resumedFrom(t, from, 4)
	s := load(t, closed(t, second))
	if got, err := s.Summarised(); err != nil || len(got) != 5 {
		t.Fatalf("whole: %d messages, %v; want 5", len(got), err)
	}

	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	write(t, from, string(data[:strings.LastIndex(string(data), "\"compaction\"")]))
	if _, err := s.Summarised(); err == nil || !strings.Contains(err.Error(), from) {
		t.Errorf("error = %v, want one naming %s", err, from)
	}
}

func TestSummarisedEndsWhereTranscriptsNameEachOther(t *testing.T) {
	w, _ := resumedFrom(t, "", 3)
	path := closed(t, w)
	s := load(t, path)
	s.Header.ResumedFrom = path
	if _, err := s.Summarised(); err == nil || !strings.Contains(err.Error(), "already followed") {
		t.Errorf("error = %v, want the loop named", err)
	}
}
