package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

func listed(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	if err := run([]string{"sessions"}, strings.NewReader(""), &out, false); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestSessionsListsEachWithIDStartModelAndOpeningNewestFirst(t *testing.T) {
	dir := homes(t, "http://127.0.0.1:1/v1", "")
	at := time.Date(2026, 12, 20, 9, 15, 0, 0, time.Local)
	older := saved(t, dir, transcript.Header{Model: "qwen4", Started: at},
		llm.Message{Role: llm.RoleUser, Content: "the older question"})
	newer := saved(t, dir, transcript.Header{Model: "qwen4", Started: at.Add(time.Hour)},
		llm.Message{Role: llm.RoleUser, Content: "the newer question, which runs on for longer than sixty characters in all"},
		llm.Message{Role: llm.RoleAssistant, Content: "ok"})
	if err := os.WriteFile(filepath.Join(dir, "garbage.jsonl"), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(newer)

	out := listed(t)
	id := func(p string) string { return strings.TrimSuffix(filepath.Base(p), ".jsonl") }
	wantNewer := "  " + id(newer) + "  2026-12-20 10:15  qwen4  “the newer question, which runs on for longer than sixty char…”  2 messages\n"
	wantOlder := "  " + id(older) + "  2026-12-20 09:15  qwen4  “the older question”  1 message\n"
	if !strings.Contains(out, wantNewer) || !strings.Contains(out, wantOlder) {
		t.Fatalf("list:\n%s\nwant lines:\n%s%s", out, wantNewer, wantOlder)
	}
	if strings.Index(out, wantNewer) > strings.Index(out, wantOlder) {
		t.Errorf("not newest first:\n%s", out)
	}
	if !strings.Contains(out, "  garbage  unreadable: not an angreal transcript") {
		t.Errorf("the garbage file is not marked unreadable:\n%s", out)
	}
	if !strings.Contains(out, "saved sessions in "+dir+", newest first:") {
		t.Errorf("the list does not say where or in what order:\n%s", out)
	}
	after, _ := os.ReadFile(newer)
	if !bytes.Equal(before, after) {
		t.Error("listing changed a transcript")
	}
}

func TestSessionsShowsTranscriptTextVisibly(t *testing.T) {
	dir := homes(t, "http://127.0.0.1:1/v1", "")
	saved(t, dir, transcript.Header{Model: "m"},
		llm.Message{Role: llm.RoleUser, Content: "hi\x1b[2J\u202ethere\nnext"})
	if err := os.WriteFile(filepath.Join(dir, "evil\x1b]0;title\x07.jsonl"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := listed(t)
	if strings.ContainsAny(out, "\x1b\x07\u202e") {
		t.Fatalf("raw control characters reached the terminal: %q", out)
	}
	if !strings.Contains(out, `“hi\x1b[2J\u202ethere\nnext”`) || !strings.Contains(out, `evil\x1b]0;title\x07  unreadable`) {
		t.Errorf("escapes not shown:\n%s", out)
	}
}

func TestSessionsWithNoneSaysWhereItLooked(t *testing.T) {
	dir := homes(t, "http://127.0.0.1:1/v1", "")
	if out := listed(t); out != "no saved sessions in "+dir+"\n" {
		t.Errorf("out = %q", out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("listing created the transcript folder")
	}
}

func TestATranscriptWithoutTheSuffixIsListedWithItsLocation(t *testing.T) {
	dir := homes(t, "http://127.0.0.1:1/v1", "")
	path := saved(t, dir, transcript.Header{Model: "m"}, llm.Message{Role: llm.RoleUser, Content: "renamed"})
	bare := strings.TrimSuffix(path, ".jsonl")
	if err := os.Rename(path, bare); err != nil {
		t.Fatal(err)
	}
	if out := listed(t); !strings.Contains(out, "resume by location: angreal resume "+bare+"\n") {
		t.Errorf("the list gives an id resume cannot find:\n%s", out)
	}
}

func TestACompactedSessionIsListedAsCompacted(t *testing.T) {
	line := sessionLine(transcript.Summary{ID: "s", Path: "s.jsonl", Model: "m", Opening: "q1", Messages: 3, SummaryTurns: 2})
	if !strings.Contains(line, "“q1”  3 messages (compacted: a summary stands for its first 2 turns)") {
		t.Errorf("line = %q, want the opening, the count and that a summary stands for 2 turns", line)
	}
	if line := sessionLine(transcript.Summary{ID: "s", Path: "s.jsonl", Model: "m", Opening: "q1", Messages: 3}); strings.Contains(line, "compacted") {
		t.Errorf("a session never compacted is listed as compacted: %q", line)
	}
}
