package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/tools"
)

// scriptedTurner returns a pre-programmed sequence of responses, one per Turn
// call, recording the requests it saw so the test can assert on context growth.
type scriptedTurner struct {
	responses []*gollama.ResponseMessageGenerate
	calls     int
	lastMsgs  []gollama.Message
	lastOpts  gollama.RequestOptions
}

func (s *scriptedTurner) TurnCtx(_ context.Context, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	s.lastMsgs = opts.Messages
	s.lastOpts = opts
	r := s.responses[s.calls]
	s.calls++
	return r, nil
}

type reasoningTurner struct {
	*scriptedTurner
	reasoningTokens int
}

func (s *reasoningTurner) ReasoningTokens() int { return s.reasoningTokens }

func assistantToolCall(name, args string) *gollama.ResponseMessageGenerate {
	return &gollama.ResponseMessageGenerate{Choices: []gollama.GenChoice{{Message: gollama.Message{
		Role:      "assistant",
		ToolCalls: []gollama.ToolCall{{ID: "c1", Type: "function", Function: gollama.ToolCallFunction{Name: name, Arguments: args}}},
	}}}}
}

func assistantText(text string) *gollama.ResponseMessageGenerate {
	return &gollama.ResponseMessageGenerate{Choices: []gollama.GenChoice{{Message: gollama.Message{Role: "assistant", Content: text}}}}
}

// truncatedTurn models an Anthropic turn cut off at the output token cap: the
// model emitted no tool call and stop_reason is "max_tokens".
func truncatedTurn(text string) *gollama.ResponseMessageGenerate {
	r := assistantText(text)
	r.StopReason = "max_tokens"
	return r
}

func newLoop(t *testing.T, turner Turner) *Loop {
	t.Helper()
	reg := tools.New()
	reg.Add(tools.Worker(&tools.Workspace{Root: t.TempDir()})...)
	return &Loop{
		Client:  turner,
		Model:   "test",
		Tools:   reg,
		Emitter: event.NewEmitter(nil, "agent"),
	}
}

// A control tool (finish) ends the loop and surfaces its report.
func TestLoopStopsOnFinish(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("finish", `{"report":"all done"}`),
	}}
	res, err := newLoop(t, turner).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Report != "all done" {
		t.Fatalf("report = %q, want %q", res.Report, "all done")
	}
	if res.Turns != 1 {
		t.Fatalf("turns = %d, want 1", res.Turns)
	}
}

// report_blocked is a control tool that ends the loop AND marks the run blocked,
// carrying the reason in Report so callers can escalate distinctly from a finish.
func TestLoopStopsOnReportBlocked(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("report_blocked", `{"reason":"need a decision on the schema"}`),
	}}
	res, err := newLoop(t, turner).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Blocked {
		t.Fatalf("Blocked = false, want true")
	}
	if res.Report != "need a decision on the schema" {
		t.Fatalf("report = %q", res.Report)
	}
}

// A turn with no tool calls yields, returning the assistant text as the report.
func TestLoopYieldsOnNoToolCalls(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantText("nothing left to do"),
	}}
	res, err := newLoop(t, turner).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Report != "nothing left to do" {
		t.Fatalf("report = %q", res.Report)
	}
}

// A non-truncated turn with empty content and no tool calls (e.g. the whole
// budget consumed by a thinking block with no follow-up text) must never surface
// as a blank assistant message: the loop synthesizes a non-empty,
// stop-reason-aware report and stores it as the assistant turn.
func TestLoopEmptyYieldSynthesizesReport(t *testing.T) {
	r := assistantText("") // no content, no tool calls
	r.StopReason = "end_turn"
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{r}}
	loop := newLoop(t, turner)
	res, err := loop.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.TrimSpace(res.Report) == "" {
		t.Fatalf("expected a non-empty report, got %q", res.Report)
	}
	if !res.NoContent {
		t.Fatal("NoContent = false, want true for a degenerate empty yield")
	}
	// The final assistant message in history must be non-empty (no blank message).
	hist := loop.History()
	last := hist[len(hist)-1]
	if last.Role != "assistant" || strings.TrimSpace(last.Content) == "" {
		t.Fatalf("expected a non-empty trailing assistant message, got %+v", last)
	}
}

