package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/transcript"
)

func toolCallDelta(t *testing.T, name string, arguments map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"n1","function":{"name":%q,"arguments":%s}}]}`, name, quoteJSON(t, string(raw)))
}

func quoteJSON(t *testing.T, s string) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func editSession(t *testing.T, text, filter, permissions, input string) (out, after string, srv *recorder) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "issue.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	srv = recordingServer(t, toolCallDelta(t, "jq_edit", map[string]string{"path": "issue.json", "filter": filter}))
	homes(t, srv.url, fmt.Sprintf("[paths]\nwritable = [%q]\n[tools]\nenabled = [\"jq_edit\"]\n%s", dir, permissions))
	var printed strings.Builder
	if err := run(nil, strings.NewReader(input), &printed, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return printed.String(), string(data), srv
}

const editedIssue = "{\n  \"title\": \"Old\",\n  \"n\": 1\n}\n"

func TestAConfirmedJQEditChangesOnlyWhatTheFilterNames(t *testing.T) {
	out, after, _ := editSession(t, editedIssue, `.title = "New title"`, "", "rename it\ny\n")
	if after != strings.Replace(editedIssue, "Old", "New title", 1) {
		t.Errorf("issue.json = %s", after)
	}
	diff := strings.Index(out, "-  \"title\": \"Old\",\n+  \"title\": \"New title\",")
	question := strings.Index(out, "Allow? [y/N]")
	if diff < 0 || question < diff || strings.Count(out, "Allow?") != 1 {
		t.Errorf("want the diff, then one question:\n%s", out)
	}
}

func TestAnAutoJQEditAsksNothing(t *testing.T) {
	out, after, _ := editSession(t, editedIssue, ".n = 2", "[tools.permissions]\njq_edit = \"auto\"", "bump it\n")
	if strings.Contains(out, "Allow?") || after != strings.Replace(editedIssue, "1", "2", 1) {
		t.Errorf("issue.json = %s after:\n%s", after, out)
	}
}

func TestAnyAnswerButYesDeclinesAJQEdit(t *testing.T) {
	for name, input := range map[string]string{
		"n": "go\nn\n", "an empty line": "go\n\n", "sure": "go\nsure\n", "end of input": "go\n", "y without a newline": "go\ny",
	} {
		t.Run(name, func(t *testing.T) {
			out, after, srv := editSession(t, editedIssue, ".n = 2", "", input)
			if after != editedIssue || !strings.Contains(out, "Allow?") {
				t.Errorf("issue.json = %s after:\n%s", after, out)
			}
			sent := srv.messages(t, 1)
			if last := sent[len(sent)-1]; last["role"] != "tool" || last["content"] != "error: the user declined this call" {
				t.Errorf("the model was told %v", last)
			}
		})
	}
}

func TestAJQEditPromptShowsControlCharactersWrittenOut(t *testing.T) {
	text := "{\n  \"a\": \"del\x7f c1\u009b bidi\u202e\",\n  \"n\": 1\n}\n"
	out, after, _ := editSession(t, text, `.n = "\u001b[1A\r" + ([155, 8238] | implode)`, "", "go\ny\n")
	for _, raw := range []string{"\x7f", "\u009b", "\u202e", "\x1b", "\r"} {
		if strings.Contains(out, raw) {
			t.Errorf("the prompt holds a raw %q:\n%q", raw, out)
		}
	}
	for _, shown := range []string{`del\x7f c1\x9b bidi\u202e`, `\u001b[1A\r\x9b\u202e`} {
		if !strings.Contains(out, shown) {
			t.Errorf("the prompt does not show %s:\n%q", shown, out)
		}
	}
	if !strings.Contains(after, "del\x7f c1\u009b bidi\u202e") {
		t.Errorf("the untouched line changed: %q", after)
	}
}

func TestTheDefaultToolsOfferJQReadAndNoEditing(t *testing.T) {
	srv := recordingServer(t)
	homes(t, srv.url, "")
	if err := run(nil, strings.NewReader("hello\n"), &strings.Builder{}, false); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range srv.requests[0]["tools"].([]any) {
		names = append(names, tool.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if got := strings.Join(names, ","); got != "jq_read,list_dir,read_file,search_files" {
		t.Errorf("tools offered = %s", got)
	}
}

func TestASessionSavedWithTheOldJQNameResumes(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("data.json", []byte(`{"n":42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := recordingServer(t, toolCallDelta(t, "jq_read", map[string]string{"path": "data.json", "filter": ".n"}))
	dir := homes(t, srv.url, "")
	path := saved(t, dir, transcript.Header{Model: "configured-model"},
		llm.Message{Role: llm.RoleUser, Content: "read n"},
		llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "q1", Name: "jq", Arguments: json.RawMessage(`{"path":"data.json","filter":".n"}`)}}},
		llm.Message{Role: llm.RoleTool, ToolName: "jq", ToolCallID: "q1", Content: "41\n"},
		llm.Message{Role: llm.RoleAssistant, Content: "It is 41."},
	)
	if _, err := resume(t, path, "and now?"); err != nil {
		t.Fatal(err)
	}

	sent := srv.messages(t, 0)
	earlier, _ := json.Marshal(sent[2])
	if !strings.Contains(string(earlier), `"name":"jq"`) || sent[3]["role"] != "tool" || sent[3]["content"] != "41\n" {
		t.Errorf("the earlier call and result reached the model as %s and %v", earlier, sent[3])
	}
	sent = srv.messages(t, 1)
	if last := sent[len(sent)-1]; last["role"] != "tool" || last["content"] != "42\n" {
		t.Errorf("the new jq_read call returned %v", last)
	}
	logged := jsonLines(t, filepath.Join(filepath.Dir(dir), "audit.jsonl"))
	if len(logged) != 1 || logged[0]["tool"] != "jq_read" || logged[0]["decision"] != "auto" {
		t.Errorf("audit log = %v, want the one new jq_read call", logged)
	}
}
