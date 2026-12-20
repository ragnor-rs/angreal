package loop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/audit"
	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/terangreal"
)

// writeFixture runs the real write_file over a writable root, with the
// permission the settings would give it.
type writeFixture struct {
	*fixture
	dir      string
	previews []string
}

func newWriteFixture(t *testing.T, overrides map[string]string, replies ...llm.Message) *writeFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := terangreal.OpenRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roots.Close() })
	reg, err := terangreal.Build(terangreal.Builtins(terangreal.Env{Writable: roots, MaxWriteBytes: 1 << 16}),
		[]string{"write_file"}, overrides)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, replies...)
	f.agent.Tools = reg
	return &writeFixture{fixture: f, dir: dir}
}

// confirmFunc records the preview it was shown and answers as told; err
// stands for a prompt that failed, such as one cancelled.
type confirmFunc struct {
	w      *writeFixture
	answer bool
	err    error
}

func (c confirmFunc) Confirm(_ context.Context, _ string, _ json.RawMessage, preview string) (bool, error) {
	c.w.previews = append(c.w.previews, preview)
	return c.answer, c.err
}

func (w *writeFixture) notes(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(w.dir, "notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeCall(path string) llm.Message {
	return toolsReply(call("write_file", `{"path":"`+path+`","content":"changed\n"}`))
}

func TestADeclinedWriteChangesNothingAndTheModelIsTold(t *testing.T) {
	for name, c := range map[string]struct {
		answer bool
		err    error
	}{
		"declined":          {false, nil},
		"prompt cancelled":  {false, context.Canceled},
		"any other failure": {true, errors.New("terminal gone")},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWriteFixture(t, nil, writeCall("notes.txt"), writeCall("brand-new.txt"), llm.Message{Content: "ok"})
			w.agent.Confirm = confirmFunc{w: w, answer: c.answer, err: c.err}
			if _, err := w.agent.Turn(t.Context(), "go"); err != nil {
				t.Fatal(err)
			}
			if got := w.notes(t); got != "original\n" {
				t.Errorf("notes.txt = %q, want it untouched", got)
			}
			if _, err := os.Stat(filepath.Join(w.dir, "brand-new.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a declined write created its file: %v", err)
			}
			for _, r := range w.toolResults() {
				if !strings.HasPrefix(r, "error: ") || (c.err == nil && !strings.Contains(r, "declined")) {
					t.Errorf("model was told %q", r)
				}
			}
			for _, e := range w.logged(t) {
				if e.Decision != "declined" {
					t.Errorf("logged %q, want declined", e.Decision)
				}
			}
		})
	}
}

func TestAWriteIsShownAsADiffBeforeItIsConfirmed(t *testing.T) {
	w := newWriteFixture(t, nil, writeCall("notes.txt"), llm.Message{Content: "ok"})
	w.agent.Confirm = confirmFunc{w: w, answer: true}
	if _, err := w.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if len(w.previews) != 1 || !strings.Contains(w.previews[0], "-original\n+changed") {
		t.Fatalf("previews = %q, want the diff", w.previews)
	}
	if got := w.notes(t); got != "changed\n" {
		t.Errorf("notes.txt = %q after a confirmed write", got)
	}
}

func TestEveryWriteAsksUnlessTheSettingsSayAuto(t *testing.T) {
	asked := newWriteFixture(t, nil, writeCall("notes.txt"), llm.Message{Content: "ok"})
	asked.agent.Confirm = confirmFunc{w: asked, answer: true}
	if _, err := asked.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if len(asked.previews) != 1 {
		t.Errorf("with no permission set the write was asked about %d times, want 1", len(asked.previews))
	}

	auto := newWriteFixture(t, map[string]string{"write_file": "auto"}, writeCall("notes.txt"), llm.Message{Content: "ok"})
	auto.agent.Confirm = confirmFunc{w: auto, answer: false}
	if _, err := auto.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if len(auto.previews) != 0 || auto.notes(t) != "changed\n" {
		t.Errorf("with write_file set to auto: asked %d times, notes.txt = %q", len(auto.previews), auto.notes(t))
	}
}

func TestEachWriteIsLoggedWithItsDecision(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.txt")
	for name, c := range map[string]struct {
		overrides map[string]string
		answer    bool
		path      string
		decision  string
	}{
		"confirmed":         {nil, true, "notes.txt", "confirmed"},
		"declined":          {nil, false, "notes.txt", "declined"},
		"auto":              {map[string]string{"write_file": "auto"}, false, "notes.txt", "auto"},
		"refused, confirm":  {nil, true, outside, "refused"},
		"refused, auto":     {map[string]string{"write_file": "auto"}, true, outside, "refused"},
		"refused directory": {nil, true, ".", "refused"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWriteFixture(t, c.overrides, writeCall(c.path), llm.Message{Content: "ok"})
			w.agent.Confirm = confirmFunc{w: w, answer: c.answer}
			if _, err := w.agent.Turn(t.Context(), "go"); err != nil {
				t.Fatal(err)
			}
			logs := w.logged(t)
			if len(logs) != 1 || logs[0].Tool != "write_file" || logs[0].Decision != c.decision {
				t.Fatalf("log = %+v, want one write_file entry decided %q", logs, c.decision)
			}
			if c.decision == "refused" && len(w.previews) != 0 {
				t.Errorf("a refused write was put to the person: %q", w.previews)
			}
			if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a write outside the roots happened: %v", err)
			}
			checkLogged(t, logs[0])
		})
	}
}

func checkLogged(t *testing.T, e audit.Entry) {
	t.Helper()
	var a map[string]string
	if err := json.Unmarshal(e.Args, &a); err != nil || a["path"] == "" {
		t.Errorf("logged arguments = %s, want the path written", e.Args)
	}
}
