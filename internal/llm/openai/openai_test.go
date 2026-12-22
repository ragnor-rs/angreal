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

	var streamed, thought strings.Builder
	msg, err := New(srv.URL+"/v1", Sampling{MaxTokens: 8192, Temperature: 1, TopP: 0.95, TopK: 20}).Chat(t.Context(), llm.Request{
		Model: "m",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: "hi"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"x"}`)}}},
			{Role: llm.RoleTool, ToolName: "read_file", ToolCallID: "c1", Content: "x"},
		},
		Tools: []llm.ToolSpec{{Name: "read_file", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}, func(c llm.Chunk) {
		if c.Reasoning {
			thought.WriteString(c.Text)
		} else {
			streamed.WriteString(c.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	if msg.Content != "Let me look." || streamed.String() != "Let me look." {
		t.Errorf("content = %q, streamed = %q; reasoning must not be part of the answer", msg.Content, streamed.String())
	}
	if thought.String() != "secret chain of thought" {
		t.Errorf("reasoning streamed = %q, want it shown apart from the answer", thought.String())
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

// chat runs one streamed reply through the client and returns the message,
// the answer as streamed and the reasoning as streamed.
func chat(t *testing.T, events ...string) (llm.Message, string, string) {
	t.Helper()
	srv := serve(t, sse(events...), nil)
	var answer, thought strings.Builder
	msg, err := New(srv.URL+"/v1", Sampling{}).Chat(t.Context(), llm.Request{}, func(c llm.Chunk) {
		if c.Reasoning {
			thought.WriteString(c.Text)
		} else {
			answer.WriteString(c.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return msg, answer.String(), thought.String()
}

func delta(s string) string {
	b, _ := json.Marshal(s)
	return `{"choices":[{"delta":{"content":` + string(b) + `}}]}`
}

func TestInlineThinkBlockIsReasoningEvenWhenTheTagsAreSplit(t *testing.T) {
	msg, answer, thought := chat(t,
		delta("\n<thi"), delta("nk>pondering"), delta(" more</th"), delta("ink>\n\nThe answer."), `[DONE]`)
	if msg.Content != "The answer." || answer != "The answer." {
		t.Errorf("content = %q, answer streamed = %q", msg.Content, answer)
	}
	if thought != "pondering more" {
		t.Errorf("reasoning = %q", thought)
	}
}

func TestUntaggedReasoningIsKeptOutOfTheAnswer(t *testing.T) {
	// The chat template put <think> in the prompt, so the reply opens inside
	// the reasoning with no tag of its own.
	msg, _, _ := chat(t, delta("thinking it over"), delta("</think>"), delta("Done. A later </think> stays."), `[DONE]`)
	if msg.Content != "Done. A later </think> stays." {
		t.Errorf("content = %q, want only what follows the first </think>", msg.Content)
	}
}

func TestEndOfUntaggedReasoningIsMarked(t *testing.T) {
	srv := serve(t, sse(delta("```thinking"), delta("</think>"), delta("Done. A later </think> stays."), `[DONE]`), nil)
	var chunks []llm.Chunk
	if _, err := New(srv.URL+"/v1", Sampling{}).Chat(t.Context(), llm.Request{}, func(c llm.Chunk) {
		chunks = append(chunks, c)
	}); err != nil {
		t.Fatal(err)
	}
	var marked []string
	for _, c := range chunks {
		if c.ReasoningEnded {
			marked = append(marked, c.Text)
		}
	}
	if len(marked) != 1 || marked[0] != "\n" {
		t.Errorf("chunks = %+v, want exactly one marking where the reasoning ended", chunks)
	}
}

func TestPlainAnswerIsUntouched(t *testing.T) {
	msg, answer, thought := chat(t, delta("<b>not"), delta(" a tag</b>"), `[DONE]`)
	if msg.Content != "<b>not a tag</b>" || answer != msg.Content || thought != "" {
		t.Errorf("content = %q, answer = %q, reasoning = %q", msg.Content, answer, thought)
	}
}

