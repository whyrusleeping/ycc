package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/notify"
	"github.com/whyrusleeping/ycc/internal/orchestrator"
	"github.com/whyrusleeping/ycc/internal/subpool"
)

// --- pure decision logic (task 0179, spec §9/§20.6) ---

func TestDecideLoopStopsWhenEmpty(t *testing.T) {
	d := decideLoop(loopDecideInput{next: "", loopStarted: true})
	if !d.stop || d.outcome != "loop complete: no ready tasks remain" {
		t.Fatalf("expected empty-backlog completion, got %+v", d)
	}
}

func TestDecideLoopStopsOnSessionBreach(t *testing.T) {
	d := decideLoop(loopDecideInput{next: "0002", loopStarted: true, prevBreach: true})
	if !d.stop || d.outcome != "loop stopped: session budget reached" {
		t.Fatalf("expected session-breach stop, got %+v", d)
	}
}

func TestDecideLoopStopsAtTokenCap(t *testing.T) {
	d := decideLoop(loopDecideInput{
		next: "0002", loopStarted: true,
		cumTokens: 12000, loopTokens: 10000,
	})
	if !d.stop {
		t.Fatalf("expected token-cap stop, got %+v", d)
	}
	if want := "loop stopped: budget reached (12.0k tokens, cap 10.0k)"; d.outcome != want {
		t.Fatalf("outcome = %q, want %q", d.outcome, want)
	}
}

func TestDecideLoopStopsAtCostCap(t *testing.T) {
	d := decideLoop(loopDecideInput{
		next: "0002", loopStarted: true,
		cumCost: 5.5, loopCost: 5.0,
	})
	if !d.stop {
		t.Fatalf("expected cost-cap stop, got %+v", d)
	}
	if want := "loop stopped: budget reached ($5.50, cap $5.00)"; d.outcome != want {
		t.Fatalf("outcome = %q, want %q", d.outcome, want)
	}
}

func TestDecideLoopNoCapContinues(t *testing.T) {
	d := decideLoop(loopDecideInput{
		next: "0002", loopStarted: true,
		cumTokens: 999999, cumCost: 999, // caps are 0 (unlimited)
	})
	if d.stop {
		t.Fatalf("expected unlimited caps to continue, got %+v", d)
	}
}

func TestDecideLoopFirstIterationSkipsGuards(t *testing.T) {
	// loopStarted=false: no prior session, so breach / cap guards must not trip.
	d := decideLoop(loopDecideInput{next: "0001", loopStarted: false, prevBreach: true, cumTokens: 1e6, loopTokens: 1})
	if d.stop {
		t.Fatalf("expected first iteration to continue, got %+v", d)
	}
}

// --- pure helpers ---

func TestTopReadyTaskDaemon(t *testing.T) {
	tasks := []*docs.Task{
		{ID: "0001", Status: docs.StatusDone, Priority: 1},
		{ID: "0002", Status: docs.StatusTodo, Priority: 3},
		{ID: "0003", Status: docs.StatusTodo, Priority: 2},
		{ID: "0004", Status: docs.StatusInProgress, Priority: 2},
		{ID: "0005", Status: docs.StatusBlocked, Priority: 1},
		{ID: "0006", Status: docs.StatusTodo, Priority: 2, DependsOn: []string{"0007"}},
		{ID: "0007", Status: docs.StatusTodo, Priority: 5},
	}
	// Highest priority ready task is 0003 (prio 2, ties break by id vs 0004).
	if got := topReadyTask(tasks); got != "0003" {
		t.Fatalf("topReadyTask = %q, want 0003", got)
	}
}

func TestTopReadyTaskAllBlocked(t *testing.T) {
	tasks := []*docs.Task{
		{ID: "0001", Status: docs.StatusBlocked, Priority: 1},
		{ID: "0002", Status: docs.StatusProposed, Priority: 1},
		{ID: "0003", Status: docs.StatusInReview, Priority: 1},
		{ID: "0004", Status: docs.StatusTodo, Priority: 1, DependsOn: []string{"9999"}},
	}
	if got := topReadyTask(tasks); got != "" {
		t.Fatalf("topReadyTask = %q, want no actionable task", got)
	}
}

func TestLoopSessionFailureUsesLastStructuredError(t *testing.T) {
	events := []event.Event{
		{Type: event.SessionError, Data: map[string]any{"kind": "auth", "retryable": false}},
		{Type: event.ModelTurn},
		{Type: event.SessionError, Data: map[string]any{"kind": "rate_limit", "retryable": true}},
	}
	kind, retryable := loopSessionFailure(events)
	if kind != "rate_limit" || !retryable {
		t.Fatalf("failure = %q/%v", kind, retryable)
	}
	kind, retryable = loopSessionFailure([]event.Event{{Type: event.SessionError}})
	if kind != "unknown" || retryable {
		t.Fatalf("missing fields failure = %q/%v", kind, retryable)
	}
}

// A session that ended because every subscription account is capped or
// cooling down is a provider wait, not a loop failure: the loop waits until
// the earliest reset the pool reported.
func TestLoopWaitsForSubscriptionPoolReset(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	events := []event.Event{{Type: event.SessionError, Data: map[string]any{
		"kind": "rate_limit", "code": "subscription_pool_exhausted", "retryable": false,
		"retry_after_ms": int64(3 * time.Hour / time.Millisecond), "retry_at": now.Add(3 * time.Hour).Format(time.RFC3339),
	}}}
	var rec loopSessRec
	rec.errKind, _, _, rec.errRetryable, rec.errRetryAfter = loopSessionFailureDetails(events, now)
	if !rec.errRetryable || rec.errRetryAfter != 3*time.Hour+loopRetrySlack {
		t.Fatalf("failure retryable=%v retryAfter=%v", rec.errRetryable, rec.errRetryAfter)
	}
	var pace loopPacing
	if outcome, delay := pace.settled(rec, false, nil); outcome != "" || delay != rec.errRetryAfter {
		t.Fatalf("settled = %q, delay %v; want a wait until the reset", outcome, delay)
	}
	// The wait never exceeds the loop's remaining provider patience.
	pace.outageWait = workLoopProviderPatience - time.Hour
	if _, delay := pace.settled(rec, false, nil); delay != time.Hour {
		t.Fatalf("delay = %v, want the remaining hour of patience", delay)
	}
}

// The coordinator's account is acquired as a session starts, so an exhausted
// pool refuses the start itself; the loop then waits for the earliest reset
// rather than stopping. A pool of failed logins still stops it.
func TestLoopWaitsWhenSessionStartFindsPoolExhausted(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour)
	startErr := error(&subpool.PoolExhaustedError{Provider: "anthropic", Total: 2, InCooldown: 2, EarliestReset: reset})
	wl := &workLoop{startSession: func(Config) (*Session, error) {
		return nil, fmt.Errorf("build coordinator backend: %w", startErr)
	}}
	want := time.Until(reset) + loopRetrySlack
	rec, _, err := wl.realRunSession(context.Background())
	if err != nil || !rec.errRetryable || rec.errKind != "rate_limit" {
		t.Fatalf("record = %+v, err = %v; want a retryable rate limit", rec, err)
	}
	if rec.errRetryAfter > want || rec.errRetryAfter < want-time.Minute {
		t.Fatalf("retry after = %v, want about %v", rec.errRetryAfter, want)
	}
	var pace loopPacing
	if outcome, delay := pace.settled(rec, false, nil); outcome != "" || delay != rec.errRetryAfter {
		t.Fatalf("settled = %q, delay %v; want a wait until the reset", outcome, delay)
	}

	startErr = &subpool.PoolExhaustedError{Provider: "anthropic", Total: 1, AuthFailed: 1}
	if _, _, err := wl.realRunSession(context.Background()); err == nil {
		t.Fatal("an exhausted pool of failed logins did not stop the loop")
	}
}

