package orchestrator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

const candidateGoMod = "module p\n\ngo 1.21\n"

// While another live session's unfinished line breaks a shared Go file, the
// coordinator's candidate Bash sees only its own lines and builds, the
// pre-review check passes, the shared worktree, index and HEAD are untouched,
// and the candidate tree is removed when the work is done.
func TestCandidateTreeHoldsOnlyTheSessionsOwnChanges(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"go.mod": candidateGoMod, "p.go": codeLinesFile})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, storeB := bookkeepingSession(t, ws, ownership, "s_b")
	regA := workerRegistry(dA)
	regB, _ := BuildMode("work", dB, true)
	path := filepath.Join(ws, "p.go")

	editLineDoc(t, regA, path, "func a() int {", "func a() int { broken(")
	editLineDoc(t, regB, path, "return 2", "return 20")
	headBefore := gitRun(t, ws, "rev-parse", "HEAD")
	statusBefore := gitRun(t, ws, "status", "--porcelain")

	res := callTool(t, regB, "Bash", map[string]any{"command": "cat p.go && go vet ./...", "candidate": true, "timeout_s": 300})
	if res.IsError || strings.Contains(res.Content, "[exit:") || !strings.Contains(res.Content, "return 20") ||
		strings.Contains(res.Content, "broken") || !strings.Contains(res.Content, "line versions (other sessions' lines left out): p.go") {
		t.Fatalf("candidate Bash:\n%s", res.Content)
	}
	dir := dB.candidate.dir
	if dir == "" || pathWithin(dir, ws) {
		t.Fatalf("candidate tree %q is not a scratch directory outside the workspace", dir)
	}
	if res := callTool(t, regB, "Bash", map[string]any{"command": "go vet ./..."}); !strings.Contains(res.Content, "[exit:") {
		t.Fatalf("shared worktree unexpectedly builds:\n%s", res.Content)
	}
	if got := gitRun(t, ws, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("HEAD moved: %s -> %s", headBefore, got)
	}
	if got := gitRun(t, ws, "status", "--porcelain"); got != statusBefore {
		t.Fatalf("worktree status changed:\nbefore %q\nafter  %q", statusBefore, got)
	}
	if staged := gitRun(t, ws, "diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "" {
		t.Fatalf("candidate run staged files: %s", staged)
	}

	task, err := storeB.Create("candidate", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	built := dB.reviewDiff(task.ID)
	if built.Err != nil || len(built.Partial) != 1 || built.Partial[0] != "p.go" {
		t.Fatalf("review snapshot: partial %v err %v", built.Partial, built.Err)
	}
	refusal, note := dB.candidateCheck(context.Background(), "spawn_reviewers", built)
	if refusal != "" || !strings.Contains(note, "passed") || !strings.Contains(note, "go vet ./...") {
		t.Fatalf("candidate check: refusal %q note %q", refusal, note)
	}

	dB.workDone("")
	if _, err := os.Stat(dir); !os.IsNotExist(err) || dB.candidate.dir != "" {
		t.Fatalf("candidate tree not removed after the work was done: %v", err)
	}
}

