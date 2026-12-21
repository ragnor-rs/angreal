// Package llm defines the conversation types and the backend interface the
// loop talks to. It knows nothing about any particular server or tool.
package llm

import (
	"context"
	"encoding/json"
)

// Role is who a message is from.
type Role string

// The roles a conversation carries.
const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message is one entry in the conversation.
type Message struct {
	Role    Role
	Content string
	// ToolCalls is set on assistant messages that ask for tools to run.
	ToolCalls []ToolCall
	// ToolName and ToolCallID are set on tool messages: the tool whose output
	// Content is, and the call it answers.
	ToolName   string
	ToolCallID string
	// Truncated is set on an assistant reply the server stopped at its token
	// limit, so it may be cut mid-answer or mid-call.
	Truncated bool
	// Usage is set on an assistant reply when the server reported the
	// tokens the request that produced it took.
	Usage *Usage
	// Model is set on an assistant reply when the server named the model
	// that produced it.
	Model string
}

// Usage is the token count a server reports for one request: the prompt it
// was sent, the whole conversation so far, and the reply it generated.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
}

// ToolCall is one tool invocation the model asked for.
type ToolCall struct {
	// ID pairs the call with its result. Backends supply one where the
	// server does not.
	ID   string
	Name string
	// Arguments is the JSON object the model supplied. It is untrusted and
	// may not even be valid JSON.
	Arguments json.RawMessage
}

// ToolSpec is what the model is told about a tool.
type ToolSpec struct {
	Name        string
	Description string
	// Parameters is a JSON Schema describing Arguments.
	Parameters json.RawMessage
}

// Request is one round trip to the model.
type Request struct {
	Model    string
	Messages []Message
	Tools    []ToolSpec
}

// Chunk is a piece of a reply as it streams in. Reasoning chunks are the
// model's thinking: shown to the person apart from the answer, and never part
// of the reply's Content, so they are never sent back to the model.
type Chunk struct {
	Text      string
	Reasoning bool
	// ReasoningEnded marks the chunk that follows reasoning streamed with no
	// opening tag: the answer text before it was reasoning, and the answer
	// proper starts here.
	ReasoningEnded bool
}

// Backend is a model server. Implementations live in subpackages.
type Backend interface {
	// Chat sends the conversation and returns the assistant's reply.
	// onChunk, when non-nil, receives the reply as it streams in.
	Chat(ctx context.Context, req Request, onChunk func(Chunk)) (Message, error)
}
