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

// Backend is a model server. Implementations live in subpackages.
type Backend interface {
	// Chat sends the conversation and returns the assistant's reply.
	// onText, when non-nil, receives reply content as it streams in.
	Chat(ctx context.Context, req Request, onText func(string)) (Message, error)
}
