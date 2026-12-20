package transcript

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ragnor-rs/angreal/internal/llm"
)

var started = time.Date(2026, 12, 21, 15, 30, 0, 0, time.UTC)

func open(t *testing.T, dir string) *Writer {
	t.Helper()
	w, err := Open(dir, Header{Model: "qwen4", ServerModels: []string{"qwen4", "spare"}, Backend: "http://127.0.0.1:8080/v1", Started: started})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

// lines decodes every line of the file at path, failing on one that is not
// a JSON object.
func lines(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %d is not a JSON object: %q", len(out)+1, sc.Text())
		}
		out = append(out, m)
	}
	return out
}

func TestTranscriptIsOwnerOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "angreal", "transcripts")
	w := open(t, dir)
	for path, want := range map[string]os.FileMode{filepath.Dir(dir): 0o700, dir: 0o700, w.Path(): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", path, got, want)
		}
	}
}

func TestAnExistingOpenFolderIsNarrowedToOwnerOnly(t *testing.T) {
	// The state folder may already exist looser, made by the audit log or by
	// hand; so may the transcript folder.
	state := filepath.Join(t.TempDir(), "angreal")
	dir := filepath.Join(state, "transcripts")
	for _, d := range []string{state, dir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o755); err != nil { // past the umask
			t.Fatal(err)
		}
	}
	open(t, dir)
	for _, d := range []string{state, dir} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("%s mode = %o, want 700", d, got)
		}
	}
}

func TestEachSessionGetsAFileOfItsOwn(t *testing.T) {
	dir := t.TempDir()
	first := open(t, dir)
	first.Message(llm.Message{Role: llm.RoleUser, Content: "first session"})
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(first.Path())
	if err != nil {
		t.Fatal(err)
	}

	// Same start time: the name must still differ.
	second := open(t, dir)
	second.Message(llm.Message{Role: llm.RoleUser, Content: "second session"})
	if second.Path() == first.Path() {
		t.Fatal("a second session opened the first session's transcript")
	}
	after, err := os.ReadFile(first.Path())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("a new session changed an earlier session's transcript")
	}
}

func TestConcurrentSessionsDoNotShareAFile(t *testing.T) {
	dir := t.TempDir()
	const n = 20
	paths := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			w, err := Open(dir, Header{Started: started})
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = w.Close() }()
			paths <- w.Path()
		})
	}
	wg.Wait()
	close(paths)
	seen := map[string]bool{}
	for p := range paths {
		if seen[p] {
			t.Errorf("two sessions got %s", p)
		}
		seen[p] = true
	}
	if len(seen) != n {
		t.Errorf("%d transcripts for %d sessions", len(seen), n)
	}
}

func TestEntriesAreJSONLinesNamingRoleOrToolAndTime(t *testing.T) {
	w := open(t, t.TempDir())
	w.Message(llm.Message{Role: llm.RoleSystem, Content: "sys"})
	w.Message(llm.Message{Role: llm.RoleAssistant, Model: "qwen4-served", ToolCalls: []llm.ToolCall{
		{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a"}`)},
		{ID: "c2", Name: "read_file", Arguments: json.RawMessage(`{not json`)},
	}})
	w.ToolCall(llm.ToolCall{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a"}`)}, "auto", nil)
	w.ToolCall(llm.ToolCall{ID: "c2", Name: "read_file", Arguments: json.RawMessage(`{not json`)}, "refused", errors.New("bad arguments"))
	w.Message(llm.Message{Role: llm.RoleTool, ToolName: "read_file", ToolCallID: "c1", Content: "text"})
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}

	got := lines(t, w.Path())
	if len(got) != 6 {
		t.Fatalf("%d lines, want a session entry and 5 more", len(got))
	}
	head := got[0]
	if head["type"] != TypeSession || head["role"] != RoleAngreal || head["model"] != "qwen4" ||
		head["backend"] != "http://127.0.0.1:8080/v1" || head["started"] != "2026-12-21T15:30:00Z" ||
		fmt.Sprint(head["server_models"]) != "[qwen4 spare]" {
		t.Errorf("session entry = %v", head)
	}
	for i, e := range got {
		if _, err := time.Parse(time.RFC3339Nano, e["time"].(string)); err != nil {
			t.Errorf("line %d: time %v: %v", i+1, e["time"], err)
		}
	}
	wantWho := []struct{ key, value string }{
		{"role", "system"}, {"role", "assistant"}, {"tool", "read_file"}, {"tool", "read_file"}, {"role", "tool"},
	}
	for i, w := range wantWho {
		if got[i+1][w.key] != w.value {
			t.Errorf("line %d: %s = %v, want %s", i+2, w.key, got[i+1][w.key], w.value)
		}
	}
	if got[2]["model"] != "qwen4-served" {
		t.Errorf("reply's model = %v", got[2]["model"])
	}
	calls := got[2]["tool_calls"].([]any)
	if calls[1].(map[string]any)["arguments"] != "{not json" {
		t.Errorf("invalid arguments were not kept as a string: %v", calls[1])
	}
	if got[4]["decision"] != "refused" || got[4]["error"] != "bad arguments" {
		t.Errorf("refused call = %v", got[4])
	}
	if got[5]["tool_call_id"] != "c1" || got[5]["content"] != "text" {
		t.Errorf("tool result = %v", got[5])
	}
}

func TestAFailedWriteIsReportedAndStopsWriting(t *testing.T) {
	w := open(t, t.TempDir())
	_ = w.f.Close() // the disk is gone, as far as the writer can tell
	w.Message(llm.Message{Role: llm.RoleUser, Content: "lost"})
	if w.Err() == nil {
		t.Fatal("a failed write was not reported")
	}
}

func TestOpenFailsWhereTheFolderCannotBeCreated(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-folder")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(file, "transcripts"), Header{Started: started}); err == nil {
		t.Error("Open succeeded under a file")
	}
}

// TestAKilledSessionLeavesWholeLines runs a writer in a child process, kills
// it outright once it has written, and reads what it left.
func TestAKilledSessionLeavesWholeLines(t *testing.T) {
	if dir := os.Getenv("ANGREAL_TRANSCRIPT_CHILD"); dir != "" {
		w, err := Open(dir, Header{Started: started})
		if err != nil {
			os.Exit(3)
		}
		for i := range 50 {
			w.Message(llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf("message %d", i)})
		}
		_, _ = os.Stdout.WriteString("written\n")
		select {} // wait to be killed, never closing the file
	}

	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAKilledSessionLeavesWholeLines$")
	cmd.Env = append(os.Environ(), "ANGREAL_TRANSCRIPT_CHILD="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "written\n" {
		_ = cmd.Process.Kill()
		t.Fatalf("child said %q (%v)", line, err)
	}
	if err := cmd.Process.Kill(); err != nil { // SIGKILL: no deferred close, no flush
		t.Fatal(err)
	}
	_ = cmd.Wait()

	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("transcripts = %v (%v)", files, err)
	}
	got := lines(t, files[0])
	if len(got) != 51 || got[50]["content"] != "message 49" {
		t.Errorf("a killed session left %d lines, want the session entry and all 50 messages", len(got))
	}
}

func TestNilWriterDiscards(t *testing.T) {
	var w *Writer
	w.Message(llm.Message{Role: llm.RoleUser})
	w.ToolCall(llm.ToolCall{}, "auto", nil)
	if w.Err() != nil || w.Close() != nil || w.Path() != "" {
		t.Error("a nil writer did something")
	}
}
