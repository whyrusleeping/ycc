package orchestrator

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/whyrusleeping/gollama"

	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/git"
)

type failEventRecorder struct {
	mu     sync.Mutex
	failAt event.Type
	failed error
	events []event.Event
}

type failSaveJournal struct {
	inner  finalizationJournal
	failAt int
	saves  int
}

func (j *failSaveJournal) Load() (*finalizationRecord, error) { return j.inner.Load() }

func (j *failSaveJournal) Save(record *finalizationRecord) error {
	j.saves++
	if j.saves == j.failAt {
		return errors.New("journal disk full")
	}
	return j.inner.Save(record)
}

func (r *failEventRecorder) Record(actor string, typ event.Type, data map[string]any) event.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed != nil {
		return event.Event{}
	}
	if typ == r.failAt {
		r.failed = errors.New("event disk full")
		return event.Event{}
	}
	ev := event.Event{Seq: len(r.events) + 1, Actor: actor, Type: typ, Data: data}
	r.events = append(r.events, ev)
	return ev
}

func (r *failEventRecorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

func setupFinalizationRepo(t *testing.T) (string, *git.Repo, *git.Baseline, *docs.Store) {
	t.Helper()
	ws := t.TempDir()
	repo, err := git.Open(ws)
	if err != nil {
		t.Fatal(err)
	}
	store := docs.NewStore(ws)
	task, err := store.Create("recover commit", "## Description\n\nKeep intent.\n\n## Acceptance criteria\n\n- works\n\n## Work log\n\n- evidence\n", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(task.ID, func(task *docs.Task) { task.Status = docs.StatusInReview }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "owned.txt"), []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, ws, "add", "-A")
	gitRun(t, ws, "commit", "-m", "seed task")
	// This staged change predates the task baseline and must survive every retry.
	if err := os.WriteFile(filepath.Join(ws, "unrelated.txt"), []byte("user work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, ws, "add", "unrelated.txt")
	repo, err = git.Open(ws)
	if err != nil {
		t.Fatal(err)
	}
	baseline := repo.OpenBaseline()
	if err := repo.PersistBaseline("finalization-test", baseline); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "owned.txt"), []byte("after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return ws, repo, baseline, store
}

func finalizationDeps(ws string, repo *git.Repo, baseline *git.Baseline, store *docs.Store, recorder event.Recorder) *Deps {
	return &Deps{
		Workspace: ws, Repo: repo, Baseline: baseline, Docs: store,
		Emitter: event.NewEmitter(recorder, "coordinator"),
	}
}

func callCommit(t *testing.T, d *Deps) (string, bool) {
	t.Helper()
	result, err := commitTool(d).Call(context.Background(), map[string]any{
		"task_id": "0001", "message": "finish safely", "outcome": "Implemented and verified recovery.",
	})
	if err != nil {
		t.Fatal(err)
	}
	return result.Content, result.IsError
}

// A commit that finalizes a task reports the session's work done with the
// canonical task id and lists its notes in the result; a chat commit without
// a task reports work done with no task id, and a failed commit nothing.
func TestCommitReportsWorkDone(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	var calls []string
	d.WorkDone = func(taskID string) []string {
		calls = append(calls, taskID)
		return []string{"session notice cleared"}
	}
	commit := func(tool *gollama.Tool, args map[string]any) *gollama.ToolResult {
		res, err := tool.Call(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := commit(commitTool(d), map[string]any{"task_id": "0099", "message": "m", "outcome": "o"}); !res.IsError || len(calls) != 0 {
		t.Fatalf("failed commit: %q, WorkDone calls %q", res.Content, calls)
	}
	// Any commit completes work: a chat commit without a task reports it with
	// no task id.
	if res := commit(chatCommitTool(d, docs.ChatCommit), map[string]any{"message": "no task", "paths": []any{"unrelated.txt"}}); res.IsError ||
		!strings.Contains(res.Content, "\n- session notice cleared") || len(calls) != 1 || calls[0] != "" {
		t.Fatalf("chat commit without a task: %q, WorkDone calls %q", res.Content, calls)
	}
	calls = nil
	res := commit(commitTool(d), map[string]any{"task_id": "1", "message": "finish safely", "outcome": "Implemented."})
	if res.IsError || !strings.Contains(res.Content, "\n- session notice cleared") || len(calls) != 1 || calls[0] != "0001" {
		t.Fatalf("task commit: %q, WorkDone calls %q", res.Content, calls)
	}
	// A retry replays the completed finalization: nothing new completes, so a
	// notice set since then stays.
	head := gitRun(t, ws, "rev-parse", "HEAD")
	res = commit(commitTool(d), map[string]any{"task_id": "0001", "message": "finish safely", "outcome": "Implemented."})
	if res.IsError || strings.Contains(res.Content, "session notice cleared") || len(calls) != 1 || gitRun(t, ws, "rev-parse", "HEAD") != head {
		t.Fatalf("replayed commit: %q, WorkDone calls %q", res.Content, calls)
	}
}

func TestCommitFinalizationRestoresAfterHookFailureAndRetryIsIdempotent(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	hook := filepath.Join(ws, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho policy says no >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	before, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "policy says no") {
		t.Fatalf("hook failure = error %v, %q", failed, got)
	}
	afterFailure, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	if afterFailure.Status != before.Status || afterFailure.Body != before.Body {
		t.Fatalf("failed commit left task completed or compacted: before=%+v after=%+v", before, afterFailure)
	}
	if staged := gitRun(t, ws, "diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "unrelated.txt" {
		t.Fatalf("failed scoped commit changed unrelated index: %q", staged)
	}
	// Fix both the rejected source and its task evidence. A retry must renew the
	// pre-commit snapshot rather than wedging on the first Completion.Before.
	if err := os.WriteFile(filepath.Join(ws, "owned.txt"), []byte("after hook fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update("0001", func(task *docs.Task) {
		task.Body += "\n- hook rejection fixed and reverified\n"
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if got, failed := callCommit(t, d); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("retry = error %v, %q", failed, got)
	}
	count := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD"))
	completed, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	body := completed.Body
	if completed.Status != docs.StatusDone || !strings.Contains(body, "Implemented and verified recovery.") {
		t.Fatalf("retry did not complete task: %+v", completed)
	}
	committedTask := gitRun(t, ws, "show", "HEAD:backlog/0001-recover-commit.md")
	if !strings.Contains(committedTask, "status: done") || !strings.Contains(committedTask, "Implemented and verified recovery.") {
		t.Fatalf("accepted commit does not contain completed outcome:\n%s", committedTask)
	}
	if got := gitRun(t, ws, "show", "HEAD:owned.txt"); got != "after hook fix\n" {
		t.Fatalf("retry committed stale rejected source: %q", got)
	}
	if got, failed := callCommit(t, d); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("already committed retry = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD")); got != count {
		t.Fatalf("already committed retry created another commit: before=%s after=%s", count, got)
	}
	again, _ := store.Get("0001")
	if again.Body != body {
		t.Fatal("already committed retry compacted the task again")
	}
	if staged := gitRun(t, ws, "diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "unrelated.txt" {
		t.Fatalf("successful scoped commit consumed unrelated index: %q", staged)
	}
	if names := gitRun(t, ws, "show", "--pretty=format:", "--name-only", "HEAD"); strings.Contains(names, "unrelated.txt") {
		t.Fatalf("scoped commit included unrelated work:\n%s", names)
	}
}

func TestCommitFinalizationResumesCreatedCommitAfterHeadUpdateFailure(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	branchRef := strings.TrimSpace(gitRun(t, ws, "symbolic-ref", "HEAD"))
	lockPath := filepath.Join(ws, ".git", filepath.FromSlash(branchRef)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte("locked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	beforeHead := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "advance HEAD") {
		t.Fatalf("HEAD update failure = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD")); got != beforeHead {
		t.Fatalf("failed HEAD CAS moved HEAD: before=%s after=%s", beforeHead, got)
	}
	if task, _ := store.Get("0001"); task.Status == docs.StatusDone {
		t.Fatalf("uninstalled created commit left task done: %+v", task)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	reopened, err := git.OpenExisting(ws)
	if err != nil {
		t.Fatal(err)
	}
	reloadedBaseline, err := reopened.LoadBaseline("finalization-test")
	if err != nil {
		t.Fatal(err)
	}
	restarted := finalizationDeps(ws, reopened, reloadedBaseline, docs.NewStore(ws), &captureRec{})
	if got, failed := callCommit(t, restarted); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("created commit restart retry = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD")); got == beforeHead {
		t.Fatal("created commit retry did not advance HEAD")
	}
}

func TestCommitFinalizationRetainsInstalledCommitUntilIndexPublicationRecovers(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	hook := filepath.Join(ws, ".git", "hooks", "pre-commit")
	script := `#!/bin/sh
set -eu
gitdir=$(git rev-parse --absolute-git-dir)
mv "$gitdir/index" "$gitdir/index.saved"
mkdir "$gitdir/index"
rm "$0"
`
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "selected index paths remain pending") {
		t.Fatalf("index publication failure = error %v, %q", failed, got)
	}
	committedHead := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	if task, _ := store.Get("0001"); task.Status != docs.StatusDone {
		t.Fatalf("installed commit rolled its task back: %+v", task)
	}
	committedTask := gitRun(t, ws, "show", "HEAD:backlog/0001-recover-commit.md")
	if !strings.Contains(committedTask, "status: done") {
		t.Fatalf("installed commit lacks completed task:\n%s", committedTask)
	}

	indexPath := filepath.Join(ws, ".git", "index")
	if err := os.Remove(indexPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(indexPath+".saved", indexPath); err != nil {
		t.Fatal(err)
	}
	reopened, err := git.OpenExisting(ws)
	if err != nil {
		t.Fatal(err)
	}
	reloadedBaseline, err := reopened.LoadBaseline("finalization-test")
	if err != nil {
		t.Fatal(err)
	}
	restarted := finalizationDeps(ws, reopened, reloadedBaseline, docs.NewStore(ws), &captureRec{})
	if got, failed := callCommit(t, restarted); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("index recovery retry = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD")); got != committedHead {
		t.Fatalf("index recovery duplicated commit: before=%s after=%s", committedHead, got)
	}
	if staged := strings.TrimSpace(gitRun(t, ws, "diff", "--cached", "--name-only")); staged != "unrelated.txt" {
		t.Fatalf("index recovery broadened or consumed unrelated staging: %q", staged)
	}
}

// An installed commit whose index publication failed, followed by another
// commit on top of it, still finalizes: the retry recognizes the commit in HEAD
// history and advances only still-stale index paths to HEAD's versions.
func TestCommitFinalizationRecoversInstalledCommitUnderDescendantHead(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	hook := filepath.Join(ws, ".git", "hooks", "pre-commit")
	script := `#!/bin/sh
set -eu
gitdir=$(git rev-parse --absolute-git-dir)
mv "$gitdir/index" "$gitdir/index.saved"
mkdir "$gitdir/index"
rm "$0"
`
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "selected index paths remain pending") {
		t.Fatalf("index publication failure = error %v, %q", failed, got)
	}
	taskCommit := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	indexPath := filepath.Join(ws, ".git", "index")
	if err := os.Remove(indexPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(indexPath+".saved", indexPath); err != nil {
		t.Fatal(err)
	}

	// Another session commits a newer owned.txt on top of the task commit
	// without touching the real index.
	newer := filepath.Join(t.TempDir(), "newer.txt")
	if err := os.WriteFile(newer, []byte("newer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(gitRun(t, ws, "hash-object", "-w", newer))
	index := filepath.Join(t.TempDir(), "index")
	cmd := exec.Command("sh", "-c", `GIT_INDEX_FILE="$1" git read-tree HEAD && GIT_INDEX_FILE="$1" git update-index --cacheinfo 100644,"$2",owned.txt && GIT_INDEX_FILE="$1" git write-tree`, "sh", index, blob)
	cmd.Dir = ws
	tree, err := cmd.Output()
	if err != nil {
		t.Fatalf("build descendant tree: %v", err)
	}
	descendant := strings.TrimSpace(gitRun(t, ws, "commit-tree", strings.TrimSpace(string(tree)), "-p", taskCommit, "-m", "newer work"))
	gitRun(t, ws, "update-ref", "HEAD", descendant, taskCommit)

	reopened, err := git.OpenExisting(ws)
	if err != nil {
		t.Fatal(err)
	}
	reloadedBaseline, err := reopened.LoadBaseline("finalization-test")
	if err != nil {
		t.Fatal(err)
	}
	recorder := &captureRec{}
	restarted := finalizationDeps(ws, reopened, reloadedBaseline, docs.NewStore(ws), recorder)
	if got, failed := callCommit(t, restarted); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("descendant-HEAD recovery = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD")); got != descendant {
		t.Fatalf("recovery moved HEAD: got %s want %s", got, descendant)
	}
	if got := gitRun(t, ws, "show", ":owned.txt"); got != "newer\n" {
		t.Fatalf("stale owned.txt index entry not advanced to HEAD: %q", got)
	}
	if staged := strings.TrimSpace(gitRun(t, ws, "diff", "--cached", "--name-only")); staged != "unrelated.txt" {
		t.Fatalf("recovery staged reverts or consumed unrelated staging: %q", staged)
	}
	if len(recorder.events) != 2 {
		t.Fatalf("recovery events = %+v", recorder.events)
	}
}

func TestCommitFinalizationRestoresTaskWhenCompletedCheckpointFails(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	before, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	path, err := repo.FinalizationPath("0001")
	if err != nil {
		t.Fatal(err)
	}
	journal := &failSaveJournal{inner: fileFinalizationJournal{path: path}, failAt: 2}
	_, _, err = finalizeTaskWithJournal(context.Background(), d, "0001", "finish safely", "Implemented and verified recovery.", nil, journal, new([]string))
	if err == nil || !strings.Contains(err.Error(), "record completed task state") || !strings.Contains(err.Error(), "task was restored") {
		t.Fatalf("completed checkpoint failure = %v", err)
	}
	after, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.Body != before.Body {
		t.Fatalf("checkpoint failure left completed task: before=%+v after=%+v", before, after)
	}
	if got, failed := callCommit(t, d); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("checkpoint retry = error %v, %q", failed, got)
	}
}

func TestCommitFinalizationAcceptsLegacyDoneAndAlreadyCommittedNoOp(t *testing.T) {
	t.Run("legacy done is compacted and committed", func(t *testing.T) {
		ws, repo, baseline, store := setupFinalizationRepo(t)
		if _, err := store.Update("0001", func(task *docs.Task) { task.Status = docs.StatusDone }); err != nil {
			t.Fatal(err)
		}
		d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
		if got, failed := callCommit(t, d); failed || !strings.Contains(got, "committed ") {
			t.Fatalf("legacy done commit = error %v, %q", failed, got)
		}
		if task, _ := store.Get("0001"); task.Status != docs.StatusDone || !strings.Contains(task.Body, "Implemented and verified recovery.") {
			t.Fatalf("legacy done task was not finalized: %+v", task)
		}
	})

	t.Run("already committed done is a no-op", func(t *testing.T) {
		ws, _, _, store := setupFinalizationRepo(t)
		if err := os.WriteFile(filepath.Join(ws, "owned.txt"), []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Update("0001", func(task *docs.Task) { task.Status = docs.StatusDone }); err != nil {
			t.Fatal(err)
		}
		gitRun(t, ws, "add", "backlog/0001-recover-commit.md")
		gitRun(t, ws, "commit", "-m", "legacy completion")
		repo, err := git.Open(ws)
		if err != nil {
			t.Fatal(err)
		}
		baseline := repo.OpenBaseline()
		beforeCount := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD"))
		recorder := &captureRec{}
		d := finalizationDeps(ws, repo, baseline, store, recorder)
		if got, failed := callCommit(t, d); failed || !strings.Contains(got, "committed ") {
			t.Fatalf("already committed no-op = error %v, %q", failed, got)
		}
		if afterCount := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD")); afterCount != beforeCount {
			t.Fatalf("no-op created commit: before=%s after=%s", beforeCount, afterCount)
		}
		if len(recorder.events) != 0 {
			t.Fatalf("no-op emitted new finalization events: %+v", recorder.events)
		}
	})
}

func TestCommitFinalizationStopsBeforeMutationWhenEventLogFailed(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	recorder := &failEventRecorder{failed: errors.New("event disk full")}
	d := finalizationDeps(ws, repo, baseline, store, recorder)
	before, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "event log is unavailable") {
		t.Fatalf("terminal event failure = error %v, %q", failed, got)
	}
	after, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.Body != before.Body {
		t.Fatalf("terminal event failure mutated task: before=%+v after=%+v", before, after)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD")); got != head {
		t.Fatalf("terminal event failure moved HEAD from %s to %s", head, got)
	}
}

func TestCommitFinalizationResumesEventPublicationAfterRestart(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	failedRecorder := &failEventRecorder{failAt: event.CommitMade}
	d := finalizationDeps(ws, repo, baseline, store, failedRecorder)
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "finalization event publication is pending") {
		t.Fatalf("event failure = error %v, %q", failed, got)
	}
	commits := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD"))
	if task, _ := store.Get("0001"); task.Status != docs.StatusDone {
		t.Fatalf("real commit did not retain completed task: %+v", task)
	}

	// A restarted session has a fresh event writer. It consumes the journal rather
	// than requiring a changeset from the now-moved baseline or creating a commit.
	healthy := &captureRec{}
	reopened, err := git.OpenExisting(ws)
	if err != nil {
		t.Fatal(err)
	}
	reloadedBaseline, err := reopened.LoadBaseline("finalization-test")
	if err != nil {
		t.Fatal(err)
	}
	restarted := finalizationDeps(ws, reopened, reloadedBaseline, docs.NewStore(ws), healthy)
	if got, failed := callCommit(t, restarted); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("restart retry = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD")); got != commits {
		t.Fatalf("event retry created another commit: before=%s after=%s", commits, got)
	}
	if len(healthy.events) != 1 || healthy.events[0].Type != event.CommitMade {
		t.Fatalf("restart published wrong pending events: %+v", healthy.events)
	}
	if healthy.events[0].Data["finalization_id"] == "" {
		t.Fatal("pending event lacks stable finalization identity")
	}
}

func TestCommitFinalizationResumesInterruptedTaskTransition(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	preflight, err := d.changeset("0001")
	if err != nil {
		t.Fatal(err)
	}
	completion, err := store.PrepareCompletion("0001", "Implemented and verified recovery.", "finish safely")
	if err != nil {
		t.Fatal(err)
	}
	path, err := repo.FinalizationPath("0001")
	if err != nil {
		t.Fatal(err)
	}
	record := &finalizationRecord{
		Version: finalizationRecordVersion, TaskID: "0001", Message: "finish safely",
		Outcome: "Implemented and verified recovery.", BaselineID: preflight.BaselineID, FinalizationID: preflight.ID,
		Phase: finalizationPrepared, Completion: completion,
	}
	if err := saveFinalization(path, record); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyCompletion(completion, true); err != nil {
		t.Fatal(err)
	}
	// Simulate process loss before recording task_completed: rebuild repository,
	// baseline, document store, emitter, and journal state from durable storage.
	reopened, err := git.OpenExisting(ws)
	if err != nil {
		t.Fatal(err)
	}
	reloadedBaseline, err := reopened.LoadBaseline("finalization-test")
	if err != nil {
		t.Fatal(err)
	}
	restarted := finalizationDeps(ws, reopened, reloadedBaseline, docs.NewStore(ws), &captureRec{})
	if got, failed := callCommit(t, restarted); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("interrupted retry = error %v, %q", failed, got)
	}
	if task, _ := store.Get("0001"); task.Status != docs.StatusDone {
		t.Fatalf("interrupted completion was not finalized: %+v", task)
	}
}

// A later session retrying a finalization prepared under an earlier baseline
// re-anchors it on its own baseline and carries the earlier scope, so the
// accepted implementation is committed rather than narrowed away.
func TestCommitFinalizationReanchorsRenewalFromDifferentBaseline(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	hook := filepath.Join(ws, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	original := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	if got, failed := callCommit(t, original); !failed {
		t.Fatalf("hook failure unexpectedly succeeded: %q", got)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}

	// A new session sees the implementation as preexisting, unchanged work.
	freshRepo, err := git.Open(ws)
	if err != nil {
		t.Fatal(err)
	}
	freshBaseline := freshRepo.OpenBaseline()
	if freshBaseline.ID == baseline.ID {
		t.Fatal("fresh session unexpectedly captured the original baseline")
	}
	fresh := finalizationDeps(ws, freshRepo, freshBaseline, docs.NewStore(ws), &captureRec{})
	if got, failed := callCommit(t, fresh); failed || !strings.Contains(got, "re-anchored") {
		t.Fatalf("different-baseline retry = error %v, %q", failed, got)
	}
	if task, _ := store.Get("0001"); task.Status != docs.StatusDone {
		t.Fatalf("different-baseline retry left task undone: %+v", task)
	}
	if got := gitRun(t, ws, "show", "HEAD:owned.txt"); got != "after\n" {
		t.Fatalf("implementation was not carried into the commit: %q", got)
	}
}

// A prepared commit that never landed because another commit moved HEAD past
// its parent is abandoned, and the retry commits the task on top of the new
// HEAD: the concurrent history is preserved and the task is not stuck.
func TestCommitFinalizationRecommitsAfterKnownHeadDivergence(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	branchRef := strings.TrimSpace(gitRun(t, ws, "symbolic-ref", "HEAD"))
	lockPath := filepath.Join(ws, ".git", filepath.FromSlash(branchRef)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte("locked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "advance HEAD") {
		t.Fatalf("initial HEAD failure = error %v, %q", failed, got)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	path, err := repo.FinalizationPath("0001")
	if err != nil {
		t.Fatal(err)
	}
	record, err := loadFinalization(path)
	if err != nil || record == nil || record.Commit == nil {
		t.Fatalf("load retained commit recovery = %+v, %v", record, err)
	}
	if _, err := store.ApplyCompletion(record.Completion, true); err != nil {
		t.Fatal(err)
	}
	record.Phase = finalizationTaskCompleted
	if err := saveFinalization(path, record); err != nil {
		t.Fatal(err)
	}

	parent := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD^{tree}"))
	cmd := exec.Command("git", "-C", ws, "commit-tree", tree, "-p", parent)
	cmd.Stdin = strings.NewReader("concurrent unrelated commit\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("create concurrent commit: %v: %s", err, out)
	}
	concurrent := strings.TrimSpace(string(out))
	gitRun(t, ws, "update-ref", "HEAD", concurrent, parent)

	if got, failed := callCommit(t, d); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("divergent retry = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD^")); got != concurrent {
		t.Fatalf("recommit did not build on the concurrent HEAD: parent=%s want=%s", got, concurrent)
	}
	if got := gitRun(t, ws, "show", "HEAD:owned.txt"); got != "after\n" {
		t.Fatalf("implementation not committed: %q", got)
	}
	if staged := gitRun(t, ws, "diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "unrelated.txt" {
		t.Fatalf("pre-existing staged work disturbed: %q", staged)
	}
	if task, _ := store.Get("0001"); task.Status != docs.StatusDone {
		t.Fatalf("recommitted task not done: %+v", task)
	}
}

func TestCommitFinalizationRejectsDirtyDoneNoOpNotPresentInHead(t *testing.T) {
	ws, _, _, store := setupFinalizationRepo(t)
	if _, err := store.Update("0001", func(task *docs.Task) { task.Status = docs.StatusDone }); err != nil {
		t.Fatal(err)
	}
	// Capturing now excludes both the implementation and dirty done task. An empty
	// scoped diff is not evidence that either was accepted into HEAD.
	repo, err := git.Open(ws)
	if err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, repo.OpenBaseline(), store, &captureRec{})
	beforeHead := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "done only in preexisting/unowned worktree state") {
		t.Fatalf("dirty done no-op = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD")); got != beforeHead {
		t.Fatalf("dirty done no-op moved HEAD: before=%s after=%s", beforeHead, got)
	}
}

func TestCommitFinalizationCanonicalizesTaskAlias(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	recorder := &captureRec{}
	d := finalizationDeps(ws, repo, baseline, store, recorder)
	call := func(id string) (string, bool) {
		result, err := commitTool(d).Call(context.Background(), map[string]any{
			"task_id": id, "message": "finish safely", "outcome": "Implemented and verified recovery.",
		})
		if err != nil {
			t.Fatal(err)
		}
		return result.Content, result.IsError
	}
	if got, failed := call("1"); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("alias commit = error %v, %q", failed, got)
	}
	beforeCount := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD"))
	if got, failed := call("1"); failed || !strings.Contains(got, "committed ") {
		t.Fatalf("alias repeat = error %v, %q", failed, got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-list", "--count", "HEAD")); got != beforeCount {
		t.Fatalf("alias repeat duplicated commit: before=%s after=%s", beforeCount, got)
	}
	if len(recorder.events) != 2 {
		t.Fatalf("canonical finalization emitted events more than once: %+v", recorder.events)
	}
	for _, ev := range recorder.events {
		if ev.Data["task"] != "0001" {
			t.Fatalf("event used noncanonical task id: %+v", ev)
		}
	}
	canonical, err := repo.FinalizationPath("0001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("canonical journal missing: %v", err)
	}
	alias, err := repo.FinalizationPath("1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(alias); !os.IsNotExist(err) {
		t.Fatalf("noncanonical alias journal exists: %v", err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// A commit rejected by a hook, followed by another session committing (HEAD
// fast-forwards), must not wedge the task: the retry re-inspects against the
// new HEAD and commits.
func TestCommitRetryAfterHookFailureAndConcurrentCommit(t *testing.T) {
	ws, repo, baseline, store := setupFinalizationRepo(t)
	hook := filepath.Join(ws, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho not yet >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, baseline, store, &captureRec{})
	if got, failed := callCommit(t, d); !failed || !strings.Contains(got, "not yet") {
		t.Fatalf("hook failure = error %v, %q", failed, got)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	// Another session commits an unrelated file.
	if err := os.WriteFile(filepath.Join(ws, "other.txt"), []byte("other session\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	blob := strings.TrimSpace(gitRun(t, ws, "hash-object", "-w", "other.txt"))
	index := filepath.Join(t.TempDir(), "index")
	cmd := exec.Command("sh", "-c", `GIT_INDEX_FILE="$1" git read-tree HEAD && GIT_INDEX_FILE="$1" git update-index --add --cacheinfo 100644,"$2",other.txt && GIT_INDEX_FILE="$1" git write-tree`, "sh", index, blob)
	cmd.Dir = ws
	tree, err := cmd.Output()
	if err != nil {
		t.Fatalf("build other tree: %v", err)
	}
	commit := strings.TrimSpace(gitRun(t, ws, "commit-tree", strings.TrimSpace(string(tree)), "-p", other, "-m", "other session"))
	gitRun(t, ws, "update-ref", "HEAD", commit, other)
	if err := os.Remove(filepath.Join(ws, "other.txt")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, ws, "checkout", "HEAD", "--", "other.txt")

	for i := 0; i < 2; i++ {
		if got, failed := callCommit(t, d); failed {
			t.Fatalf("retry %d after concurrent commit = %q", i+1, got)
		} else if i == 0 && !strings.Contains(got, "committed ") {
			t.Fatalf("retry = %q", got)
		}
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD^")); got != commit {
		t.Fatalf("task commit parent = %s, want the other session's %s", got, commit)
	}
	if got := gitRun(t, ws, "show", "--name-only", "--format=", "HEAD"); strings.Contains(got, "other.txt") || !strings.Contains(got, "owned.txt") {
		t.Fatalf("task commit files:\n%s", got)
	}
}

// The commit tool includes files the session changed whole, even when they
// already held other uncommitted work; commits named paths; survives a HEAD
// move outside the baseline's history; and accepts long outcomes and subjects.
// Dirty files the session neither touched nor named stay out.
func TestCommitToolCarriesPreexistingWorkNamedPathsAndMovedHead(t *testing.T) {
	ws, _, _, store := setupFinalizationRepo(t)
	for name, content := range map[string]string{"shared.txt": "other task\n", "named.txt": "other task\n"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repo, err := git.Open(ws)
	if err != nil {
		t.Fatal(err)
	}
	d := finalizationDeps(ws, repo, repo.OpenBaseline(), store, &captureRec{})
	if err := os.WriteFile(filepath.Join(ws, "shared.txt"), []byte("other task\nthis task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Amend-style rewrite: HEAD moves outside the baseline's history.
	amended := strings.TrimSpace(gitRun(t, ws, "commit-tree", "HEAD^{tree}", "-p", "HEAD^", "-m", "amended"))
	gitRun(t, ws, "update-ref", "HEAD", amended)

	subject := strings.Repeat("s", 300)
	message := subject + "\n\nbody"
	outcome := strings.TrimSpace(strings.Repeat("outcome ", 200))
	result, err := commitTool(d).Call(context.Background(), map[string]any{
		"task_id": "0001", "message": message, "outcome": outcome, "paths": []any{"named.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("commit refused: %s", result.Content)
	}
	for _, want := range []string{"shared.txt", "named.txt", "HEAD had moved", "shortened to 240"} {
		if !strings.Contains(result.Content, want) {
			t.Fatalf("result does not report %q: %s", want, result.Content)
		}
	}
	for file, want := range map[string]string{"shared.txt": "other task\nthis task\n", "named.txt": "other task\n", "owned.txt": "before\n"} {
		if got := gitRun(t, ws, "show", "HEAD:"+file); got != want {
			t.Fatalf("HEAD:%s = %q, want %q", file, got, want)
		}
	}
	if got := gitRun(t, ws, "ls-tree", "--name-only", "HEAD", "--", "unrelated.txt"); got != "" {
		t.Fatalf("committed untouched staged file: %q", got)
	}
	if got := gitRun(t, ws, "show", ":unrelated.txt"); got != "user work\n" {
		t.Fatalf("lost staged untouched file: %q", got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "log", "-1", "--format=%B")); got != message {
		t.Fatalf("commit message = %q", got)
	}
	if got := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD^")); got != amended {
		t.Fatalf("commit parent = %s, want rewritten HEAD %s", got, amended)
	}
	task, err := store.Get("0001")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != docs.StatusDone || !strings.Contains(task.Body, outcome) {
		t.Fatalf("task not completed with full outcome: %+v", task)
	}
}
