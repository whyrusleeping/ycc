package session

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/orchestrator"
)

func waitBatchPending(t *testing.T, in *interaction) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		in.mu.Lock()
		pending := in.batchWaiting != nil
		in.mu.Unlock()
		if pending {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("batch question never became pending")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// In unattended execution AskMany must not block: it auto-answers every question and
// records each as an assumption.
func TestAskManyAutonomous(t *testing.T) {
	in := newInteraction(true, discardEmitter())
	qs := []orchestrator.Question{
		{Prompt: "which database?"},
		{Prompt: "which language?", Options: []string{"go", "rust"}},
	}
	ans, err := in.AskMany(context.Background(), qs)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans) != 2 {
		t.Fatalf("answers = %v", ans)
	}
	for _, a := range ans {
		if !strings.Contains(strings.ToLower(a), "unattended") {
			t.Fatalf("answer = %q", a)
		}
	}
	as := in.Assumptions()
	if len(as) != 2 || as[0] != "which database?" || as[1] != "which language?" {
		t.Fatalf("assumptions = %v", as)
	}
}

// Interactive AskMany blocks until AnswerAll delivers; option indices resolve to
// option text and free-text answers pass through.
func TestAskManyInteractive(t *testing.T) {
	in := newInteraction(false, discardEmitter())

	// No batch pending yet.
	if in.AnswerAll([]answer{{idx: 0}}) {
		t.Fatal("AnswerAll with no pending batch should return false")
	}

	qs := []orchestrator.Question{
		{Prompt: "db?", Options: []string{"postgres", "sqlite"}},
		{Prompt: "name?"},
	}
	got := make(chan []string, 1)
	go func() {
		a, _ := in.AskMany(context.Background(), qs)
		got <- a
	}()
	waitBatchPending(t, in)

	if !in.AnswerAll([]answer{{idx: 1}, {idx: -1, text: "myproj"}}) {
		t.Fatal("AnswerAll on pending batch should return true")
	}
	select {
	case a := <-got:
		if len(a) != 2 || a[0] != "sqlite" || a[1] != "myproj" {
			t.Fatalf("answers = %v, want [sqlite myproj]", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AskMany did not return after AnswerAll")
	}
}

// A plain free-form Answer (as delivered by SendInput) arriving while a batch
// ask_user is pending must resolve the batch — the reply lands in A1 and the
// other slots point back to it — rather than returning false and being lost.
func TestAnswerResolvesPendingBatch(t *testing.T) {
	in := newInteraction(false, discardEmitter())

	qs := []orchestrator.Question{
		{Prompt: "db?", Options: []string{"postgres", "sqlite"}},
		{Prompt: "name?"},
		{Prompt: "region?"},
	}
	got := make(chan []string, 1)
	go func() {
		a, _ := in.AskMany(context.Background(), qs)
		got <- a
	}()
	waitBatchPending(t, in)

	if !in.Answer("use sqlite and call it myproj in us-east") {
		t.Fatal("Answer on pending batch should return true")
	}
	select {
	case a := <-got:
		if len(a) != 3 {
			t.Fatalf("answers = %v, want 3 entries", a)
		}
		if a[0] != "use sqlite and call it myproj in us-east" {
			t.Fatalf("a[0] = %q, want the free-form text", a[0])
		}
		for i := 1; i < len(a); i++ {
			if a[i] != batchFreeTextMarker {
				t.Fatalf("a[%d] = %q, want marker %q", i, a[i], batchFreeTextMarker)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AskMany did not return after Answer")
	}

	// The batch is fully claimed: nothing pending and a second Answer is a no-op.
	if in.pending() {
		t.Fatal("pending() should be false after batch answered")
	}
	if in.Answer("late") {
		t.Fatal("second Answer with nothing pending should return false")
	}
}

// Regression: ask_user called with a ONE-element `questions` list is a pending
// batch, but clients (iOS) render it as a single question and answer via
// AnswerQuestion → AnswerOption. That used to fail with "no pending question";
// it must resolve the batch, mapping the option index against the question's
// options (or passing free text through).
func TestAnswerOptionResolvesSingleQuestionBatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		idx  int
		text string
		want string
	}{
		{"option", 2, "", "stop"},
		{"free text", -1, "do it later", "do it later"},
		{"out of range index is free text", 7, "hmm", "hmm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInteraction(false, discardEmitter())
			qs := []orchestrator.Question{{Prompt: "how?", Options: []string{"restore", "leave", "stop"}}}
			got := make(chan []string, 1)
			go func() {
				a, _ := in.AskMany(context.Background(), qs)
				got <- a
			}()
			waitBatchPending(t, in)
			if !in.AnswerOption(tc.idx, tc.text) {
				t.Fatal("AnswerOption on a pending one-question batch should return true")
			}
			select {
			case a := <-got:
				if len(a) != 1 || a[0] != tc.want {
					t.Fatalf("answers = %q, want [%q]", a, tc.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("AskMany did not return after AnswerOption")
			}
			if in.pending() || in.AnswerOption(0, "") {
				t.Fatal("batch should be fully claimed")
			}
		})
	}
}

// AnswerOption on a multi-question batch answers Q1 and marks the rest, like Answer.
func TestAnswerOptionOnMultiBatchAnswersFirst(t *testing.T) {
	in := newInteraction(false, discardEmitter())
	qs := []orchestrator.Question{{Prompt: "db?", Options: []string{"postgres", "sqlite"}}, {Prompt: "name?"}}
	got := make(chan []string, 1)
	go func() {
		a, _ := in.AskMany(context.Background(), qs)
		got <- a
	}()
	waitBatchPending(t, in)
	if !in.AnswerOption(1, "") {
		t.Fatal("AnswerOption on a pending batch should return true")
	}
	a := <-got
	if len(a) != 2 || a[0] != "sqlite" || a[1] != batchFreeTextMarker {
		t.Fatalf("answers = %q", a)
	}
}

// Session.SendInput arriving while a batch ask_user is pending must answer the
// batch, not silently buffer the text into the idle queue (where the AskMany-blocked
// loop would never drain it).
func TestSendInputAnswersPendingBatch(t *testing.T) {
	rec := &captureRecorder{}
	s := &Session{
		ID:        "test",
		emitter:   event.NewEmitter(rec, "coordinator"),
		inter:     newInteraction(false, event.NewEmitter(rec, "coordinator")),
		messageCh: make(chan engine.UserMessage, 4),
	}

	qs := []orchestrator.Question{{Prompt: "q1"}, {Prompt: "q2"}}
	got := make(chan []string, 1)
	go func() {
		a, _ := s.inter.AskMany(context.Background(), qs)
		got <- a
	}()
	waitBatchPending(t, s.inter)

	if err := s.SendInput("here is my reply"); err != nil {
		t.Fatalf("SendInput: %v", err)
	}

	select {
	case a := <-got:
		if len(a) != 2 || a[0] != "here is my reply" || a[1] != batchFreeTextMarker {
			t.Fatalf("answers = %v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AskMany did not return after SendInput")
	}

	// The text must NOT have been buffered onto the idle queue.
	select {
	case input := <-s.messageCh:
		t.Fatalf("text was buffered onto the idle queue (%q); it should have answered the batch", input.Text)
	default:
	}
}

// A cancelled context unblocks a pending AskMany with an error.
func TestAskManyContextCancel(t *testing.T) {
	in := newInteraction(false, discardEmitter())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := in.AskMany(ctx, []orchestrator.Question{{Prompt: "q1"}, {Prompt: "q2"}})
		done <- err
	}()
	waitBatchPending(t, in)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error on cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AskMany did not return on cancel")
	}
}

// AnswerOptionAt answers only the ask the client showed, named by its
// question_asked seq: not another pending question, even one worded the same.
func TestAnswerOptionAtGuardsTheAsk(t *testing.T) {
	opts := []string{"Yes", "No"}
	asked := make(chan int64, 8)
	in := newInteraction(false, event.NewEmitter(event.NewFuncRecorder(func(ev event.Event) {
		if ev.Type == event.QuestionAsked {
			asked <- int64(ev.Seq)
		}
	}), "coordinator"))
	if answered, matched := in.AnswerOptionAt(1, 0, ""); answered || !matched {
		t.Fatalf("nothing pending: answered=%v matched=%v", answered, matched)
	}
	ask := func() (int64, chan string) {
		got := make(chan string, 1)
		go func() { a, _ := in.Ask(context.Background(), "Proceed?", opts); got <- a }()
		select {
		case seq := <-asked:
			return seq, got
		case <-time.After(2 * time.Second):
			t.Fatal("question never asked")
			return 0, nil
		}
	}
	first, got := ask()
	for _, stale := range []int64{0, first + 100} {
		if answered, matched := in.AnswerOptionAt(stale, 0, ""); answered || matched {
			t.Fatalf("seq %d: answered=%v matched=%v", stale, answered, matched)
		}
	}
	if answered, matched := in.AnswerOptionAt(first, 1, ""); !answered || !matched {
		t.Fatalf("matching answer: answered=%v matched=%v", answered, matched)
	}
	if a := <-got; a != "No" {
		t.Fatalf("answer = %q, want No", a)
	}
	// The same wording asked again is another ask: the first one's answer is refused.
	second, got := ask()
	if answered, matched := in.AnswerOptionAt(first, 0, ""); answered || matched {
		t.Fatalf("stale ask answered the repeated question: answered=%v matched=%v", answered, matched)
	}
	if answered, _ := in.AnswerOptionAt(second, 0, ""); !answered {
		t.Fatal("the current ask was not answered")
	}
	if a := <-got; a != "Yes" {
		t.Fatalf("answer = %q, want Yes", a)
	}

	// A restored gate keeps its recorded seq.
	wait := in.restore([]orchestrator.Question{{Prompt: "Proceed?", Options: opts}}, false, 42)
	if answered, matched := in.AnswerOptionAt(41, 0, ""); answered || matched {
		t.Fatal("restored gate answered under another seq")
	}
	if answered, _ := in.AnswerOptionAt(42, 0, ""); !answered {
		t.Fatal("restored gate not answered under its seq")
	}
	if a, err := wait(context.Background()); err != nil || len(a) != 1 || a[0] != "Yes" {
		t.Fatalf("restored answers %q %v", a, err)
	}

	// A one-question batch is answered under its seq; a longer batch never.
	for _, qs := range [][]orchestrator.Question{
		{{Prompt: "Proceed?", Options: opts}},
		{{Prompt: "Proceed?", Options: opts}, {Prompt: "When?"}},
	} {
		got := make(chan []string, 1)
		go func() { a, _ := in.AskMany(context.Background(), qs); got <- a }()
		seq := <-asked
		answered, matched := in.AnswerOptionAt(seq, 0, "")
		if one := len(qs) == 1; answered != one || matched != one {
			t.Fatalf("%d-question batch: answered=%v matched=%v", len(qs), answered, matched)
		}
		if len(qs) == 1 {
			if a := <-got; len(a) != 1 || a[0] != "Yes" {
				t.Fatalf("batch answers %q", a)
			}
		} else if !in.pending() || !in.AnswerAll([]answer{{idx: 0}, {idx: -1, text: "now"}}) {
			t.Fatal("a refused answer claimed the batch")
		}
	}
}
