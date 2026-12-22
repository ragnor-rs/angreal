package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/loop"
)

// standIn is a model server that answers every request with "reply N" and,
// when reportUsage is set and the request asked for it, reports usage that
// grows by 600 prompt tokens a request. Without reportUsage it ignores the
// request for usage, as servers that do not know stream_options do.
type standIn struct {
	reportUsage bool
	failFrom    int // the request number from which the server answers 500; 0 never
	requests    []map[string]any
}

func (s *standIn) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[]}`)
			return
		}
		var req map[string]any
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		s.requests = append(s.requests, req)
		n := len(s.requests)
		if s.failFrom > 0 && n >= s.failFrom {
			http.Error(w, "out of memory", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply %d\"}}]}\n\n", n)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		opts, _ := req["stream_options"].(map[string]any)
		if s.reportUsage && opts["include_usage"] == true {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":100,\"total_tokens\":%d}}\n\n",
				600*n, 600*n+100)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// session runs angreal against url with the given token budget, types each
// line of input, and returns what it printed.
func session(t *testing.T, url string, budget int, input ...string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	settings := filepath.Join(dir, "config", "angreal", "settings.toml")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[backend]\nurl = %q\n\n[limits]\ntoken_budget = %d\n", url, budget)
	if err := os.WriteFile(settings, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run(nil, strings.NewReader(strings.Join(input, "\n")+"\n"), &out, false); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestWarnedAfterEveryReplyPastTheBudget(t *testing.T) {
	server := &standIn{reportUsage: true}
	out := session(t, server.start(t), 1000, "one", "two", "three")

	if got := server.requests[0]["stream_options"]; fmt.Sprint(got) != "map[include_usage:true]" {
		t.Errorf("stream_options = %v, want usage asked for", got)
	}
	// Sizes: 700 after the first reply, within the budget; 1300 and 1900
	// after the next two, each past it.
	if strings.Contains(out, "700 tokens") {
		t.Errorf("warned within the budget:\n%s", out)
	}
	for _, size := range []string{"1300 tokens", "1900 tokens"} {
		if !strings.Contains(out, "this conversation is "+size+", past its budget of 1000") {
			t.Errorf("no warning giving %s and the budget:\n%s", size, out)
		}
	}
	if n := strings.Count(out, "press Ctrl-D and start angreal again"); n != 2 {
		t.Errorf("%d warnings saying how to start fresh, want 2:\n%s", n, out)
	}
	if strings.Contains(out, "estimate") {
		t.Errorf("a measured size was called an estimate:\n%s", out)
	}
	// Past the budget the conversation still goes to the model whole.
	msgs, _ := server.requests[2]["messages"].([]any)
	var sent []string
	for _, m := range msgs {
		sent = append(sent, fmt.Sprint(m.(map[string]any)["content"]))
	}
	if got := strings.Join(sent[1:], "|"); got != "one|reply 1|two|reply 2|three" {
		t.Errorf("third request sent %q after the system prompt, want the whole conversation", got)
	}
}

func TestServerIgnoringTheUsageRequestGetsAnEstimate(t *testing.T) {
	server := &standIn{}
	// The default system prompt alone is well past 10 tokens.
	out := session(t, server.start(t), 10, "hi")
	if !strings.Contains(out, "reply 1") {
		t.Fatalf("the reply did not arrive:\n%s", out)
	}
	if !strings.Contains(out, "this conversation is about ") ||
		!strings.Contains(out, "(an estimate: the server reported no usage), past its budget of 10") {
		t.Errorf("no warning marked as an estimate:\n%s", out)
	}
}

func TestNoWarningRepeatedAfterATurnWithNoReply(t *testing.T) {
	// The first reply leaves the conversation past the budget; the second
	// turn fails before any reply, so there is no new size to warn about.
	server := &standIn{reportUsage: true, failFrom: 2}
	out := session(t, server.start(t), 500, "one", "two")
	if !strings.Contains(out, "[error: ") {
		t.Fatalf("the second turn did not fail:\n%s", out)
	}
	if n := strings.Count(out, "past its budget"); n != 1 {
		t.Errorf("%d warnings, want only the one after the reply:\n%s", n, out)
	}
}

func TestNoWarningWithinTheBudget(t *testing.T) {
	server := &standIn{reportUsage: true}
	out := session(t, server.start(t), 32768, "one", "two")
	if strings.Contains(out, "past its budget") {
		t.Errorf("warned within the budget:\n%s", out)
	}
	if !strings.Contains(out, "token budget: 32768") {
		t.Errorf("the banner does not show the budget:\n%s", out)
	}
}

func TestBudgetWarningWording(t *testing.T) {
	for _, c := range []struct {
		size loop.Size
		want string
	}{
		{loop.Size{Tokens: 32768}, ""},
		{loop.Size{Tokens: 40000}, "[this conversation is 40000 tokens, past its budget of 32768"},
		{loop.Size{Tokens: 40000, Estimated: true}, "[this conversation is about 40000 tokens (an estimate: the server reported no usage), past its budget of 32768"},
	} {
		got := budgetWarning(c.size, 32768)
		if c.want == "" && got != "" || !strings.HasPrefix(got, c.want) {
			t.Errorf("budgetWarning(%+v) = %q, want it to start %q", c.size, got, c.want)
		}
	}
}