// A session whose change calls a function another live session is still
// adding does not build separated from that work: the pre-review check refuses
// the review, naming the line version and the check, and a repeated request
// for the same snapshot proceeds with the failure in the reviewers' evidence.
func TestCandidateCheckRefusesACandidateThatDoesNotBuildSeparated(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"go.mod": candidateGoMod, "p.go": codeLinesFile})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, storeB := bookkeepingSession(t, ws, ownership, "s_b")
	regA, regB := workerRegistry(dA), workerRegistry(dB)
	path := filepath.Join(ws, "p.go")

	editLineDoc(t, regA, path, "func b() int {", "func c() int { return 3 }\n\nfunc b() int {")
	editLineDoc(t, regB, path, "return 1", "return c()")
	task, err := storeB.Create("candidate", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Output a candidate command leaves behind in the reusable candidate
	// tree must not make the check pass: it runs in a fresh checkout.
	regBCoord, _ := BuildMode("work", dB, true)
	t.Cleanup(dB.RemoveCandidate)
	if res := callTool(t, regBCoord, "Bash", map[string]any{"command": "printf 'package p\\nfunc c() int { return 3 }\\n' > generated.go", "candidate": true}); res.IsError || strings.Contains(res.Content, "[exit:") {
		t.Fatalf("candidate Bash: %s", res.Content)
	}
	built := dB.reviewDiff(task.ID)
	if built.Err != nil || len(built.Partial) != 1 {
		t.Fatalf("review snapshot: partial %v err %v", built.Partial, built.Err)
	}
	refusal, note := dB.candidateCheck(context.Background(), "spawn_reviewers", built)
	if note != "" || !strings.Contains(refusal, "reviewers were not started") || !strings.Contains(refusal, "go vet ./...") ||
		!strings.Contains(refusal, "Line versions of shared files (other sessions' lines left out): p.go") ||
		!strings.Contains(refusal, "undefined: c") {
		t.Fatalf("candidate check: refusal %q note %q", refusal, note)
	}
	refusal, note = dB.candidateCheck(context.Background(), "spawn_reviewers", built)
	if refusal != "" || !strings.Contains(note, "FAILED") || !strings.Contains(note, "p.go") {
		t.Fatalf("repeated candidate check: refusal %q note %q", refusal, note)
	}
}

// A configured [review] candidate_check replaces the Go default, and a
// snapshot that is not separated from other work runs no check.
func TestCandidateCheckUsesTheConfiguredCommandOnlyWhenSeparated(t *testing.T) {
	ws := lineDocTree(t, map[string]string{
		"p.go":             codeLinesFile,
		".ycc/config.toml": "[review]\ncandidate_check = \"grep -q 'return 20' p.go && ! grep -q 'return 10' p.go\"\n",
	})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, storeB := bookkeepingSession(t, ws, ownership, "s_b")
	regA, regB := workerRegistry(dA), workerRegistry(dB)
	path := filepath.Join(ws, "p.go")
	task, err := storeB.Create("candidate", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	editLineDoc(t, regB, path, "return 2", "return 20")
	if refusal, note := dB.candidateCheck(context.Background(), "spawn_reviewers", dB.reviewDiff(task.ID)); refusal != "" || note != "" {
		t.Fatalf("unseparated snapshot ran a check: refusal %q note %q", refusal, note)
	}
	editLineDoc(t, regA, path, "return 1", "return 10")
	refusal, note := dB.candidateCheck(context.Background(), "spawn_reviewers", dB.reviewDiff(task.ID))
	if refusal != "" || !strings.Contains(note, "passed") || !strings.Contains(note, "! grep -q 'return 10' p.go") {
		t.Fatalf("configured check: refusal %q note %q", refusal, note)
	}
}

// A removal requested while a command runs in the candidate tree (a review
// ending under a long build) waits for that command, and a command for a
// different tree is refused meanwhile rather than rewriting files under it.
func TestCandidateTreeRemovalWaitsForRunningCommands(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
	dB, _ := bookkeepingSession(t, ws, workspacelease.NewService(), "s_b")
	head := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD^{tree}"))
	use, err := dB.candidate.acquire(dB.Repo, ws, "", head)
	if err != nil {
		t.Fatal(err)
	}
	dir, release := use.dir, use.release
	if _, err := os.Stat(filepath.Join(dir, "p.go")); err != nil {
		t.Fatal(err)
	}
	empty := strings.TrimSpace(gitRun(t, ws, "mktree"))
	if _, err := dB.candidate.acquire(dB.Repo, ws, "", empty); err == nil {
		t.Fatal("a different tree was checked out under a running command")
	}
	dB.candidate.remove()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("candidate tree removed under a running command: %v", err)
	}
	release()
	release()
	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Fatalf("candidate tree kept after its last command: %v", err)
	}
}

