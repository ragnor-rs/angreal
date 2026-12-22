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
	// ReasoningEffort is passed to the chat template as reasoning_effort.
	// "off" also sends enable_thinking=false, which mlx_lm.server otherwise
	// sets to true. Empty sends no template arguments at all.
	ReasoningEffort string
}

// Client talks to one server.
type Client struct {
	baseURL  string
	sampling Sampling
	http     *http.Client
	// models is what the server listed at its Check.
	models []string
}

// Models is the model ids the server listed when Check asked it, in its
// order; nil before Check succeeds.
func (c *Client) Models() []string { return c.models }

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
	Model    string        `json:"model,omitempty"`
	Messages []wireMessage `json:"messages"`
	Tools    []wireTool    `json:"tools,omitempty"`
	Stream   bool          `json:"stream"`
	// StreamOptions asks the server to report the request's token usage in
	// the stream; servers that do not know it ignore it.
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
	MaxTokens     int            `json:"max_tokens,omitempty"`
	Temperature   float64        `json:"temperature"`
	TopP          float64        `json:"top_p"`
	TopK          int            `json:"top_k,omitempty"`
	// ChatTemplateKwargs are extra arguments for the server's chat template.
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// wireUsage is a request's token count. Servers send it on a chunk of its
// own with no choices, or on the chunk that finishes the reply.
type wireUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			// Reasoning arrives in a field of its own: `reasoning` on
			// mlx_lm.server and Ollama, `reasoning_content` on others.
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				// Index is a pointer so that a server leaving it out is told
				// apart from one sending index 0.
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	// Model is the model the server says produced the reply.
	Model string     `json:"model"`
	Usage *wireUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Chat implements llm.Backend. The reply streams as server-sent events:
// content arrives token by token, and each tool call's arguments arrive in
// fragments keyed by the call's index.
func (c *Client) Chat(ctx context.Context, req llm.Request, onChunk func(llm.Chunk)) (llm.Message, error) {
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
	return readStream(io.LimitReader(resp.Body, maxStreamBytes), onChunk)
}

type partialCall struct {
	id, name string
	args     strings.Builder
}

// calls assembles tool calls from their streamed fragments, in the order
// they first appeared.
type calls struct {
	list    []*partialCall
	byIndex map[int]*partialCall
}

