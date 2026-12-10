package session

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/orchestrator"
)

// interaction implements orchestrator.Asker. Normal sessions suspend for human
// answers; internal unattended sessions auto-answer so daemon work loops cannot
// block with nobody attached. Unattended is execution context, not a user setting.
// Each pending question gets a fresh single-use channel held under the mutex, so
// an answer can never be buffered across questions or silently dropped.
type interaction struct {
	unattended bool
	emitter    *event.Emitter

	mu      sync.Mutex
	waiting chan string // non-nil only while a question is pending
	options []string    // suggested answers for the pending question, if any
	// askSeq is the question_asked seq of the pending gate (single or batch),
	// 0 until that event is recorded; AnswerOptionAt matches it. askReady is
	// closed once askSeq is set for the gate armed with it, so a guarded
	// answer that read the published event before then waits for it.
	askSeq      int64
	askReady    chan struct{}
	assumptions []string

	// batch question state (ask_user with multiple questions). Only one of the
	// single-question (waiting) or batch (batchWaiting) gates is pending at a time.
	batchWaiting   chan []string           // non-nil only while a batch is pending
	batchQuestions []orchestrator.Question // the pending batch, for option resolution
}

// answer is one user reply within a batch: idx selects an option from the
// matching question's Options when >= 0 and in range, otherwise text is free text.
type answer struct {
	idx  int
	text string
}

func newInteraction(unattended bool, emitter *event.Emitter) *interaction {
	return &interaction{unattended: unattended, emitter: emitter}
}

// unattendedAutoAnswer is the canned reply every ask_user call receives in
// unattended execution: no human is available, so the agent is told to
// proceed on its own judgement — or, when a wrong guess would be hard to
// reverse, to mark the affected backlog task "blocked" instead of guessing.
// One constant serves both the single-question and batch paths so the two
// can't drift apart.
const unattendedAutoAnswer = "You are in unattended execution and no human is available, so this question " +
	"cannot be answered. If you can responsibly proceed, do so on your best judgement and note the " +
	"assumption in your final report. If you genuinely cannot — the answer is needed and a wrong guess " +
	"is hard to reverse — do not guess: mark the affected backlog task \"blocked\" (update_task) with a " +
	"brief note of this question, then move on to other work or finish."

// Ask implements orchestrator.Asker.
func (in *interaction) Ask(ctx context.Context, question string, options []string) (string, error) {
	in.mu.Lock()
	unattended := in.unattended
	in.mu.Unlock()
	if unattended {
		in.emitter.Emit(event.QuestionAsked, askData(question, options, true))
		in.mu.Lock()
		in.assumptions = append(in.assumptions, question)
		in.mu.Unlock()
		in.emitter.Emit(event.QuestionAnswered, map[string]any{"answer": unattendedAutoAnswer, "auto": true})
		return unattendedAutoAnswer, nil
	}

	ch := make(chan string, 1)
	ready := make(chan struct{})
	in.mu.Lock()
	in.waiting = ch
	in.askSeq, in.askReady = 0, ready
	in.options = options
	in.mu.Unlock()
	// Stop pointing at this channel when we leave, whatever the outcome.
	defer func() {
		in.mu.Lock()
		if in.waiting == ch {
			in.waiting = nil
			in.options = nil
		}
		in.mu.Unlock()
	}()

	in.markAsked(in.emitter.Emit(event.QuestionAsked, askData(question, options, false)), ready, ch, nil)
	select {
	case ans := <-ch:
		in.emitter.Emit(event.QuestionAnswered, map[string]any{"answer": ans})
		return ans, nil
	case <-ctx.Done():
		return "", context.Cause(ctx)
	}
}