// A provider-side safety refusal (stop_reason "refusal", no tool call) sets
// Result.Refused and keeps the refused turn OUT of history: refusals are sticky
// per provider semantics, so the pending user turn must stay unanswered for a
// later Run (typically on a different model) to re-run it cleanly.
func TestLoopRefusalKeptOutOfHistory(t *testing.T) {
	r := assistantText("")
	r.StopReason = "refusal"
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		r,
		assistantText("recovered on retry"),
	}}
	loop := newLoop(t, turner)
	loop.Seed("please do the thing")
	res, err := loop.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Refused {
		t.Fatal("Refused = false, want true for stop_reason refusal")
	}
	if !strings.Contains(strings.ToLower(res.Report), "declined") {
		t.Fatalf("report should mention the refusal/declination, got %q", res.Report)
	}
	// The refused turn is NOT in history: the seed user message is still the
	// tail, and the loop still owes it a response.
	hist := loop.History()
	if len(hist) != 1 || hist[0].Role != "user" {
		t.Fatalf("history = %+v, want only the seed user message", hist)
	}
	if !loop.PendingResponse() {
		t.Fatal("PendingResponse = false, want true after a refusal")
	}
	// A second Run (the retry, e.g. after a model switch) re-runs the SAME
	// pending turn: the request must not carry any refusal placeholder.
	res2, err := loop.Run(context.Background())
	if err != nil {
		t.Fatalf("retry Run: %v", err)
	}
	if res2.Refused || res2.Report != "recovered on retry" {
		t.Fatalf("retry result = %+v, want clean recovery", res2)
	}
	for _, m := range turner.lastMsgs {
		if m.Role == "assistant" && strings.Contains(m.Content, "declined") {
			t.Fatalf("retry request still carries the refusal placeholder: %+v", m)
		}
	}
}

// A refusal that arrives WITH partial visible text (the streaming classifier can
// cut a turn off mid-output) is still a refusal: Refused is set, the partial
// text is the report, and the turn stays out of history.
func TestLoopRefusalWithPartialTextKeptOutOfHistory(t *testing.T) {
	r := assistantText("Hello, I was about to sa")
	r.StopReason = "refusal"
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{r}}
	loop := newLoop(t, turner)
	loop.Seed("hi")
	res, err := loop.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Refused {
		t.Fatal("Refused = false, want true")
	}
	if res.NoContent {
		t.Fatal("NoContent = true, want false when partial text was produced")
	}
	if res.Report != "Hello, I was about to sa" {
		t.Fatalf("report = %q, want the partial text", res.Report)
	}
	if hist := loop.History(); len(hist) != 1 {
		t.Fatalf("history = %+v, want only the seed user message", hist)
	}
}

// An unfamiliar/odd stop reason on an empty turn surfaces the raw reason in the
// synthesized report so it isn't hidden behind a blank message.
func TestLoopEmptyYieldUnknownStopReason(t *testing.T) {
	r := assistantText("")
	r.StopReason = "content_filter"
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{r}}
	res, err := newLoop(t, turner).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(res.Report, "content_filter") {
		t.Fatalf("report should surface the raw stop reason, got %q", res.Report)
	}
}

// Truncation records cost/evidence but leaves the input pending without retries
// or synthetic messages, so an explicit retry/reopen can answer it cleanly.
func TestLoopTruncationLeavesPendingHistory(t *testing.T) {
	for _, text := range []string{"", "partial answer"} {
		t.Run(text, func(t *testing.T) {
			partial := truncatedTurn(text)
			partial.Usage = gollama.Usage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30}
			partial.Choices[0].Message.ThinkingBlocks = []gollama.ThinkingBlock{{Thinking: "unsigned partial thought"}}
			turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{partial, assistantText("recovered")}}
			rec := &captureRecorder{}
			loop := newLoop(t, turner)
			loop.Emitter = event.NewEmitter(rec, "coordinator")
			loop.Seed("go")
			rec.evs = append(rec.evs, event.Event{Actor: "user", Type: event.UserInput, Data: map[string]any{"text": "go"}})
			res, err := loop.Run(context.Background())
			if err == nil || !strings.Contains(err.Error(), "raise max_tokens") || res == nil || !res.Truncated || turner.calls != 1 {
				t.Fatalf("truncation did not stop clearly: res=%+v err=%v calls=%d", res, err, turner.calls)
			}
			if len(loop.history) != 1 || loop.history[0].Content != "go" {
				t.Fatalf("partial turn poisoned history: %+v", loop.history)
			}
			if got := ReplayHistory(rec.evs); len(got) != 1 || got[0].Content != "go" {
				t.Fatalf("replay differs from live: %+v", got)
			}
			var recorded bool
			for _, ev := range rec.evs {
				if ev.Type == event.ModelTurn {
					u, _ := ev.Data["usage"].(event.Usage)
					recorded = boolv(ev.Data, "truncated") && u.Total == 30 && ev.Data["text"] == text
				}
			}
			if !recorded {
				t.Fatal("truncated usage/text missing from log")
			}
			res, err = loop.Run(context.Background())
			if err != nil || res.Report != "recovered" || len(turner.lastMsgs) != 1 || turner.lastMsgs[0].Content != "go" {
				t.Fatalf("retry received partial history: res=%+v err=%v messages=%+v", res, err, turner.lastMsgs)
			}
		})
	}
}