// --- digest roll-up + classification + pricing + blocked reason ---

func TestBuildLoopDigest(t *testing.T) {
	wl := &workLoop{
		baseline: map[string]docs.Status{"0001": docs.StatusTodo, "0002": docs.StatusTodo},
		sessions: []loopSessRec{
			{
				id: "s1", focus: "0001", tokens: 1000, cost: 0.10, priceStatus: "priced",
				commits:  []loopCommit{{task: "0001", sha: "abcdef1234567", message: "do it"}},
				verdicts: []string{"approve", "approve"},
			},
			{id: "s2", focus: "0002", tokens: 500, cost: 0, priceStatus: "unpriced"},
		},
	}
	final := []*docs.Task{
		{ID: "0001", Title: "First", Status: docs.StatusDone},
		{ID: "0002", Title: "Second", Status: docs.StatusBlocked, Body: "## Work log\n- started\n- blocked: needs the staging DB password"},
		{ID: "0003", Title: "Follow-up", Status: docs.StatusTodo},
		{ID: "0004", Title: "Review me", Status: docs.StatusInReview},
	}
	// 0004 must be in baseline (not created) to classify as in_review.
	wl.baseline["0004"] = docs.StatusInProgress

	wl.buildDigestLocked(final)

	if len(wl.completed) != 1 || wl.completed[0].ID != "0001" {
		t.Fatalf("completed = %+v", wl.completed)
	}
	c := wl.completed[0]
	if c.SHA != "abcdef1234567" || c.VerdictTally != "approve×2" || c.Tokens != 1000 || c.Cost != 0.10 || c.PriceStatus != "priced" {
		t.Fatalf("completed row wrong: %+v", c)
	}
	if len(wl.blocked) != 1 || wl.blocked[0].ID != "0002" {
		t.Fatalf("blocked = %+v", wl.blocked)
	}
	if wl.blocked[0].Reason != "blocked: needs the staging DB password" {
		t.Fatalf("blocked reason = %q", wl.blocked[0].Reason)
	}
	if len(wl.created) != 1 || wl.created[0].ID != "0003" {
		t.Fatalf("created = %+v", wl.created)
	}
	if len(wl.inReview) != 1 || wl.inReview[0].ID != "0004" {
		t.Fatalf("in_review = %+v", wl.inReview)
	}
}

func TestBuildLoopDigestExcludesUntouchedBaselineStates(t *testing.T) {
	wl := &workLoop{
		baseline: map[string]docs.Status{
			"0001": docs.StatusBlocked,
			"0002": docs.StatusInReview,
			"0003": docs.StatusInReview,
			"0004": docs.StatusTodo,
			"0005": docs.StatusTodo,
			"0006": docs.StatusBlocked,
		},
		sessions: []loopSessRec{{
			id: "s1", focus: "0003", priceStatus: "unpriced",
			commits: []loopCommit{{task: "0006", sha: "abcdef"}},
		}},
	}
	final := []*docs.Task{
		{ID: "0001", Status: docs.StatusBlocked},
		{ID: "0002", Status: docs.StatusInReview},
		{ID: "0003", Status: docs.StatusInReview},
		{ID: "0004", Status: docs.StatusBlocked},
		{ID: "0005", Status: docs.StatusInReview},
		{ID: "0006", Status: docs.StatusBlocked},
	}

	wl.buildDigestLocked(final)

	if len(wl.blocked) != 2 || wl.blocked[0].ID != "0004" || wl.blocked[1].ID != "0006" {
		t.Fatalf("blocked = %+v, want changed 0004 and commit-touched 0006", wl.blocked)
	}
	if len(wl.inReview) != 2 || wl.inReview[0].ID != "0003" || wl.inReview[1].ID != "0005" {
		t.Fatalf("in review = %+v, want focus-touched 0003 and changed 0005", wl.inReview)
	}
}

func TestMergeCostStatus(t *testing.T) {
	cases := []struct{ a, b, want string }{
		{"", "priced", "priced"},
		{"priced", "", "priced"},
		{"priced", "priced", "priced"},
		{"priced", "unpriced", "partial"},
	}
	for _, c := range cases {
		if got := mergeCostStatus(c.a, c.b); got != c.want {
			t.Fatalf("mergeCostStatus(%q,%q) = %q, want %q", c.a, c.b, got, c.want)
		}
	}
}

// --- end-to-end drive via the injectable runSession seam ---

// loopTestManager builds a manager with a real backlog dir and a notifier sink,
// plus a runSession seam factory that mutates the backlog to advance the loop.
func loopTestManager(t *testing.T, runSession func(wl *workLoop) func(context.Context) (loopSessRec, bool, error)) (*Manager, *notifySink, string) {
	t.Helper()
	sink := newNotifySink(t)
	reg := config.NewRegistry(&config.Config{
		Models: map[string]config.Model{"c": {Backend: "ollama", Model: "m"}},
		Roles:  config.Roles{Coordinator: "c", Implementer: "c", Reviewers: []string{"c"}},
	})
	m := NewManager(reg, "")
	m.SetNotifier(notify.New(config.Notify{URL: sink.URL}, nil))
	m.newRunSession = runSession

	ws := t.TempDir()
	if _, err := m.AddProject(ws, "demo"); err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	return m, sink, ws
}

