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
	"github.com/ragnor-rs/angreal/internal/transcript"
)

// ErrStepLimit is returned when the model is still calling tools after
// Limits.MaxSteps round trips.
var ErrStepLimit = errors.New("step limit reached before the model answered")

// ErrTruncated is returned when the server stopped the model's reply at its
// token limit. The cut reply's text is kept; tool calls in it are not run,
// since their arguments may be cut too.
var ErrTruncated = errors.New("the reply was cut off at the server's token limit")

// ErrAudit is returned when a tool call could not be written to the audit
// log. The turn ends there, so nothing runs unlogged.
var ErrAudit = errors.New("audit log write failed")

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
	// Transcript records every message as it joins the conversation and
	// every tool call's decision. Nil records nothing. Its write failures
	// are its own to report: they do not end a turn.
	Transcript *transcript.Writer
	Limits     Limits
	// OnChunk receives the reply as it streams, reasoning marked apart from
	// the answer. May be nil.
	OnChunk func(llm.Chunk)
	// OnTool is told about each tool call and the decision taken on it, once
	// the call has been handled and logged. May be nil.
	OnTool func(call llm.ToolCall, decision string)

	history []llm.Message
	size    Size
	// turns counts Turn calls, and sizeTurn is the one size was taken in.
	turns, sizeTurn int
	// summarised is how many turns the summary a compaction left after the
	// system prompt stands for; 0 when there is none.
	summarised int
}

// Size is how many tokens the conversation takes: the latest request's
// prompt and what the model generated for it, its reasoning included.
// Estimated is set where the server reported no usage and the count was
// worked out from the text instead, which leaves the reasoning out.
type Size struct {
	Tokens    int
	Estimated bool
}

// Size reports the conversation's size as of the latest reply, and false
// where the latest turn ended before any reply arrived: the conversation has
// grown since the last size, so that size no longer describes it.
func (a *Agent) Size() (Size, bool) {
	return a.size, a.size.Tokens > 0 && a.sizeTurn == a.turns
}

// SetSystemPrompt starts the conversation over with the given system prompt.
func (a *Agent) SetSystemPrompt(prompt string) {
	a.history, a.size, a.summarised = nil, Size{}, 0
	if prompt != "" {
		a.record(llm.Message{Role: llm.RoleSystem, Content: prompt})
	}
}

// Load carries on an earlier conversation: its messages join this one after
// the system prompt, each with the role it was recorded with, and are
// recorded in the transcript. Nothing in them runs, tool calls included: only
// a call in a new reply is ever run, and it goes through Tools as it stands.
// Call it after SetSystemPrompt. The size stays unknown until the next reply.
//
// summaryTurns is how many turns msgs[0] stands for where it is the summary
// an earlier compaction left, and 0 otherwise. Such a summary is recorded as
// a compaction replacing no messages, so this session's transcript says what
// it stands for too.
func (a *Agent) Load(msgs []llm.Message, summaryTurns int) {
	if summaryTurns > 0 && len(msgs) > 0 {
		a.history = append(a.history, msgs[0])
		a.Transcript.Compaction(0, summaryTurns, msgs[0])
		a.summarised = summaryTurns
		msgs = msgs[1:]
	}
	for _, m := range msgs {
		a.record(m)
	}
}

// record adds a message to the conversation and to the transcript, so the
// transcript holds exactly what the model is sent.
func (a *Agent) record(m llm.Message) {
	a.history = append(a.history, m)
	a.Transcript.Message(m)
}