// With thinking on, a no-tool truncation is re-asked once at lower effort on the
// same clean history; effort returns to normal once the model acts, and a
// second truncation in a row fails.
func TestLoopTruncationRetriesOnceAtLowerEffort(t *testing.T) {
	t.Run("recovers", func(t *testing.T) {
		turner := &effortTurner{scriptedTurner: &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
			truncatedTurn(""), assistantToolCall("read_file", `{"path":"x"}`), assistantText("done"),
		}}}
		loop := newLoop(t, turner)
		loop.Backend, loop.Thinking, loop.Effort = "anthropic", "adaptive", "high"
		loop.Seed("go")
		res, err := loop.Run(context.Background())
		if err != nil || res.Report != "done" {
			t.Fatalf("Run: res=%+v err=%v", res, err)
		}
		if got := strings.Join(turner.efforts, ","); got != "high,medium,high" {
			t.Fatalf("efforts = %s, want high,medium,high", got)
		}
		if len(turner.msgs[1]) != 1 || turner.msgs[1][0].Content != "go" {
			t.Fatalf("retry saw partial history: %+v", turner.msgs[1])
		}
	})
	t.Run("fails after one retry", func(t *testing.T) {
		turner := &effortTurner{scriptedTurner: &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
			truncatedTurn(""), truncatedTurn(""),
		}}}
		loop := newLoop(t, turner)
		loop.Backend, loop.Thinking, loop.Effort = "anthropic", "adaptive", "medium"
		loop.Seed("go")
		res, err := loop.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), `retried at effort "low"`) || res == nil || !res.Truncated || turner.calls != 2 {
			t.Fatalf("second truncation did not fail: res=%+v err=%v calls=%d", res, err, turner.calls)
		}
		if len(loop.history) != 1 {
			t.Fatalf("partial turns entered history: %+v", loop.history)
		}
	})
}

type effortTurner struct {
	*scriptedTurner
	efforts []string
	msgs    [][]gollama.Message
}

func (e *effortTurner) TurnCtx(ctx context.Context, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	e.efforts = append(e.efforts, opts.Effort)
	e.msgs = append(e.msgs, opts.Messages)
	return e.scriptedTurner.TurnCtx(ctx, opts)
}

func TestLoopTruncatedToolCallPreservesExecution(t *testing.T) {
	partial := assistantToolCall("probe", `{}`)
	partial.StopReason = "max_tokens"
	partial.Choices[0].Message.ThinkingBlocks = []gollama.ThinkingBlock{{Thinking: "incomplete"}}
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{partial, assistantText("done")}}
	rec := &captureRecorder{}
	reg := tools.New()
	calls := 0
	reg.Add(&gollama.Tool{Name: "probe", Params: tools.Obj(nil), Call: func(context.Context, any) (*gollama.ToolResult, error) {
		calls++
		return &gollama.ToolResult{Content: "ok"}, nil
	}})
	loop := &Loop{Client: turner, Model: "test", Tools: reg, Emitter: event.NewEmitter(rec, "coordinator")}
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	replayed := ReplayHistory(rec.evs)
	if calls != 1 || len(replayed) != len(loop.history) || len(replayed[0].ToolCalls) != 1 || replayed[1].Content != "ok" {
		t.Fatalf("truncated tool call lost or repeated: calls=%d live=%+v replay=%+v", calls, loop.history, replayed)
	}
	if len(loop.history[0].ThinkingBlocks) != 0 || len(replayed[0].ThinkingBlocks) != 0 || len(turner.lastMsgs[0].ThinkingBlocks) != 0 {
		t.Fatal("incomplete reasoning entered continuation history")
	}
}

// Tool results are fed back into context, and the loop continues across turns
// until a control tool stops it.
func TestLoopFeedsResultsAndContinues(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("Write", `{"file_path":"a.txt","content":"hi"}`),
		assistantToolCall("finish", `{"report":"wrote a.txt"}`),
	}}
	loop := newLoop(t, turner)
	res, err := loop.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Turns != 2 {
		t.Fatalf("turns = %d, want 2", res.Turns)
	}
	// By the 2nd turn the history must contain: user seed is absent (none seeded),
	// assistant tool_call, and the tool result message.
	var sawToolResult bool
	for _, m := range turner.lastMsgs {
		if m.Role == "tool" && m.ToolCallID == "c1" {
			sawToolResult = true
		}
	}
	if !sawToolResult {
		t.Fatal("tool result was not fed back into context")
	}
}