func waitLoopFinished(t *testing.T, m *Manager, project string) *WorkLoop {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		wl, err := m.GetWorkLoop(project)
		if err != nil {
			t.Fatalf("GetWorkLoop: %v", err)
		}
		if wl != nil && wl.State == "finished" {
			return wl
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("loop did not finish within deadline")
	return nil
}

func TestRealRunSessionTerminalLifecycle(t *testing.T) {
	tests := []struct {
		name        string
		act         func(*Manager, *Session, context.CancelFunc)
		wantErr     string
		wantErrKind string
	}{
		{
			name: "idle",
			act: func(_ *Manager, s *Session, _ context.CancelFunc) {
				s.emitter.Emit(event.SessionIdle, map[string]any{"report": "done"})
				s.setStatus(event.StatusIdle)
			},
		},
		{
			name: "error",
			act: func(_ *Manager, s *Session, _ context.CancelFunc) {
				s.emitter.Emit(event.SessionError, map[string]any{"kind": "auth", "retryable": false})
				s.setStatus(event.StatusError)
			},
			wantErrKind: "auth",
		},
		{
			name: "hard stop",
			act: func(m *Manager, s *Session, _ context.CancelFunc) {
				if err := m.Stop(s.ID); err != nil {
					t.Errorf("Stop: %v", err)
				}
			},
			wantErr: "work session controlled-hard-stop",
		},
		{
			name: "reclaimed",
			act: func(m *Manager, s *Session, _ context.CancelFunc) {
				m.reclaimIfCurrent(s)
			},
			wantErr: "disappeared or was reclaimed",
		},
		{
			name: "canceled",
			act: func(_ *Manager, _ *Session, cancel context.CancelFunc) {
				cancel()
			},
			wantErr: "interrupted: context canceled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewManager(testRegistry(), "")
			defer m.ReclaimAll()
			ws := t.TempDir()
			s := newStopSession(t)
			s.ID = "controlled-" + strings.ReplaceAll(tt.name, " ", "-")
			s.Workspace = ws
			started := make(chan struct{})
			wl := &workLoop{
				m: m, loopID: "loop-controlled", project: "demo", workspace: ws,
				state: "running", startedAt: time.Now(), baseline: map[string]docs.Status{},
				startSession: func(Config) (*Session, error) {
					m.mu.Lock()
					m.sessions[s.ID] = s
					m.mu.Unlock()
					close(started)
					return s, nil
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type result struct {
				rec loopSessRec
				err error
			}
			done := make(chan result, 1)
			go func() {
				rec, _, err := wl.realRunSession(ctx)
				done <- result{rec: rec, err: err}
			}()
			<-started
			tt.act(m, s, cancel)

			var got result
			select {
			case got = <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("realRunSession did not return")
			}
			if tt.wantErr == "" && got.err != nil {
				t.Fatalf("realRunSession error = %v", got.err)
			}
			if tt.wantErr != "" && (got.err == nil || !strings.Contains(got.err.Error(), tt.wantErr)) {
				t.Fatalf("realRunSession error = %v, want substring %q", got.err, tt.wantErr)
			}
			if got.rec.id != s.ID || got.rec.errKind != tt.wantErrKind {
				t.Fatalf("record = %+v, want id %q and error kind %q", got.rec, s.ID, tt.wantErrKind)
			}
			if current := wl.snapshot().CurrentSessionID; current != "" {
				t.Fatalf("current session = %q after runner returned", current)
			}
			if _, ok := m.Get(s.ID); ok {
				t.Fatal("session remained live after runner returned")
			}
			persisted, ok := readPersistedWorkLoop(ws)
			if !ok || persisted.CurrentSessionID != "" {
				t.Fatalf("persisted loop = %+v, present %v", persisted, ok)
			}
		})
	}
}

func TestRealRunSessionTerminalRemovalPreservesSameIDReplacement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(*Manager, *Session) error
	}{
		{
			name: "hard stop after idle",
			remove: func(m *Manager, s *Session) error {
				return m.Stop(s.ID)
			},
		},
		{
			name: "reclaim after idle",
			remove: func(m *Manager, s *Session) error {
				m.reclaimIfCurrent(s)
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(testRegistry(), "")
			defer m.ReclaimAll()
			ws := t.TempDir()
			original := newStopSession(t)
			original.ID = "reopened-session"
			original.Workspace = ws
			replacement := newStopSession(t)
			replacement.ID = original.ID
			replacement.Workspace = ws
			startEntered := make(chan struct{})
			releaseStart := make(chan struct{})
			wl := &workLoop{
				m: m, loopID: "loop-reopen-race", project: "demo", workspace: ws,
				state: "running", startedAt: time.Now(), baseline: map[string]docs.Status{},
				startSession: func(Config) (*Session, error) {
					m.mu.Lock()
					m.sessions[original.ID] = original
					m.mu.Unlock()
					close(startEntered)
					<-releaseStart
					return original, nil
				},
			}

			type result struct {
				rec loopSessRec
				err error
			}
			done := make(chan result, 1)
			go func() {
				rec, _, err := wl.realRunSession(context.Background())
				done <- result{rec: rec, err: err}
			}()
			<-startEntered

			// The old implementation could observe this terminal status, then let
			// Stop/reclaim remove the session and finally reclaim a reopened session
			// by id during delayed cleanup. Hold startSession so that ordering is
			// deterministic rather than relying on the runner's polling ticker.
			original.emitter.Emit(event.SessionIdle, map[string]any{"report": "done"})
			original.setStatus(event.StatusIdle)
			if err := tc.remove(m, original); err != nil {
				t.Fatal(err)
			}
			m.mu.Lock()
			m.sessions[replacement.ID] = replacement
			m.mu.Unlock()
			close(releaseStart)

			select {
			case got := <-done:
				if got.err == nil || !strings.Contains(got.err.Error(), "disappeared or was reclaimed") {
					t.Fatalf("realRunSession error = %v", got.err)
				}
				if got.rec.id != original.ID {
					t.Fatalf("record id = %q, want %q", got.rec.id, original.ID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("realRunSession did not return")
			}
			if live, ok := m.Get(replacement.ID); !ok || live != replacement {
				t.Fatalf("same-id replacement was removed: live=%p ok=%v, want %p", live, ok, replacement)
			}
			select {
			case <-replacement.ctx.Done():
				t.Fatal("same-id replacement was canceled")
			default:
			}
			if current := wl.snapshot().CurrentSessionID; current != "" {
				t.Fatalf("current session = %q after runner returned", current)
			}
		})
	}
}

// An unattended batch session that finished its turn while delegated background
// work can still resume it is NOT terminal: reclaiming there would kill the jobs
// the coordinator is waiting for. The hold covers the gap between a job
// finishing and its report being claimed by the wake.
func TestRealRunSessionWaitsForBackgroundJobContinuation(t *testing.T) {
	m := NewManager(testRegistry(), "")
	defer m.ReclaimAll()
	ws := t.TempDir()
	s := newStopSession(t)
	s.ID = "awaiting-jobs"
	s.Workspace = ws
	jr := jobs.NewRegistry()
	defer jr.KillAll()
	s.deps = &orchestrator.Deps{Jobs: jr, Emitter: s.emitter}
	job := jr.Start("agent", "background implementer", "coordinator")
	s.emitter.Emit(event.SessionIdle, map[string]any{"report": "spawned work, waiting"})
	s.setIdle(true)

	started := make(chan struct{})
	wl := &workLoop{
		m: m, loopID: "loop-awaiting", project: "demo", workspace: ws,
		state: "running", startedAt: time.Now(), baseline: map[string]docs.Status{},
		startSession: func(Config) (*Session, error) {
			m.mu.Lock()
			m.sessions[s.ID] = s
			m.mu.Unlock()
			close(started)
			return s, nil
		},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := wl.realRunSession(context.Background())
		done <- err
	}()
	<-started

	select {
	case err := <-done:
		t.Fatalf("runner treated an idle session with a live job as finished (err %v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	if _, ok := m.Get(s.ID); !ok {
		t.Fatal("session was reclaimed while its background job was live")
	}

	// Finished but not yet claimed: the wake still owes this report.
	job.Finish(jobs.Done, "IMPLEMENTER REPORT: done")
	select {
	case err := <-done:
		t.Fatalf("runner reclaimed the session in the finished-to-wake gap (err %v)", err)
	case <-time.After(500 * time.Millisecond):
	}

	// The wake claims the report; once nothing is outstanding the batch ends.
	if reports := jr.DrainFinished("coordinator"); len(reports) != 1 {
		t.Fatalf("claimable reports = %d, want 1", len(reports))
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("realRunSession error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runner did not finish after the continuation was accounted")
	}
	if _, ok := m.Get(s.ID); ok {
		t.Fatal("session remained live after the runner returned")
	}
}

// A blocked final report is never woken by job completion, so the batch must not
// wait on delegated work that will never be delivered to it.
func TestRealRunSessionBlockedIdleDoesNotWaitForJobs(t *testing.T) {
	m := NewManager(testRegistry(), "")
	defer m.ReclaimAll()
	ws := t.TempDir()
	s := newStopSession(t)
	s.ID = "blocked-with-jobs"
	s.Workspace = ws
	jr := jobs.NewRegistry()
	defer jr.KillAll()
	s.deps = &orchestrator.Deps{Jobs: jr, Emitter: s.emitter}
	jr.Start("bash", "watcher", "coordinator")
	s.emitter.Emit(event.SessionIdle, map[string]any{"report": "need a decision", "blocked": true})
	s.setIdle(false)

	started := make(chan struct{})
	wl := &workLoop{
		m: m, loopID: "loop-blocked", project: "demo", workspace: ws,
		state: "running", startedAt: time.Now(), baseline: map[string]docs.Status{},
		startSession: func(Config) (*Session, error) {
			m.mu.Lock()
			m.sessions[s.ID] = s
			m.mu.Unlock()
			close(started)
			return s, nil
		},
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := wl.realRunSession(context.Background())
		done <- err
	}()
	<-started
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("realRunSession error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked session was held by an unwakeable background job")
	}
}

func controlledRealWorkLoop(t *testing.T) (*Manager, string, *Session, <-chan struct{}) {
	t.Helper()
	s := newStopSession(t)
	s.ID = "controlled-loop-session"
	started := make(chan struct{})
	var m *Manager
	factory := func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
		wl.startSession = func(Config) (*Session, error) {
			m.mu.Lock()
			m.sessions[s.ID] = s
			m.mu.Unlock()
			close(started)
			return s, nil
		}
		return wl.realRunSession
	}
	var ws string
	m, _, ws = loopTestManager(t, factory)
	s.Workspace = ws
	if _, err := docs.NewStore(ws).Create("controlled task", "", 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	return m, ws, s, started
}

func TestHardStoppedRealSessionTerminatesWorkLoop(t *testing.T) {
	m, _, s, started := controlledRealWorkLoop(t)
	defer m.ReclaimAll()
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := m.Stop(s.ID); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	if final.SessionsRun != 1 || final.CurrentSessionID != "" || !strings.Contains(final.Outcome, "work session "+s.ID) {
		t.Fatalf("finished loop = %+v", final)
	}
}

func TestGracefulStopWorkLoopLetsRealCurrentSessionFinish(t *testing.T) {
	m, _, s, started := controlledRealWorkLoop(t)
	defer m.ReclaimAll()
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	<-started
	stopping, err := m.StopWorkLoop("demo")
	if err != nil || stopping.State != "stopping" {
		t.Fatalf("StopWorkLoop = %+v, %v", stopping, err)
	}
	if s.Status() != event.StatusRunning {
		t.Fatalf("graceful stop changed session status to %q", s.Status())
	}
	s.emitter.Emit(event.SessionIdle, map[string]any{"report": "finished after stop request"})
	s.setStatus(event.StatusIdle)
	final := waitLoopFinished(t, m, "demo")
	if final.Outcome != "loop stopped: requested" || final.SessionsRun != 1 || final.CurrentSessionID != "" {
		t.Fatalf("finished loop = %+v", final)
	}
}

func TestReclaimAllReleasesProviderRetryWait(t *testing.T) {
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			return loopSessRec{id: "failed", errKind: "network", errRetryable: true}, false, nil
		}
	}
	m, _, ws := loopTestManager(t, factory)
	if _, err := docs.NewStore(ws).Create("provider outage", "", 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		current, err := m.GetWorkLoop("demo")
		if err != nil {
			t.Fatal(err)
		}
		if current.State == "waiting" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("loop did not enter provider retry wait")
		}
		time.Sleep(time.Millisecond)
	}
	done := make(chan struct{})
	go func() {
		m.ReclaimAll()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ReclaimAll did not release the provider retry waiter")
	}
	final, err := m.GetWorkLoop("demo")
	if err != nil {
		t.Fatal(err)
	}
	if final.State != "finished" || final.Outcome != "loop interrupted: daemon shutting down" {
		t.Fatalf("finished loop = %+v", final)
	}
}

