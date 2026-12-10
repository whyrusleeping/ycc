package session

import (
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/docs"
)

func TestObserveTaskStatusesDatesChanges(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	mtimes := map[string]time.Time{}
	mtime := func(t *docs.Task) time.Time { return mtimes[t.ID] }
	state := projectDigestState{Tasks: map[string]digestJournalEntry{}}

	// First scan: a recent mtime counts, but an old `updated` day caps a
	// clone-fresh mtime so old work does not read as new.
	mtimes["0001"] = base.Add(-time.Hour)
	mtimes["0002"] = base.Add(-time.Minute)
	tasks := []*docs.Task{
		{ID: "0001", Status: docs.StatusDone, Updated: "2026-12-10"},
		{ID: "0002", Status: docs.StatusDone, Updated: "2026-11-01"},
		{ID: "0003", Status: docs.StatusTodo, Updated: "2026-12-10"},
	}
	if !observeTaskStatuses(&state, tasks, mtime, base) {
		t.Fatal("first scan reported no change")
	}
	if got := state.Tasks["0001"].Since; !got.Equal(base.Add(-time.Hour)) {
		t.Fatalf("0001 since = %v", got)
	}
	if got, want := state.Tasks["0002"].Since, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("0002 since = %v, want end of its updated day %v", got, want)
	}
	if got := state.Tasks["0003"].Since; !got.Equal(base) {
		t.Fatalf("0003 since = %v (zero mtime should date it now)", got)
	}

	// An unchanged status keeps its date; nothing to write.
	later := base.Add(time.Hour)
	if observeTaskStatuses(&state, tasks, mtime, later) {
		t.Fatal("unchanged backlog reported a change")
	}
	if got := state.Tasks["0001"].Since; !got.Equal(base.Add(-time.Hour)) {
		t.Fatalf("0001 since moved to %v", got)
	}

	// A status change takes its file's mtime; an mtime older than the previous
	// scan (or the seen mark) is clamped just after it; a deleted task drops.
	state.SeenThrough = later.Add(10 * time.Minute)
	tasks = []*docs.Task{
		{ID: "0001", Status: docs.StatusDone},
		{ID: "0003", Status: docs.StatusBlocked},
		{ID: "0004", Status: docs.StatusInReview},
	}
	mtimes["0003"] = later.Add(30 * time.Minute)
	mtimes["0004"] = base // restored with an old mtime
	now := later.Add(time.Hour)
	if !observeTaskStatuses(&state, tasks, mtime, now) {
		t.Fatal("changed backlog reported no change")
	}
	if got := state.Tasks["0003"].Since; !got.Equal(later.Add(30 * time.Minute)) {
		t.Fatalf("0003 since = %v", got)
	}
	if got, want := state.Tasks["0004"].Since, state.SeenThrough.Add(time.Millisecond); !got.Equal(want) {
		t.Fatalf("0004 since = %v, want %v", got, want)
	}
	if _, ok := state.Tasks["0002"]; ok {
		t.Fatal("deleted task kept in the journal")
	}

	// A change written during the scan is dated at the scan's as_of, which
	// covers it, so marking that digest seen does not show it again.
	mtimes["0001"] = now.Add(2 * time.Hour)
	tasks[0] = &docs.Task{ID: "0001", Status: docs.StatusBlocked}
	scan := now.Add(time.Hour)
	observeTaskStatuses(&state, tasks, mtime, scan)
	if got := state.Tasks["0001"].Since; !got.Equal(scan) {
		t.Fatalf("future mtime since = %v, want %v", got, scan)
	}
	first := deriveProjectDigest(state, tasks, nil, now, scan)
	if len(first.Blocked) != 1 || first.Blocked[0].ID != "0001" {
		t.Fatalf("change during the scan not reported: %+v", first.Blocked)
	}
	if again := deriveProjectDigest(state, tasks, nil, first.AsOf, scan.Add(time.Second)); again.Changed {
		t.Fatalf("change reported again after its digest was seen: %+v", again)
	}
}