// model_turn and tool_result events carry an elapsed duration_ms so per-session
// performance is visible in the logs (task 0055).
func TestLoopRecordsTiming(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("Write", `{"file_path":"a.txt","content":"hi"}`),
		assistantToolCall("finish", `{"report":"done"}`),
	}}
	rec := &captureRecorder{}
	loop := newLoop(t, turner)
	loop.Emitter = event.NewEmitter(rec, "agent")
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var sawTurn, sawTool bool
	for _, ev := range rec.evs {
		switch ev.Type {
		case event.ModelTurn:
			sawTurn = true
			if _, ok := ev.Data["duration_ms"].(int64); !ok {
				t.Fatalf("model_turn duration_ms = %v (%T), want int64", ev.Data["duration_ms"], ev.Data["duration_ms"])
			}
			if ev.Data["duration_ms"].(int64) < 0 {
				t.Fatalf("model_turn duration_ms = %d, want >= 0", ev.Data["duration_ms"].(int64))
			}
		case event.ToolResult:
			sawTool = true
			if _, duplicated := ev.Data["delivered_result"]; duplicated {
				t.Fatalf("tool_result duplicated the delivered projection: %+v", ev.Data)
			}
			if _, ok := ev.Data["result"].(string); !ok {
				t.Fatalf("tool_result did not preserve its delivered result: %+v", ev.Data)
			}
			if _, ok := ev.Data["duration_ms"].(int64); !ok {
				t.Fatalf("tool_result duration_ms = %v (%T), want int64", ev.Data["duration_ms"], ev.Data["duration_ms"])
			}
			if ev.Data["duration_ms"].(int64) < 0 {
				t.Fatalf("tool_result duration_ms = %d, want >= 0", ev.Data["duration_ms"].(int64))
			}
		}
	}
	if !sawTurn {
		t.Fatal("no model_turn event emitted")
	}
	if !sawTool {
		t.Fatal("no tool_result event emitted")
	}
}

func TestLoopRecordsCaptureMetadataSeparatelyFromDeliveredProjection(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("capture", `{}`),
		assistantToolCall("finish", `{"report":"done"}`),
	}}
	reg := tools.New()
	reg.Add(&gollama.Tool{Name: "capture", Params: tools.Obj(map[string]any{}), Call: func(context.Context, any) (*gollama.ToolResult, error) {
		return &gollama.ToolResult{Content: "HEAD\n…omitted…\nTAIL", Structured: &tools.OutputMetadata{
			OutputFile: "/s/output/ref.out", CapturedBytes: 100000, CapturedLines: 4000, SHA256: "digest", Truncated: true,
		}}, nil
	}})
	reg.Add(tools.Finish())
	rec := &captureRecorder{}
	loop := &Loop{Client: turner, Model: "test", Tools: reg, Emitter: event.NewEmitter(rec, "coordinator")}
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, ev := range rec.evs {
		if ev.Type != event.ToolResult || ev.Data["name"] != "capture" {
			continue
		}
		if ev.Data["result"] != "HEAD\n…omitted…\nTAIL" || ev.Data["result_kind"] != "bounded_projection" {
			t.Fatalf("bounded projection fields = %+v", ev.Data)
		}
		if _, duplicated := ev.Data["delivered_result"]; duplicated {
			t.Fatalf("bounded projection was duplicated in durable event: %+v", ev.Data)
		}
		meta, ok := ev.Data["capture"].(*tools.OutputMetadata)
		if !ok || meta.OutputFile != "/s/output/ref.out" || meta.CapturedBytes != 100000 {
			t.Fatalf("capture metadata = %#v", ev.Data["capture"])
		}
		return
	}
	t.Fatal("capture tool_result event not found")
}

// captureRecorder records emitted events in memory for assertions.
type captureRecorder struct{ evs []event.Event }

func (c *captureRecorder) Record(actor string, t event.Type, data map[string]any) event.Event {
	ev := event.Event{Seq: len(c.evs) + 1, Actor: actor, Type: t, Data: data}
	c.evs = append(c.evs, ev)
	return ev
}

// The engine carries the loop's per-model reasoning settings into every request.
func TestLoopSetsThinkingOptions(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{assistantText("hi")}}
	loop := newLoop(t, turner)
	loop.Thinking = "adaptive"
	loop.Effort = "high"
	loop.ThinkingDisplay = "summarized"
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if turner.lastOpts.Thinking != "adaptive" || turner.lastOpts.Effort != "high" || turner.lastOpts.ThinkingDisplay != "summarized" {
		t.Fatalf("opts thinking=%q effort=%q display=%q", turner.lastOpts.Thinking, turner.lastOpts.Effort, turner.lastOpts.ThinkingDisplay)
	}
}

// SetBackend updates the reasoning settings used by the next turn.
func TestLoopSetBackendUpdatesThinking(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{assistantText("hi")}}
	loop := newLoop(t, turner) // starts with no thinking
	loop.SetBackend(turner, "test2", "claude", "anthropic", Thinking{Thinking: "adaptive", Effort: "max", ThinkingDisplay: "summarized"})
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if turner.lastOpts.Model != "test2" || turner.lastOpts.Effort != "max" {
		t.Fatalf("opts model=%q effort=%q", turner.lastOpts.Model, turner.lastOpts.Effort)
	}
	if loop.ModelName != "claude" || loop.Backend != "anthropic" {
		t.Fatalf("SetBackend identity model_name=%q backend=%q", loop.ModelName, loop.Backend)
	}
}