// Another session's change already dirty when this session started is left
// out of its candidate although no claim or line record names it; the check
// still runs and names the file.
func TestCandidateCheckCountsBaselineDirtyWorkAsSeparated(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"go.mod": candidateGoMod, "p.go": codeLinesFile, "dependency.go": "package p\n"})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	editLineDoc(t, workerRegistry(dA), filepath.Join(ws, "dependency.go"), "package p", "package p\n\nfunc c() int { return 3 }")
	dB, storeB := bookkeepingSession(t, ws, ownership, "s_b")
	editLineDoc(t, workerRegistry(dB), filepath.Join(ws, "p.go"), "return 1", "return c()")
	task, err := storeB.Create("candidate", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	built := dB.reviewDiff(task.ID)
	if built.Err != nil || len(built.LeftOut) != 1 || built.LeftOut[0] != "dependency.go" {
		t.Fatalf("review snapshot: left out %v err %v", built.LeftOut, built.Err)
	}
	refusal, _ := dB.candidateCheck(context.Background(), "spawn_reviewers", built)
	if !strings.Contains(refusal, "Worktree changes left out: dependency.go") || !strings.Contains(refusal, "undefined: c") {
		t.Fatalf("candidate check: refusal %q", refusal)
	}
}

// A background spawn_reviewers returns its job id at once and runs the
// candidate check as the job's first stage: a failing check ends the job with
// the refusal and starts no reviewers.
func TestBackgroundReviewRunsTheCandidateCheckInTheJob(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	check := fmt.Sprintf("[review]\ncandidate_check = \"while [ ! -e '%s' ]; do sleep 0.01; done; echo separated check failed; exit 3\"\n", release)
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile, ".ycc/config.toml": check})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, storeB := bookkeepingSession(t, ws, ownership, "s_b")
	dB.Jobs = jobs.NewRegistry()
	path := filepath.Join(ws, "p.go")
	editLineDoc(t, workerRegistry(dA), path, "return 1", "return 10")
	editLineDoc(t, workerRegistry(dB), path, "return 2", "return 20")
	task, err := storeB.Create("candidate", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := BuildMode("work", dB, true)
	// The check blocks until released, so the job id can only come back
	// while the check is still running in the job.
	res := callTool(t, reg, "spawn_reviewers", map[string]any{"task_id": task.ID, "background": true})
	if res.IsError || !strings.Contains(res.Content, "started background job") {
		t.Fatalf("background spawn_reviewers: %s", res.Content)
	}
	dB.mu.Lock()
	job := dB.reviewJob
	dB.mu.Unlock()
	if job == nil || job.Status() != jobs.Running {
		t.Fatalf("review job is not running during its candidate check: %v", job)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("review job did not finish")
	}
	if job.Status() != jobs.Failed || !strings.Contains(job.Report().Result, "reviewers were not started") ||
		!strings.Contains(job.Report().Result, "separated check failed") {
		t.Fatalf("review job %s: %s", job.Status(), job.Report().Result)
	}
	dB.mu.Lock()
	reviewers := len(dB.reviewers)
	dB.mu.Unlock()
	if reviewers != 0 {
		t.Fatalf("%d reviewers started after a failed candidate check", reviewers)
	}
}