func TestObserveTaskStatusesSubMillisecondAfterMark(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tasks := []*docs.Task{{ID: "0010", Status: docs.StatusDone}}
	state := projectDigestState{SeenThrough: base, ScannedAt: base, Tasks: map[string]digestJournalEntry{
		"0010": {Status: docs.StatusTodo, Since: base.Add(-time.Hour)},
	}}
	now := base.Add(time.Second)
	observeTaskStatuses(&state, tasks, func(*docs.Task) time.Time { return base.Add(500 * time.Microsecond) }, now)
	if d := deriveProjectDigest(state, tasks, nil, base, now); len(d.Completed) != 1 {
		t.Fatalf("a completion 500µs after the mark was dated %v and dropped", state.Tasks["0010"].Since)
	}
}

func TestObserveOwnerAssignment(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	task := &docs.Task{ID: "0010", Status: docs.StatusBlocked, Updated: "2026-12-01"}
	tasks := []*docs.Task{task}
	at := base.Add(-48 * time.Hour)
	mtime := func(*docs.Task) time.Time { return at }
	state := projectDigestState{Tasks: map[string]digestJournalEntry{}}
	observeTaskStatuses(&state, tasks, mtime, base)
	state.SeenThrough = base

	// Assigning the old blocked task to the owner is new; its status is not.
	task.Assignee = docs.AssigneeOwner
	at = base.Add(time.Minute)
	now := base.Add(time.Hour)
	if !observeTaskStatuses(&state, tasks, mtime, now) {
		t.Fatal("owner assignment did not change the journal")
	}
	d := deriveProjectDigest(state, tasks, nil, base, now)
	if !d.Changed || len(d.OwnerTasks) != 1 || !d.OwnerTasks[0].ChangedAt.Equal(at) {
		t.Fatalf("owner assignment: changed=%v owner=%+v", d.Changed, d.OwnerTasks)
	}
	if len(d.Blocked) != 0 {
		t.Fatalf("the old blocked status read as new: %+v", d.Blocked)
	}

	// Completing it leaves the owner queue; reopening it is new again.
	task.Status = docs.StatusDone
	observeTaskStatuses(&state, tasks, mtime, now.Add(time.Minute))
	if state.Tasks["0010"].OwnerSince != (time.Time{}) {
		t.Fatal("a done owner task kept its owner date")
	}
}