func TestReclaimAllCancelsAndJoinsRealWorkLoop(t *testing.T) {
	m, ws, _, started := controlledRealWorkLoop(t)
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	<-started
	done := make(chan struct{})
	go func() {
		m.ReclaimAll()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ReclaimAll did not release the work-loop waiter")
	}
	final, err := m.GetWorkLoop("demo")
	if err != nil {
		t.Fatal(err)
	}
	if final.State != "finished" || final.CurrentSessionID != "" || !strings.Contains(final.Outcome, "interrupted: context canceled") {
		t.Fatalf("finished loop = %+v", final)
	}
	persisted, ok := readPersistedWorkLoop(ws)
	if !ok || persisted.State != "finished" || persisted.CurrentSessionID != "" || persisted.Outcome != final.Outcome {
		t.Fatalf("persisted loop = %+v, present %v", persisted, ok)
	}
}

func TestWorkLoopStartupFailureNotifiesWithoutSession(t *testing.T) {
	const reason = "build coordinator backend: Refresh token expired; re-run ycc login anthropic"
	m, sink, ws := loopTestManager(t, func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
		// Exercise the real runner's pre-session error path, not a session_error.
		wl.startSession = func(Config) (*Session, error) { return nil, fmt.Errorf("%s", reason) }
		return wl.realRunSession
	})
	if _, err := docs.NewStore(ws).Create("ready task", "", 3, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	// Finished state is published before notification; join the driver before Flush.
	m.loopWG.Wait()
	m.notifier.Flush()
	if final.SessionsRun != 0 || final.CurrentSessionID != "" || final.Outcome != "loop stopped: "+reason {
		t.Fatalf("unexpected snapshot: %+v", final)
	}
	persisted, ok := readPersistedWorkLoop(ws)
	if !ok || persisted.Outcome != final.Outcome {
		t.Fatalf("missing persisted reason: %+v", persisted)
	}
	recs := sink.all()
	if len(recs) != 1 || recs[0].tags != notify.KindError || !strings.Contains(recs[0].body, reason) {
		t.Fatalf("expected startup error notification, got %+v", recs)
	}
}

func TestWorkLoopEmptyBacklogDoesNotNotifyError(t *testing.T) {
	m, sink, _ := loopTestManager(t, func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			t.Error("empty backlog must not start a session")
			return loopSessRec{}, false, nil
		}
	})
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	m.loopWG.Wait()
	m.notifier.Flush()
	if final.Outcome != "loop complete: no ready tasks remain" || len(sink.all()) != 0 {
		t.Fatalf("empty backlog reported failure: %+v, notifications %+v", final, sink.all())
	}
}

func TestWorkLoopOnlyDeferredTasks(t *testing.T) {
	m, _, ws := loopTestManager(t, func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			return loopSessRec{}, false, fmt.Errorf("unexpected start")
		}
	})
	defer m.ReclaimAll()
	store := docs.NewStore(ws)
	due := time.Now().UTC().Add(48 * time.Hour)
	for _, when := range []time.Time{due.Add(time.Hour), due} {
		if _, err := store.CreateScheduled("observe", "", 3, nil, nil, docs.StatusTodo, when); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	s := waitLoopFinished(t, m, "demo")
	if s.SessionsRun != 0 || !strings.Contains(s.Outcome, "deferred tasks: 0001, 0002; earliest not_before: "+due.Format(time.RFC3339Nano)) {
		t.Fatalf("deferred-only loop: %+v", s)
	}
}

func TestWorkLoopDrainsBacklogAndPushesDigest(t *testing.T) {
	// The fake session runner marks the top-ready task done on each call and
	// returns a canned per-session record, so the loop drains the backlog and then
	// stops with "no ready tasks remain".
	var m *Manager
	var ws string
	var createdSide bool
	factory := func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(ctx context.Context) (loopSessRec, bool, error) {
			store := docs.NewStore(ws)
			tasks, _ := store.List()
			id := topReadyTask(tasks)
			if id == "" {
				return loopSessRec{}, false, nil
			}
			_, _ = store.Update(id, func(tk *docs.Task) { tk.Status = docs.StatusDone })
			if !createdSide {
				// The first session also creates a task it finishes and one left open.
				createdSide = true
				side, _ := store.Create("side", "", 3, nil, nil)
				_, _ = store.Update(side.ID, func(tk *docs.Task) { tk.Status = docs.StatusDone })
				_, _ = store.CreateWithStatus("later", "", 3, nil, nil, docs.StatusProposed)
			}
			return loopSessRec{id: "sess_" + id, focus: id, updated: []string{id}, tokens: 100, cost: 0.01, priceStatus: "priced"}, false, nil
		}
	}
	var sink *notifySink
	m, sink, ws = loopTestManager(t, factory)

	store := docs.NewStore(ws)
	for _, title := range []string{"one", "two"} {
		if _, err := store.Create(title, "", 3, nil, nil); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}

	wl, err := m.StartWorkLoop("demo")
	if err != nil {
		t.Fatalf("StartWorkLoop: %v", err)
	}
	if wl.State != "running" {
		t.Fatalf("initial state = %q, want running", wl.State)
	}

	final := waitLoopFinished(t, m, "demo")
	if final.Outcome != "loop complete: no ready tasks remain" {
		t.Fatalf("outcome = %q", final.Outcome)
	}
	if final.SessionsRun != 2 {
		t.Fatalf("sessions run = %d, want 2", final.SessionsRun)
	}
	if len(final.Completed) != 2 {
		t.Fatalf("completed = %d, want 2", len(final.Completed))
	}
	if final.TotalTokens != 200 {
		t.Fatalf("total tokens = %d, want 200", final.TotalTokens)
	}

	// The completion digest is pushed via the daemon notifier (digest kind).
	// Finished state is published before notification; join the driver first.
	m.loopWG.Wait()
	m.notifier.Flush()
	var digestPush *notifyRec
	for _, r := range sink.all() {
		if r.tags == notify.KindDigest {
			rr := r
			digestPush = &rr
		}
	}
	if digestPush == nil {
		t.Fatalf("expected a digest notification, got %+v", sink.all())
	}
	if len(final.Created) != 2 {
		t.Fatalf("created = %+v, want side and later", final.Created)
	}
	// The created task that reached done counts as completed.
	if want := "work loop finished: 3 completed, 0 blocked, 0 in review"; !strings.Contains(digestPush.body, want) {
		t.Fatalf("digest body = %q, want to contain %q", digestPush.body, want)
	}
}

