package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
)

func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	return b.String()
}

func serve(t *testing.T, body string, got *chatRequest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got != nil {
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, got); err != nil {
				t.Errorf("decode request: %v", err)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestChatStreamsContentAndAssemblesFragmentedToolCalls(t *testing.T) {
	var got chatRequest
	srv := serve(t, sse(
		`{"choices":[{"delta":{"role":"assistant","content":"Let me "}}]}`,
		`{"choices":[{"delta":{"reasoning":"secret chain of thought"}}]}`,
		`{"choices":[{"delta":{"content":"look."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"a.txt\"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"list_dir","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	), &got)

	var streamed strings.Builder
	msg, err := New(srv.URL+"/v1", Sampling{MaxTokens: 8192, Temperature: 1, TopP: 0.95, TopK: 20}).Chat(t.Context(), llm.Request{
		Model: "m",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: "hi"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"x"}`)}}},
			{Role: llm.RoleTool, ToolName: "read_file", ToolCallID: "c1", Content: "x"},
		},
		Tools: []llm.ToolSpec{{Name: "read_file", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}, func(s string) { streamed.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}

	if msg.Content != "Let me look." || streamed.String() != "Let me look." {
		t.Errorf("content = %q, streamed = %q; reasoning must not appear", msg.Content, streamed.String())
	}
	if len(msg.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
	if c := msg.ToolCalls[0]; c.ID != "call_a" || c.Name != "read_file" || string(c.Arguments) != `{"path":"a.txt"}` {
		t.Errorf("first call = %+v", c)
	}
	if c := msg.ToolCalls[1]; c.ID == "" || c.Name != "list_dir" || string(c.Arguments) != `{}` {
		t.Errorf("second call = %+v, want a generated id and empty arguments read as {}", c)
	}

	if !got.Stream || got.Model != "m" || got.MaxTokens != 8192 || got.TopK != 20 || got.TopP != 0.95 {
		t.Errorf("request = %+v", got)
	}
	if got.Tools[0].Type != "function" {
		t.Errorf("tools = %+v", got.Tools)
	}
	if a := got.Messages[1].ToolCalls[0]; a.Function.Arguments != `{"path":"x"}` || a.ID != "c1" {
		t.Errorf("assistant tool call sent as %+v, want arguments as a JSON string", a)
	}
	if m := got.Messages[2]; m.ToolCallID != "c1" || m.Role != "tool" {
		t.Errorf("tool result sent as %+v, want it tied to its call", m)
	}
}

func TestChatReportsServerErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"model not loaded"}}`, http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := New(srv.URL, Sampling{}).Chat(t.Context(), llm.Request{}, nil)
	if err == nil || !strings.Contains(err.Error(), "model not loaded") {
		t.Fatalf("err = %v, want the server's message", err)
	}
}

func TestChatReportsErrorsInsideTheStream(t *testing.T) {
	srv := serve(t, sse(`{"error":{"message":"out of memory"}}`), nil)
	_, err := New(srv.URL+"/v1", Sampling{}).Chat(t.Context(), llm.Request{}, nil)
	if err == nil || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("err = %v", err)
	}
}

func TestChatRejectsATruncatedStream(t *testing.T) {
	srv := serve(t, sse(`{"choices":[{"delta":{"content":"partial"}}]}`), nil)
	if _, err := New(srv.URL+"/v1", Sampling{}).Chat(t.Context(), llm.Request{}, nil); err == nil {
		t.Fatal("a stream that never sends [DONE] must be an error")
	}
}

func TestCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	if err := New(srv.URL+"/v1", Sampling{}).Check(t.Context()); err != nil {
		t.Errorf("reachable server: %v", err)
	}
	if err := New(srv.URL+"/wrong", Sampling{}).Check(t.Context()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("wrong API root: err = %v", err)
	}
	srv.Close()
	if err := New(srv.URL+"/v1", Sampling{}).Check(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot reach") {
		t.Errorf("server down: err = %v", err)
	}
}
