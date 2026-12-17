// Package loop is angreal's core: send the conversation and tool specs to the
// model, run the tool calls it asks for after permission checks, feed the
// results back, and repeat until it answers or a limit is hit.
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/ragnor-rs/angreal/internal/audit"
	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/terangreal"
)

// ErrStepLimit is returned when the model is still calling tools after
// Limits.MaxSteps round trips.
var ErrStepLimit = errors.New("step limit reached before the model answered")

// Confirmer asks the user whether a tool call may run.
type Confirmer interface {
	Confirm(ctx context.Context, tool string, args json.RawMessage, preview string) (bool, error)
}

// Limits bound one user turn.
type Limits struct {
	MaxSteps           int // model round trips per turn
	MaxToolCalls       int // tool calls per turn, across all steps
	MaxToolOutputBytes int // bytes of one tool result sent back to the model
}

// Agent holds one conversation.
type Agent struct {
	Backend llm.Backend
	Model   string
	Tools   *terangreal.Registry
	// Confirm is asked before Confirm-level tools run. Nil declines them all.
	Confirm Confirmer
	Log     *audit.Logger
	Limits  Limits
	// OnText receives assistant text as it streams. May be nil.
	OnText func(string)
	// OnTool is told about each tool call and the decision taken on it, once
	// the call has been handled and logged. May be nil.
	OnTool func(call llm.ToolCall, decision string)

	history []llm.Message
}

// SetSystemPrompt starts the conversation over with the given system prompt.
func (a *Agent) SetSystemPrompt(prompt string) {
	a.history = nil
	if prompt != "" {
		a.history = append(a.history, llm.Message{Role: llm.RoleSystem, Content: prompt})
	}
}

// Turn sends one user message and runs the loop until the model answers.
func (a *Agent) Turn(ctx context.Context, input string) (string, error) {
	a.history = append(a.history, llm.Message{Role: llm.RoleUser, Content: input})
	calls := 0
	for range a.Limits.MaxSteps {
		reply, err := a.Backend.Chat(ctx, llm.Request{
			Model:    a.Model,
			Messages: a.history,
			Tools:    a.Tools.Specs(),
		}, a.OnText)
		if err != nil {
			return "", err
		}
		a.history = append(a.history, reply)
		if len(reply.ToolCalls) == 0 {
			return reply.Content, nil
		}
		for _, call := range reply.ToolCalls {
			calls++
			var out string
			if calls > a.Limits.MaxToolCalls {
				out = fmt.Sprintf("error: the limit of %d tool calls per turn is reached; this call did not run", a.Limits.MaxToolCalls)
				a.logCall(call, "over_limit", "", errors.New(out))
			} else {
				out = a.runTool(ctx, call)
			}
			a.history = append(a.history, llm.Message{Role: llm.RoleTool, ToolName: call.Name, Content: out})
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return "", ErrStepLimit
}

// runTool executes one call after its permission check and returns the text
// the model sees. Failures are reported to the model, not to the caller, so
// it can correct itself.
func (a *Agent) runTool(ctx context.Context, call llm.ToolCall) string {
	tool, perm, ok := a.Tools.Lookup(call.Name)
	if !ok {
		err := fmt.Errorf("unknown tool %q", call.Name)
		a.logCall(call, "unknown", "", err)
		return "error: " + err.Error()
	}

	decision := string(perm)
	switch perm {
	case terangreal.Auto:
	case terangreal.Confirm:
		allowed, err := a.confirm(ctx, tool, call)
		if err != nil {
			a.logCall(call, "declined", "", err)
			return "error: confirmation failed: " + err.Error()
		}
		if !allowed {
			err := errors.New("the user declined this call")
			a.logCall(call, "declined", "", err)
			return "error: " + err.Error()
		}
		decision = "confirmed"
	default: // Deny, or anything unexpected: fail closed.
		err := fmt.Errorf("tool %q is not permitted", call.Name)
		a.logCall(call, "denied", "", err)
		return "error: " + err.Error()
	}

	out, err := tool.Run(ctx, call.Arguments)
	if err != nil {
		a.logCall(call, decision, "", err)
		return "error: " + err.Error()
	}
	out = truncate(out, a.Limits.MaxToolOutputBytes)
	a.logCall(call, decision, out, nil)
	return out
}

func (a *Agent) confirm(ctx context.Context, tool terangreal.Tool, call llm.ToolCall) (bool, error) {
	if a.Confirm == nil {
		return false, nil
	}
	var preview string
	if p, ok := tool.(terangreal.Previewer); ok {
		var err error
		if preview, err = p.Preview(ctx, call.Arguments); err != nil {
			return false, fmt.Errorf("preview: %w", err)
		}
	}
	return a.Confirm.Confirm(ctx, call.Name, call.Arguments, preview)
}

func (a *Agent) logCall(call llm.ToolCall, decision, out string, err error) {
	e := audit.Entry{Tool: call.Name, Args: call.Arguments, Decision: decision, Output: out}
	if err != nil {
		e.Error = err.Error()
	}
	_ = a.Log.Log(e) // a failed log write must not change what the model sees
	if a.OnTool != nil {
		a.OnTool(call, decision)
	}
}

// truncate caps s at max bytes without splitting a UTF-8 sequence.
func truncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s\n[truncated: output was %d bytes; only the first %d are shown]", s[:cut], len(s), cut)
}
