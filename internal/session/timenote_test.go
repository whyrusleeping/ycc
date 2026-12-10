package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/tools"
)

func timeNoteEvents(t *testing.T, s *Session) []event.Event {
	t.Helper()
	var out []event.Event
	for _, ev := range s.log.Snapshot() {
		if ev.Type == event.TimeNote {
			out = append(out, ev)
		}
	}
	return out
}

// A turn that starts long after the coordinator's previous turn ended is told
// the current time once; subagent turns and short gaps do not count, and a
// reopened session does not repeat a note it already gave.
func TestTimeNoteAfterGap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	openAt := func() *Session {
		log, err := event.OpenLog(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { log.Close() })
		s := newStopSession(t)
		s.log, s.emitter = log, event.NewEmitter(log, "coordinator")
		return s
	}
	s := openAt()
	s.emitter.Emit(event.ModelTurn, map[string]any{"text": "first"})
	turnEnd := time.Now()

	if notes, err := s.drainTimeNotes(context.Background(), turnEnd.Add(time.Minute)); err != nil || len(notes) != 0 {
		t.Fatalf("short gap notes = %q, %v", notes, err)
	}
	// A subagent's later turn does not reset the coordinator's gap.
	s.emitter.EmitAs("implementer", event.ModelTurn, map[string]any{"text": "sub"})
	now := turnEnd.Add(47 * time.Minute)
	notes, err := s.drainTimeNotes(context.Background(), now)
	if err != nil || len(notes) != 1 {
		t.Fatalf("gap notes = %q, %v", notes, err)
	}
	if want := "It is now " + now.UTC().Format("2006-01-02 15:04 UTC") + "; 47m"; !strings.Contains(notes[0], want) {
		t.Fatalf("gap note = %q, want %q", notes[0], want)
	}
	evs := timeNoteEvents(t, s)
	if len(evs) != 1 || evs[0].Actor != "system" || str(evs[0].Data, "kind") != "gap" || str(evs[0].Data, "text") != notes[0] {
		t.Fatalf("time_note events = %+v", evs)
	}
	if notes, _ := s.drainTimeNotes(context.Background(), now.Add(time.Minute)); len(notes) != 0 {
		t.Fatalf("second checkpoint in the same gap repeated the note: %q", notes)
	}

	// Reopen: the replayed log already holds the note for this turn.
	s.log.Close()
	re := openAt()
	if notes, _ := re.drainTimeNotes(context.Background(), now.Add(2*time.Hour)); len(notes) != 0 {
		t.Fatalf("reopened session repeated the note: %q", notes)
	}
	re.emitter.Emit(event.ModelTurn, map[string]any{"text": "after reopen"})
	if notes, _ := re.drainTimeNotes(context.Background(), time.Now().Add(6*time.Minute)); len(notes) != 1 {
		t.Fatalf("gap after a new turn = %q, want one note", notes)
	}
}

// A queued deadline note enters at the checkpoint as a tail message, recorded
// so that replay places it where the live loop posted it.
func TestDeadlineNoteCheckpointAndReplay(t *testing.T) {
	s := newStopSession(t)
	loop := &engine.Loop{System: "static system prompt", Emitter: s.emitter}
	loop.Post("opening task")
	s.emitter.Emit(event.ModelTurn, map[string]any{"text": "working"})
	before := append([]string(nil), loop.System)
	prefix := len(loop.History())

	s.queueDeadlineNote("[watch deadline] wrap up")
	msgs, err := s.CheckpointMessages(context.Background())
	if err != nil || len(msgs) != 1 || msgs[0].Text != "[watch deadline] wrap up" {
		t.Fatalf("checkpoint = %+v, %v", msgs, err)
	}
	for _, m := range msgs {
		loop.PostMessage(m)
	}
	if loop.System != before[0] {
		t.Fatalf("system prompt changed: %q", loop.System)
	}
	h := loop.History()
	if len(h) != prefix+1 || h[0].Content != "opening task" || h[len(h)-1].Content != "[watch deadline] wrap up" {
		t.Fatalf("history = %+v", h)
	}
	if evs := timeNoteEvents(t, s); len(evs) != 1 || str(evs[0].Data, "kind") != "watch_deadline" {
		t.Fatalf("time_note events = %+v", evs)
	}
	// Replay places the note exactly where the live loop posted it.
	replayed := engine.ReplayHistory(s.log.Snapshot())
	if last := replayed[len(replayed)-1]; last.Role != "user" || last.Content != "[watch deadline] wrap up" {
		t.Fatalf("replayed tail = %+v", last)
	}
}

