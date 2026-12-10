package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/event"
)

func TestToRevisitRule(t *testing.T) {
	marks := sessionDoneMarks{BaselineAt: ts(1), Sessions: map[string]time.Time{"done": ts(5)}}
	base := SessionSummary{ID: "s", Mode: "chat", Origin: OriginUser, Status: event.StatusIdle, TurnEndedAt: ts(4)}
	cases := []struct {
		name string
		edit func(*SessionSummary)
		want bool
	}{
		{"user chat after reply", func(*SessionSummary) {}, true},
		{"stopped after reply", func(s *SessionSummary) { s.Status = event.StatusStopped }, true},
		{"error-ended turn", func(s *SessionSummary) { s.Status = event.StatusError }, true},
		{"no turn ended", func(s *SessionSummary) { s.TurnEndedAt = time.Time{} }, false},
		{"automatic chat", func(s *SessionSummary) { s.Origin = OriginWorkLoop }, false},
		{"work without a follow-up", func(s *SessionSummary) { s.Mode = "work"; s.Origin = OriginWorkLoop }, false},
		{"work with a follow-up", func(s *SessionSummary) { s.Mode = "work"; s.Origin = OriginWorkLoop; s.HumanFollowUp = true }, true},
		{"unengaged watch run", func(s *SessionSummary) { s.Mode = "work"; s.Origin = OriginWatch }, false},
		{"answered watch run", func(s *SessionSummary) { s.Mode = "work"; s.Origin = OriginWatch; s.HumanParticipated = true }, true},
		{"running", func(s *SessionSummary) { s.Status = event.StatusRunning }, false},
		{"paused", func(s *SessionSummary) { s.Status = event.StatusPaused }, false},
		{"awaiting its jobs", func(s *SessionSummary) { s.AwaitingJobs = true }, false},
		{"pending question", func(s *SessionSummary) { s.Waiting = true }, false},
		{"before the baseline", func(s *SessionSummary) { s.TurnEndedAt = ts(0) }, false},
		{"at its done mark", func(s *SessionSummary) { s.ID = "done"; s.TurnEndedAt = ts(5) }, false},
		{"after its done mark", func(s *SessionSummary) { s.ID = "done"; s.TurnEndedAt = ts(6) }, true},
	}
	for _, tc := range cases {
		s := base
		tc.edit(&s)
		if got := marks.toRevisit(s); got != tc.want {
			t.Errorf("%s: toRevisit = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSessionTurnEnd(t *testing.T) {
	reply := event.Event{Seq: 3, TS: ts(3), Actor: "coordinator", Type: event.SessionIdle, Data: map[string]any{"report": "## Done\n\n- **Fixed** the `parser`\n- added tests"}}
	end := sessionTurnEnd([]event.Event{{TS: ts(1), Type: event.UserInput}, {TS: ts(2), Actor: "coordinator", Type: event.ModelTurn}, reply})
	if !end.at.Equal(ts(3)) || end.seq != 3 || end.preview != "Done Fixed the parser added tests" {
		t.Fatalf("reply: %+v", end)
	}
	end = sessionTurnEnd([]event.Event{reply, {Seq: 4, TS: ts(4), Actor: "coordinator", Type: event.SessionError, Data: map[string]any{"msg": "rate limited"}}})
	if !end.at.Equal(ts(4)) || end.seq != 4 || end.preview != "Error: rate limited" {
		t.Fatalf("error: %+v", end)
	}
	// Subagent work and lifecycle markers after the reply leave it ended.
	end = sessionTurnEnd([]event.Event{reply, {TS: ts(4), Actor: "implementer", Type: event.ModelTurn}, {TS: ts(5), Type: event.SessionStopped}})
	if !end.at.Equal(ts(3)) {
		t.Fatalf("after markers: %+v", end)
	}
	for _, next := range []event.Event{
		{TS: ts(4), Type: event.UserInput},
		{TS: ts(4), Actor: "coordinator", Type: event.ModelTurn},
		{TS: ts(4), Type: event.Resumed},
		{TS: ts(4), Type: event.SessionForked},
	} {
		if end := sessionTurnEnd([]event.Event{reply, next}); !end.at.IsZero() || end.seq != 0 {
			t.Fatalf("%s starts a new turn, got end %+v", next.Type, end)
		}
	}
}

func writeDoneMarks(t *testing.T, ws, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(ws, ".ycc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".ycc", doneMarksFile), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func userChat(id string, replyAt time.Time) []event.Event {
	return []event.Event{
		{Seq: 1, TS: replyAt.Add(-2 * time.Second), Type: event.SessionStarted, Data: map[string]any{"mode": "chat", "origin": OriginUser}},
		{Seq: 2, TS: replyAt.Add(-time.Second), Type: event.UserInput, Data: map[string]any{"text": "look into " + id, "opening": true}},
		{Seq: 3, TS: replyAt, Actor: "coordinator", Type: event.SessionIdle, Data: map[string]any{"report": "Found it in " + id}},
	}
}

func revisitRow(t *testing.T, m *Manager, id string) SessionSummary {
	t.Helper()
	rows, err := m.ListSessionHistory("")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("no row %s in %+v", id, rows)
	return SessionSummary{}
}

func TestToRevisitBaselineDoneAndUndo(t *testing.T) {
	ws := t.TempDir()
	writeSession(t, ws, "old", userChat("old", ts(3)))
	m := NewManager(config.NewRegistry(nil), ws)
	defer m.ReclaimAll()
	// The first listing records the baseline: a reply from before it is not listed.
	if row := revisitRow(t, m, "old"); row.ToRevisit || !row.TurnEndedAt.Equal(ts(3)) {
		t.Fatalf("pre-baseline row: %+v", row)
	}
	if _, err := os.Stat(filepath.Join(ws, ".ycc", doneMarksFile)); err != nil {
		t.Fatalf("baseline not recorded: %v", err)
	}

	// A persisted session whose reply came after the baseline is listed.
	now := time.Now().UTC().Truncate(time.Millisecond)
	first := now.Add(-2 * time.Second)
	writeSession(t, ws, "new", userChat("new", first))
	writeDoneMarks(t, ws, `{"baseline_at":"`+now.Add(-time.Minute).Format(time.RFC3339Nano)+`","sessions":{}}`)
	row := revisitRow(t, m, "new")
	if !row.ToRevisit || row.Live || row.ReplyPreview != "Found it in new" {
		t.Fatalf("persisted row: %+v", row)
	}

	// A later reply lands; a Done sent from the stale list leaves it listed.
	evs := append(userChat("new", first),
		event.Event{Seq: 4, TS: now.Add(-time.Second + time.Millisecond), Type: event.UserInput, Data: map[string]any{"text": "and?"}},
		event.Event{Seq: 5, TS: now.Add(-time.Second + 2*time.Millisecond), Actor: "coordinator", Type: event.SessionIdle, Data: map[string]any{"report": "More"}})
	writeSession(t, ws, "new", evs)
	stale, err := m.MarkSessionDone("", "new", first, false)
	if err != nil || !stale.Previous.IsZero() || !stale.Current.Equal(first) {
		t.Fatalf("stale done: %+v %v", stale, err)
	}
	row = revisitRow(t, m, "new")
	if !row.ToRevisit || row.ReplyPreview != "More" {
		t.Fatalf("stale done settled a later reply: %+v", row)
	}
	if !row.ReadThrough.Equal(first) {
		t.Fatalf("done did not advance the read mark: %v", row.ReadThrough)
	}

	// Done through the shown turn settles it; Undo restores the earlier mark.
	done, err := m.MarkSessionDone("", "new", row.TurnEndedAt, false)
	if err != nil || !done.Previous.Equal(first) {
		t.Fatalf("done: %+v %v", done, err)
	}
	if row := revisitRow(t, m, "new"); row.ToRevisit || !row.ReadThrough.Equal(done.Current) {
		t.Fatalf("after done: %+v", row)
	}
	// A repeated older Done never moves the mark back.
	if again, err := m.MarkSessionDone("", "new", first, false); err != nil || !again.Current.Equal(done.Current) {
		t.Fatalf("older done: %+v %v", again, err)
	}
	if _, err := m.MarkSessionDone("", "new", done.Previous, true); err != nil {
		t.Fatal(err)
	}
	if row := revisitRow(t, m, "new"); !row.ToRevisit {
		t.Fatalf("undo did not restore: %+v", row)
	}
	// Undoing a first Done removes the mark entirely.
	if got, err := m.MarkSessionDone("", "new", time.Time{}, true); err != nil || !got.Current.IsZero() {
		t.Fatalf("undo to none: %+v %v", got, err)
	}
	if _, err := m.MarkSessionDone("", "missing", now, false); err == nil {
		t.Fatal("unknown session accepted")
	}
}

func TestToRevisitCorruptMarksFile(t *testing.T) {
	ws := t.TempDir()
	reply := time.Now().UTC().Add(-time.Second)
	writeSession(t, ws, "s", userChat("s", reply))
	writeDoneMarks(t, ws, "{not json")
	m := NewManager(config.NewRegistry(nil), ws)
	defer m.ReclaimAll()
	// A corrupt file starts over with a fresh baseline: nothing older is listed.
	if row := revisitRow(t, m, "s"); row.ToRevisit {
		t.Fatalf("corrupt marks listed old history: %+v", row)
	}
	data, err := os.ReadFile(filepath.Join(ws, ".ycc", doneMarksFile))
	if err != nil || !strings.Contains(string(data), "baseline_at") {
		t.Fatalf("not replaced: %q %v", data, err)
	}
	writeDoneMarks(t, ws, "[]")
	if _, err := m.MarkSessionDone("", "s", reply, false); err != nil {
		t.Fatalf("done over a corrupt file: %v", err)
	}
}

func TestToRevisitPinnedBeyondFirstPage(t *testing.T) {
	ws := t.TempDir()
	now := time.Now().UTC()
	writeSession(t, ws, "revisit", userChat("revisit", now.Add(-time.Hour)))
	writeSession(t, ws, "newer", []event.Event{{Seq: 1, TS: now.Add(-time.Minute), Type: event.SessionStarted, Data: map[string]any{"mode": "work", "origin": OriginWorkLoop}}})
	writeDoneMarks(t, ws, `{"baseline_at":"`+now.Add(-2*time.Hour).Format(time.RFC3339Nano)+`","sessions":{}}`)
	m := NewManager(config.NewRegistry(nil), ws)
	defer m.ReclaimAll()
	page, pinned, _, err := m.ListSessionHistoryPagePinning("", 1, "", HistoryPins{ToRevisit: true})
	if err != nil || len(page) != 1 || page[0].ID != "newer" || len(pinned) != 1 || pinned[0].ID != "revisit" || !pinned[0].ToRevisit {
		t.Fatalf("page %+v pinned %+v %v", page, pinned, err)
	}
	// Clients that do not ask keep live and flagged pins only.
	if _, pinned, _, err := m.ListSessionHistoryPage("", 1, ""); err != nil || len(pinned) != 0 {
		t.Fatalf("unrequested revisit pin: %+v %v", pinned, err)
	}
}

func TestToRevisitPersistedProgressReportAndSameMillisecond(t *testing.T) {
	ws := t.TempDir()
	now := time.Now().UTC().Truncate(time.Millisecond)
	writeDoneMarks(t, ws, `{"baseline_at":"`+now.Add(-time.Minute).Format(time.RFC3339Nano)+`","sessions":{}}`)
	// A progress report while the session's own jobs still ran is not a finished turn.
	progress := userChat("progress", now.Add(-2*time.Second))
	progress[len(progress)-1].Data["awaiting_jobs"] = true
	writeSession(t, ws, "progress", progress)
	reply := now.Add(-time.Second).Add(500 * time.Microsecond)
	writeSession(t, ws, "chat", userChat("chat", reply))
	m := NewManager(config.NewRegistry(nil), ws)
	defer m.ReclaimAll()
	if row := revisitRow(t, m, "progress"); row.ToRevisit {
		t.Fatalf("persisted progress report listed: %+v", row)
	}
	// A Done stamped earlier in the same millisecond does not settle the reply.
	if _, err := m.MarkSessionDone("", "chat", reply.Add(-100*time.Microsecond), false); err != nil {
		t.Fatal(err)
	}
	row := revisitRow(t, m, "chat")
	if !row.ToRevisit {
		t.Fatalf("same-millisecond older Done settled the reply: %+v", row)
	}
	if _, err := m.MarkSessionDone("", "chat", row.TurnEndedAt, false); err != nil || revisitRow(t, m, "chat").ToRevisit {
		t.Fatalf("exact Done did not settle: %v", err)
	}
}
