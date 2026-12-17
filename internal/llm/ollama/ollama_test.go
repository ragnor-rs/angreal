package ollama

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ragnor-rs/angreal/internal/llm"
)

func TestChatStreamsContentAndCollectsToolCalls(t *testing.T) {
	var got chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Errorf("path = %q, want /api/chat", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			`{"message":{"role":"assistant","content":"Let me "},"done":false}`,
			`{"message":{"role":"assistant","content":"look."},"done":false}`,
			`{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"index":0,"name":"read_file","arguments":{"path":"a.txt"}}}]},"done":false}`,
			`{"message":{"role":"assistant","content":""},"done":true,"done_reason":"stop"}`,
		}, "\n"))
	}))
	defer srv.Close()

	var streamed strings.Builder
	msg, err := New(srv.URL).Chat(t.Context(), llm.Request{
		Model:    "m",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}, {Role: llm.RoleTool, ToolName: "read_file", Content: "x"}},
		Tools:    []llm.ToolSpec{{Name: "read_file", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}, func(s string) { streamed.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}

	if msg.Content != "Let me look." || streamed.String() != "Let me look." {
		t.Errorf("content = %q, streamed = %q", msg.Content, streamed.String())
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Name != "read_file" || string(msg.ToolCalls[0].Arguments) != `{"path":"a.txt"}` {
		t.Errorf("tool calls = %+v", msg.ToolCalls)
	}
	if !got.Stream || got.Model != "m" || len(got.Tools) != 1 || got.Tools[0].Type != "function" {
		t.Errorf("request = %+v", got)
	}
	if got.Messages[1].ToolName != "read_file" {
		t.Errorf("tool message lost its tool_name: %+v", got.Messages[1])
	}
}

func TestChatReportsServerErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := New(srv.URL).Chat(t.Context(), llm.Request{Model: "missing"}, nil)
	if err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("err = %v, want the server's message", err)
	}
}

func TestCheckModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/api/show" || req.Model != "present" {
			http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	c := New(srv.URL)
	if err := c.CheckModel(t.Context(), "present"); err != nil {
		t.Errorf("present model: %v", err)
	}
	if err := c.CheckModel(t.Context(), "absent"); err == nil || !strings.Contains(err.Error(), "ollama pull absent") {
		t.Errorf("absent model: err = %v, want advice naming the model", err)
	}

	srv.Close()
	if err := c.CheckModel(t.Context(), "present"); err == nil || !strings.Contains(err.Error(), "is it running?") {
		t.Errorf("server down: err = %v, want it to say Ollama cannot be reached", err)
	}
}

func TestChatRejectsTruncatedStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"message":{"role":"assistant","content":"partial"},"done":false}`)
	}))
	defer srv.Close()

	if _, err := New(srv.URL).Chat(t.Context(), llm.Request{Model: "m"}, nil); err == nil {
		t.Fatal("a stream that never reports done must be an error")
	}
}