// A watch run's context states its active-time limit, and a run nearing the
// limit is warned once at its next checkpoint.
func TestWatchRunDeadlineWarning(t *testing.T) {
	h := newWatchHarness(t)
	h.m.watchTimeout = 1200 * time.Millisecond // warned at 1s
	h.create(WatchDefinition{})
	h.m.tickWatches()
	waitFor(t, func() bool { return h.runs() == 1 })
	s, ctx := h.run(0)
	if !strings.Contains(ctx, "The run may use 1.2s of active time; time parked on ask_user does not count") ||
		!strings.Contains(ctx, "warns you once at 1s") {
		t.Fatalf("run context lacks the limit:\n%s", ctx)
	}
	waitFor(t, func() bool {
		s.timeMu.Lock()
		defer s.timeMu.Unlock()
		return len(s.timing.deadlines) > 0
	})
	msgs, err := s.CheckpointMessages(context.Background())
	if err != nil || len(msgs) != 1 || !strings.Contains(msgs[0].Text, "[watch deadline] This run has used") ||
		!strings.Contains(msgs[0].Text, "1.2s active-time limit") || !strings.Contains(msgs[0].Text, "watch_report") {
		t.Fatalf("checkpoint = %+v, %v", msgs, err)
	}
	// Unanswered, the run is stopped at the limit, without a second warning.
	h.waitIdle()
	if rs := h.reports(); len(rs) == 0 || !strings.Contains(rs[0].Summary, "stopped after 1.2s") {
		t.Fatalf("reports = %+v, want the run stopped at its limit", rs)
	}
	s.timeMu.Lock()
	queued := len(s.timing.deadlines)
	s.timeMu.Unlock()
	if queued != 0 || len(timeNoteEvents(t, s)) != 1 {
		t.Fatalf("warned more than once: queued=%d events=%d", queued, len(timeNoteEvents(t, s)))
	}
}

// A gap note is a tail message: the next request repeats the system prompt and
// every earlier message unchanged, so the provider's prompt-cache prefix stays
// valid. The forked fixture's turns ended long ago, so its first turn gets one.
func TestGapNoteKeepsRequestPrefix(t *testing.T) {
	ws, _ := forkParent(t)
	stub, bodies := writeStub(t, ws)
	m := NewManager(stubRegistry(t, stub.URL), ws)
	t.Cleanup(m.ReclaimAll)
	fork, err := m.ForkSession("", "s_parent", 5)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := m.Reopen("", fork.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.SendInput("edited steer"); err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, sess, 1)
	if err := sess.SendInput("next"); err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, sess, 2)
	reqs := bodies()
	if len(reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(reqs))
	}
	parse := func(body string) []json.RawMessage {
		var req struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		return req.Messages
	}
	first, second := parse(reqs[0]), parse(reqs[1])
	if len(second) <= len(first) {
		t.Fatalf("second request has %d messages, first %d", len(second), len(first))
	}
	for i := range first {
		if string(first[i]) != string(second[i]) {
			t.Fatalf("message %d changed between requests:\n%s\n%s", i, first[i], second[i])
		}
	}
	if !strings.Contains(string(first[len(first)-1]), "[time] It is now ") ||
		strings.Count(reqs[1], "[time] It is now ") != 1 {
		t.Fatalf("want exactly one gap note, at the tail of the first request:\n%s", reqs[1])
	}
}

