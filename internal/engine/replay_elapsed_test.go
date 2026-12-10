package engine

import (
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/event"
)

// A restored report keeps only a recorded runtime: neither a lost job's
// reconciliation time nor a finish event's timestamp is taken as its end.
func TestRestoreJobsRuntimeOnlyWhenRecorded(t *testing.T) {
	start := time.Now().Add(-8 * time.Hour)
	reg := RestoreJobs([]event.Event{
		{Seq: 1, TS: start, Actor: "coordinator", Type: event.JobStarted, Data: map[string]any{"id": "job_1", "kind": "bash", "label": "lost"}},
		{Seq: 2, TS: start, Actor: "coordinator", Type: event.JobStarted, Data: map[string]any{"id": "job_2", "kind": "bash", "label": "timed"}},
		{Seq: 3, TS: start.Add(5 * time.Hour), Actor: "coordinator", Type: event.JobFinished,
			Data: map[string]any{"id": "job_2", "status": "done", "tail": "exit 0", "elapsed_ms": float64(134000)}},
		{Seq: 4, TS: start, Actor: "coordinator", Type: event.JobStarted, Data: map[string]any{"id": "job_3", "kind": "bash", "label": "legacy"}},
		{Seq: 5, TS: start.Add(time.Hour), Actor: "coordinator", Type: event.JobFinished,
			Data: map[string]any{"id": "job_3", "status": "done", "tail": "exit 0"}},
		{Seq: 6, TS: start.Add(7 * time.Hour), Actor: "user", Type: event.UserInput, Data: map[string]any{"text": "later"}},
	})
	for id, want := range map[string]time.Duration{"job_1": 0, "job_2": 134 * time.Second, "job_3": 0} {
		job, ok := reg.Get(id)
		if !ok {
			t.Fatalf("%s not restored", id)
		}
		if got := job.Report().Elapsed; got != want {
			t.Errorf("%s elapsed = %s, want %s", id, got, want)
		}
	}
}