func TestEveryRequestAsksForUsage(t *testing.T) {
	var got map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = io.WriteString(w, sse(delta("hi"), `[DONE]`))
	}))
	t.Cleanup(srv.Close)
	if _, err := New(srv.URL+"/v1", Sampling{}).Chat(t.Context(), llm.Request{}, nil); err != nil {
		t.Fatal(err)
	}
	if string(got["stream_options"]) != `{"include_usage":true}` {
		t.Errorf("stream_options = %s, want include_usage set", got["stream_options"])
	}
}

func TestUsageIsReadFromWhicheverChunkCarriesIt(t *testing.T) {
	// OpenAI, Ollama and mlx_lm.server send usage on a chunk of its own
	// with no choices; other servers put it on the finishing chunk.
	own, _, _ := chat(t, delta("hi"), `{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":1200,"completion_tokens":34,"total_tokens":1234}}`, `[DONE]`)
	finishing, _, _ := chat(t, delta("hi"),
		`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1200,"completion_tokens":34,"total_tokens":1234}}`, `[DONE]`)
	for name, msg := range map[string]llm.Message{"own chunk": own, "finishing chunk": finishing} {
		if msg.Usage == nil || *msg.Usage != (llm.Usage{PromptTokens: 1200, CompletionTokens: 34}) {
			t.Errorf("%s: usage = %+v, want 1200 prompt and 34 completion tokens", name, msg.Usage)
		}
		if msg.Content != "hi" {
			t.Errorf("%s: content = %q", name, msg.Content)
		}
	}
}

func TestReplyCarriesTheModelTheServerNamed(t *testing.T) {
	msg, _, _ := chat(t, `{"model":"qwen4","choices":[{"delta":{"content":"hi"}}]}`,
		`{"model":"qwen4","choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`)
	if msg.Model != "qwen4" {
		t.Errorf("model = %q, want the qwen4 the stream named", msg.Model)
	}
	msg, _, _ = chat(t, delta("hi"), `[DONE]`)
	if msg.Model != "" {
		t.Errorf("model = %q, want none from a stream that names none", msg.Model)
	}
}

func TestReplyWithoutUsageHasNone(t *testing.T) {
	msg, _, _ := chat(t, delta("hi"), `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":null}`, `[DONE]`)
	if msg.Usage != nil {
		t.Errorf("usage = %+v, want none from a server that reports none", msg.Usage)
	}
}

func TestReplyCutAtTheTokenLimitIsMarked(t *testing.T) {
	msg, _, _ := chat(t, delta("half an ans"), `{"choices":[{"delta":{},"finish_reason":"length"}]}`, `[DONE]`)
	if !msg.Truncated {
		t.Error("a reply finished for length must be marked truncated")
	}
	msg, _, _ = chat(t, delta("whole"), `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`)
	if msg.Truncated {
		t.Error("a reply finished for stop must not be marked truncated")
	}
}

func TestToolCallsWithoutIndexOrWithRepeatedNamesStayApart(t *testing.T) {
	msg, _, _ := chat(t,
		`{"choices":[{"delta":{"tool_calls":[{"id":"a","function":{"name":"read_file","arguments":"{\"path\":\"x\"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"b","function":{"name":"list_dir","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":"th\":\"y\"}"}}]}}]}`,
		`[DONE]`)
	want := []struct{ id, name, args string }{
		{"a", "read_file", `{"path":"x"}`},
		{"b", "list_dir", `{}`},
		{"c", "read_file", `{"path":"y"}`},
	}
	if len(msg.ToolCalls) != len(want) {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
	for i, w := range want {
		if c := msg.ToolCalls[i]; c.ID != w.id || c.Name != w.name || string(c.Arguments) != w.args {
			t.Errorf("call %d = %+v, want %+v", i, c, w)
		}
	}
}

func TestUnparseableArgumentsAreNotSentBackVerbatim(t *testing.T) {
	var got chatRequest
	srv := serve(t, sse(delta("ok"), `[DONE]`), &got)
	_, err := New(srv.URL+"/v1", Sampling{}).Chat(t.Context(), llm.Request{Messages: []llm.Message{
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":`)}}},
		{Role: llm.RoleTool, ToolName: "read_file", ToolCallID: "c1", Content: "error: invalid arguments"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a := got.Messages[0].ToolCalls[0].Function.Arguments; a != "{}" {
		t.Errorf("arguments sent back as %q, want {} so the server can parse its history", a)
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
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<!doctype html><html></html>")
	}))
	defer web.Close()
	if err := New(web.URL+"/v1", Sampling{}).Check(t.Context()); err == nil || !strings.Contains(err.Error(), web.URL) {
		t.Errorf("a web server answering 200 on every path: err = %v, want a refusal naming the address", err)
	}
	srv.Close()
	if err := New(srv.URL+"/v1", Sampling{}).Check(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot reach") {
		t.Errorf("server down: err = %v", err)
	}
}

func TestCheckKeepsTheModelsTheServerListed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen4-abl","object":"model"},{"id":"other"}]}`)
	}))
	defer srv.Close()
	c := New(srv.URL+"/v1", Sampling{})
	if c.Models() != nil {
		t.Errorf("models before Check = %v, want none", c.Models())
	}
	if err := c.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Models(), ","); got != "qwen4-abl,other" {
		t.Errorf("models = %q, want the server's list in its order", got)
	}
}

