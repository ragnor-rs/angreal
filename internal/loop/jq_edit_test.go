package loop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/terangreal"
)

func newEditFixture(t *testing.T, overrides map[string]string, replies ...llm.Message) *writeFixture {
	t.Helper()
	w := newWriteFixture(t, nil, replies...)
	for name, text := range map[string]string{"a.json": `{"n":1,"m":1}`, "b.json": `{"n":1}`} {
		if err := os.WriteFile(filepath.Join(w.dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roots, err := terangreal.OpenRoots([]string{w.dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roots.Close() })
	w.agent.Tools, err = terangreal.Build(terangreal.Builtins(terangreal.Env{Writable: roots}), []string{"jq_edit"}, overrides)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func editCall(path, filter string) llm.ToolCall {
	return call("jq_edit", `{"path":"`+path+`","filter":"`+filter+`"}`)
}

func (w *writeFixture) file(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(w.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestEachJQEditCallAsksOnceWithItsOwnDiff(t *testing.T) {
	w := newEditFixture(t, nil,
		toolsReply(editCall("a.json", ".n = 2"), editCall("a.json", ".m = .n"), editCall("b.json", ".n = 7")), llm.Message{Content: "ok"})
	w.agent.Confirm = confirmFunc{w: w, answer: true}
	if _, err := w.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if len(w.previews) != 3 {
		t.Fatalf("asked %d times, want 3: %q", len(w.previews), w.previews)
	}
	for i, want := range []string{
		"+++ a.json\n@@ -1,4 +1,4 @@\n {\n-  \"n\": 1,\n+  \"n\": 2,\n   \"m\": 1\n }",
		"+++ a.json\n@@ -1,4 +1,4 @@\n {\n   \"n\": 2,\n-  \"m\": 1\n+  \"m\": 2\n }",
		"+++ b.json\n@@ -1,3 +1,3 @@\n {\n-  \"n\": 1\n+  \"n\": 7\n }",
	} {
		if !strings.HasSuffix(w.previews[i], want) {
			t.Errorf("diff %d:\n%s\nwant it to end:\n%s", i, w.previews[i], want)
		}
	}
	if a, b := w.file(t, "a.json"), w.file(t, "b.json"); a != `{"n":2,"m":2}` || b != `{"n":7}` {
		t.Errorf("a.json = %s, b.json = %s", a, b)
	}
}

func TestEachJQEditIsLoggedWithItsPathFilterAndDecision(t *testing.T) {
	auto := map[string]string{"jq_edit": "auto"}
	for name, c := range map[string]struct {
		overrides map[string]string
		answer    bool
		filter    string
		decision  string
		asked     int
		after     string
	}{
		"confirmed":        {nil, true, ".n = 2", "confirmed", 1, `{"n":2,"m":1}`},
		"declined":         {nil, false, ".n = 2", "declined", 1, `{"n":1,"m":1}`},
		"auto":             {auto, false, ".n = 2", "auto", 0, `{"n":2,"m":1}`},
		"refused, confirm": {nil, true, ".titel", "refused", 0, `{"n":1,"m":1}`},
		"refused, auto":    {auto, true, ".n", "refused", 0, `{"n":1,"m":1}`},
	} {
		t.Run(name, func(t *testing.T) {
			w := newEditFixture(t, c.overrides, toolsReply(editCall("a.json", c.filter)), llm.Message{Content: "ok"})
			w.agent.Confirm = confirmFunc{w: w, answer: c.answer}
			if _, err := w.agent.Turn(t.Context(), "go"); err != nil {
				t.Fatal(err)
			}
			if len(w.previews) != c.asked {
				t.Errorf("asked %d times, want %d", len(w.previews), c.asked)
			}
			if got := w.file(t, "a.json"); got != c.after {
				t.Errorf("a.json = %s, want %s", got, c.after)
			}
			logs := w.logged(t)
			if len(logs) != 1 || logs[0].Tool != "jq_edit" || logs[0].Decision != c.decision {
				t.Fatalf("log = %+v, want one jq_edit entry decided %q", logs, c.decision)
			}
			var a map[string]string
			if err := json.Unmarshal(logs[0].Args, &a); err != nil || a["path"] != "a.json" || a["filter"] != c.filter {
				t.Errorf("logged arguments = %s, want the path and the filter", logs[0].Args)
			}
		})
	}
}