func TestWorkLoopPublishesIncrementalDigest(t *testing.T) {
	type observation struct {
		loop *WorkLoop
		err  error
	}
	observed := make(chan observation, 1)
	var m *Manager
	var ws string
	calls := 0
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			calls++
			if calls == 2 {
				loop, err := m.GetWorkLoop("demo")
				observed <- observation{loop: loop, err: err}
			}
			store := docs.NewStore(ws)
			tasks, err := store.List()
			if err != nil {
				return loopSessRec{}, false, err
			}
			id := topReadyTask(tasks)
			_, err = store.Update(id, func(task *docs.Task) { task.Status = docs.StatusDone })
			return loopSessRec{id: fmt.Sprintf("session-%d", calls), focus: id, updated: []string{id}, priceStatus: "unpriced"}, false, err
		}
	}
	m, _, ws = loopTestManager(t, factory)
	store := docs.NewStore(ws)
	first, err := store.Create("first task", "", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("second task", "", 2, nil, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	if final.SessionsRun != 2 {
		t.Fatalf("sessions run = %d, want 2", final.SessionsRun)
	}

	select {
	case got := <-observed:
		if got.err != nil {
			t.Fatalf("mid-loop GetWorkLoop: %v", got.err)
		}
		if got.loop == nil || got.loop.State != "running" {
			t.Fatalf("mid-loop snapshot = %+v, want running", got.loop)
		}
		if len(got.loop.Completed) != 1 || got.loop.Completed[0].ID != first.ID || got.loop.Completed[0].Title != first.Title {
			t.Fatalf("mid-loop completed = %+v, want first task %+v", got.loop.Completed, first)
		}
	case <-time.After(time.Second):
		t.Fatal("second session did not observe a mid-loop snapshot")
	}
}

func TestWorkLoopUnchangedSessions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcome  string
		sessions int
	}{
		{"complete", "loop complete: no ready tasks remain", 4},
		{"tokens", "loop stopped: budget reached (100 tokens, cap 100)", 2},
		{"cost", "loop stopped: budget reached ($1.00, cap $1.00)", 2},
		{"session budget", "loop stopped: session budget reached", 2},
		{"stop", "loop stopped: requested", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m *Manager
			var store *docs.Store
			var id string
			calls := 0
			factory := func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
				if tc.name == "tokens" {
					wl.loopTokens = 100
				}
				if tc.name == "cost" {
					wl.loopCost = 1
				}
				return func(context.Context) (loopSessRec, bool, error) {
					calls++
					// Three sessions return the task to todo after recording evidence.
					// The fourth completes it. Metadata equality is not a retry limit.
					_, err := store.Update(id, func(task *docs.Task) {
						task.Body += fmt.Sprintf("\n- experiment %d", calls)
						if calls >= 4 {
							task.Status = docs.StatusDone
						}
					})
					if tc.name == "stop" && calls == 2 {
						_, err = m.StopWorkLoop("demo")
					}
					return loopSessRec{id: fmt.Sprintf("s%d", calls), focus: id, updated: []string{id},
							tokens: 50, cost: 0.5, priceStatus: "priced"},
						tc.name == "session budget" && calls == 2, err
				}
			}
			var ws string
			m, _, ws = loopTestManager(t, factory)
			store = docs.NewStore(ws)
			task, err := store.Create("unfinished criteria", "## Work log", 3, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			id = task.ID
			if _, err := m.StartWorkLoop("demo"); err != nil {
				t.Fatal(err)
			}
			final := waitLoopFinished(t, m, "demo")
			if final.Outcome != tc.outcome || final.SessionsRun != tc.sessions {
				t.Fatalf("final = %+v, want %q after %d sessions", final, tc.outcome, tc.sessions)
			}
			if final.TotalTokens != int64(tc.sessions*50) || final.TotalCost != float64(tc.sessions)*0.5 {
				t.Fatalf("usage lost across unchanged sessions: %+v", final)
			}
			task, err = store.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			want := docs.StatusTodo
			if tc.name == "complete" {
				want = docs.StatusDone
			}
			if task.Status != want {
				t.Fatalf("status = %s, want %s", task.Status, want)
			}
		})
	}
}

// A ready task that another live session is actively working on is not loop
// work: starting sessions for it only produces sessions that decline to collide.
// Once that session is idle between turns, its in_progress task is ordinary
// continuation work again.
func TestWorkLoopSkipsTaskHeldByActiveSession(t *testing.T) {
	calls := 0
	var store *docs.Store
	factory := func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			calls++
			tasks, _ := store.List()
			id := topReadyTask(tasks)
			_, err := store.Update(id, func(tk *docs.Task) { tk.Status = docs.StatusDone })
			return loopSessRec{id: fmt.Sprintf("s%d", calls), focus: id, updated: []string{id}}, false, err
		}
	}
	m, _, ws := loopTestManager(t, factory)
	store = docs.NewStore(ws)
	task, err := store.Create("chat-owned audit", "", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(task.ID, func(tk *docs.Task) { tk.Status = docs.StatusInProgress }); err != nil {
		t.Fatal(err)
	}
	absWS, _, err := m.resolveWorkspace("demo")
	if err != nil {
		t.Fatal(err)
	}
	chat := newStopSession(t)
	chat.ID = "s_chat"
	// Reach the workspace through a symlink alias and focus the unpadded id that
	// update_task accepts: both still name the loop's task.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(absWS, alias); err != nil {
		t.Fatal(err)
	}
	chat.Workspace = alias
	chat.emitter.Emit(event.TaskFocus, map[string]any{"task": strings.TrimLeft(task.ID, "0")})
	m.mu.Lock()
	m.sessions[chat.ID] = chat
	m.mu.Unlock()

	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	want := "loop complete: remaining ready tasks are held by other live sessions: " + task.ID + " (s_chat)"
	if final.Outcome != want || final.SessionsRun != 0 || calls != 0 {
		t.Fatalf("held: outcome %q after %d sessions (%d calls), want %q and none", final.Outcome, final.SessionsRun, calls, want)
	}

	chat.setStatus(event.StatusIdle)
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final = waitLoopFinished(t, m, "demo")
	if final.Outcome != "loop complete: no ready tasks remain" || final.SessionsRun != 1 {
		t.Fatalf("released: outcome %q after %d sessions, want the task continued", final.Outcome, final.SessionsRun)
	}
}