func (cs *calls) add(index *int, id, name, args string) {
	var p *partialCall
	switch {
	case index != nil && cs.byIndex[*index] != nil && (id == "" || id == cs.byIndex[*index].id || cs.byIndex[*index].id == ""):
		p = cs.byIndex[*index]
	case index == nil && id == "" && len(cs.list) > 0:
		// No index and no id: a continuation of the latest call.
		p = cs.list[len(cs.list)-1]
	default:
		// A new index, or a new id where the index was reused or left out.
		p = &partialCall{}
		cs.list = append(cs.list, p)
		if index != nil {
			if cs.byIndex == nil {
				cs.byIndex = map[int]*partialCall{}
			}
			cs.byIndex[*index] = p
		}
	}
	if id != "" {
		p.id = id
	}
	// Some servers repeat the whole name in every fragment; others stream
	// it in pieces.
	if name != "" && name != p.name {
		p.name += name
	}
	p.args.WriteString(args)
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

// content splits streamed content into reasoning and answer. Reasoning comes
// either in a field of its own, or inline in the content: opened by
// <think>, or with the opening tag left in the prompt by the chat template,
// in which case it is only known for reasoning once </think> arrives.
type content struct {
	onChunk func(llm.Chunk)
	answer  strings.Builder
	pending string // held back: it may be the start of a tag
	started bool   // anything but whitespace has been seen
	inThink bool   // inside an inline <think> block
	closed  bool   // a </think> was seen: the rest is answer, tags and all
}

func (c *content) emit(text string, reasoning bool) {
	if text == "" {
		return
	}
	if !reasoning {
		c.answer.WriteString(text)
	}
	if c.onChunk != nil {
		c.onChunk(llm.Chunk{Text: text, Reasoning: reasoning})
	}
}

func (c *content) reasoning(text string) { c.emit(text, true) }

func (c *content) write(text string) {
	c.pending += text
	for {
		if !c.started {
			trimmed := strings.TrimLeft(c.pending, " \t\r\n")
			if trimmed == "" {
				return
			}
			if strings.HasPrefix(thinkOpen, trimmed) && trimmed != thinkOpen {
				return // could still become <think>
			}
			c.started = true
			if rest, ok := strings.CutPrefix(trimmed, thinkOpen); ok {
				c.inThink, c.pending = true, rest
			}
		}
		i := -1
		if !c.closed {
			i = strings.Index(c.pending, thinkClose)
		}
		if i < 0 {
			// Emit all but a tail that could be the start of </think>.
			keep := 0
			if !c.closed {
				keep = partialSuffix(c.pending, thinkClose)
			}
			c.emit(c.pending[:len(c.pending)-keep], c.inThink)
			c.pending = c.pending[len(c.pending)-keep:]
			return
		}
		if c.inThink {
			c.emit(c.pending[:i], true)
		} else {
			// Untagged reasoning, already shown as it came: it is dropped
			// from the answer, so it is never sent back to the model.
			c.emit(c.pending[:i], false)
			c.answer.Reset()
			if c.onChunk != nil {
				c.onChunk(llm.Chunk{Text: "\n", ReasoningEnded: true})
			}
		}
		c.inThink, c.closed = false, true
		c.pending = strings.TrimLeft(c.pending[i+len(thinkClose):], "\r\n")
	}
}

func (c *content) flush() string {
	c.emit(c.pending, c.inThink)
	c.pending = ""
	return c.answer.String()
}

// partialSuffix is the length of the longest suffix of s that is a proper
// prefix of tag.
func partialSuffix(s, tag string) int {
	for n := min(len(s), len(tag)-1); n > 0; n-- {
		if strings.HasSuffix(s, tag[:n]) {
			return n
		}
	}
	return 0
}

func readStream(r io.Reader, onChunk func(llm.Chunk)) (llm.Message, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	text := content{onChunk: onChunk}
	var cs calls
	var usage *llm.Usage
	var model string
	truncated := false
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue // blank separators, comments, event names
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			reply := finish(text.flush(), cs, truncated, usage)
			reply.Model = model
			return reply, nil
		}
		var ch chunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return llm.Message{}, fmt.Errorf("model server: decode stream: %w", err)
		}
		if ch.Error != nil {
			return llm.Message{}, fmt.Errorf("model server: %s", ch.Error.Message)
		}
		if model == "" {
			model = ch.Model
		}
		if u := ch.Usage; u != nil {
			usage = &llm.Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens}
		}
		for _, choice := range ch.Choices {
			d := choice.Delta
			text.reasoning(d.Reasoning)
			text.reasoning(d.ReasoningContent)
			text.write(d.Content)
			for _, tc := range d.ToolCalls {
				cs.add(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
			}
			if choice.FinishReason != nil && *choice.FinishReason == "length" {
				truncated = true
			}
		}
	}
	if err := sc.Err(); err != nil {
		return llm.Message{}, fmt.Errorf("model server: read stream: %w", err)
	}
	return llm.Message{}, errors.New("model server: stream ended before the reply was done")
}

func finish(answer string, cs calls, truncated bool, usage *llm.Usage) llm.Message {
	out := llm.Message{Role: llm.RoleAssistant, Content: answer, Truncated: truncated, Usage: usage}
	for n, p := range cs.list {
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
		Model:         req.Model,
		Stream:        true,
		StreamOptions: &streamOptions{IncludeUsage: true},
		MaxTokens:     c.sampling.MaxTokens,
		Temperature:   c.sampling.Temperature,
		TopP:          c.sampling.TopP,
		TopK:          c.sampling.TopK,
	}
	if e := c.sampling.ReasoningEffort; e != "" {
		w.ChatTemplateKwargs = map[string]any{"reasoning_effort": e}
		if e == "off" {
			w.ChatTemplateKwargs["enable_thinking"] = false
		}
	}
	for _, m := range req.Messages {
		wm := wireMessage{Role: string(m.Role), Content: m.Content, ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			// Arguments that are not JSON were already refused as a tool
			// error; servers that parse history would refuse them again on
			// every later request, so they are sent back as an empty object.
			args := string(tc.Arguments)
			if !json.Valid(tc.Arguments) {
				args = "{}"
			}
			wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
				ID: tc.ID, Type: "function",
				Function: wireCallFunction{Name: tc.Name, Arguments: args},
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
		return fmt.Errorf("cannot reach the model server at %s (is it running?): %w", c.baseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the model server at %s answered %s; is this an OpenAI-compatible API root?", c.baseURL, resp.Status)
	}
	// A server that answers 200 on every path (a web app, a proxy's index
	// page) is not a model server: the model list must decode.
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&models); err != nil || models.Data == nil {
		return fmt.Errorf("the server at %s did not answer %s/models with a model list; is this an OpenAI-compatible API root?", c.baseURL, c.baseURL)
	}
	c.models = make([]string, 0, len(models.Data))
	for _, m := range models.Data {
		c.models = append(c.models, m.ID)
	}
	return nil
}
