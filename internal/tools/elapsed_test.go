package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/jobshim"
)

func TestFormatElapsed(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0s"},
		{350 * time.Millisecond, "350ms"},
		{4249 * time.Millisecond, "4.2s"},
		{2*time.Minute + 14*time.Second + 300*time.Millisecond, "2m14s"},
		{10 * time.Minute, "10m"},
		{time.Hour, "1h0m"},
		{time.Hour + 3*time.Minute + 12*time.Second, "1h3m"},
		{50*time.Hour + 29*time.Second, "50h0m"},
	} {
		if got := FormatElapsed(tc.d); got != tc.want {
			t.Errorf("FormatElapsed(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// A finished report states its known runtime; a lost job, or one restored
// without a recorded runtime, shows none.
func TestFormatJobReportElapsed(t *testing.T) {
	r := jobs.Report{ID: "job_1", Status: jobs.Done, Label: "go test ./...", Result: "exit 0",
		Elapsed: 2*time.Minute + 14*time.Second}
	if got := FormatJobReport(r); !strings.HasPrefix(got, "[job job_1 done, 2m14s] go test ./...\nexit 0") {
		t.Fatalf("report = %q", got)
	}
	r.Elapsed = 0
	if got := FormatJobReport(r); !strings.HasPrefix(got, "[job job_1 done] go test ./...") {
		t.Fatalf("report without runtime = %q", got)
	}

	jr := jobs.NewRegistry()
	t.Cleanup(func() { _ = jr.KillAll() })
	done := jr.Start("bash", "quick", "coordinator")
	done.Finish(jobs.Done, "exit 0")
	if got := done.Report(); got.Elapsed <= 0 || got.Elapsed > time.Minute {
		t.Fatalf("finished job elapsed = %s", got.Elapsed)
	}
	lost := jr.Start("bash", "gone", "coordinator")
	lost.Finish(jobs.Lost, "supervision lost")
	if got := FormatJobReport(lost.Report()); !strings.HasPrefix(got, "[job job_2 lost] gone") {
		t.Fatalf("lost report = %q", got)
	}
	timed := jr.Start("bash", "supervised", "coordinator")
	timed.SetElapsed(90 * time.Second) // from the supervisor's exit record
	timed.Finish(jobs.Done, "exit 0")
	if got := FormatJobReport(timed.Report()); !strings.HasPrefix(got, "[job job_3 done, 1m30s] supervised") {
		t.Fatalf("supervised report = %q", got)
	}
	if data := WithElapsed(map[string]any{}, timed.Report()); data["elapsed_ms"] != int64(90000) {
		t.Fatalf("event data = %v", data)
	}
}

// job_output on a running job and a timed-out wait both say how long each
// still-running job has run.
func TestRunningJobsReportElapsed(t *testing.T) {
	reg, jr, _ := jobsReg(t)
	j := jr.Start("bash", "slow", "coordinator")
	j.Append([]byte("partial\n"))
	out := dispatch(t, reg, "job_output", `{"job_id":"job_1"}`)
	if !strings.HasPrefix(out.Content, "job job_1 [running ") || !strings.Contains(out.Content, "partial") {
		t.Fatalf("job_output = %q", out.Content)
	}
	res := dispatch(t, reg, "wait", `{"job_ids":["job_1"],"timeout_s":1}`)
	if !strings.Contains(res.Content, "still running after waiting 1s: job_1 (running 1") {
		t.Fatalf("wait = %q", res.Content)
	}
}

// An "any" wait that returned because a job finished does not claim it
// waited its whole timeout.
func TestWaitAnyEarlyReturnStatesNoWaitedTime(t *testing.T) {
	reg, jr, _ := jobsReg(t)
	quick := jr.Start("bash", "quick", "coordinator")
	quick.Finish(jobs.Done, "exit 0")
	jr.Start("bash", "slow", "coordinator")
	res := dispatch(t, reg, "wait", `{"job_ids":["job_1","job_2"],"timeout_s":600}`)
	if !strings.Contains(res.Content, "still running: job_2 (running ") || strings.Contains(res.Content, "after waiting") {
		t.Fatalf("wait = %q", res.Content)
	}
}

// The wait tool documents the work-loop cap on shell-only waits instead of
// clamping timeout_s silently; other sessions see no cap.
func TestWaitDescriptionDocumentsShellCap(t *testing.T) {
	jr := jobs.NewRegistry()
	t.Cleanup(func() { _ = jr.KillAll() })
	rec := &captureRec{}
	capped := waitTool(&Workspace{Jobs: jr, Emitter: event.NewEmitter(rec, "coordinator"), ShellWaitCap: 10 * time.Minute})
	if !strings.Contains(capped.Description, "returns after at most 10m, whatever timeout_s says") {
		t.Fatalf("capped description = %q", capped.Description)
	}
	plain := waitTool(&Workspace{Jobs: jr, Emitter: event.NewEmitter(rec, "coordinator")})
	if strings.Contains(plain.Description, "at most") {
		t.Fatalf("uncapped description mentions a cap: %q", plain.Description)
	}
}

// Foreground Bash states the runtime of a slow command only.
func TestForegroundBashElapsed(t *testing.T) {
	old := bashElapsedThreshold
	bashElapsedThreshold = 200 * time.Millisecond
	t.Cleanup(func() { bashElapsedThreshold = old })
	reg := workerReg(t.TempDir())
	if res := dispatch(t, reg, "Bash", `{"command":"echo quick"}`); strings.Contains(res.Content, "[elapsed:") {
		t.Fatalf("quick command = %q, want no elapsed line", res.Content)
	}
	res := dispatch(t, reg, "Bash", `{"command":"sleep 0.3; echo slow"}`)
	if !strings.Contains(res.Content, "slow") || !strings.Contains(res.Content, "\n[elapsed: 3") {
		t.Fatalf("slow command = %q, want an elapsed line", res.Content)
	}
}

// A supervised job that exited while the daemon was down keeps the runtime its
// exit record measured, in the recovered report and its job_finished event.
func TestDowntimeFinishKeepsExitRuntime(t *testing.T) {
	root := t.TempDir()
	sup := (&jobshim.Launcher{}).ForSession(filepath.Join(root, ".ycc", "sessions", "s_test"))
	const id = "job_1"
	dir := sup.JobDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().Add(-8 * time.Hour)
	const elapsed = 134 * time.Second
	write("spec.json", jobshim.Spec{Version: jobshim.ProtocolVersion, JobID: id, Dir: root})
	write("exit.json", jobshim.ExitRecord{Version: jobshim.ProtocolVersion, JobID: id, State: jobshim.StateExited,
		Started: start, Finished: start.Add(elapsed)})
	entries := []jobs.Restored{{ID: id, Kind: "bash", Owner: "coordinator", Label: "test", Status: jobs.Running,
		Started: start, Supervised: true}}
	r := ReconcileSupervisedJobs(sup, entries, "coordinator", time.Now(), nil)
	if !r.Reconciled()[id] || entries[0].Status != jobs.Done {
		t.Fatalf("exit record not seen: %+v", entries[0])
	}
	rec := &captureRec{}
	ws := reopenWorkspace(t, sup, entries, rec)
	r.Activate(ws)
	job, _ := ws.Jobs.Get(id)
	if got := FormatJobReport(job.Report()); !strings.HasPrefix(got, "[job job_1 done, 2m14s]") {
		t.Errorf("recovered report = %q", got)
	}
	if fin := rec.find(event.JobFinished); fin == nil || fin.Data["elapsed_ms"] != elapsed.Milliseconds() {
		t.Errorf("recovered job_finished = %+v", fin)
	}
}