// Two live sessions racing to claim one task: exactly one wins, and the loser
// is told the winner's id without recording a focus of its own.
func TestClaimTaskRaceHasOneWinner(t *testing.T) {
	m, _, ws := loopTestManager(t, nil)
	add := func(id string) *Session {
		s := newStopSession(t)
		s.ID, s.Workspace, s.Mode = id, ws, "work"
		m.mu.Lock()
		m.sessions[id] = s
		m.mu.Unlock()
		return s
	}
	sessions := []*Session{add("s_a"), add("s_b")}
	for round := 1; round <= 50; round++ {
		task := fmt.Sprintf("%04d", round)
		holders := make([]string, len(sessions))
		var start, done sync.WaitGroup
		start.Add(1)
		for i, s := range sessions {
			done.Add(1)
			go func() {
				defer done.Done()
				start.Wait()
				// The unpadded id names the same task.
				holders[i] = m.claimTask(ws, s.ID, strings.TrimLeft(task, "0"), func() {
					s.emitter.Emit(event.TaskFocus, map[string]any{"task": task})
				})
			}()
		}
		start.Done()
		done.Wait()
		winners := 0
		for i, s := range sessions {
			focused := slices.Contains(focusTasks(s.Log().Snapshot()), task)
			switch holders[i] {
			case "":
				winners++
				if !focused {
					t.Fatalf("task %s: winner %s recorded no focus", task, s.ID)
				}
			case sessions[1-i].ID:
				if focused {
					t.Fatalf("task %s: loser %s recorded a focus", task, s.ID)
				}
			default:
				t.Fatalf("task %s: %s got holder %q", task, s.ID, holders[i])
			}
		}
		if winners != 1 {
			t.Fatalf("task %s: %d winners, want exactly one (holders %q)", task, winners, holders)
		}
	}
}

// Work-loop sessions get the session-scoped notice tool and show their intents to siblings even
// with session coordination off; other sessions get neither.
func TestWorkLoopSessionsDeclareIntentsWithoutCoordination(t *testing.T) {
	m := NewManager(testRegistry(), t.TempDir())
	defer m.ReclaimAll()
	ws := t.TempDir()
	loop, err := m.Start(Config{Workspace: ws, Mode: "work", Unattended: true, Origin: OriginWorkLoop})
	if err != nil {
		t.Fatal(err)
	}
	defer loop.Stop()
	other, err := m.Start(Config{Workspace: ws, Mode: "work", Unattended: true})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Stop()
	if m.coordinationEnabled(ws) || loop.deps.Board != nil {
		t.Fatal("test needs session coordination off")
	}
	if loop.deps.SetIntent == nil || other.deps.SetIntent != nil {
		t.Fatalf("session notice wiring: loop %v, other %v", loop.deps.SetIntent != nil, other.deps.SetIntent != nil)
	}
	if _, err := loop.deps.SetIntent("editing internal/session; using the gpu box"); err != nil {
		t.Fatal(err)
	}
	if got := m.otherSessionsNote(ws, other.ID, time.Now()); !strings.Contains(got, `notice: "editing internal/session; using the gpu box"`) {
		t.Fatalf("sibling's backlog footer lacks the loop session's intent:\n%s", got)
	}
}

// A loop session started with coordination on keeps its intent current after
// coordination is turned off, since the intent stays visible.
func TestWorkLoopIntentUpdatesAfterCoordinationTurnsOff(t *testing.T) {
	m := NewManager(testRegistry(), t.TempDir())
	defer m.ReclaimAll()
	ws := t.TempDir()
	if err := docs.SetSessionCoordination(ws, true); err != nil {
		t.Fatal(err)
	}
	s, err := m.Start(Config{Workspace: ws, Mode: "work", Unattended: true, Origin: OriginWorkLoop})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	setIntent := func(text string) {
		t.Helper()
		res := s.currentLoop().Tools.Dispatch(context.Background(), gollama.ToolCall{Function: gollama.ToolCallFunction{Name: "notice", Arguments: `{"text":"` + text + `"}`}})
		if res.IsError {
			t.Fatalf("notice: %s", res.Content)
		}
	}
	setIntent("GPU A")
	if err := docs.SetSessionCoordination(ws, false); err != nil {
		t.Fatal(err)
	}
	setIntent("GPU B")
	if got := m.otherSessionsNote(ws, "s_sibling", time.Now()); !strings.Contains(got, `notice: "GPU B"`) {
		t.Fatalf("loop intent not updated after coordination turned off:\n%s", got)
	}
}

// A work session's backlog view names the project's other live sessions and
// distinguishes one still working on a task from one idle since its last turn,
// whose earlier focus is not held. Its own session is left out, and so is an
// idle session quiet for over an hour, but not a working one.
func TestOtherSessionsNoteSeparatesWorkingFromIdle(t *testing.T) {
	m, _, ws := loopTestManager(t, nil)
	now := time.Now()
	later := now.Add(quietSessionAge + time.Minute)
	if got := m.otherSessionsNote(ws, "s_self", now); !strings.Contains(got, "none has been active") {
		t.Fatalf("no sessions: %q", got)
	}
	add := func(id, mode string) *Session {
		s := newStopSession(t)
		s.ID, s.Workspace, s.Mode = id, ws, mode
		m.mu.Lock()
		m.sessions[id] = s
		m.mu.Unlock()
		return s
	}
	add("s_self", "work")
	chat := add("s_chat", "chat")
	chat.emitter.Emit(event.TaskFocus, map[string]any{"task": "0567"})

	for _, at := range []time.Time{now, later} {
		got := m.otherSessionsNote(ws, "s_self", at)
		if strings.Contains(got, "s_self") || !strings.Contains(got, "- s_chat (chat, running) working on 0567\n") {
			t.Fatalf("working at %v: %q", at, got)
		}
	}
	chat.setStatus(event.StatusIdle)
	got := m.otherSessionsNote(ws, "s_self", now)
	if !strings.Contains(got, "(chat, idle since ") || !strings.Contains(got, " earlier focus 0567 (not held)\n") {
		t.Fatalf("idle: %q", got)
	}
	if got := m.otherSessionsNote(ws, "s_self", later); strings.Contains(got, "s_chat") {
		t.Fatalf("quiet idle session listed: %q", got)
	}

	// An unfocused chat session without a declared intent shows its title so
	// work-loop sessions can see what the user is discussing.
	topic := add("s_topic", "chat")
	topic.emitter.Emit(event.UserInput, map[string]any{"text": "Let's rethink the daily discovery pass"})
	topic.setStatus(event.StatusIdle)
	if got := m.otherSessionsNote(ws, "s_self", now); !strings.Contains(got, "    title: Let's rethink the daily discovery pass\n") {
		t.Fatalf("unfocused chat lacks title in footer:\n%s", got)
	}
	// Once coordination is on and it declares an intent, the footer shows the
	// intent without the redundant title line.
	if err := docs.SetSessionCoordination(ws, true); err != nil {
		t.Fatal(err)
	}
	if _, err := topic.declareIntent("redesigning discovery"); err != nil {
		t.Fatal(err)
	}
	if got := m.otherSessionsNote(ws, "s_self", now); !strings.Contains(got, `notice: "redesigning discovery"`) || strings.Contains(got, "    title: ") {
		t.Fatalf("chat with intent should show intent without redundant title:\n%s", got)
	}
}

func TestWorkLoopRetryableFailureWaitsThenResumes(t *testing.T) {
	var m *Manager
	var ws string
	calls := 0
	factory := func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			calls++
			if calls == 1 {
				return loopSessRec{id: "failed", errKind: "rate_limit", errRetryable: true}, false, nil
			}
			store := docs.NewStore(ws)
			tasks, _ := store.List()
			id := topReadyTask(tasks)
			_, err := store.Update(id, func(task *docs.Task) { task.Status = docs.StatusDone })
			return loopSessRec{id: "recovered", focus: id, updated: []string{id}, priceStatus: "unpriced"}, false, err
		}
	}
	m, _, ws = loopTestManager(t, factory)
	var waits []time.Duration
	m.newLoopWait = func(*workLoop) func(time.Duration) bool {
		return func(delay time.Duration) bool {
			waits = append(waits, delay)
			return true
		}
	}
	store := docs.NewStore(ws)
	if _, err := store.Create("recover after limit reset", "", 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	if final.Outcome != "loop complete: no ready tasks remain" || final.SessionsRun != 2 {
		t.Fatalf("final loop = %+v", final)
	}
	if len(waits) != 1 || waits[0] != time.Minute {
		t.Fatalf("waits = %v, want [1m]", waits)
	}
}