// A turn that returns a reasoning summary emits a dedicated thinking event
// before the model_turn event.
func TestLoopEmitsThinkingEvent(t *testing.T) {
	resp := assistantText("the answer")
	resp.Choices[0].Message.Thinking = "let me reason about this"
	resp.Choices[0].Message.ThinkingBlocks = []gollama.ThinkingBlock{{Thinking: "let me reason about this", Signature: "sig"}}
	turner := &reasoningTurner{
		scriptedTurner:  &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{resp}},
		reasoningTokens: 384,
	}
	rec := &captureRecorder{}
	loop := newLoop(t, turner)
	loop.Emitter = event.NewEmitter(rec, "agent")
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var thinkIdx, turnIdx = -1, -1
	for i, ev := range rec.evs {
		switch ev.Type {
		case event.Thinking:
			thinkIdx = i
			if got, _ := ev.Data["text"].(string); got != "let me reason about this" {
				t.Fatalf("thinking text = %q", got)
			}
			if got, _ := ev.Data["reasoning_tokens"].(int); got != 384 {
				t.Fatalf("thinking reasoning_tokens = %d, want 384", got)
			}
		case event.ModelTurn:
			turnIdx = i
			u, ok := ev.Data["usage"].(event.Usage)
			if !ok || u.ReasoningTokens != 384 {
				t.Fatalf("model_turn usage = %+v, want 384 reasoning tokens", ev.Data["usage"])
			}
		}
	}
	if thinkIdx < 0 {
		t.Fatal("no thinking event emitted")
	}
	if turnIdx >= 0 && thinkIdx > turnIdx {
		t.Fatal("thinking event should precede model_turn")
	}
}

// No thinking event is emitted when the turn has no reasoning summary.
func TestLoopNoThinkingEventWhenEmpty(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{assistantText("plain")}}
	rec := &captureRecorder{}
	loop := newLoop(t, turner)
	loop.Emitter = event.NewEmitter(rec, "agent")
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, ev := range rec.evs {
		if ev.Type == event.Thinking {
			t.Fatal("unexpected thinking event for empty reasoning")
		}
	}
}

// An empty-text, non-redacted thinking block must be stripped from the history
// (and the recorded thinking_blocks) before the loop echoes the turn back:
// Anthropic 400s on "content.N.thinking.thinking: field required" if it isn't.
// Redacted blocks and real text blocks in the same turn are preserved so a
// legitimately signed reasoning turn still round-trips.
func TestLoopStripsEmptyThinkingBlocks(t *testing.T) {
	// Turn 1: a tool call carrying a mix of blocks — one empty (illegal to
	// replay), one real, one redacted. Turn 2: yield.
	call := assistantToolCall("ls", `{}`)
	call.Choices[0].Message.ThinkingBlocks = []gollama.ThinkingBlock{
		{Thinking: "   ", Signature: "sig-empty"}, // whitespace-only ⇒ dropped
		{Thinking: "real reasoning", Signature: "sig-ok"},
		{Redacted: "opaque-data"},
	}
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		call,
		assistantText("done"),
	}}
	loop := newLoop(t, turner)
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The assistant turn stored in history is history[1] (history[0] is the tool
	// result-bearing exchange is not relevant here; find the assistant turn).
	var asst *gollama.Message
	for i := range loop.history {
		if loop.history[i].Role == "assistant" && len(loop.history[i].ToolCalls) > 0 {
			asst = &loop.history[i]
			break
		}
	}
	if asst == nil {
		t.Fatalf("no assistant tool-call turn in history: %+v", loop.history)
	}
	if len(asst.ThinkingBlocks) != 2 {
		t.Fatalf("kept %d thinking blocks, want 2 (empty one dropped): %+v", len(asst.ThinkingBlocks), asst.ThinkingBlocks)
	}
	for _, b := range asst.ThinkingBlocks {
		if b.Redacted == "" && strings.TrimSpace(b.Thinking) == "" {
			t.Fatalf("an empty thinking block survived: %+v", b)
		}
	}
}

