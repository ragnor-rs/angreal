package loop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ragnor-rs/angreal/internal/audit"
	"github.com/ragnor-rs/angreal/internal/llm"
	"github.com/ragnor-rs/angreal/internal/terangreal"
)

// scripted is a fake backend: it answers each Chat with the next reply and
// records the request it was sent.
type scripted struct {
	replies  []llm.Message
	requests []llm.Request
}

func (s *scripted) Chat(_ context.Context, req llm.Request, _ func(llm.Chunk)) (llm.Message, error) {
	s.requests = append(s.requests, req)
	if len(s.replies) == 0 {
		return llm.Message{}, errors.New("script exhausted")
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	r.Role = llm.RoleAssistant
	return r, nil
}

// echo is a stand-in tool that returns its "text" argument, or fails when
// asked to.
type echo struct {
	name string
	perm terangreal.Permission
	runs int
}

func (e *echo) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: e.name, Description: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (e *echo) DefaultPermission() terangreal.Permission { return e.perm }
func (e *echo) Run(_ context.Context, args json.RawMessage) (string, error) {
	e.runs++
	var a struct {
		Text string `json:"text"`
		Fail bool   `json:"fail"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", err
	}
	if a.Fail {
		return "", errors.New("boom" + a.Text) // quotes the text, so an error can run long
	}
	return a.Text, nil
}

type answer bool

func (a answer) Confirm(context.Context, string, json.RawMessage, string) (bool, error) {
	return bool(a), nil
}

func call(name, args string) llm.ToolCall {
	return llm.ToolCall{Name: name, Arguments: json.RawMessage(args)}
}

func toolsReply(calls ...llm.ToolCall) llm.Message { return llm.Message{ToolCalls: calls} }

type fixture struct {
	agent   *Agent
	backend *scripted
	auto    *echo
	confirm *echo
	deny    *echo
	logPath string
}

func newFixture(t *testing.T, replies ...llm.Message) *fixture {
	t.Helper()
	f := &fixture{
		backend: &scripted{replies: replies},
		auto:    &echo{name: "auto_tool", perm: terangreal.Auto},
		confirm: &echo{name: "confirm_tool", perm: terangreal.Confirm},
		deny:    &echo{name: "deny_tool", perm: terangreal.Deny},
		logPath: filepath.Join(t.TempDir(), "audit.jsonl"),
	}
	reg, err := terangreal.Build([]terangreal.Tool{f.auto, f.confirm, f.deny},
		[]string{"auto_tool", "confirm_tool", "deny_tool"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	log, err := audit.Open(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	f.agent = &Agent{
		Backend: f.backend, Model: "m", Tools: reg, Log: log,
		Limits: Limits{MaxSteps: 5, MaxToolCalls: 3, MaxToolOutputBytes: 1000},
	}
	f.agent.SetSystemPrompt("sys")
	return f
}

// toolResults returns the content of every tool message in the history the
// backend was last sent, or of the final history if lastRequest is false.
func (f *fixture) toolResults() []string {
	var out []string
	for _, m := range f.agent.history {
		if m.Role == llm.RoleTool {
			out = append(out, m.Content)
		}
	}
	return out
}

func (f *fixture) logged(t *testing.T) []audit.Entry {
	t.Helper()
	file, err := os.Open(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var entries []audit.Entry
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		var e audit.Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("log line is not JSON: %q", sc.Text())
		}
		entries = append(entries, e)
	}
	return entries
}

func TestPlainAnswer(t *testing.T) {
	f := newFixture(t, llm.Message{Content: "hello"})
	got, err := f.agent.Turn(t.Context(), "hi")
	if err != nil || got != "hello" {
		t.Fatalf("Turn = %q, %v", got, err)
	}
	req := f.backend.requests[0]
	if req.Messages[0].Role != llm.RoleSystem || req.Messages[1].Content != "hi" {
		t.Errorf("conversation sent = %+v", req.Messages)
	}
}

func TestToolResultIsFedBackAndLogged(t *testing.T) {
	f := newFixture(t, toolsReply(call("auto_tool", `{"text":"found it"}`)), llm.Message{Content: "done"})
	got, err := f.agent.Turn(t.Context(), "look")
	if err != nil || got != "done" {
		t.Fatalf("Turn = %q, %v", got, err)
	}
	second := f.backend.requests[1].Messages
	last := second[len(second)-1]
	if last.Role != llm.RoleTool || last.ToolName != "auto_tool" || last.Content != "found it" {
		t.Errorf("tool result not fed back: %+v", last)
	}
	logs := f.logged(t)
	if len(logs) != 1 || logs[0].Tool != "auto_tool" || logs[0].Decision != "auto" || logs[0].Output != "found it" {
		t.Errorf("log = %+v", logs)
	}
}

func TestDeniedToolIsNotAdvertisedAndNeverRuns(t *testing.T) {
	f := newFixture(t, toolsReply(call("deny_tool", `{"text":"x"}`)), llm.Message{Content: "ok"})
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.backend.requests[0].Tools {
		if s.Name == "deny_tool" {
			t.Error("a denied tool was advertised to the model")
		}
	}
	if f.deny.runs != 0 {
		t.Error("a denied tool ran")
	}
	if r := f.toolResults(); len(r) != 1 || !strings.HasPrefix(r[0], "error:") {
		t.Errorf("model was not told the call was refused: %v", r)
	}
	if logs := f.logged(t); len(logs) != 1 || logs[0].Decision != "denied" {
		t.Errorf("log = %+v", logs)
	}
}

func TestConfirmGate(t *testing.T) {
	for name, c := range map[string]struct {
		confirmer Confirmer
		runs      int
		decision  string
	}{
		"accepted":     {answer(true), 1, "confirmed"},
		"declined":     {answer(false), 0, "declined"},
		"no confirmer": {nil, 0, "declined"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, toolsReply(call("confirm_tool", `{"text":"write"}`)), llm.Message{Content: "ok"})
			f.agent.Confirm = c.confirmer
			if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
				t.Fatal(err)
			}
			if f.confirm.runs != c.runs {
				t.Errorf("runs = %d, want %d", f.confirm.runs, c.runs)
			}
			if logs := f.logged(t); len(logs) != 1 || logs[0].Decision != c.decision {
				t.Errorf("log = %+v, want decision %q", logs, c.decision)
			}
		})
	}
}

func TestUnknownToolAndToolErrorAreReportedToTheModel(t *testing.T) {
	f := newFixture(t,
		toolsReply(call("rm_rf", `{}`), call("auto_tool", `{"fail":true}`)),
		llm.Message{Content: "ok"})
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	r := f.toolResults()
	if len(r) != 2 || !strings.Contains(r[0], "unknown tool") || !strings.Contains(r[1], "boom") {
		t.Errorf("results = %v", r)
	}
	logs := f.logged(t)
	if len(logs) != 2 || logs[0].Decision != "unknown" || logs[1].Error != "boom" {
		t.Errorf("log = %+v", logs)
	}
}

func TestToolCallCapPerTurn(t *testing.T) {
	calls := make([]llm.ToolCall, 5)
	for i := range calls {
		calls[i] = call("auto_tool", `{"text":"x"}`)
	}
	f := newFixture(t, toolsReply(calls...), llm.Message{Content: "ok"})
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if f.auto.runs != 3 {
		t.Errorf("runs = %d, want the cap of 3", f.auto.runs)
	}
	r := f.toolResults()
	if len(r) != 5 || !strings.Contains(r[3], "limit") || !strings.Contains(r[4], "limit") {
		t.Errorf("over-cap calls not reported: %v", r)
	}
	over := 0
	for _, e := range f.logged(t) {
		if e.Decision == "over_limit" {
			over++
		}
	}
	if over != 2 {
		t.Errorf("over-limit calls logged = %d, want 2", over)
	}
}

func TestToolCallCapSpansSteps(t *testing.T) {
	one := toolsReply(call("auto_tool", `{"text":"x"}`), call("auto_tool", `{"text":"x"}`))
	f := newFixture(t, one, one, llm.Message{Content: "ok"})
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if f.auto.runs != 3 {
		t.Errorf("runs = %d, want 3: the cap is per user turn, not per step", f.auto.runs)
	}
}

func TestStepLimit(t *testing.T) {
	loop := toolsReply(call("auto_tool", `{"text":"again"}`))
	f := newFixture(t, loop, loop, loop, loop, loop, loop)
	f.agent.Limits.MaxToolCalls = 100
	if _, err := f.agent.Turn(t.Context(), "go"); !errors.Is(err, ErrStepLimit) {
		t.Fatalf("err = %v, want ErrStepLimit", err)
	}
	if len(f.backend.requests) != 5 {
		t.Errorf("round trips = %d, want 5", len(f.backend.requests))
	}
}

func TestOutputStaysWithinTheCapOnARuneBoundary(t *testing.T) {
	const capBytes = 61 // leaves an odd number of bytes for 2-byte runes
	f := newFixture(t, toolsReply(call("auto_tool", `{"text":"`+strings.Repeat("é", 100)+`"}`)), llm.Message{Content: "ok"})
	f.agent.Limits.MaxToolOutputBytes = capBytes
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	r := f.toolResults()[0]
	if len(r) > capBytes {
		t.Errorf("result is %d bytes, over the cap of %d: %q", len(r), capBytes, r)
	}
	if !utf8.ValidString(r) {
		t.Errorf("result splits a rune: %q", r)
	}
	if !strings.HasPrefix(r, "é") || !strings.Contains(r, "[truncated") {
		t.Errorf("result = %q, want whole runes then a notice saying it was cut", r)
	}
}

func TestErrorResultsAreCappedToo(t *testing.T) {
	const capBytes = 100
	long := strings.Repeat("x", 1000)
	f := newFixture(t,
		toolsReply(call(long, `{}`), call("auto_tool", `{"fail":true,"text":"`+long+`"}`)),
		llm.Message{Content: "ok"})
	f.agent.Limits.MaxToolOutputBytes = capBytes
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	for i, r := range f.toolResults() {
		if len(r) > capBytes {
			t.Errorf("result %d is %d bytes, over the cap of %d", i, len(r), capBytes)
		}
		checkNotice(t, r, -1)
	}
}

// noticeRE matches the notice truncate appends: the bytes shown, then the
// original total.
var noticeRE = regexp.MustCompile(`\n\[truncated: showing the first (\d+) of (\d+) bytes\]$`)

// checkNotice asserts that r ends in the notice, that its shown count is the
// number of bytes before it, and, where total is not negative, that its total
// is total.
func checkNotice(t *testing.T, r string, total int) {
	t.Helper()
	m := noticeRE.FindStringSubmatchIndex(r)
	if m == nil {
		t.Errorf("result does not end in the notice: %q", r)
		return
	}
	shown, _ := strconv.Atoi(r[m[2]:m[3]])
	gotTotal, _ := strconv.Atoi(r[m[4]:m[5]])
	if shown != m[0] {
		t.Errorf("notice says %d bytes are shown, but %d come before it", shown, m[0])
	}
	if total >= 0 && gotTotal != total {
		t.Errorf("notice gives a total of %d bytes, want %d", gotTotal, total)
	}
}

func TestTruncateNoticeWording(t *testing.T) {
	got := truncate(strings.Repeat("a", 82053), 32768)
	want := strings.Repeat("a", 32716) + "\n[truncated: showing the first 32716 of 82053 bytes]"
	if got != want {
		t.Errorf("truncate ended in %q, want %q", got[len(got)-60:], want[len(want)-60:])
	}
}

func TestTruncateShowsWhatItSays(t *testing.T) {
	cases := map[string]struct {
		s        string
		maxBytes int
	}{
		"ascii, default cap":            {strings.Repeat("a", 82053), 32768},
		"two-byte runes at the cut":     {strings.Repeat("é", 1000), 257},
		"three-byte runes at the cut":   {strings.Repeat("€", 1000), 256},
		"four-byte runes at the cut":    {strings.Repeat("😀", 1000), 259},
		"shown count drops below 100":   {strings.Repeat("a", 2000), 148},
		"shown count drops below 1000":  {strings.Repeat("a", 2000), 1046},
		"just over the cap":             {strings.Repeat("a", 257), 256},
		"multi-byte, just over the cap": {strings.Repeat("é", 129), 256},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := truncate(c.s, c.maxBytes)
			if len(r) > c.maxBytes {
				t.Errorf("result is %d bytes, over the cap of %d", len(r), c.maxBytes)
			}
			if !utf8.ValidString(r) {
				t.Errorf("result splits a rune: %q", r)
			}
			checkNotice(t, r, len(c.s))
			if m := noticeRE.FindStringIndex(r); m != nil && !strings.HasPrefix(c.s, r[:m[0]]) {
				t.Error("the shown bytes are not the start of the original output")
			}
		})
	}
}

// The notice is 46 bytes plus the digits of the shown count when the total
// has four digits, so these counts follow from the wording alone. Where the
// shown count drops a digit, the cut settles with a byte to spare.
func TestTruncateShownCountAtDigitBoundaries(t *testing.T) {
	s := strings.Repeat("a", 2000)
	cases := []struct{ maxBytes, shown int }{
		{148, 99},   // 148 with a 3-digit notice leaves 99; 99's notice is a byte shorter
		{145, 96},   // 145 leaves 96, and 96 + 48 = 144 fits
		{1046, 996}, // 1046 with a 4-digit notice leaves 996
		{1050, 1000},
	}
	for _, c := range cases {
		m := noticeRE.FindStringSubmatchIndex(truncate(s, c.maxBytes))
		if m == nil || m[0] != c.shown {
			t.Errorf("cap %d: want %d bytes shown, got notice at %v", c.maxBytes, c.shown, m)
		}
	}
}

func TestTruncateLeavesOutputWithinTheCapAlone(t *testing.T) {
	s := strings.Repeat("é", 128) // exactly 256 bytes
	if got := truncate(s, 256); got != s {
		t.Errorf("output at the cap was changed: %q", got)
	}
}

func TestAuditWriteFailureEndsTheTurn(t *testing.T) {
	f := newFixture(t,
		toolsReply(call("auto_tool", `{"text":"a"}`), call("auto_tool", `{"text":"b"}`)),
		llm.Message{Content: "ok"})
	if err := f.agent.Log.Close(); err != nil { // every later write fails
		t.Fatal(err)
	}
	_, err := f.agent.Turn(t.Context(), "go")
	if !errors.Is(err, ErrAudit) {
		t.Fatalf("err = %v, want ErrAudit", err)
	}
	if f.auto.runs != 1 {
		t.Errorf("runs = %d: a call ran after the audit log had already failed", f.auto.runs)
	}
}

func TestBackendErrorEndsTheTurn(t *testing.T) {
	f := newFixture(t) // empty script: the backend fails
	if _, err := f.agent.Turn(t.Context(), "go"); err == nil {
		t.Fatal("want the backend's error")
	}
}

func TestReplyCutAtTheTokenLimitRunsNoToolAndSaysSo(t *testing.T) {
	cut := toolsReply(call("auto_tool", `{"text":"half`))
	cut.Content, cut.Truncated = "partial", true
	f := newFixture(t, cut, llm.Message{Content: "next turn"})
	got, err := f.agent.Turn(t.Context(), "go")
	if !errors.Is(err, ErrTruncated) || got != "partial" {
		t.Fatalf("Turn = %q, %v; want the cut text and ErrTruncated", got, err)
	}
	if f.auto.runs != 0 || len(f.logged(t)) != 0 {
		t.Errorf("a cut reply's tool call ran (runs = %d)", f.auto.runs)
	}
	// The cut reply stays in the conversation without its calls, so the next
	// request carries no call left unanswered.
	if _, err := f.agent.Turn(t.Context(), "again"); err != nil {
		t.Fatal(err)
	}
	for _, m := range f.backend.requests[1].Messages {
		if len(m.ToolCalls) > 0 {
			t.Errorf("history carries a call with no result: %+v", m)
		}
	}
}

// typed is a stand-in tool whose schema asks for an integer.
type typed struct{ got int }

func (*typed) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: "typed", Parameters: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`)}
}
func (*typed) DefaultPermission() terangreal.Permission { return terangreal.Auto }
func (t *typed) Run(_ context.Context, args json.RawMessage) (string, error) {
	var a struct {
		N int `json:"n"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", err
	}
	t.got = a.N
	return "ok", nil
}

func TestStringValuesAreCoercedToTheSchemaType(t *testing.T) {
	f := newFixture(t, toolsReply(call("typed", `{"n":"42"}`)), llm.Message{Content: "done"})
	tool := &typed{}
	reg, err := terangreal.Build([]terangreal.Tool{tool}, []string{"typed"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.agent.Tools = reg
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if tool.got != 42 || f.toolResults()[0] != "ok" {
		t.Errorf("tool got n = %d, result %q; want the string \"42\" run as 42", tool.got, f.toolResults()[0])
	}
}

func usage(prompt, completion int) *llm.Usage {
	return &llm.Usage{PromptTokens: prompt, CompletionTokens: completion}
}

func TestSizeIsTheLatestRequestsUsageNotASum(t *testing.T) {
	// A turn with a tool step makes two requests; the second one's prompt
	// already holds the first, so its usage alone is the conversation's size.
	reply := toolsReply(call("auto_tool", `{"text":"x"}`))
	reply.Usage = usage(1000, 20)
	f := newFixture(t, reply, llm.Message{Content: "done", Usage: usage(1100, 50)})
	if _, ok := f.agent.Size(); ok {
		t.Error("a size is reported before any reply")
	}
	if _, err := f.agent.Turn(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	size, ok := f.agent.Size()
	if !ok || size != (Size{Tokens: 1150}) {
		t.Errorf("size = %+v (%v), want 1150 tokens measured", size, ok)
	}
}

func TestSizeIsEstimatedWhenTheServerReportsNoUsage(t *testing.T) {
	text := strings.Repeat("a", 4000)
	f := newFixture(t, llm.Message{Content: text})
	if _, err := f.agent.Turn(t.Context(), text); err != nil {
		t.Fatal(err)
	}
	size, ok := f.agent.Size()
	if !ok || !size.Estimated {
		t.Fatalf("size = %+v (%v), want an estimate", size, ok)
	}
	// 8000 bytes of conversation text at about four bytes a token, plus the
	// system prompt and the tool specs.
	if size.Tokens < 2000 || size.Tokens > 2100 {
		t.Errorf("estimated %d tokens for 8000 bytes of text, want about 2000", size.Tokens)
	}

	// A later reply that does report usage replaces the estimate.
	f.backend.replies = []llm.Message{{Content: "ok", Usage: usage(2500, 1)}}
	if _, err := f.agent.Turn(t.Context(), "more"); err != nil {
		t.Fatal(err)
	}
	if size, _ := f.agent.Size(); size != (Size{Tokens: 2501}) {
		t.Errorf("size = %+v, want the reported 2501 tokens", size)
	}
}

func TestHistoryIsKeptWholeHoweverLarge(t *testing.T) {
	f := newFixture(t,
		llm.Message{Content: "one", Usage: usage(900000, 10)},
		llm.Message{Content: "two", Usage: usage(950000, 10)})
	for _, in := range []string{"first", "second"} {
		if _, err := f.agent.Turn(t.Context(), in); err != nil {
			t.Fatal(err)
		}
	}
	var sent []string
	for _, m := range f.backend.requests[1].Messages {
		sent = append(sent, m.Content)
	}
	if strings.Join(sent, "|") != "sys|first|one|second" {
		t.Errorf("second request sent %q, want the whole conversation", sent)
	}
}

func TestNewConversationStartsWithNoSize(t *testing.T) {
	f := newFixture(t, llm.Message{Content: "one", Usage: usage(10, 1)})
	if _, err := f.agent.Turn(t.Context(), "hi"); err != nil {
		t.Fatal(err)
	}
	f.agent.SetSystemPrompt("sys")
	if size, ok := f.agent.Size(); ok {
		t.Errorf("size = %+v after starting over, want none", size)
	}
}