func TestWorkLoopNonRetryableFailureStopsTruthfully(t *testing.T) {
	var store *docs.Store
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			tasks, _ := store.List()
			id := topReadyTask(tasks)
			_, _ = store.Update(id, func(task *docs.Task) { task.Status = docs.StatusBlocked })
			return loopSessRec{id: "failed", focus: id, updated: []string{id}, errKind: "auth"}, false, nil
		}
	}
	m, _, ws := loopTestManager(t, factory)
	store = docs.NewStore(ws)
	if _, err := store.Create("requires provider", "", 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	if want := "loop stopped: session failed (auth)"; final.Outcome != want {
		t.Fatalf("outcome = %q, want %q", final.Outcome, want)
	}
	if len(final.Blocked) != 1 {
		t.Fatalf("blocked digest = %+v, want session's pre-failure backlog update", final.Blocked)
	}
}

func TestWorkLoopProviderPatienceExhaustion(t *testing.T) {
	calls := 0
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			calls++
			return loopSessRec{id: fmt.Sprintf("failed-%d", calls), errKind: "overloaded", errRetryable: true}, false, nil
		}
	}
	m, _, ws := loopTestManager(t, factory)
	var waited time.Duration
	m.newLoopWait = func(*workLoop) func(time.Duration) bool {
		return func(delay time.Duration) bool { waited += delay; return true }
	}
	if _, err := docs.NewStore(ws).Create("provider outage", "", 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	if want := "loop stopped: provider unavailable (overloaded), gave up after 8h"; final.Outcome != want {
		t.Fatalf("outcome = %q, want %q", final.Outcome, want)
	}
	if waited != workLoopProviderPatience {
		t.Fatalf("waited = %v, want exactly %v", waited, workLoopProviderPatience)
	}
}