func TestLoopRecordsRejectedToolArgumentsUnchanged(t *testing.T) {
	const leaked = `{"question":"Pick one?</question>\n<parameter name=\"options\">[\"a\",\"b\"]"}`
	call := assistantToolCall("repair_test", leaked)
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{call, assistantText("done")}}
	rec := &captureRecorder{}
	reg := tools.New()
	reg.Add(&gollama.Tool{
		Name: "repair_test",
		Params: tools.Obj(map[string]any{
			"question": tools.StrProp("question"),
			"options":  tools.StrArrProp("options"),
		}, "question"),
		Call: func(context.Context, any) (*gollama.ToolResult, error) {
			t.Fatal("malformed call executed")
			return nil, nil
		},
	})
	loop := &Loop{Client: turner, Model: "test", Tools: reg, Emitter: event.NewEmitter(rec, "coordinator")}
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var assistant *gollama.Message
	for i := range loop.history {
		if loop.history[i].Role == "assistant" && len(loop.history[i].ToolCalls) > 0 {
			assistant = &loop.history[i]
			break
		}
	}
	if assistant == nil {
		t.Fatalf("no tool-call assistant in history: %+v", loop.history)
	}
	canonicalArgs := assistant.ToolCalls[0].Function.Arguments
	if canonicalArgs != leaked {
		t.Fatalf("history arguments were rewritten: %q", canonicalArgs)
	}

	var toolCall, toolResult *event.Event
	for i := range rec.evs {
		switch rec.evs[i].Type {
		case event.ToolCall:
			toolCall = &rec.evs[i]
		case event.ToolResult:
			toolResult = &rec.evs[i]
		}
	}
	if toolCall == nil || toolCall.Data["args"] != canonicalArgs {
		t.Fatalf("tool_call event does not match canonical history: %+v", toolCall)
	}
	if _, repaired := toolCall.Data["repaired"]; repaired {
		t.Fatal("rejection was recorded as repair")
	}
	if toolResult == nil {
		t.Fatal("no tool_result event")
	}
	result, _ := toolResult.Data["result"].(string)
	if toolResult.Data["error"] != true || !strings.Contains(result, "resend") {
		t.Fatalf("tool_result does not explain the rejection: %+v", toolResult)
	}
	if replayed := ReplayHistory(rec.evs); len(replayed) != len(loop.history) || replayed[0].ToolCalls[0].Function.Arguments != leaked {
		t.Fatalf("replay rewrote rejected call: %+v", replayed)
	}
}

func TestMessagesForBackendStripsOnlyCodexItemsBlocks(t *testing.T) {
	codexBlock := gollama.ThinkingBlock{Redacted: codexItemsBlockMarker + `{"model":"m","items":[]}`}
	anthropicBlock := gollama.ThinkingBlock{Thinking: "thought", Signature: "sig"}
	history := []gollama.Message{{Role: "assistant", ThinkingBlocks: []gollama.ThinkingBlock{codexBlock, anthropicBlock}}}

	openai := messagesForBackend(history, "openai")
	if len(openai[0].ThinkingBlocks) != 2 {
		t.Fatalf("openai blocks = %+v", openai[0].ThinkingBlocks)
	}
	anthropic := messagesForBackend(history, "anthropic")
	if len(anthropic[0].ThinkingBlocks) != 1 || anthropic[0].ThinkingBlocks[0] != anthropicBlock {
		t.Fatalf("anthropic blocks = %+v", anthropic[0].ThinkingBlocks)
	}
	if len(history[0].ThinkingBlocks) != 2 {
		t.Fatalf("filter mutated history: %+v", history)
	}
}

func TestLoopActivityReportsOnlyToolAndUsageMetadata(t *testing.T) {
	resp := assistantToolCall("finish", `{"report":"private report text"}`)
	resp.Usage = gollama.Usage{PromptTokens: 8, CompletionTokens: 3, TotalTokens: 11}
	loop := newLoop(t, &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{resp}})
	var updates []ActivityUpdate
	loop.Activity = func(update ActivityUpdate) { updates = append(updates, update) }
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var sawUsage, sawTool, sawClear bool
	for _, update := range updates {
		if update.TurnComplete && update.Usage.Total == 11 {
			sawUsage = true
		}
		if update.CurrentTool == "finish" {
			sawTool = true
		}
		if sawTool && update.CurrentTool == "" {
			sawClear = true
		}
	}
	if !sawUsage || !sawTool || !sawClear {
		t.Fatalf("activity updates = %+v", updates)
	}
}

// model_turn events carry per-turn token usage and model identity sourced from
// resp.Usage and the loop's model labelling (spec §20.1).
func TestLoopModelTurnCarriesUsage(t *testing.T) {
	resp := assistantText("answered")
	resp.Usage = gollama.Usage{
		PromptTokens:             100,
		CompletionTokens:         20,
		TotalTokens:              120,
		CacheReadInputTokens:     30,
		CacheCreationInputTokens: 10,
	}
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{resp}}
	rec := &captureRecorder{}
	loop := newLoop(t, turner)
	loop.ModelName = "claude"
	loop.Backend = "anthropic"
	loop.Emitter = event.NewEmitter(rec, "agent")
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var found bool
	for _, ev := range rec.evs {
		if ev.Type != event.ModelTurn {
			continue
		}
		found = true
		if ev.Data["model_name"] != "claude" || ev.Data["backend"] != "anthropic" || ev.Data["model_id"] != "test" {
			t.Fatalf("identity = name=%v backend=%v id=%v", ev.Data["model_name"], ev.Data["backend"], ev.Data["model_id"])
		}
		u, ok := ev.Data["usage"].(event.Usage)
		if !ok {
			t.Fatalf("usage type = %T, want event.Usage", ev.Data["usage"])
		}
		want := event.Usage{Input: 100, Output: 20, CacheRead: 30, CacheWrite: 10, Total: 120}
		if u != want {
			t.Fatalf("usage = %+v, want %+v", u, want)
		}
	}
	if !found {
		t.Fatal("no model_turn event emitted")
	}
}

