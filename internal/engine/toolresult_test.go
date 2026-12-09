package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/tools"
)

func TestBoundToolResultKeepsHeadAndTail(t *testing.T) {
	small := strings.Repeat("x", maxToolErrorResultBytes)
	if got := boundToolResult(small, true); got != small {
		t.Fatal("a result within its cap changed")
	}
	// Multi-byte runes around both cut points must survive whole.
	big := "HEAD" + strings.Repeat("é", 2<<20) + "argument list too long"
	got := boundToolResult(big, true)
	if len(got) > maxToolErrorResultBytes+200 || !utf8.ValidString(got) {
		t.Fatalf("bounded error is %d bytes (valid UTF-8 %v)", len(got), utf8.ValidString(got))
	}
	if !strings.HasPrefix(got, "HEAD") || !strings.HasSuffix(got, "argument list too long") || !strings.Contains(got, "bytes omitted") {
		t.Fatalf("bounded error lost its head, tail or note: %.80s … %.80s", got, got[len(got)-80:])
	}
	if got := boundToolResult(big, false); len(got) <= maxToolErrorResultBytes || len(got) > maxToolResultBytes+200 {
		t.Fatalf("bounded result is %d bytes", len(got))
	}
}

// A tool error the size of the one that ended a session (a git command echoing
// thousands of paths) reaches the event log and the model bounded.
func TestLoopBoundsOversizedToolError(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		assistantToolCall("huge", `{}`),
		assistantToolCall("finish", `{"report":"done"}`),
	}}
	reg := tools.New()
	reg.Add(&gollama.Tool{Name: "huge", Params: tools.Obj(map[string]any{}), Call: func(context.Context, any) (*gollama.ToolResult, error) {
		return nil, errors.New(strings.Repeat(":(top,literal)some/path ", 150000) + "argument list too long")
	}})
	reg.Add(tools.Finish())
	rec := &captureRecorder{}
	loop := &Loop{Client: turner, Model: "test", Tools: reg, Emitter: event.NewEmitter(rec, "coordinator")}
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var delivered string
	for _, m := range turner.lastMsgs {
		if m.Role == "tool" && m.ToolCallID == "c1" {
			delivered = m.Content
		}
	}
	if len(delivered) > maxToolErrorResultBytes+200 || !strings.HasSuffix(delivered, "argument list too long") {
		t.Fatalf("model got a %d-byte result", len(delivered))
	}
	for _, ev := range rec.evs {
		if ev.Type == event.ToolResult && ev.Data["name"] == "huge" {
			if ev.Data["result"] != delivered {
				t.Fatal("event result differs from the delivered result")
			}
			return
		}
	}
	t.Fatal("tool_result event not found")
}

// Logs written before the cap replay with it, so such a session can resume.
func TestReplayBoundsOversizedToolResult(t *testing.T) {
	huge := strings.Repeat("p", 3<<20) + "argument list too long"
	events := []event.Event{
		{Seq: 1, Actor: "user", Type: event.UserInput, Data: map[string]any{"text": "review it"}},
		{Seq: 2, Actor: "coordinator", Type: event.ModelTurn, Data: map[string]any{"text": "", "tool_calls": 1}},
		{Seq: 3, Actor: "coordinator", Type: event.ToolCall, Data: map[string]any{"name": "spawn_reviewers", "args": `{}`, "id": "c1"}},
		{Seq: 4, Actor: "coordinator", Type: event.ToolResult, Data: map[string]any{"id": "c1", "result": huge, "error": true}},
	}
	history := ReplayHistory(events)
	got := history[len(history)-1].Content
	if len(got) > maxToolErrorResultBytes+200 || !strings.HasSuffix(got, "argument list too long") {
		t.Fatalf("replayed a %d-byte result", len(got))
	}
}