func TestStopWorkLoopDuringProviderWait(t *testing.T) {
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			return loopSessRec{id: "failed", errKind: "network", errRetryable: true}, false, nil
		}
	}
	m, _, ws := loopTestManager(t, factory)
	m.newLoopWait = func(wl *workLoop) func(time.Duration) bool {
		return func(time.Duration) bool {
			<-wl.stopCh
			return false
		}
	}
	if _, err := docs.NewStore(ws).Create("provider outage", "", 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		current, err := m.GetWorkLoop("demo")
		if err != nil {
			t.Fatal(err)
		}
		if current != nil && current.State == "waiting" {
			if current.WaitKind != "network" || current.ResumeAt.IsZero() {
				t.Fatalf("waiting snapshot = %+v", current)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("loop did not enter waiting")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := m.StartWorkLoop("demo"); err == nil {
		t.Fatal("waiting loop did not reject duplicate start")
	}
	stopped, err := m.StopWorkLoop("demo")
	if err != nil || stopped.State != "stopping" {
		t.Fatalf("StopWorkLoop = %+v, %v", stopped, err)
	}
	final := waitLoopFinished(t, m, "demo")
	if final.Outcome != "loop stopped: requested" {
		t.Fatalf("outcome = %q", final.Outcome)
	}
}

// A session that neither commits nor changes the backlog file of a task it
// focused made no progress: the loop backs off on an escalating schedule, and
// a commit or a focused task's change (here a work-log entry) resets it.
// Creating tasks or editing a task it never focused is not progress; the
// digest reports the tasks each session created.
func TestWorkLoopNoProgressBackoffResetsOnProgress(t *testing.T) {
	var m *Manager
	var store *docs.Store
	var id, other string
	calls := 0
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			calls++
			rec := loopSessRec{id: fmt.Sprintf("s%d", calls), focus: id, updated: []string{id}}
			switch calls {
			case 2:
				created, err := store.Create("split-off piece", "", 1, nil, nil)
				if err != nil {
					return rec, false, err
				}
				rec.created = []string{created.ID}
				_, err = store.AppendWorkLog(other, "groomed a task it never focused")
				return rec, false, err
			case 3:
				_, err := store.AppendWorkLog(id, "ruled out the cache")
				return rec, false, err
			case 5:
				rec.commits = []loopCommit{{task: id, sha: "abc123"}}
			case 6:
				_, err := m.StopWorkLoop("demo")
				return rec, false, err
			}
			return rec, false, nil
		}
	}
	var ws string
	m, _, ws = loopTestManager(t, factory)
	var waits []time.Duration
	var kinds []string
	m.newLoopWait = func(wl *workLoop) func(time.Duration) bool {
		return func(d time.Duration) bool {
			snap := wl.snapshot()
			if snap.State != "waiting" || snap.ResumeAt.IsZero() {
				t.Errorf("waiting snapshot = %+v", snap)
			}
			waits = append(waits, d)
			kinds = append(kinds, snap.WaitKind)
			return true
		}
	}
	store = docs.NewStore(ws)
	task, err := store.Create("time-gated", "## Work log", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	id = task.ID
	otherTask, err := store.Create("someone else's", "## Work log", 2, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	other = otherTask.ID
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	if final.Outcome != "loop stopped: requested" || final.SessionsRun != 6 {
		t.Fatalf("final = %+v", final)
	}
	if got := final.Sessions[1].CreatedTasks; len(got) != 1 || got[0] == id || got[0] == other {
		t.Fatalf("session 2 created tasks = %v", got)
	}
	want := []time.Duration{2 * time.Minute, 5 * time.Minute, 2 * time.Minute}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	for _, k := range kinds {
		if k != waitKindNoProgress {
			t.Fatalf("wait kinds = %v, want %s", kinds, waitKindNoProgress)
		}
	}
}

// The loop prompt states the shell-only wait cap rather than clamping silently.
func TestWorkLoopPromptStatesShellWaitCap(t *testing.T) {
	want := fmt.Sprintf("returns after at most %d minutes", int(loopShellWaitCap.Minutes()))
	if !strings.Contains(workLoopPrompt, want) {
		t.Fatalf("prompt lacks %q:\n%s", want, workLoopPrompt)
	}
}

// The loop prompt leaves the choice to the session, with sibling awareness.
func TestWorkLoopPromptSiblingAwareChoice(t *testing.T) {
	for _, want := range []string{"in parallel", "list_backlog", "sibling activity",
		"recent chat or pm session", "skip a task for size", "split once and work the first piece",
		"update_task in_progress", "session notice (notice tool) naming the areas or files", "GPUs, databases"} {
		if !strings.Contains(workLoopPrompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, workLoopPrompt)
		}
	}
}

// Through the real work tools: claiming a task already in progress changes
// nothing, so a sibling's work-log edit after that claim is not the session's
// progress; the session's own Edit of the task file is.
func TestLoopProgressFromSessionToolEvents(t *testing.T) {
	ws := t.TempDir()
	store := docs.NewStore(ws)
	task, err := store.CreateWithStatus("already in progress", "## Work log\n", 1, nil, nil, docs.StatusInProgress)
	if err != nil {
		t.Fatal(err)
	}
	sess := newStopSession(t)
	reg, _ := orchestrator.BuildMode("work", &orchestrator.Deps{Workspace: ws, Docs: store, Emitter: sess.emitter}, true)
	dispatch := func(name string, args any) {
		t.Helper()
		raw, _ := json.Marshal(args)
		if res := reg.Dispatch(context.Background(), gollama.ToolCall{Function: gollama.ToolCallFunction{Name: name, Arguments: string(raw)}}); res.IsError {
			t.Fatalf("%s: %s", name, res.Content)
		}
	}
	start := backlogTaskHashes(store)
	dispatch("update_task", map[string]string{"task_id": task.ID, "status": "in_progress"})
	if _, err := docs.NewStore(ws).AppendWorkLog(task.ID, "sibling's work only"); err != nil {
		t.Fatal(err)
	}
	var rec loopSessRec
	rec.addEvents(sess.Log().Snapshot())
	if rec.focus != task.ID || focusedTasksChanged(start, backlogTaskHashes(store), rec) {
		t.Fatalf("no-op claim plus a sibling edit counted as progress (focus %q, updated %v)", rec.focus, rec.updated)
	}
	start = backlogTaskHashes(store)
	cursor := len(sess.Log().Snapshot())
	dispatch("update_task", map[string]string{"task_id": task.ID, "not_before": "2099-01-01T00:00:00Z"})
	deferral := loopSessRec{focus: task.ID}
	deferral.addEvents(sess.Log().Snapshot()[cursor:])
	if !focusedTasksChanged(start, backlogTaskHashes(store), deferral) {
		t.Fatal("deferring the focused task without changing status did not count as progress")
	}
	start = backlogTaskHashes(store)
	cursor = len(sess.Log().Snapshot())
	dispatch("Edit", map[string]string{"file_path": task.Path, "old_string": "## Work log\n", "new_string": "## Work log\n- ruled out the cache\n"})
	rec = loopSessRec{focus: task.ID}
	rec.addEvents(sess.Log().Snapshot()[cursor:])
	if !focusedTasksChanged(start, backlogTaskHashes(store), rec) {
		t.Fatalf("the session's own edit of %s was not progress (updated %v)", task.ID, rec.updated)
	}
}

// A sibling that moves the task to in_progress after update_task's claim but
// before its write leaves the session's update a no-op, so the sibling's change
// is not the session's progress.
func TestLoopProgressIgnoresSiblingStatusChangeBeforeOwnUpdate(t *testing.T) {
	ws := t.TempDir()
	store := docs.NewStore(ws)
	task, err := store.Create("shared task", "## Work log\n", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess := newStopSession(t)
	start := backlogTaskHashes(store)
	deps := &orchestrator.Deps{Workspace: ws, Docs: store, Emitter: sess.emitter, ClaimTask: func(id string, record func()) string {
		if _, err := docs.NewStore(ws).Update(task.ID, func(t *docs.Task) { t.Status = docs.StatusInProgress }); err != nil {
			t.Fatal(err)
		}
		record()
		return ""
	}}
	reg, _ := orchestrator.BuildMode("work", deps, true)
	if res := reg.Dispatch(context.Background(), gollama.ToolCall{Function: gollama.ToolCallFunction{Name: "update_task", Arguments: `{"task_id":"` + task.ID + `","status":"in_progress"}`}}); res.IsError {
		t.Fatalf("update_task: %s", res.Content)
	}
	var rec loopSessRec
	rec.addEvents(sess.Log().Snapshot())
	if focusedTasksChanged(start, backlogTaskHashes(store), rec) {
		t.Fatalf("sibling's status change counted as the session's progress (updated %v)", rec.updated)
	}
}

// Progress needs the session's own update of a task it focused that existed
// before it ran; a sibling's edit of that task, an update of a task it never
// focused, and a task it created do not count.
func TestFocusedTasksChangedNeedsTheSessionsOwnUpdate(t *testing.T) {
	before := map[string]string{"0001": "a", "0002": "b"}
	after := map[string]string{"0001": "a2", "0002": "b2", "0003": "c"}
	for _, tc := range []struct {
		name string
		rec  loopSessRec
		want bool
	}{
		{"sibling edit only", loopSessRec{focus: "0001"}, false},
		{"own update", loopSessRec{focus: "0001", updated: []string{"1"}}, true},
		{"earlier focus", loopSessRec{focus: "0002", focused: []string{"0001", "0002"}, updated: []string{"0001"}}, true},
		{"unfocused update", loopSessRec{focus: "0001", updated: []string{"0002"}}, false},
		{"created task", loopSessRec{focus: "0003", created: []string{"0003"}, updated: []string{"0003"}}, false},
	} {
		if got := focusedTasksChanged(before, after, tc.rec); got != tc.want {
			t.Errorf("%s: progress = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A stall that outlasts the patience stops the loop and names the ready work.
func TestWorkLoopStallPatienceStops(t *testing.T) {
	calls := 0
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			calls++
			return loopSessRec{id: fmt.Sprintf("idle-%d", calls), report: "nothing actionable yet"}, false, nil
		}
	}
	m, _, ws := loopTestManager(t, factory)
	var waited time.Duration
	m.newLoopWait = func(*workLoop) func(time.Duration) bool {
		return func(d time.Duration) bool { waited += d; return true }
	}
	task, err := docs.NewStore(ws).Create("waits for a download", "", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	// 2+5+15+30 minutes, eleven hourly waits, then the 8 minutes left: 16 waits.
	want := "loop stalled: 17 consecutive sessions made no progress (ready: " + task.ID + "); gave up after 12h"
	if final.Outcome != want || final.SessionsRun != 17 {
		t.Fatalf("final = %q after %d sessions, want %q", final.Outcome, final.SessionsRun, want)
	}
	if waited != workLoopStallPatience {
		t.Fatalf("waited = %v, want exactly %v", waited, workLoopStallPatience)
	}
}

// The loop re-reads the backlog after a no-progress wait, so work parked during
// the wait ends the loop without another session; budget stops never wait.
func TestWorkLoopRedecidesAfterNoProgressWait(t *testing.T) {
	calls := 0
	factory := func(*workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(context.Context) (loopSessRec, bool, error) {
			calls++
			return loopSessRec{id: fmt.Sprintf("idle-%d", calls)}, false, nil
		}
	}
	m, _, ws := loopTestManager(t, factory)
	store := docs.NewStore(ws)
	task, err := store.Create("parked while waiting", "", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	waits := 0
	m.newLoopWait = func(*workLoop) func(time.Duration) bool {
		return func(time.Duration) bool {
			waits++
			_, err := store.Update(task.ID, func(tk *docs.Task) { tk.Status = docs.StatusBlocked })
			return err == nil
		}
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	if final.Outcome != "loop complete: no ready tasks remain" || final.SessionsRun != 1 || waits != 1 {
		t.Fatalf("final = %+v after %d waits", final, waits)
	}
}

func TestStartWorkLoopRejectsDuplicate(t *testing.T) {
	// A runner that blocks until released so the loop stays running.
	release := make(chan struct{})
	factory := func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(ctx context.Context) (loopSessRec, bool, error) {
			<-release
			return loopSessRec{}, false, nil
		}
	}
	m, _, ws := loopTestManager(t, factory)
	store := docs.NewStore(ws)
	if _, err := store.Create("task", "", 3, nil, nil); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatalf("first StartWorkLoop: %v", err)
	}
	// The loop is now running its (blocked) session.
	if _, err := m.StartWorkLoop("demo"); err == nil {
		t.Fatal("expected duplicate StartWorkLoop to error")
	}

	// StopWorkLoop flips it to stopping; Get reflects it.
	stopped, err := m.StopWorkLoop("demo")
	if err != nil {
		t.Fatalf("StopWorkLoop: %v", err)
	}
	if stopped == nil || stopped.State != "stopping" {
		t.Fatalf("stopped state = %+v, want stopping", stopped)
	}
	close(release)
	waitLoopFinished(t, m, "demo")
}

func TestWorkLoopUnknownProject(t *testing.T) {
	m, _, _ := loopTestManager(t, nil)
	if _, err := m.StartWorkLoop("nope"); err == nil {
		t.Fatal("expected unknown-project error")
	}
	// Empty selection resolves the sole named project even with no loop.
	if _, err := m.GetWorkLoop(""); err != nil {
		t.Fatalf("GetWorkLoop(\"\"): %v", err)
	}
}