// The loop terminates with an error when it exceeds MaxTurns (model never stops).
func TestLoopMaxTurns(t *testing.T) {
	loopForever := make([]*gollama.ResponseMessageGenerate, 10)
	for i := range loopForever {
		loopForever[i] = assistantToolCall("Bash", `{"command":"echo hi"}`)
	}
	turner := &scriptedTurner{responses: loopForever}
	loop := newLoop(t, turner)
	loop.MaxTurns = 3
	_, err := loop.Run(context.Background())
	if err == nil {
		t.Fatal("expected max-turns error, got nil")
	}
}

// An unset MaxTurns still stops a degenerate infinite tool-call loop.
func TestLoopDefaultMaxTurnsBackstop(t *testing.T) {
	loopForever := make([]*gollama.ResponseMessageGenerate, defaultMaxTurns+5)
	for i := range loopForever {
		loopForever[i] = assistantToolCall("Bash", `{"command":"echo hi"}`)
	}
	turner := &scriptedTurner{responses: loopForever}
	loop := newLoop(t, turner) // MaxTurns unset => default backstop
	res, err := loop.Run(context.Background())
	if err == nil {
		t.Fatal("expected max-turns error from default backstop, got nil")
	}
	if res.Turns != defaultMaxTurns {
		t.Fatalf("turns = %d, want default backstop %d", res.Turns, defaultMaxTurns)
	}
}

// MaxTurns is a per-Run budget, not cumulative: a second Run on the same loop
// (as send_to_implementer does for a revise round) gets a fresh turn count.
func TestLoopMaxTurnsResetsPerRun(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		// Run #1: two turns then finish.
		assistantToolCall("Bash", `{"command":"echo a"}`),
		assistantText("done round one"),
		// Run #2: two turns then finish — would exceed a cumulative cap of 3.
		assistantToolCall("Bash", `{"command":"echo b"}`),
		assistantText("done round two"),
	}}
	loop := newLoop(t, turner)
	loop.MaxTurns = 3
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	loop.Post("revise please")
	res, err := loop.Run(context.Background())
	if err != nil {
		t.Fatalf("run 2: %v (cap should reset per Run)", err)
	}
	if res.Report != "done round two" {
		t.Fatalf("report = %q", res.Report)
	}
}

// mediaTool returns a tool result carrying an image and a PDF, modelling the
// multimodal Read path.
func mediaTool() *gollama.Tool {
	return &gollama.Tool{
		Name:   "Read",
		Params: gollama.ToolFunctionParams{Type: "object", Properties: map[string]any{}, Required: []string{}},
		Call: func(ctx context.Context, _ any) (*gollama.ToolResult, error) {
			return &gollama.ToolResult{
				Content:   "Read image pic.png; it is attached.",
				Images:    []string{"aW1hZ2U="},
				Documents: []gollama.Document{{Base64: "ZG9j", MediaType: "application/pdf"}},
			}, nil
		},
	}
}

func mediaLoop(t *testing.T, turner Turner, backend string) *Loop {
	t.Helper()
	reg := tools.New()
	reg.Add(mediaTool())
	return &Loop{Client: turner, Model: "test", Backend: backend, Tools: reg, Emitter: event.NewEmitter(nil, "agent")}
}

// On Anthropic, tool-result media attaches directly to the tool message.
func TestToolResultMediaAttachesToToolMessageAnthropic(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("Read", `{}`),
		assistantText("looked at it"),
	}}
	loop := mediaLoop(t, turner, "anthropic")
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	var tool *gollama.Message
	for i := range turner.lastMsgs {
		if turner.lastMsgs[i].Role == "tool" {
			tool = &turner.lastMsgs[i]
		}
	}
	if tool == nil {
		t.Fatal("no tool message in history")
	}
	if len(tool.Images) != 1 || len(tool.Documents) != 1 {
		t.Fatalf("expected media on tool message, got images=%d docs=%d", len(tool.Images), len(tool.Documents))
	}
}

// On OpenAI-compatible backends, images come back as a follow-up user message
// (tool messages can't carry images there); documents are dropped.
func TestToolResultMediaFollowupUserMessageOpenAI(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("Read", `{}`),
		assistantText("looked at it"),
	}}
	loop := mediaLoop(t, turner, "openai")
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	var sawToolText, sawUserImage bool
	for _, m := range turner.lastMsgs {
		if m.Role == "tool" && len(m.Images) != 0 {
			t.Fatal("openai tool message should not carry images")
		}
		if m.Role == "tool" && m.Content != "" {
			sawToolText = true
		}
		if m.Role == "user" && len(m.MultiContent) > 0 {
			for _, b := range m.MultiContent {
				if b.Type == "image" && b.ImageBase64 == "aW1hZ2U=" {
					sawUserImage = true
				}
			}
		}
	}
	if !sawToolText || !sawUserImage {
		t.Fatalf("expected tool text + follow-up user image (toolText=%v userImage=%v)", sawToolText, sawUserImage)
	}
}