// A follower reattached to a reopened run keeps the run's counted active time
// and does not repeat a warning its log shows was delivered.
func TestWatchReattachedRunKeepsActiveTimeAndWarning(t *testing.T) {
	h := newWatchHarness(t)
	h.m.watchTimeout = 1200 * time.Millisecond
	h.create(WatchDefinition{})
	s := newStopSession(t)
	s.ID, s.Workspace, s.Mode = "s_reopened", h.ws, watchMode
	s.emitter.EmitAs("system", event.TimeNote, map[string]any{"kind": "watch_deadline", "text": "first warning"})
	h.m.mu.Lock()
	h.m.sessions[s.ID] = s
	h.m.mu.Unlock()
	h.m.watchMu.Lock()
	rec, err := loadWatch(h.ws, "live")
	if err != nil {
		h.m.watchMu.Unlock()
		t.Fatal(err)
	}
	rec.NextDue = h.now.Add(time.Hour)
	rec.Runs = append(rec.Runs, watchRun{SessionID: s.ID, ScheduledFor: h.now, Started: h.now, ActiveMs: 1100})
	h.m.reconcileWatchRuns(h.ws, &rec, h.now)
	err = saveWatch(h.ws, rec)
	h.m.watchMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	h.waitIdle()
	if took := time.Since(start); took > time.Second {
		t.Fatalf("reattached run ran %s more; its earlier 1.1s should count toward the 1.2s limit", took)
	}
	if rs := h.reports(); len(rs) == 0 || !strings.Contains(rs[0].Summary, "stopped after 1.2s") {
		t.Fatalf("reports = %+v, want the run stopped at its limit", rs)
	}
	s.timeMu.Lock()
	queued := len(s.timing.deadlines)
	s.timeMu.Unlock()
	if queued != 0 {
		t.Fatalf("reattached follower queued %d more warnings", queued)
	}
}

// clockSteer drives drainTimeNotes through a real engine loop at scripted
// clock offsets from the previous turn's end, one per checkpoint.
type clockSteer struct {
	s       *Session
	at      time.Time
	offsets []time.Duration
	checks  int
}

func (c *clockSteer) Checkpoint(ctx context.Context) ([]string, error) {
	offset := c.offsets[min(c.checks, len(c.offsets)-1)]
	c.checks++
	return c.s.drainTimeNotes(ctx, c.at.Add(offset))
}

type turnerFunc func(context.Context, gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error)

func (f turnerFunc) TurnCtx(ctx context.Context, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	return f(ctx, opts)
}

// Checkpoints inside a tool-call batch give no gap note: their messages wait
// for the batch to end, so the time would be stale. The between-turn
// checkpoint states the gap as of the next request.
func TestGapNoteWaitsForBatchEnd(t *testing.T) {
	s := newStopSession(t)
	reg := tools.New()
	reg.Add(&gollama.Tool{Name: "probe", Call: func(context.Context, any) (*gollama.ToolResult, error) {
		return &gollama.ToolResult{Content: "ok"}, nil
	}})
	steer := &clockSteer{s: s, at: time.Now(),
		offsets: []time.Duration{0, 6 * time.Minute, 25 * time.Minute, 25 * time.Minute}}
	var last []string
	n := 0
	loop := &engine.Loop{Backend: "openai", Steer: steer, Tools: reg, Emitter: s.emitter,
		Client: turnerFunc(func(_ context.Context, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
			n++
			msg := gollama.Message{Role: "assistant", Content: "done"}
			if n == 1 {
				steer.at = time.Now() // the turn's end, as its model_turn records it
				msg.ToolCalls = []gollama.ToolCall{
					{ID: "c1", Type: "function", Function: gollama.ToolCallFunction{Name: "probe", Arguments: "{}"}},
					{ID: "c2", Type: "function", Function: gollama.ToolCallFunction{Name: "probe", Arguments: "{}"}},
				}
			} else {
				last = nil
				for _, m := range opts.Messages {
					last = append(last, fmt.Sprint(m.Content))
				}
			}
			return &gollama.ResponseMessageGenerate{Choices: []gollama.GenChoice{{Message: msg}}}, nil
		})}
	loop.Post("go")
	if _, err := loop.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(last) == 0 {
		t.Fatalf("requests = %d", n)
	}
	if tail := last[len(last)-1]; !strings.Contains(tail, "; 25m") || strings.Count(strings.Join(last, "\n"), "[time]") != 1 {
		t.Fatalf("second request messages = %q, want one gap note of 25m at the tail", last)
	}
}