// injectGitFailure puts a git wrapper first on PATH that fails the given
// subcommand, so the candidate check's Git lookups and checkout can fail.
func injectGitFailure(t *testing.T, subcommand string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := fmt.Sprintf("#!/bin/sh\nfor arg; do case \"$arg\" in %s) echo 'injected %s error' >&2; exit 1;; esac; done\nexec '%s' \"$@\"\n",
		subcommand, subcommand, real)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A Go module lookup or checkout that fails refuses the review like a failed
// check (a failed lookup is not "no module"), and asking again proceeds.
func TestCandidateCheckRefusesWhenItCannotPrepare(t *testing.T) {
	for _, subcommand := range []string{"ls-tree", "read-tree"} {
		t.Run(subcommand, func(t *testing.T) {
			ws := lineDocTree(t, map[string]string{"go.mod": candidateGoMod, "p.go": codeLinesFile})
			ownership := workspacelease.NewService()
			dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
			dB, storeB := bookkeepingSession(t, ws, ownership, "s_b")
			path := filepath.Join(ws, "p.go")
			editLineDoc(t, workerRegistry(dA), path, "return 1", "return 10")
			editLineDoc(t, workerRegistry(dB), path, "return 2", "return 20")
			task, err := storeB.Create("candidate", "Body.", 3, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			built := dB.reviewDiff(task.ID)
			if built.Err != nil || len(built.Partial) != 1 {
				t.Fatalf("review snapshot: partial %v err %v", built.Partial, built.Err)
			}
			injectGitFailure(t, subcommand)
			want := "injected " + subcommand + " error"
			refusal, note := dB.candidateCheck(context.Background(), "spawn_reviewers", built)
			if note != "" || !strings.Contains(refusal, want) || !strings.Contains(refusal, "reviewers were not started") {
				t.Fatalf("candidate check: refusal %q note %q", refusal, note)
			}
			if refusal, note = dB.candidateCheck(context.Background(), "spawn_reviewers", built); refusal != "" || !strings.Contains(note, want) {
				t.Fatalf("repeated candidate check: refusal %q note %q", refusal, note)
			}
		})
	}
}

// A background review whose candidate check is still running when a newer
// review of another task starts (agent reviewers or self-review) does not
// replace that newer review's state once its check passes.
func TestSupersededBackgroundReviewKeepsTheNewerReviewers(t *testing.T) {
	for _, tier := range []string{"standard", "self-review"} {
		t.Run(tier, func(t *testing.T) { supersededBackgroundReview(t, tier) })
	}
}

func supersededBackgroundReview(t *testing.T, newerTier string) {
	signals := t.TempDir()
	started, release := filepath.Join(signals, "started"), filepath.Join(signals, "release")
	check := fmt.Sprintf("[review]\ncandidate_check = \"if grep -q 'return 20' p.go; then touch '%s'; while [ ! -e '%s' ]; do sleep 0.01; done; fi\"\n", started, release)
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile, ".ycc/config.toml": check})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, storeB := bookkeepingSession(t, ws, ownership, "s_b")
	dB.Jobs = jobs.NewRegistry()
	dB.ReviewTier = func(tier string) ReviewPlan {
		return ReviewPlan{Tier: tier, SelfReview: tier == "self-review", Specs: dB.Reviewers}
	}
	dB.Reviewers = []AgentSpec{{Name: "reviewer", Model: "m", NewClient: func(string) engine.Turner {
		return &scripted{resp: []*gollama.ResponseMessageGenerate{call("submit_review", `{"verdict":"accept","summary":"ok"}`)}}
	}}}
	path := filepath.Join(ws, "p.go")
	editLineDoc(t, workerRegistry(dA), path, "return 1", "return 10")
	editLineDoc(t, workerRegistry(dB), path, "return 2", "return 20")
	older, err := storeB.Create("older review", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := storeB.Create("newer review", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := BuildMode("work", dB, true)
	if res := callTool(t, reg, "spawn_reviewers", map[string]any{"task_id": older.ID, "background": true}); res.IsError {
		t.Fatal(res.Content)
	}
	dB.mu.Lock()
	job := dB.reviewJob
	dB.mu.Unlock()
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		<-job.Done()
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the older review's check did not start")
		}
	}
	editLineDoc(t, workerRegistry(dB), path, "return 20", "return 30")
	if res := callTool(t, reg, "spawn_reviewers", map[string]any{"task_id": newer.ID, "review_tier": newerTier}); res.IsError {
		t.Fatal(res.Content)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the older review job did not finish")
	}
	dB.mu.Lock()
	task, reviewers := dB.reviewTask, len(dB.reviewers)
	dB.mu.Unlock()
	wantTask, wantReviewers := newer.ID, 1
	if newerTier == "self-review" {
		wantTask, wantReviewers = "", 0
	}
	if task != wantTask || reviewers != wantReviewers || job.Status() != jobs.Failed || !strings.Contains(job.Report().Result, "a newer review replaced this one") {
		t.Fatalf("after the older job: review task %q (want %q), %d reviewers, job %s: %s", task, wantTask, reviewers, job.Status(), job.Report().Result)
	}
}