// TestPendingResponse covers the reopen-mid-turn detector: the loop "owes a
// turn" whenever its history ends on a user input or an unanswered tool result.
func TestPostMessageCarriesNativeImages(t *testing.T) {
	loop := &Loop{}
	loop.PostMessage(UserMessage{Text: "what is this?", Images: []Image{{
		Base64: "aW1hZ2U=", MediaType: "image/png", Filename: "photo.png",
	}}})
	history := loop.History()
	if len(history) != 1 || history[0].Role != "user" || len(history[0].MultiContent) != 2 {
		t.Fatalf("history = %+v", history)
	}
	if history[0].MultiContent[0].Text != "what is this?" || history[0].MultiContent[1].ImageMediaType != "image/png" {
		t.Fatalf("content blocks = %+v", history[0].MultiContent)
	}
}

func TestPendingResponse(t *testing.T) {
	cases := []struct {
		name string
		hist []gollama.Message
		want bool
	}{
		{"empty", nil, false},
		{"ends user", []gollama.Message{{Role: "user", Content: "hi"}}, true},
		{"ends tool", []gollama.Message{{Role: "user"}, {Role: "assistant"}, {Role: "tool", Content: "r"}}, true},
		{"ends assistant", []gollama.Message{{Role: "user"}, {Role: "assistant", Content: "done"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &Loop{}
			l.SetHistory(tc.hist)
			if got := l.PendingResponse(); got != tc.want {
				t.Fatalf("PendingResponse() = %v, want %v", got, tc.want)
			}
		})
	}
}

// countThinkingWarnings returns the number of Narration events whose msg looks
// like the one-time thinking/effort degrade warning.
func countThinkingWarnings(rec *captureRecorder) int {
	n := 0
	for _, ev := range rec.evs {
		if ev.Type != event.Narration {
			continue
		}
		if msg, _ := ev.Data["msg"].(string); strings.HasPrefix(msg, "thinking: backend ") {
			n++
		}
	}
	return n
}

// On the Ollama backend, a thinking+effort setting can only partially be
// expressed (on/off, no levels). The loop must emit exactly one session-log
// warning across a multi-turn run — not one per turn.
func TestLoopWarnsOnceOllamaEffortIgnored(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("Write", `{"file_path":"a.txt","content":"hi"}`),
		assistantToolCall("finish", `{"report":"done"}`),
	}}
	rec := &captureRecorder{}
	loop := newLoop(t, turner)
	loop.Emitter = event.NewEmitter(rec, "agent")
	loop.Backend = "ollama"
	loop.Thinking = "adaptive"
	loop.Effort = "high"
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := countThinkingWarnings(rec); got != 1 {
		t.Fatalf("thinking warnings = %d, want exactly 1 across the multi-turn run", got)
	}
}

// Anthropic (fully expressible) and OpenAI (effort expressible via
// reasoning_effort) must never warn even with thinking + effort set.
func TestLoopNoWarnOnExpressibleBackends(t *testing.T) {
	for _, backend := range []string{"anthropic", "openai"} {
		t.Run(backend, func(t *testing.T) {
			turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{assistantText("hi")}}
			rec := &captureRecorder{}
			loop := newLoop(t, turner)
			loop.Emitter = event.NewEmitter(rec, "agent")
			loop.Backend = backend
			loop.Thinking = "adaptive"
			loop.Effort = "high"
			if _, err := loop.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := countThinkingWarnings(rec); got != 0 {
				t.Fatalf("%s: thinking warnings = %d, want 0", backend, got)
			}
		})
	}
}

// An unknown backend (e.g. bedrock) that does not translate thinking/effort at
// all warns once when thinking is enabled.
func TestLoopWarnsOnceUnknownBackend(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{assistantText("hi")}}
	rec := &captureRecorder{}
	loop := newLoop(t, turner)
	loop.Emitter = event.NewEmitter(rec, "agent")
	loop.Backend = "bedrock"
	loop.Thinking = "adaptive"
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := countThinkingWarnings(rec); got != 1 {
		t.Fatalf("thinking warnings = %d, want 1", got)
	}
}

// With thinking disabled (empty Thinking), no warning fires regardless of
// backend.
func TestLoopNoWarnWhenThinkingDisabled(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{assistantText("hi")}}
	rec := &captureRecorder{}
	loop := newLoop(t, turner)
	loop.Emitter = event.NewEmitter(rec, "agent")
	loop.Backend = "ollama" // would warn if thinking were on
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := countThinkingWarnings(rec); got != 0 {
		t.Fatalf("thinking warnings = %d, want 0 when thinking disabled", got)
	}
}