// Turn sends one user message and runs the loop until the model answers.
func (a *Agent) Turn(ctx context.Context, input string) (string, error) {
	a.record(llm.Message{Role: llm.RoleUser, Content: input})
	a.turns++
	calls := 0
	for range a.Limits.MaxSteps {
		specs := a.Tools.Specs()
		reply, err := a.Backend.Chat(ctx, llm.Request{
			Model:    a.Model,
			Messages: a.history,
			Tools:    specs,
		}, a.OnChunk)
		if err != nil {
			return "", err
		}
		a.measure(reply, specs)
		if reply.Truncated {
			reply.ToolCalls = nil
			a.record(reply)
			return reply.Content, ErrTruncated
		}
		a.record(reply)
		if len(reply.ToolCalls) == 0 {
			return reply.Content, nil
		}
		for _, call := range reply.ToolCalls {
			calls++
			var out string
			var logErr error
			if calls > a.Limits.MaxToolCalls {
				out = fmt.Sprintf("error: the limit of %d tool calls per turn is reached; this call did not run", a.Limits.MaxToolCalls)
				logErr = a.logCall(call, "over_limit", "", errors.New(out))
			} else {
				out, logErr = a.runTool(ctx, call)
			}
			// Every result the model sees is held to the cap, errors included:
			// they can quote model-supplied text of any length.
			a.record(llm.Message{
				Role: llm.RoleTool, ToolName: call.Name, ToolCallID: call.ID,
				Content: truncate(out, a.Limits.MaxToolOutputBytes),
			})
			if logErr != nil {
				// Fail closed: no further call runs once one could not be logged.
				return "", fmt.Errorf("%w: %w", ErrAudit, logErr)
			}
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return "", ErrStepLimit
}

// measure records the conversation's size after a request. The latest
// request's prompt already holds every earlier message, so its usage replaces
// the size before it rather than adding to it. Usage with no prompt count has
// not measured the conversation, so it is estimated from what the request
// sent and the reply instead, as where there is no usage at all.
func (a *Agent) measure(reply llm.Message, specs []llm.ToolSpec) {
	a.sizeTurn = a.turns
	if u := reply.Usage; u != nil && u.PromptTokens > 0 {
		a.size = Size{Tokens: u.PromptTokens + u.CompletionTokens}
		return
	}
	a.size = Size{Tokens: estimateTokens(messageBytes(reply) + a.historyBytes(specs)), Estimated: true}
}

// historyBytes is the size in bytes of the conversation and the tool specs
// sent with it, for an estimate of its tokens.
func (a *Agent) historyBytes(specs []llm.ToolSpec) int {
	n := 0
	for _, m := range a.history {
		n += messageBytes(m)
	}
	for _, t := range specs {
		n += len(t.Name) + len(t.Description) + len(t.Parameters)
	}
	return n
}

func messageBytes(m llm.Message) int {
	n := len(m.Content)
	for _, c := range m.ToolCalls {
		n += len(c.Name) + len(c.Arguments)
	}
	return n
}

// estimateTokens turns a byte count into tokens at the common rule of about
// four characters a token. Counting UTF-8 bytes rather than characters counts
// text outside ASCII higher, as such text takes more tokens a character; the
// figure stays rough either way, and is reported as an estimate.
func estimateTokens(bytes int) int {
	return (bytes + 3) / 4
}

// runTool executes one call after its permission check and returns the text
// the model sees. Failures are reported to the model, not to the caller, so
// it can correct itself; the error returned is the audit log's alone.
func (a *Agent) runTool(ctx context.Context, call llm.ToolCall) (string, error) {
	tool, perm, ok := a.Tools.Lookup(call.Name)
	if !ok {
		err := fmt.Errorf("unknown tool %q", call.Name)
		return "error: " + err.Error(), a.logCall(call, "unknown", "", err)
	}

	if perm != terangreal.Auto && perm != terangreal.Confirm {
		// Deny, or anything unexpected: fail closed, before the arguments
		// are read at all.
		err := fmt.Errorf("tool %q is not permitted", call.Name)
		return "error: " + err.Error(), a.logCall(call, "denied", "", err)
	}

	// Convert the arguments once, here, so the confirm prompt, the preview,
	// the tool and the audit log all see the values that will actually run.
	args, err := terangreal.CoerceArgs(tool.Spec().Parameters, call.Arguments)
	if err != nil {
		return "error: " + err.Error(), a.logCall(call, "refused", "", err)
	}
	call.Arguments = args

	decision := string(perm)
	if perm == terangreal.Confirm {
		allowed, err := a.confirm(ctx, tool, call)
		if errors.Is(err, terangreal.ErrRefused) {
			// The preview found the call one the tool will not run: nobody is asked.
			return "error: " + err.Error(), a.logCall(call, "refused", "", err)
		}
		if err != nil {
			return "error: confirmation failed: " + err.Error(), a.logCall(call, "declined", "", err)
		}
		if !allowed {
			err := errors.New("the user declined this call")
			return "error: " + err.Error(), a.logCall(call, "declined", "", err)
		}
		decision = "confirmed"
	}

	out, err := tool.Run(ctx, call.Arguments)
	if errors.Is(err, terangreal.ErrRefused) {
		decision = "refused"
	}
	if err != nil {
		return "error: " + err.Error(), a.logCall(call, decision, "", err)
	}
	out = truncate(out, a.Limits.MaxToolOutputBytes)
	return out, a.logCall(call, decision, out, nil)
}

func (a *Agent) confirm(ctx context.Context, tool terangreal.Tool, call llm.ToolCall) (bool, error) {
	if a.Confirm == nil {
		return false, nil
	}
	var preview string
	if p, ok := tool.(terangreal.Previewer); ok {
		var err error
		if preview, err = p.Preview(ctx, call.Arguments); errors.Is(err, terangreal.ErrRefused) {
			return false, err
		} else if err != nil {
			return false, fmt.Errorf("preview: %w", err)
		}
	}
	return a.Confirm.Confirm(ctx, call.Name, call.Arguments, preview)
}

func (a *Agent) logCall(call llm.ToolCall, decision, out string, err error) error {
	e := audit.Entry{Tool: call.Name, Args: call.Arguments, Decision: decision, Output: out}
	if err != nil {
		e.Error = err.Error()
	}
	logErr := a.Log.Log(e)
	a.Transcript.ToolCall(call, decision, err)
	if a.OnTool != nil {
		a.OnTool(call, decision)
	}
	return logErr
}

// truncate caps s at maxBytes, notice included, without splitting a UTF-8
// sequence. The notice gives the bytes shown and the original total, so the
// model cannot take the total for the point the text was cut at. Settings
// refuse a cap too small to hold the notice; were one given anyway, the text
// is cut to the cap with no notice.
func truncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// The notice's length depends on the number it reports, so look for the
	// cut that fits beside a notice reporting that same cut. Each pass can
	// only lower the cut, so the loop ends. Where the shown count drops a
	// digit on the way, the shorter notice can leave a byte unused.
	cut := maxBytes
	for {
		notice := truncationNotice(cut, len(s))
		budget := maxBytes - len(notice)
		if budget < 0 {
			return s[:runeStart(s, maxBytes)]
		}
		next := runeStart(s, min(cut, budget))
		if next == cut {
			return s[:cut] + notice
		}
		cut = next
	}
}

func truncationNotice(shown, total int) string {
	return fmt.Sprintf("\n[truncated: showing the first %d of %d bytes]", shown, total)
}

// runeStart moves i back to the start of the UTF-8 sequence it falls in.
func runeStart(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}