// AskMany implements orchestrator.Asker for a batch of questions, each with its
// own optional option set. The returned slice is parallel to questions.
func (in *interaction) AskMany(ctx context.Context, questions []orchestrator.Question) ([]string, error) {
	in.mu.Lock()
	unattended := in.unattended
	in.mu.Unlock()

	if unattended {
		in.emitter.Emit(event.QuestionAsked, askManyData(questions, true))
		answers := make([]string, len(questions))
		in.mu.Lock()
		for i, q := range questions {
			in.assumptions = append(in.assumptions, q.Prompt)
			answers[i] = unattendedAutoAnswer
		}
		in.mu.Unlock()
		in.emitter.Emit(event.QuestionAnswered, map[string]any{"answers": answers, "auto": true})
		return answers, nil
	}

	ch := make(chan []string, 1)
	ready := make(chan struct{})
	in.mu.Lock()
	in.batchWaiting = ch
	in.batchQuestions = questions
	in.askSeq, in.askReady = 0, ready
	in.mu.Unlock()
	defer func() {
		in.mu.Lock()
		if in.batchWaiting == ch {
			in.batchWaiting = nil
			in.batchQuestions = nil
		}
		in.mu.Unlock()
	}()

	in.markAsked(in.emitter.Emit(event.QuestionAsked, askManyData(questions, false)), ready, nil, ch)
	select {
	case answers := <-ch:
		in.emitter.Emit(event.QuestionAnswered, map[string]any{"answers": answers})
		return answers, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// restore re-arms a question recorded by an earlier live instance of this
// session (it was closed or the daemon restarted while ask_user waited) WITHOUT
// emitting a new question_asked — the durable log already holds it. The gate is
// installed synchronously so answers are accepted immediately; the returned
// wait blocks for the answer and records question_answered exactly like
// Ask/AskMany. A single question returns a one-element slice.
func (in *interaction) restore(questions []orchestrator.Question, batch bool, askSeq int64) func(context.Context) ([]string, error) {
	if batch {
		ch := make(chan []string, 1)
		in.mu.Lock()
		in.batchWaiting = ch
		in.batchQuestions = questions
		in.askSeq, in.askReady = askSeq, nil
		in.mu.Unlock()
		return func(ctx context.Context) ([]string, error) {
			defer func() {
				in.mu.Lock()
				if in.batchWaiting == ch {
					in.batchWaiting = nil
					in.batchQuestions = nil
				}
				in.mu.Unlock()
			}()
			select {
			case answers := <-ch:
				in.emitter.Emit(event.QuestionAnswered, map[string]any{"answers": answers})
				return answers, nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}
	}
	ch := make(chan string, 1)
	in.mu.Lock()
	in.waiting = ch
	in.askSeq, in.askReady = askSeq, nil
	if len(questions) > 0 {
		in.options = questions[0].Options
	}
	in.mu.Unlock()
	return func(ctx context.Context) ([]string, error) {
		defer func() {
			in.mu.Lock()
			if in.waiting == ch {
				in.waiting = nil
				in.options = nil
			}
			in.mu.Unlock()
		}()
		select {
		case ans := <-ch:
			in.emitter.Emit(event.QuestionAnswered, map[string]any{"answer": ans})
			return []string{ans}, nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

// Confirm asks a yes/no question for a high-impact, hard-to-reverse action. Unlike
// Ask, it does NOT auto-answer in unattended execution: starting the work pipeline is
// hard to reverse, so it always seeks a real human answer. When no human is
// available (the session is cancelled before answering), it returns (false, nil)
// so the action is declined rather than silently taken.
func (in *interaction) Confirm(ctx context.Context, question string) (bool, error) {
	const (
		yes = "Yes"
		no  = "No"
	)
	opts := []string{yes, no}

	ch := make(chan string, 1)
	ready := make(chan struct{})
	in.mu.Lock()
	in.waiting = ch
	in.askSeq, in.askReady = 0, ready
	in.options = opts
	in.mu.Unlock()
	defer func() {
		in.mu.Lock()
		if in.waiting == ch {
			in.waiting = nil
			in.options = nil
		}
		in.mu.Unlock()
	}()

	in.markAsked(in.emitter.Emit(event.QuestionAsked, askData(question, opts, false)), ready, ch, nil)
	select {
	case ans := <-ch:
		ok := isAffirmative(ans)
		in.emitter.Emit(event.QuestionAnswered, map[string]any{"answer": ans, "confirmed": ok})
		return ok, nil
	case <-ctx.Done():
		// Session cancelled / no human available: decline rather than proceed.
		return false, nil
	}
}

// isAffirmative reports whether a confirmation answer means "yes".
func isAffirmative(ans string) bool {
	switch strings.ToLower(strings.TrimSpace(ans)) {
	case "yes", "y", "ok", "okay", "approve", "approved", "confirm", "confirmed", "go", "proceed", "sure":
		return true
	default:
		return false
	}
}

// askData builds the question_asked payload, including options when offered.
func askData(question string, options []string, auto bool) map[string]any {
	d := map[string]any{"question": question}
	if auto {
		d["auto"] = true
	}
	if len(options) > 0 {
		d["options"] = options
	}
	return d
}

// askManyData builds the question_asked payload for a batch of questions. Each
// entry carries its prompt and (when offered) its own options list.
func askManyData(questions []orchestrator.Question, auto bool) map[string]any {
	qs := make([]map[string]any, 0, len(questions))
	for _, q := range questions {
		qm := map[string]any{"question": q.Prompt}
		if len(q.Options) > 0 {
			qm["options"] = q.Options
		}
		qs = append(qs, qm)
	}
	d := map[string]any{"questions": qs}
	if auto {
		d["auto"] = true
	}
	return d
}

// batchFreeTextMarker is placed in every batch answer slot after the first when
// a plain free-form Answer (SendInput) resolves a pending multi-question ask_user:
// the user's whole reply lands in A1 and the remaining slots point back to it, so
// the model sees the message once, unambiguously, and knows the other questions
// weren't answered individually.
const batchFreeTextMarker = "(the user replied with a single free-form message; see the answer to Q1)"

// Answer delivers a user answer to the pending question, returning true if one
// was pending and accepted. It claims the pending channel under the lock so a
// duplicate or racing answer can't double-deliver.
//
// If a batch (multi-question) ask_user is pending instead of a single question,
// the free-form text is delivered as the answer to the first question and the
// remaining questions get batchFreeTextMarker pointing back to it. This keeps
// scripted / non-TUI clients (e.g. `ycc send`) from having their reply silently
// buffered into the idle queue and lost while the loop is blocked inside AskMany.
func (in *interaction) Answer(text string) bool {
	in.mu.Lock()
	ch := in.waiting
	in.waiting = nil
	in.options = nil
	if ch == nil {
		// No single question pending; fall back to a pending batch, if any.
		// in.mu is released by answerBatchFirstLocked.
		return in.answerBatchFirstLocked(-1, text)
	}
	in.mu.Unlock()
	ch <- text // buffered(1), single sender, single use: never blocks
	return true
}

// answerBatchFirstLocked resolves a pending batch from a single-question style
// answer: idx/text answer the FIRST question (idx resolved against its options
// when in range) and every later slot gets batchFreeTextMarker. For the common
// one-question batch (ask_user called with a one-element `questions` list) this
// is an exact answer. Must be called with in.mu held; it always releases it.
// Returns false when no batch is pending.
func (in *interaction) answerBatchFirstLocked(idx int, text string) bool {
	bch := in.batchWaiting
	qs := in.batchQuestions
	if bch == nil {
		in.mu.Unlock()
		return false
	}
	in.batchWaiting = nil
	in.batchQuestions = nil
	in.mu.Unlock()
	out := make([]string, len(qs))
	for i := range out {
		if i == 0 {
			out[i] = text
			if idx >= 0 && idx < len(qs[0].Options) {
				out[i] = qs[0].Options[idx]
			}
		} else {
			out[i] = batchFreeTextMarker
		}
	}
	bch <- out // buffered(1), single sender, single use: never blocks
	return true
}

// AnswerOption resolves a chosen option for the pending question. If idx is a
// valid index into the pending options, that option's text is delivered;
// otherwise text is delivered as free text. Returns true if a question was
// pending and answered.
//
// If a batch is pending instead (ask_user with a `questions` list — clients such
// as iOS present a one-element batch as a single question and answer it via
// AnswerQuestion), idx/text answer the batch's first question; see
// answerBatchFirstLocked.
func (in *interaction) AnswerOption(idx int, text string) bool {
	in.mu.Lock()
	ch := in.waiting
	opts := in.options
	if ch == nil {
		// in.mu is released by answerBatchFirstLocked.
		return in.answerBatchFirstLocked(idx, text)
	}
	in.waiting = nil
	in.options = nil
	in.mu.Unlock()
	if idx >= 0 && idx < len(opts) {
		text = opts[idx]
	}
	ch <- text
	return true
}

// markAsked records the question_asked seq of the gate it belongs to, if that
// gate is still the pending one.
func (in *interaction) markAsked(ev event.Event, ready chan struct{}, single chan string, batch chan []string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if single != nil && in.waiting == single || batch != nil && in.batchWaiting == batch {
		in.askSeq = int64(ev.Seq)
	}
	close(ready)
}

// askReadyWait bounds how long a guarded answer waits for the gate's
// question_asked seq, which is set right after the event is recorded.
const askReadyWait = 2 * time.Second

// AnswerOptionAt is AnswerOption for a client answering from a copy of the
// question that may be stale: it answers only while the pending gate is the
// ask recorded at askSeq (a single question, or a one-question batch), checked
// and claimed under one lock. matched is false when another gate is pending;
// answered is false when nothing was answered.
func (in *interaction) AnswerOptionAt(askSeq int64, idx int, text string) (answered, matched bool) {
	in.mu.Lock()
	// The client may have read the question_asked event in the moment
	// between its recording and markAsked: wait for the seq rather than
	// refuse a correct answer.
	if (in.waiting != nil || in.batchWaiting != nil) && in.askSeq == 0 && in.askReady != nil {
		ready := in.askReady
		in.mu.Unlock()
		select {
		case <-ready:
		case <-time.After(askReadyWait):
		}
		in.mu.Lock()
	}
	if in.waiting == nil && in.batchWaiting == nil {
		in.mu.Unlock()
		return false, true
	}
	if askSeq <= 0 || in.askSeq != askSeq {
		in.mu.Unlock()
		return false, false
	}
	if ch := in.waiting; ch != nil {
		opts := in.options
		in.waiting = nil
		in.options = nil
		in.mu.Unlock()
		if idx >= 0 && idx < len(opts) {
			text = opts[idx]
		}
		ch <- text
		return true, true
	}
	if len(in.batchQuestions) != 1 {
		in.mu.Unlock()
		return false, false
	}
	// in.mu is released by answerBatchFirstLocked.
	return in.answerBatchFirstLocked(idx, text), true
}

// AnswerAll delivers a batch of user answers to the pending batch question,
// resolving each answer's text by option index against the corresponding
// question's Options (idx in range → that option text; else free text). The
// answers are padded/truncated to the number of pending questions. Returns true
// if a batch was pending and accepted.
func (in *interaction) AnswerAll(ans []answer) bool {
	in.mu.Lock()
	ch := in.batchWaiting
	qs := in.batchQuestions
	if ch == nil {
		in.mu.Unlock()
		return false
	}
	in.batchWaiting = nil
	in.batchQuestions = nil
	in.mu.Unlock()

	out := make([]string, len(qs))
	for i := range qs {
		text := ""
		if i < len(ans) {
			a := ans[i]
			if a.idx >= 0 && a.idx < len(qs[i].Options) {
				text = qs[i].Options[a.idx]
			} else {
				text = a.text
			}
		}
		out[i] = text
	}
	ch <- out
	return true
}

// pending reports whether a question (single or batch) is currently awaiting a
// user answer. Used by the idle reaper so a session blocked on ask_user is never
// reaped as "idle".
func (in *interaction) pending() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.waiting != nil || in.batchWaiting != nil
}

// Assumptions returns the questions auto-answered in unattended execution.
func (in *interaction) Assumptions() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]string(nil), in.assumptions...)
}
