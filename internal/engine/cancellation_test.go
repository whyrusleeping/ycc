package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/tools"
)

type blockingStreamTurner struct {
	started chan struct{}
	exited  chan struct{}
}

func (b *blockingStreamTurner) TurnCtx(ctx context.Context, _ gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	return b.wait(ctx)
}

func (b *blockingStreamTurner) TurnStreamCtx(ctx context.Context, _ gollama.RequestOptions, _ func(string)) (*gollama.ResponseMessageGenerate, error) {
	return b.wait(ctx)
}

func (b *blockingStreamTurner) wait(ctx context.Context) (*gollama.ResponseMessageGenerate, error) {
	close(b.started)
	<-ctx.Done()
	close(b.exited)
	return nil, ctx.Err()
}

func TestLoopCancellationStopsInflightStreamingTurnWithoutSessionError(t *testing.T) {
	log, err := event.OpenLog(filepath.Join(t.TempDir(), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	backend := &blockingStreamTurner{started: make(chan struct{}), exited: make(chan struct{})}
	loop := &Loop{
		Client:  backend,
		Model:   "test",
		Tools:   tools.New(),
		Emitter: event.NewEmitter(log, "agent"),
	}
	loop.Seed("go")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(ctx)
		done <- err
	}()

	select {
	case <-backend.started:
	case <-time.After(time.Second):
		t.Fatal("streaming turn did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return promptly after cancellation")
	}
	select {
	case <-backend.exited:
	case <-time.After(time.Second):
		t.Fatal("backend goroutine did not exit after cancellation")
	}
	for _, ev := range log.Snapshot() {
		if ev.Type == event.SessionError {
			t.Fatalf("cancellation emitted session_error: %+v", ev)
		}
	}
}

// A Run cancelled mid-tool (kill_job on a subagent) leaves its tool calls
// unanswered; continuing the same loop (send_to_agent, context_mode=retain) must
// send each a synthetic result ahead of the new prompt, or Anthropic 400s.
func TestLoopContinuesAfterCancelledToolCall(t *testing.T) {
	turner := &scriptedTurner{responses: []*gollama.ResponseMessageGenerate{
		{Choices: []gollama.GenChoice{{Message: gollama.Message{Role: "assistant", ToolCalls: []gollama.ToolCall{
			{ID: "c1", Type: "function", Function: gollama.ToolCallFunction{Name: "slow", Arguments: "{}"}},
			{ID: "c2", Type: "function", Function: gollama.ToolCallFunction{Name: "slow", Arguments: "{}"}},
		}}}}},
		assistantText("finished"),
	}}
	started := make(chan struct{})
	reg := tools.New()
	reg.Add(&gollama.Tool{Name: "slow", Params: tools.Obj(nil), Call: func(ctx context.Context, _ any) (*gollama.ToolResult, error) {
		close(started)
		<-ctx.Done()
		return &gollama.ToolResult{Content: "[exit: signal: killed]"}, nil
	}})
	loop := &Loop{Client: turner, Model: "test", Tools: reg, Emitter: event.NewEmitter(nil, "agent")}
	loop.Seed("go")

	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	if _, err := loop.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Run error = %v, want context.Canceled", err)
	}

	loop.Post("please finish")
	res, err := loop.Run(context.Background())
	if err != nil {
		t.Fatalf("continued Run: %v", err)
	}
	if res.Report != "finished" {
		t.Fatalf("report = %q", res.Report)
	}
	msgs := turner.lastMsgs
	if len(msgs) != 5 {
		t.Fatalf("got %d messages, want 5 (seed, tool_use, 2 results, prompt): %+v", len(msgs), msgs)
	}
	for i, id := range []string{"c1", "c2"} {
		m := msgs[2+i]
		if m.Role != "tool" || m.ToolCallID != id || m.Content != InterruptedToolResult {
			t.Fatalf("message %d = %+v, want synthetic result for %s", 2+i, m, id)
		}
	}
	if msgs[4].Role != "user" || msgs[4].Content != "please finish" {
		t.Fatalf("last message = %+v, want the posted prompt", msgs[4])
	}
}
