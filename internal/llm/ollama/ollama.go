// Package ollama implements llm.Backend over Ollama's /api/chat endpoint.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ragnor-rs/angreal/internal/llm"
)

// maxStreamBytes bounds how much a single reply may stream before it is cut off.
const maxStreamBytes = 64 << 20

// Client talks to one Ollama server.
type Client struct {
	baseURL string
	http    *http.Client
}

// New returns a client for the server at baseURL, e.g. http://localhost:11434.
// Requests are bounded by their context, not by a client timeout, because a
// streamed reply can legitimately take minutes.
func New(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{}}
}

type wireMessage struct {
	Role      string         `json:"role"`
	Content   string         `json:"content"`
	ToolCalls []wireToolCall `json:"tool_calls,omitempty"`
	ToolName  string         `json:"tool_name,omitempty"`
}

type wireToolCall struct {
	Function wireCallFunction `json:"function"`
}

type wireCallFunction struct {
	Name string `json:"name"`
	// Ollama sends arguments as a JSON object, not as a string.
	Arguments json.RawMessage `json:"arguments"`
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
	Model    string        `json:"model"`
	Messages []wireMessage `json:"messages"`
	Tools    []wireTool    `json:"tools,omitempty"`
	Stream   bool          `json:"stream"`
}

type chatChunk struct {
	Message wireMessage `json:"message"`
	Done    bool        `json:"done"`
	Error   string      `json:"error"`
}

// Chat implements llm.Backend. The reply streams as newline-delimited JSON;
// content arrives token by token and each tool call arrives whole.
func (c *Client) Chat(ctx context.Context, req llm.Request, onText func(string)) (llm.Message, error) {
	body, err := json.Marshal(toWire(req))
	if err != nil {
		return llm.Message{}, fmt.Errorf("encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return llm.Message{}, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return llm.Message{}, fmt.Errorf("ollama: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return llm.Message{}, fmt.Errorf("ollama: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}

	return readStream(io.LimitReader(resp.Body, maxStreamBytes), onText)
}

// CheckModel reports, in words a person can act on, whether the server is
// reachable and has model available. It is meant for startup, before the
// first turn, under a short timeout.
func (c *Client) CheckModel(ctx context.Context, model string) error {
	body, err := json.Marshal(map[string]string{"model": model})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/show", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach Ollama at %s (is it running?): %w", c.baseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
		return fmt.Errorf("model %q is not available in Ollama; pull it with: ollama pull %s", model, model)
	default:
		return fmt.Errorf("ollama at %s answered %s when asked about model %q", c.baseURL, resp.Status, model)
	}
}

func readStream(r io.Reader, onText func(string)) (llm.Message, error) {
	dec := json.NewDecoder(r)
	out := llm.Message{Role: llm.RoleAssistant}
	var content strings.Builder
	for {
		var chunk chatChunk
		if err := dec.Decode(&chunk); err != nil {
			if errors.Is(err, io.EOF) {
				return llm.Message{}, errors.New("ollama: stream ended before the reply was done")
			}
			return llm.Message{}, fmt.Errorf("ollama: decode stream: %w", err)
		}
		if chunk.Error != "" {
			return llm.Message{}, fmt.Errorf("ollama: %s", chunk.Error)
		}
		if text := chunk.Message.Content; text != "" {
			content.WriteString(text)
			if onText != nil {
				onText(text)
			}
		}
		for _, tc := range chunk.Message.ToolCalls {
			args := tc.Function.Arguments
			if len(args) == 0 || string(args) == "null" {
				args = json.RawMessage("{}")
			}
			out.ToolCalls = append(out.ToolCalls, llm.ToolCall{Name: tc.Function.Name, Arguments: args})
		}
		if chunk.Done {
			out.Content = content.String()
			return out, nil
		}
	}
}

func toWire(req llm.Request) chatRequest {
	w := chatRequest{Model: req.Model, Stream: true}
	for _, m := range req.Messages {
		wm := wireMessage{Role: string(m.Role), Content: m.Content, ToolName: m.ToolName}
		for _, tc := range m.ToolCalls {
			wm.ToolCalls = append(wm.ToolCalls, wireToolCall{Function: wireCallFunction{Name: tc.Name, Arguments: tc.Arguments}})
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
