// Package openai implements llm.Backend over the OpenAI-compatible
// /chat/completions API, as served by mlx_lm.server, Ollama's /v1 endpoint
// and others.
package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// maxStreamBytes bounds how much a single reply may stream before it is cut off.
const maxStreamBytes = 64 << 20

// Sampling holds the generation parameters sent with every request. A zero
// TopK is left out of the request.
type Sampling struct {
	MaxTokens   int
	Temperature float64
	TopP        float64
	TopK        int
}

// Client talks to one server.
type Client struct {
	baseURL  string
	sampling Sampling
	http     *http.Client
}

// New returns a client for the API rooted at baseURL, e.g.
// http://127.0.0.1:8080/v1. Requests are bounded by their context, not by a
// client timeout, because a streamed reply can legitimately take minutes.
func New(baseURL string, sampling Sampling) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), sampling: sampling, http: &http.Client{}}
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function wireCallFunction `json:"function"`
}

type wireCallFunction struct {
	Name string `json:"name"`
	// The API carries arguments as a JSON-encoded string.
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

type wireToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type chatRequest struct {
	Model       string        `json:"model,omitempty"`
	Messages    []wireMessage `json:"messages"`
	Tools       []wireTool    `json:"tools,omitempty"`
	Stream      bool          `json:"stream"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature float64       `json:"temperature"`
	TopP        float64       `json:"top_p"`
	TopK        int           `json:"top_k,omitempty"`
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			// Reasoning arrives in a field of its own on some servers. It is
			// deliberately not decoded: it is never shown as the answer and
			// never fed back into the conversation.
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Chat implements llm.Backend. The reply streams as server-sent events:
// content arrives token by token, and each tool call's arguments arrive in
// fragments keyed by the call's index.
func (c *Client) Chat(ctx context.Context, req llm.Request, onText func(string)) (llm.Message, error) {
	body, err := json.Marshal(c.toWire(req))
	if err != nil {
		return llm.Message{}, fmt.Errorf("encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return llm.Message{}, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return llm.Message{}, fmt.Errorf("model server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return llm.Message{}, fmt.Errorf("model server: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return readStream(io.LimitReader(resp.Body, maxStreamBytes), onText)
}

type partialCall struct {
	id, name string
	args     strings.Builder
}

func readStream(r io.Reader, onText func(string)) (llm.Message, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	var content strings.Builder
	calls := map[int]*partialCall{}
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue // blank separators, comments, event names
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return finish(content.String(), calls), nil
		}
		var ch chunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return llm.Message{}, fmt.Errorf("model server: decode stream: %w", err)
		}
		if ch.Error != nil {
			return llm.Message{}, fmt.Errorf("model server: %s", ch.Error.Message)
		}
		for _, choice := range ch.Choices {
			if text := choice.Delta.Content; text != "" {
				content.WriteString(text)
				if onText != nil {
					onText(text)
				}
			}
			for _, tc := range choice.Delta.ToolCalls {
				p := calls[tc.Index]
				if p == nil {
					p = &partialCall{}
					calls[tc.Index] = p
				}
				if tc.ID != "" {
					p.id = tc.ID
				}
				p.name += tc.Function.Name
				p.args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return llm.Message{}, fmt.Errorf("model server: read stream: %w", err)
	}
	return llm.Message{}, errors.New("model server: stream ended before the reply was done")
}

func finish(content string, calls map[int]*partialCall) llm.Message {
	out := llm.Message{Role: llm.RoleAssistant, Content: content}
	indexes := make([]int, 0, len(calls))
	for i := range calls {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	for n, i := range indexes {
		p := calls[i]
		args := strings.TrimSpace(p.args.String())
		if args == "" {
			args = "{}"
		}
		id := p.id
		if id == "" {
			id = fmt.Sprintf("call_%d", n)
		}
		out.ToolCalls = append(out.ToolCalls, llm.ToolCall{ID: id, Name: p.name, Arguments: json.RawMessage(args)})
	}
	return out
}

func (c *Client) toWire(req llm.Request) chatRequest {
	w := chatRequest{
		Model:       req.Model,
		Stream:      true,
		MaxTokens:   c.sampling.MaxTokens,
		Temperature: c.sampling.Temperature,
		TopP:        c.sampling.TopP,
		TopK:        c.sampling.TopK,
	}
	for _, m := range req.Messages {
		wm := wireMessage{Role: string(m.Role), Content: m.Content, ToolCallID: m.ToolCallID}
		if m.Role == llm.RoleTool {
			wm.Name = m.ToolName
		}
		for _, tc := range m.ToolCalls {
			wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
				ID: tc.ID, Type: "function",
				Function: wireCallFunction{Name: tc.Name, Arguments: string(tc.Arguments)},
			})
		}
		w.Messages = append(w.Messages, wm)
	}
	for _, t := range req.Tools {
		w.Tools = append(w.Tools, wireTool{
			Type:     "function",
			Function: wireToolFunction{Name: t.Name, Description: t.Description, Parameters: t.Parameters},
		})
	}
	return w
}

// Check reports, in words a person can act on, whether the server answers.
// It is meant for startup, before the first turn, under a short timeout.
func (c *Client) Check(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/models", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the model server at %s (is mlx_lm.server running?): %w", c.baseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the model server at %s answered %s; is this an OpenAI-compatible API root?", c.baseURL, resp.Status)
	}
	return nil
}