func TestReasoningEffortIsSentAsChatTemplateArguments(t *testing.T) {
	for effort, want := range map[string]string{
		"off":  `{"enable_thinking":false,"reasoning_effort":"off"}`,
		"low":  `{"reasoning_effort":"low"}`,
		"high": `{"reasoning_effort":"high"}`,
		"":     ``, // left out: the server's default applies
	} {
		var raw []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ = io.ReadAll(r.Body)
			_, _ = io.WriteString(w, sse(delta("ok"), "[DONE]"))
		}))
		_, err := New(srv.URL+"/v1", Sampling{ReasoningEffort: effort}).Chat(t.Context(), llm.Request{}, nil)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		var req map[string]json.RawMessage
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatal(err)
		}
		if got := string(req["chat_template_kwargs"]); got != want {
			t.Errorf("effort %q: chat_template_kwargs = %q, want %q", effort, got, want)
		}
	}
}

// A reply carrying reasoning and a tool call goes back into the history; the
// next request must hold its answer and its call, and no trace of the
// reasoning, whether it came in a field of its own, inline in <think> tags, or
// inline with the opening tag left in the prompt.
func TestReasoningIsNeverSentBack(t *testing.T) {
	call := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{}"}}]}}]}`
	cases := map[string]string{
		"field":    sse(`{"choices":[{"delta":{"reasoning":"THOUGHT "}}]}`, delta("Checking."), call, "[DONE]"),
		"tagged":   sse(delta("<think>THOUGHT</think>Checking."), call, "[DONE]"),
		"untagged": sse(delta("THOUGHT</think>Checking."), call, "[DONE]"),
	}
	for _, effort := range []string{"", "low"} {
		for kind, first := range cases {
			name := kind + ", effort " + effort
			replies := []string{first, sse(delta("done"), "[DONE]")}
			var bodies []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(raw))
				_, _ = io.WriteString(w, replies[len(bodies)-1])
			}))
			c := New(srv.URL+"/v1", Sampling{ReasoningEffort: effort})

			history := []llm.Message{{Role: llm.RoleUser, Content: "q"}}
			reply, err := c.Chat(t.Context(), llm.Request{Messages: history}, nil)
			if err == nil {
				history = append(history, reply, llm.Message{Role: llm.RoleTool, ToolCallID: "c1", Content: "x"})
				_, err = c.Chat(t.Context(), llm.Request{Messages: history}, nil)
			}
			srv.Close()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}

			sent := bodies[1]
			if strings.Contains(sent, "THOUGHT") || strings.Contains(sent, "think>") ||
				strings.Contains(sent, `"reasoning":`) || strings.Contains(sent, `"reasoning_content":`) {
				t.Errorf("%s: reasoning was sent back: %s", name, sent)
			}
			if !strings.Contains(sent, `"content":"Checking."`) || !strings.Contains(sent, `"id":"c1"`) {
				t.Errorf("%s: the answer and the tool call must still be sent back: %s", name, sent)
			}
		}
	}
}