// A parked watch run is followed as soon as it is reopened, whether the
// answer RPC reopens it or an ordinary reopen comes first, so its remaining
// active time is enforced before the answer resumes it rather than from the
// scheduler's next tick.
func TestWatchAnswerOnReopenedRunEnforcesRemainingTime(t *testing.T) {
	for _, order := range []string{"answer_reopens", "reopen_first", "answer_during_reopen"} {
		t.Run(order, func(t *testing.T) { testWatchAnswerOnReopenedRun(t, order) })
	}
}

func testWatchAnswerOnReopenedRun(t *testing.T, order string) {
	ws, _ := forkParent(t)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(350 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"finished past the watch deadline"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer stub.Close()
	m := NewManager(stubRegistry(t, stub.URL), ws)
	defer m.ReclaimAll()
	m.watchTimeout, m.watchPoll = 1200*time.Millisecond, 5*time.Millisecond
	if _, err := m.CreateWatch("", WatchDefinition{Name: "review", Brief: "check", Interval: Duration(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	const id = "s_reopen_watch"
	log, err := event.OpenLog(filepath.Join(ws, ".ycc", "sessions", id, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	evs := askUserTail()
	evs[0].Data["mode"] = watchMode
	for _, ev := range evs {
		log.Record(ev.Actor, ev.Type, ev.Data)
	}
	log.Close()
	rec, err := loadWatch(ws, "review")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec.NextDue = now.Add(time.Hour)
	rec.Runs = append(rec.Runs, watchRun{SessionID: id, Started: now.Add(-time.Hour), ScheduledFor: now.Add(-time.Hour), ActiveMs: 1100})
	if err := saveWatch(ws, rec); err != nil {
		t.Fatal(err)
	}
	m.tickWatches() // the parked run is not live: nothing follows it yet
	var s *Session
	switch order {
	case "answer_reopens": // the answer RPC reopens the cold session
	case "reopen_first": // the ordinary ResumeSession RPC, then the answer
		if _, err := m.Reopen("", id); err != nil {
			t.Fatal(err)
		}
	case "answer_during_reopen":
		// Hold reopen just after publication (lease adoption) while the
		// answer reaches the already-live session.
		m.leaseMu.Lock()
		reopened := make(chan error, 1)
		go func() { _, err := m.Reopen("", id); reopened <- err }()
		waitFor(t, func() bool { _, ok := m.Get(id); return ok })
		live, err := m.ReopenForAnswer(id)
		if err == nil {
			err = live.AnswerOption(2, "")
		}
		m.leaseMu.Unlock()
		if openErr := <-reopened; openErr != nil {
			t.Fatal(openErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		s = live
	}
	if s == nil {
		live, err := m.ReopenForAnswer(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := live.AnswerOption(2, ""); err != nil {
			t.Fatal(err)
		}
		s = live
	}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		for _, ev := range s.log.Snapshot() {
			if ev.Type == event.ModelTurn && ev.Data["text"] == "finished past the watch deadline" {
				t.Fatal("the answer resumed the model past the run's remaining 100ms")
			}
			if ev.Type == event.SessionStopped {
				return
			}
		}
	}
	t.Fatal("the reopened run was not stopped at its limit")
}