func TestDeriveProjectDigest(t *testing.T) {
	since := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	before, after := since.Add(-time.Hour), since.Add(time.Hour)
	tasks := []*docs.Task{
		{ID: "0001", Title: "old done", Status: docs.StatusDone},
		{ID: "0002", Title: "new done", Status: docs.StatusDone},
		{ID: "0003", Title: "newer done", Status: docs.StatusDone},
		{ID: "0004", Title: "new blocked", Status: docs.StatusBlocked},
		{ID: "0005", Title: "new review", Status: docs.StatusInReview},
		{ID: "0006", Title: "new todo", Status: docs.StatusTodo},
		{ID: "0007", Title: "old owner", Status: docs.StatusTodo, Assignee: docs.AssigneeOwner},
		{ID: "0008", Title: "unjournaled", Status: docs.StatusDone},
	}
	state := projectDigestState{Tasks: map[string]digestJournalEntry{
		"0001": {Status: docs.StatusDone, Since: before},
		"0002": {Status: docs.StatusDone, Since: after},
		"0003": {Status: docs.StatusDone, Since: after.Add(time.Minute)},
		"0004": {Status: docs.StatusBlocked, Since: after},
		"0005": {Status: docs.StatusInReview, Since: after},
		"0006": {Status: docs.StatusTodo, Since: after},
		"0007": {Status: docs.StatusTodo, Since: before, OwnerSince: before},
	}}
	now := after.Add(time.Hour)
	ids := func(rows []DigestTask) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	d := deriveProjectDigest(state, tasks, nil, since, now)
	if !d.Changed || !d.AsOf.Equal(now) || !d.Since.Equal(since) {
		t.Fatalf("digest header: %+v", d)
	}
	if got := ids(d.Completed); len(got) != 2 || got[0] != "0003" || got[1] != "0002" {
		t.Fatalf("completed = %v, want newest first [0003 0002]", got)
	}
	if got := ids(d.Blocked); len(got) != 1 || got[0] != "0004" {
		t.Fatalf("blocked = %v", got)
	}
	if got := ids(d.InReview); len(got) != 1 || got[0] != "0005" {
		t.Fatalf("in review = %v", got)
	}
	if got := ids(d.OwnerTasks); len(got) != 1 || got[0] != "0007" || !d.OwnerTasks[0].Owner {
		t.Fatalf("owner tasks = %+v", d.OwnerTasks)
	}

	// An old open owner task alone is listed but is no change.
	quiet := projectDigestState{Tasks: map[string]digestJournalEntry{"0007": {Status: docs.StatusTodo, Since: before, OwnerSince: before}}}
	d = deriveProjectDigest(quiet, tasks[6:7], nil, since, now)
	if d.Changed || len(d.OwnerTasks) != 1 {
		t.Fatalf("old owner task only: changed=%v owner=%d", d.Changed, len(d.OwnerTasks))
	}
	// A new owner task is a change.
	quiet.Tasks["0007"] = digestJournalEntry{Status: docs.StatusTodo, Since: before, OwnerSince: after}
	if d = deriveProjectDigest(quiet, tasks[6:7], nil, since, now); !d.Changed {
		t.Fatal("new owner task is not a change")
	}

	// Loops: a loop running since before the baseline is shown but no change;
	// one that finished after it is a change; one that finished before is omitted.
	empty := projectDigestState{Tasks: map[string]digestJournalEntry{}}
	running := &WorkLoop{State: "running", StartedAt: before, SessionsRun: 3,
		Completed: []WorkLoopDigestTask{{ID: "0002"}}}
	d = deriveProjectDigest(empty, nil, running, since, now)
	if d.Changed || d.Loop == nil || d.Loop.SessionsRun != 3 || d.Loop.Completed != 1 {
		t.Fatalf("running loop: changed=%v loop=%+v", d.Changed, d.Loop)
	}
	// The loop is shown as it stood at as_of: one that finished after it is
	// still running there, and its outcome is news for the next digest.
	late := &WorkLoop{State: "finished", Outcome: "drained", StartedAt: after, FinishedAt: now.Add(time.Millisecond)}
	d = deriveProjectDigest(empty, nil, late, since, now)
	if !d.Changed || d.Loop == nil || d.Loop.State != "running" || d.Loop.Outcome != "" || !d.Loop.FinishedAt.IsZero() {
		t.Fatalf("loop finished after as_of: changed=%v loop=%+v", d.Changed, d.Loop)
	}
	if next := deriveProjectDigest(empty, nil, late, d.AsOf, now.Add(time.Second)); !next.Changed || next.Loop == nil || next.Loop.Outcome != "drained" {
		t.Fatalf("loop outcome after as_of not reported next: %+v", next.Loop)
	}
	// One started after as_of waits, even beside other news.
	early := &WorkLoop{State: "running", StartedAt: now.Add(time.Millisecond)}
	if d = deriveProjectDigest(state, tasks, early, since, now); d.Loop != nil {
		t.Fatalf("loop started after as_of shown: %+v", d.Loop)
	}
	finished := &WorkLoop{State: "finished", StartedAt: before, FinishedAt: after, Outcome: "drained"}
	if d = deriveProjectDigest(empty, nil, finished, since, now); !d.Changed || d.Loop == nil || d.Loop.Outcome != "drained" {
		t.Fatalf("finished loop: changed=%v loop=%+v", d.Changed, d.Loop)
	}
	old := &WorkLoop{State: "finished", StartedAt: before, FinishedAt: before}
	if d = deriveProjectDigest(empty, nil, old, since, now); d.Changed || d.Loop != nil {
		t.Fatalf("old loop: changed=%v loop=%+v", d.Changed, d.Loop)
	}
}
