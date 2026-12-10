package sessionview

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/event"
)

func writeLog(t *testing.T, path string, events []event.Event) {
	t.Helper()
	var out strings.Builder
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(b)
		out.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(out.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func ev(seq int, typ event.Type, data map[string]any) event.Event {
	return event.Event{Seq: seq, TS: time.Unix(int64(seq), 0).UTC(), Actor: "coordinator", Type: typ, Data: data}
}

func TestPauseRequestReconcilesAcrossCatchUp(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events := []event.Event{ev(1, event.PauseRequested, nil)}
	check := func(want bool) {
		t.Helper()
		writeLog(t, path, events)
		state, err := store.CatchUp(ctx, "s", path, -1)
		if err != nil {
			t.Fatal(err)
		}
		if state.PauseRequested != want {
			t.Fatalf("after %s: pause requested=%v, want %v", events[len(events)-1].Type, state.PauseRequested, want)
		}
	}
	check(true)
	for _, typ := range []event.Type{event.SessionError, event.SessionIdle} {
		events = append(events, ev(len(events)+1, typ, nil))
		check(true)
	}
	for _, clear := range []event.Type{event.PauseCancelled, event.Interrupted, event.Resumed, event.SessionStopped, event.SessionReopened} {
		events = append(events, ev(len(events)+1, clear, nil))
		check(false)
		events = append(events, ev(len(events)+1, event.PauseRequested, nil))
		check(true)
	}
}

// An idle report that left delegated work running stays awaiting through
// subagent activity and clears on the next coordinator phase change or reopen.
func TestAwaitingJobsQualifiesIdleUntilCoordinatorResumes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sub := func(e event.Event) event.Event { e.Actor = "agent_1"; return e }
	var events []event.Event
	add := func(e event.Event, wantPhase string, wantAwaiting bool) {
		t.Helper()
		e.Seq = len(events) + 1
		events = append(events, e)
		writeLog(t, path, events)
		state, err := store.CatchUp(ctx, "s", path, -1)
		if err != nil {
			t.Fatal(err)
		}
		if state.Phase != wantPhase || state.AwaitingJobs != wantAwaiting {
			t.Fatalf("after %s/%s: phase=%q awaiting=%v, want %q/%v", e.Actor, e.Type, state.Phase, state.AwaitingJobs, wantPhase, wantAwaiting)
		}
	}
	add(ev(0, event.SessionStarted, nil), "running", false)
	add(ev(0, event.SessionIdle, map[string]any{"report": "spawned", "awaiting_jobs": true}), "idle", true)
	add(sub(ev(0, event.ToolCall, map[string]any{"name": "Read"})), "idle", true)
	add(sub(ev(0, event.ModelTurn, map[string]any{"text": "working"})), "idle", true)
	add(ev(0, event.ModelTurn, map[string]any{"text": "agent finished"}), "running", false)
	add(ev(0, event.SessionIdle, map[string]any{"report": "done"}), "idle", false)
	add(ev(0, event.SessionIdle, map[string]any{"report": "again", "awaiting_jobs": true}), "idle", true)
	add(ev(0, event.SessionReopened, nil), "idle", false)
	add(ev(0, event.SessionIdle, map[string]any{"report": "again", "awaiting_jobs": true}), "idle", true)
	// A restart reopen straight into awaiting idle keeps it; a downtime finish
	// recorded just before changes nothing.
	add(ev(0, event.JobFinished, map[string]any{"id": "job_1", "status": "done", "recovered": true}), "idle", true)
	add(ev(0, event.SessionReopened, map[string]any{"surviving_jobs": []any{"job_2"}, "awaiting_jobs": true}), "idle", true)
	add(ev(0, event.SessionReopened, map[string]any{}), "idle", false)
	add(ev(0, event.SessionStopped, nil), "stopped", false)
}

func TestIndexIncrementalPagesEditsAndDetails(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	large := strings.Repeat("x", 40000)
	events := []event.Event{
		ev(1, event.SessionStarted, map[string]any{"coordinator": "claude"}),
		ev(2, event.UserInput, map[string]any{"text": "hello", "queued": true}),
		ev(3, event.ModelTurn, map[string]any{"text": "answer"}),
		ev(4, event.ToolCall, map[string]any{"id": "old", "name": "Read", "args": large}),
		ev(5, event.QuestionAsked, map[string]any{"question": "Proceed?", "options": []string{"yes", "no"}}),
	}
	writeLog(t, logPath, events)
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state, err := store.CatchUp(ctx, "s1", logPath, -1)
	if err != nil {
		t.Fatal(err)
	}
	if state.IndexedThrough != 5 || state.Coordinator != "claude" || len(state.Pending) != 1 {
		t.Fatalf("state=%+v", state)
	}

	page, cursor, err := store.Page(ctx, "s1", 0, 2, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || cursor == 0 || page[0].ID != "tool-old" || page[1].ID != "seq-5" {
		t.Fatalf("page=%+v cursor=%d", page, cursor)
	}
	if !page[0].HasDetail {
		t.Fatal("large tool args were not abbreviated")
	}
	detail, err := store.Detail(ctx, "s1", "tool-old")
	if err != nil {
		t.Fatal(err)
	}
	if got := detail.Events[0].Data["args"].(string); got != large {
		t.Fatalf("detail length=%d", len(got))
	}
	earlier, next, err := store.Page(ctx, "s1", cursor, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if next != 0 || len(earlier) != 3 {
		t.Fatalf("earlier=%d next=%d", len(earlier), next)
	}

	// Catch up only through the exact live event sequence. The tool result edits a
	// row in an earlier page and the answer edits the question row in place.
	events = append(events,
		ev(6, event.ToolResult, map[string]any{"id": "old", "name": "Read", "result": "ok"}),
		ev(7, event.QuestionAnswered, map[string]any{"answer": "yes"}),
		ev(8, event.ModelTurn, map[string]any{"text": "later"}),
	)
	writeLog(t, logPath, events)
	state, err = store.CatchUp(ctx, "s1", logPath, 6)
	if err != nil {
		t.Fatal(err)
	}
	if state.IndexedThrough != 6 {
		t.Fatalf("watermark=%d", state.IndexedThrough)
	}
	updates, err := store.Updates(ctx, "s1", 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 1 || updates[0].RowID != "tool-old" {
		t.Fatalf("updates=%+v", updates)
	}
	state, err = store.CatchUp(ctx, "s1", logPath, -1)
	if err != nil {
		t.Fatal(err)
	}
	if state.IndexedThrough != 8 || len(state.Pending) != 0 {
		t.Fatalf("state=%+v", state)
	}
	// The snapshot's indexedThrough cursor is exclusive for a subscription:
	// events appended during or after paging must reappear as upserts, while
	// the snapshot's last event itself must not be replayed.
	streamState, changed, deleted, err := store.ChangesSince(ctx, "s1", logPath, 8, -1, 5)
	if err != nil || streamState.IndexedThrough != 8 || len(deleted) != 0 {
		t.Fatalf("overlap handoff: state=%+v deleted=%v err=%v", streamState, deleted, err)
	}
	got := make(map[string]int64)
	for _, row := range changed {
		got[row.ID] = row.UpdatedSeq
	}
	if !reflect.DeepEqual(got, map[string]int64{"tool-old": 6, "seq-5": 7, "seq-8": 8}) {
		t.Fatalf("missing or duplicated handoff changes: %v", got)
	}
	_, changed, deleted, err = store.ChangesSince(ctx, "s1", logPath, 8, -1, streamState.IndexedThrough)
	if err != nil || len(changed) != 0 || len(deleted) != 0 {
		t.Fatalf("duplicate after subscription cursor: %+v %v %v", changed, deleted, err)
	}
	tool, err := store.Detail(ctx, "s1", "tool-old")
	if err != nil {
		t.Fatal(err)
	}
	if len(tool.Events) != 2 || tool.UpdatedSeq != 6 {
		t.Fatalf("tool=%+v", tool)
	}
}

func TestAutoQuestionDoesNotExposeGateAndFoldsAnswer(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	events := []event.Event{
		ev(1, event.QuestionAsked, map[string]any{"question": "Proceed?", "auto": true}),
	}
	writeLog(t, logPath, events)
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state, rows, _, err := store.View(ctx, "s", logPath, -1, -1, 10, DefaultBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Pending) != 0 || state.PendingRowID != "" || len(rows) != 1 || rows[0].Events[0].Data["auto"] != true {
		t.Fatalf("ask state=%+v rows=%+v", state, rows)
	}
	events = append(events, ev(2, event.QuestionAnswered, map[string]any{"answer": "yes", "auto": true}))
	writeLog(t, logPath, events)
	state, rows, _, err = store.View(ctx, "s", logPath, -1, -1, 10, DefaultBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Pending) != 0 || state.PendingRowID != "" || len(rows) != 1 || rows[0].ID != "seq-1" || rows[0].UpdatedSeq != 2 || len(rows[0].Events) != 2 || rows[0].Events[1].Data["auto"] != true {
		t.Fatalf("answer state=%+v rows=%+v", state, rows)
	}
}

func TestIndexRebuildsWhenAuthoritativeLogChanges(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	writeLog(t, logPath, []event.Event{ev(1, event.UserInput, map[string]any{"text": "one"}), ev(2, event.ModelTurn, map[string]any{"text": "old"})})
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first, err := store.CatchUp(ctx, "s", logPath, -1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Generation != 0 {
		t.Fatalf("first build generation=%d, want 0", first.Generation)
	}
	// Same sequence count and nearly identical size: source metadata plus the
	// indexed boundary must prevent an old row masquerading as current.
	newer := []event.Event{ev(1, event.UserInput, map[string]any{"text": "one"}), ev(2, event.ModelTurn, map[string]any{"text": "new"})}
	writeLog(t, logPath, newer)
	rebuilt, err := store.CatchUp(ctx, "s", logPath, -1)
	if err != nil {
		t.Fatal(err)
	}
	row, err := store.Detail(ctx, "s", "seq-2")
	if err != nil {
		t.Fatal(err)
	}
	if got := row.Events[0].Data["text"]; got != "new" {
		t.Fatalf("stale row text=%v", got)
	}
	// The rebuild starts a new generation that every later read reports; an
	// ordinary append keeps it.
	if rebuilt.Generation == 0 {
		t.Fatal("rebuild kept generation 0")
	}
	if g, err := store.Generation(ctx, "s"); err != nil || g != rebuilt.Generation {
		t.Fatalf("Generation=%d err=%v, want %d", g, err, rebuilt.Generation)
	}
	writeLog(t, logPath, append(newer, ev(3, event.ModelTurn, map[string]any{"text": "more"})))
	appended, _, _, err := store.ChangesSince(ctx, "s", logPath, -1, -1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if appended.IndexedThrough != 3 || appended.Generation != rebuilt.Generation {
		t.Fatalf("append: through=%d generation=%d, want 3 and %d", appended.IndexedThrough, appended.Generation, rebuilt.Generation)
	}
}

func TestIndexDetectsSameSizeReplacementWithChangedMiddle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	original := []event.Event{
		ev(1, event.UserInput, map[string]any{"text": strings.Repeat("f", 400)}),
		ev(2, event.ModelTurn, map[string]any{"text": "middle-old"}),
		ev(3, event.ModelTurn, map[string]any{"text": strings.Repeat("l", 400)}),
	}
	writeLog(t, logPath, original)
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CatchUp(ctx, "s", logPath, -1); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	changed := append([]event.Event(nil), original...)
	changed[1] = ev(2, event.ModelTurn, map[string]any{"text": "middle-new"})
	// Rewrite the existing inode with the same byte count. The unchanged first
	// line and final 256-byte boundary leave mtime as the replacement evidence.
	writeLog(t, logPath, changed)
	after, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() != after.Size() {
		t.Fatal("test replacement must preserve size")
	}
	later := before.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(logPath, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CatchUp(ctx, "s", logPath, -1); err != nil {
		t.Fatal(err)
	}
	row, err := store.Detail(ctx, "s", "seq-2")
	if err != nil {
		t.Fatal(err)
	}
	if got := row.Events[0].Data["text"]; got != "middle-new" {
		t.Fatalf("replacement left stale middle row: %v", got)
	}
}

func TestOlderDurableBoundaryDoesNotRebuildAfterOrdinaryAppend(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	writeLog(t, logPath, []event.Event{ev(1, event.ModelTurn, map[string]any{"text": "first"})})
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CatchUp(ctx, "s", logPath, -1); err != nil {
		t.Fatal(err)
	}
	captured, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	line, err := json.Marshal(ev(2, event.ModelTurn, map[string]any{"text": "second"}))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Make the mtime difference deterministic on coarse filesystems. It belongs to
	// the larger observation and must not be compared to the captured byte cap.
	later := captured.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(logPath, later, later); err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_row_rebuild BEFORE DELETE ON rows BEGIN SELECT RAISE(FAIL, 'unexpected rebuild'); END`); err != nil {
		t.Fatal(err)
	}

	state, err := store.CatchUpBounded(ctx, "s", logPath, 1, captured.Size())
	if err != nil || state.IndexedThrough != 1 {
		t.Fatalf("older boundary rebuilt the index: state=%+v err=%v", state, err)
	}
	state, err = store.CatchUpBounded(ctx, "s", logPath, 2, current.Size())
	if err != nil || state.IndexedThrough != 2 {
		t.Fatalf("newer boundary did not catch up incrementally: state=%+v err=%v", state, err)
	}
	for _, id := range []string{"seq-1", "seq-2"} {
		if _, err := store.Detail(ctx, "s", id); err != nil {
			t.Fatalf("detail %s: %v", id, err)
		}
	}
}

func TestCatchUpHonorsExplicitDurableBoundAndCompleteLines(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	writeLog(t, logPath, []event.Event{
		ev(1, event.ModelTurn, map[string]any{"text": "committed"}),
		ev(2, event.ModelTurn, map[string]any{"text": "visible but not committed"}),
	})
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state, err := store.CatchUp(ctx, "s", logPath, 0)
	if err != nil || state.IndexedThrough != 0 {
		t.Fatalf("empty durable bound indexed file bytes: state=%+v err=%v", state, err)
	}
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	committedOffset := int64(strings.IndexByte(string(contents), '\n') + 1)
	state, err = store.CatchUpBounded(ctx, "s", logPath, 1, committedOffset)
	if err != nil || state.IndexedThrough != 1 {
		t.Fatalf("durable bound not honored: state=%+v err=%v", state, err)
	}
	if _, err := store.Detail(ctx, "s", "seq-2"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("uncommitted row is indexed: %v", err)
	}

	partialPath := filepath.Join(dir, "partial.jsonl")
	line, _ := json.Marshal(ev(1, event.ModelTurn, map[string]any{"text": "partial"}))
	if err := os.WriteFile(partialPath, line, 0o600); err != nil {
		t.Fatal(err)
	}
	partial, err := Open(filepath.Join(dir, "partial.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	state, err = partial.CatchUp(ctx, "partial", partialPath, -1)
	if err != nil || state.IndexedThrough != 0 {
		t.Fatalf("unterminated record was indexed: state=%+v err=%v", state, err)
	}
	f, err := os.OpenFile(partialPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{'\n'}); err != nil {
		t.Fatal(err)
	}
	f.Close()
	state, err = partial.CatchUp(ctx, "partial", partialPath, -1)
	if err != nil || state.IndexedThrough != 1 {
		t.Fatalf("completed record was not indexed: state=%+v err=%v", state, err)
	}
}

func TestChangesSinceCoalescesSharedAheadIndex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	writeLog(t, logPath, []event.Event{
		ev(1, event.ModelTurn, map[string]any{"text": "first"}),
		ev(2, event.ModelTurn, map[string]any{"text": "last"}),
		ev(3, event.SessionIdle, map[string]any{"report": "last"}),
	})
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CatchUp(ctx, "s", logPath, -1); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	oldBoundary := int64(strings.IndexByte(string(contents), '\n') + 1)
	snapshot, snapshotRows, _, err := store.View(ctx, "s", logPath, 1, oldBoundary, 20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.IndexedThrough != 3 || slices.ContainsFunc(snapshotRows, func(row Row) bool { return row.ID == "seq-2" }) {
		t.Fatalf("snapshot state/rows disagree at shared watermark: state=%+v rows=%+v", snapshot, snapshotRows)
	}
	state, rows, deleted, err := store.ChangesSince(ctx, "s", logPath, 1, oldBoundary, 0)
	if err != nil {
		t.Fatal(err)
	}
	if state.IndexedThrough != 3 {
		t.Fatalf("advertised cursor=%d, want shared watermark 3", state.IndexedThrough)
	}
	if !slices.Contains(deleted, "seq-2") {
		t.Fatalf("coalesced changes missed old-row deletion: deleted=%v rows=%v", deleted, rows)
	}
	for _, row := range rows {
		if row.UpdatedSeq > state.IndexedThrough {
			t.Fatalf("row version %d outruns snapshot %d", row.UpdatedSeq, state.IndexedThrough)
		}
	}

	// Two streams can observe the same already-ahead shared index independently;
	// neither may receive only its triggering event while advertising seq 3.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, _, tombstones, err := store.ChangesSince(ctx, "s", logPath, 1, oldBoundary, 0)
			if err == nil && (st.IndexedThrough != 3 || !slices.Contains(tombstones, "seq-2")) {
				err = fmt.Errorf("incomplete shared handoff: state=%+v tombstones=%v", st, tombstones)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenMakesTranscriptIndexPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not provide Unix permission semantics")
	}
	dir := filepath.Join(t.TempDir(), ".ycc")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session-view.sqlite")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, check := range []struct {
		path string
		want os.FileMode
	}{{dir, 0o700}, {path, 0o600}} {
		info, err := os.Stat(check.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != check.want {
			t.Fatalf("mode %s=%#o, want %#o", check.path, got, check.want)
		}
	}
	companions, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, companion := range companions {
		info, err := os.Stat(companion)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("SQLite companion %s mode=%#o is not private", companion, info.Mode().Perm())
		}
	}
}

// The stamped user_version must equal schemaVersion, or every daemon start
// would see a "stale" index and drop/rebuild it.
func TestOpenStampsCurrentSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "view.sqlite")
	for i := 0; i < 2; i++ {
		store, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := store.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			t.Fatal(err)
		}
		store.Close()
		if version != schemaVersion {
			t.Fatalf("open %d: user_version=%d, want %d", i, version, schemaVersion)
		}
	}
}

// Review rows are rendered from page summaries: the verdict heading and the
// reviewed snapshot (which links to GetWorkingChanges) must survive them.
func TestReviewSummaryKeepsVerdictAndSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	review := map[string]any{
		"reviewer": "opus", "model": "opus", "logical_model": "opus-4", "verdict": "revise", "round": 2,
		"findings": 3, "findings_by_severity": map[string]any{"high": 1, "low": 2}, "task": "0042",
		"reviewed_snapshot_id": "ws_abc", "summary": "fix it", "role": "reviewer", "internal_only": "x",
	}
	writeLog(t, logPath, []event.Event{ev(1, event.ReviewSubmitted, review)})
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, rows, _, err := store.View(ctx, "s", logPath, -1, -1, 10, DefaultBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Events) != 1 {
		t.Fatalf("rows=%+v", rows)
	}
	data := rows[0].Events[0].Data
	for _, k := range []string{"reviewer", "logical_model", "verdict", "round", "findings", "findings_by_severity", "task", "reviewed_snapshot_id", "summary"} {
		if _, ok := data[k]; !ok {
			t.Errorf("summary dropped %q: %v", k, data)
		}
	}
	if _, ok := data["internal_only"]; ok {
		t.Errorf("summary kept a non-presentation key: %v", data)
	}
}

// A log that is truncated and then appended past the hole (a working-tree
// checkout restoring an older copy, a restore from backup) loses events. The
// survivors are still ordered, so the session must remain openable for reading
// and live tailing instead of failing every request on a missing seq forever.
func TestIndexToleratesLostEventsBehindForwardGap(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	complete := []event.Event{
		ev(1, event.UserInput, map[string]any{"text": "one"}),
		ev(2, event.ModelTurn, map[string]any{"text": "two"}),
		ev(3, event.ModelTurn, map[string]any{"text": "three"}),
	}
	writeLog(t, logPath, complete)
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err = store.CatchUp(ctx, "s", logPath, -1); err != nil {
		t.Fatal(err)
	}

	// The file is rolled back to its first event, then the live writer continues
	// from sequence 5, leaving 2..4 unaccounted for.
	writeLog(t, logPath, []event.Event{
		complete[0],
		ev(5, event.ModelTurn, map[string]any{"text": "five"}),
		ev(6, event.SessionIdle, map[string]any{"report": "done"}),
	})
	state, err := store.CatchUp(ctx, "s", logPath, -1)
	if err != nil {
		t.Fatalf("catch-up over a forward gap: %v", err)
	}
	if state.IndexedThrough != 6 || state.Phase != "idle" {
		t.Fatalf("state=%+v, want indexed through 6 and idle", state)
	}
	if _, err := store.Detail(ctx, "s", "seq-5"); err != nil {
		t.Fatalf("detail for an event after the gap: %v", err)
	}
	// A client whose cursor fell inside the lost range resumes at the next
	// surviving update rather than failing or replaying rows behind its cursor.
	_, changed, _, err := store.ChangesSince(ctx, "s", logPath, -1, -1, 3)
	if err != nil {
		t.Fatalf("changes since a cursor inside the gap: %v", err)
	}
	if len(changed) == 0 {
		t.Fatal("no updates after a cursor inside the gap")
	}
	for _, row := range changed {
		if row.PositionSeq <= 3 {
			t.Fatalf("replayed row %s at or behind the cursor: %+v", row.ID, row)
		}
	}
}

// Sequence numbers are the reader's ordering proof. A repeat means something other
// than the session's writer appended to the log. The first event recorded for a
// number wins and later ones are dropped, so the damaged log still opens: the
// index is a presentation projection, while the log keeps every record.
func TestIndexKeepsFirstEventForRepeatedSequence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	writeLog(t, logPath, []event.Event{
		ev(1, event.UserInput, map[string]any{"text": "one"}),
		ev(2, event.ModelTurn, map[string]any{"text": "two"}),
		ev(2, event.ModelTurn, map[string]any{"text": "again"}),
		ev(3, event.SessionIdle, map[string]any{"report": "done"}),
	})
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state, err := store.CatchUp(ctx, "s", logPath, -1)
	if err != nil {
		t.Fatalf("catch-up over a repeated sequence: %v", err)
	}
	if state.IndexedThrough != 3 {
		t.Fatalf("indexed through %d, want 3", state.IndexedThrough)
	}
	row, err := store.Detail(ctx, "s", "seq-2")
	if err != nil {
		t.Fatal(err)
	}
	if got := row.Events[0].Data["text"]; got != "two" {
		t.Fatalf("kept the later duplicate (seq-2 text=%v), want the first", got)
	}
}

// plan_only_changed drives state.plan_only and shows as a transcript row; the
// model-facing plan_only_delivered note does not.
func TestPlanOnlyStateAndRows(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events := []event.Event{
		ev(1, event.SessionStarted, map[string]any{"mode": "chat"}),
		ev(2, event.PlanOnlyChanged, map[string]any{"plan_only": true}),
		ev(3, event.PlanOnlyDelivered, map[string]any{"plan_only": true, "text": "[plan only: on] ..."}),
	}
	writeLog(t, path, events)
	state, err := store.CatchUp(ctx, "s", path, -1)
	if err != nil || !state.PlanOnly {
		t.Fatalf("state = %+v, %v", state, err)
	}
	rows, _, err := store.Page(ctx, "s", 0, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[1].ID != "seq-2" || rows[1].Events[0].Data["plan_only"] != true {
		t.Fatalf("rows = %+v", rows)
	}
	events = append(events, ev(4, event.PlanOnlyChanged, map[string]any{"plan_only": false}))
	writeLog(t, path, events)
	if state, err = store.CatchUp(ctx, "s", path, -1); err != nil || state.PlanOnly {
		t.Fatalf("after off: state = %+v, %v", state, err)
	}
}

// task_focus events fold into state.focus_tasks: distinct, first seen first,
// whichever transcript page they fall on.
func TestFocusTasksState(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events := []event.Event{
		ev(1, event.SessionStarted, map[string]any{"mode": "work"}),
		ev(2, event.TaskFocus, map[string]any{"task": "0466", "title": "A"}),
		ev(3, event.TaskFocus, map[string]any{"task": ""}),
		ev(4, event.TaskFocus, map[string]any{"task": "0470"}),
		ev(5, event.TaskFocus, map[string]any{"task": "0466"}),
	}
	writeLog(t, path, events)
	state, err := store.CatchUp(ctx, "s", path, -1)
	if err != nil || !reflect.DeepEqual(state.FocusTasks, []string{"0466", "0470"}) {
		t.Fatalf("state.FocusTasks = %v, %v", state.FocusTasks, err)
	}
}

// A fork's marker leaves it idle with no gate, whatever its copied prefix was
// doing, and keeps the parent link for its row.
func TestSessionForkedMarkerIdlesAndDropsQuestion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	writeLog(t, logPath, []event.Event{
		ev(1, event.SessionStarted, nil),
		ev(2, event.SessionIdle, map[string]any{"awaiting_jobs": true}),
		ev(3, event.QuestionAsked, map[string]any{"question": "Which?"}),
		ev(4, event.SessionIdle, map[string]any{"awaiting_jobs": true}),
		{Seq: 5, TS: time.Unix(5, 0).UTC(), Actor: "coordinator", Type: event.SessionForked, Data: map[string]any{"parent": "s_p", "at_seq": 6}},
	})
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state, rows, _, err := store.View(ctx, "s", logPath, -1, -1, 10, DefaultBytes)
	if err != nil {
		t.Fatal(err)
	}
	// A fork's copied jobs are settled (job_claimed), so it waits only for input.
	if state.Phase != "idle" || state.AwaitingJobs || len(state.Pending) != 0 || state.PendingRowID != "" {
		t.Fatalf("state = %+v", state)
	}
	last := rows[len(rows)-1].Events[0]
	if last.Type != event.SessionForked || last.Data["parent"] != "s_p" || last.Data["at_seq"] != float64(6) {
		t.Fatalf("marker row = %+v", last)
	}
}

// Subscription bookkeeping makes no transcript row (a switch's notice does),
// so it does not keep the idle report from replacing the identical final
// model text.
func TestSubscriptionEventsMakeNoRows(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	store, err := Open(filepath.Join(dir, "view.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	switched := ev(4, event.SubscriptionSwitched, map[string]any{"provider": "anthropic", "from_account_id": "a", "to_account_id": "b", "reason": "cooldown"})
	switched.Actor = "implementer"
	writeLog(t, path, []event.Event{
		ev(1, event.SessionStarted, map[string]any{"mode": "chat"}),
		ev(2, event.ModelTurn, map[string]any{"text": "done"}),
		ev(3, event.SubscriptionAssigned, map[string]any{"provider": "anthropic", "account_id": "a"}),
		switched,
		ev(5, event.SessionIdle, map[string]any{"report": "done"}),
	})
	if _, err := store.CatchUp(ctx, "s", path, -1); err != nil {
		t.Fatal(err)
	}
	rows, _, err := store.Page(ctx, "s", 0, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"seq-1", "seq-5"}) {
		t.Fatalf("rows = %v, want the start and the idle report only", ids)
	}
}

func TestQuestionRowIDRoundTrip(t *testing.T) {
	if got := QuestionSeq(QuestionRowID(42)); got != 42 {
		t.Fatalf("round trip = %d", got)
	}
	for _, id := range []string{"", "seq-", "seq-0", "seq-x", "row-42", "42"} {
		if got := QuestionSeq(id); got != 0 {
			t.Fatalf("QuestionSeq(%q) = %d", id, got)
		}
	}
}
