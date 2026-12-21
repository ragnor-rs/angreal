package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

// toolServer is a model server that names its model, asks for one list_dir
// call on its first request, and answers "done" to every later one.
func toolServer(t *testing.T) string {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"listed-model"}]}`)
			return
		}
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, `data: {"model":"served-model","choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"list_dir","arguments":"{\"path\":\".\"}"}}]}}]}`+"\n\n")
		} else {
			_, _ = io.WriteString(w, `data: {"model":"served-model","choices":[{"delta":{"content":"done"}}]}`+"\n\n")
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// sessionIn runs angreal with its config and state homes in a fresh folder,
// the settings file holding the backend URL and extra, and returns what it
// printed and the state home. Its output is not a terminal.
func sessionIn(t *testing.T, url, extra string, input ...string) (string, string) {
	t.Helper()
	return sessionOn(t, url, extra, false, input...)
}

// sessionOn is sessionIn with terminal saying whether angreal is to take its
// output for a terminal.
func sessionOn(t *testing.T, url, extra string, terminal bool, input ...string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", state)
	settings := filepath.Join(dir, "config", "angreal", "settings.toml")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("model = \"configured-model\"\n%s\n[backend]\nurl = %q\n", extra, url)
	if err := os.WriteFile(settings, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run(nil, strings.NewReader(strings.Join(input, "\n")+"\n"), &out, terminal); err != nil {
		t.Fatal(err)
	}
	return out.String(), state
}

func jsonLines(t *testing.T, path string) []map[string]any {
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
			t.Fatalf("%s: line %q: %v", path, sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func TestASessionLeavesATranscriptNamedAtStart(t *testing.T) {
	out, state := sessionIn(t, toolServer(t), "", "look around")
	files, err := filepath.Glob(filepath.Join(state, "angreal", "transcripts", "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("transcripts = %v (%v), want one", files, err)
	}
	if !strings.Contains(out, "transcript: "+files[0]+"\n") {
		t.Errorf("the start banner does not name %s:\n%s", files[0], out)
	}

	got := jsonLines(t, files[0])
	var order []string
	for _, e := range got {
		order = append(order, fmt.Sprintf("%v %v%v %v", e["type"], e["role"], e["tool"], e["decision"]))
	}
	want := []string{
		"session angreal<nil> <nil>",
		"message system<nil> <nil>",
		"message user<nil> <nil>",
		"message assistant<nil> <nil>",
		"tool_call <nil>list_dir auto",
		"message toollist_dir <nil>",
		"message assistant<nil> <nil>",
	}
	if strings.Join(order, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript:\n%s\nwant:\n%s", strings.Join(order, "\n"), strings.Join(want, "\n"))
	}
	if got[0]["model"] != "configured-model" || got[0]["started"] == nil || fmt.Sprint(got[0]["server_models"]) != "[listed-model]" {
		t.Errorf("session entry = %v, want the configured model, the server's model list and the start time", got[0])
	}
	if got[3]["model"] != "served-model" {
		t.Errorf("reply entry = %v, want the model the server named", got[3])
	}
	if got[2]["content"] != "look around" || got[6]["content"] != "done" {
		t.Errorf("user message or final reply is wrong: %v / %v", got[2], got[6])
	}
}

func TestTranscriptsOffWritesNoneAndKeepsTheAuditLog(t *testing.T) {
	out, state := sessionIn(t, toolServer(t), "[transcripts]\nenabled = false", "look around")
	if _, err := os.Stat(filepath.Join(state, "angreal", "transcripts")); !os.IsNotExist(err) {
		t.Errorf("transcripts off, but the transcript folder exists (stat: %v)", err)
	}
	if !strings.Contains(out, "transcript: off (transcripts.enabled = false in the settings)\n") {
		t.Errorf("the banner does not say transcripts are off:\n%s", out)
	}
	logged := jsonLines(t, filepath.Join(state, "angreal", "audit.jsonl"))
	if len(logged) != 1 || logged[0]["tool"] != "list_dir" || logged[0]["decision"] != "auto" {
		t.Errorf("audit log = %v, want the one list_dir call", logged)
	}
}

func TestATranscriptThatCannotBeCreatedIsToldAndTheSessionGoesOn(t *testing.T) {
	url := toolServer(t)
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	// The audit log's folder is fine; the transcript folder cannot be made.
	if err := os.MkdirAll(filepath.Join(state, "angreal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "angreal", "transcripts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", state)
	settings := filepath.Join(dir, "config", "angreal", "settings.toml")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, fmt.Appendf(nil, "[backend]\nurl = %q\n", url), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run(nil, strings.NewReader("look around\n"), &out, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "this session is not being recorded]") ||
		!strings.Contains(out.String(), "transcript: NOT RECORDED") {
		t.Errorf("the person was not told the session is unrecorded:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "done") {
		t.Errorf("the session did not go on:\n%s", out.String())
	}
}

func TestAFailedTranscriptWriteIsToldOnce(t *testing.T) {
	w, err := transcript.Open(t.TempDir(), transcript.Header{})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if transcriptNotice(&out, w, false) || out.Len() != 0 {
		t.Fatalf("a working transcript was reported failed: %q", out.String())
	}
	_ = w.Close()
	w.Message(llm.Message{Role: llm.RoleUser, Content: "lost"}) // fails: the file is gone
	told := transcriptNotice(&out, w, false)
	told = transcriptNotice(&out, w, told)
	if !told || strings.Count(out.String(), "the rest of this session is not being recorded") != 1 ||
		!strings.Contains(out.String(), w.Path()) {
		t.Errorf("notice = %q, want it once, naming the file", out.String())
	}
}
