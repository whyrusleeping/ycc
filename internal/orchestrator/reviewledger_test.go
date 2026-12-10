package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/git"
	"github.com/whyrusleeping/ycc/internal/jobs"
)

// ledgerSession is a work session on task 0001 whose review tier runs one
// reviewer per turner, labeled r1, r2, ….
func ledgerSession(t *testing.T, cap int, turners ...engine.Turner) (*Deps, *captureRec, func(tool *gollama.Tool, params map[string]any) *gollama.ToolResult) {
	t.Helper()
	ws := t.TempDir()
	repo, err := git.Open(ws)
	if err != nil {
		t.Fatal(err)
	}
	store := docs.NewStore(ws)
	if _, err := store.CreateWithStatus("ledger task", "## Acceptance criteria\n- correct\n\n## Work log\n", 1, nil, nil, docs.StatusInProgress); err != nil {
		t.Fatal(err)
	}
	var specs []AgentSpec
	for i, turner := range turners {
		turner := turner
		specs = append(specs, AgentSpec{Name: "m", Label: "r" + string(rune('1'+i)), Model: "m",
			NewClient: func(string) engine.Turner { return turner }})
	}
	rec := &captureRec{}
	d := &Deps{Workspace: ws, Docs: store, Repo: repo, Emitter: event.NewEmitter(rec, "coordinator"), Asker: noopAsker{},
		ReviewRoundCap: cap,
		ReviewTier:     func(string) ReviewPlan { return ReviewPlan{Tier: "standard", Specs: specs} }}
	run := func(tool *gollama.Tool, params map[string]any) *gollama.ToolResult {
		t.Helper()
		res, err := tool.Call(context.Background(), params)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	return d, rec, run
}

func lastUser(s *scripted) string {
	for i := len(s.messages) - 1; i >= 0; i-- {
		if s.messages[i].Role == "user" {
			return s.messages[i].Content
		}
	}
	return ""
}

// Two reviewers raising one defect share a ledger id, a reworded restatement
// that names the id keeps it, and the next round's prompt carries only the
// unresolved finding under that id.
func TestReviewLedgerMergesDuplicateAndRestatedFindings(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"revise","summary":"bug","findings":[{"severity":"major","message":"Nil map write in Foo()."},{"severity":"nit","message":"rename x"}]}`),
		call("submit_review", `{"verdict":"revise","summary":"still","findings":[{"id":"F1","severity":"blocker","message":"Foo still writes to a nil map"}]}`),
	}}
	r2 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"revise","summary":"same","findings":[{"severity":"major","message":"nil map write in foo"}]}`),
		call("submit_review", `{"verdict":"accept","summary":"ok"}`),
	}}
	d, rec, run := ledgerSession(t, 3, r1, r2)
	res := run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	if strings.Count(res.Content, "F1 accepted [major]") != 2 || !strings.Contains(res.Content, "F2 accepted [nit]") || strings.Contains(res.Content, "F3") {
		t.Fatalf("duplicate findings were not merged:\n%s", res.Content)
	}
	res = run(reReview(d), map[string]any{"task_id": "0001", "handoff": "fixed Foo"})
	prompt := lastUser(r2)
	// Either reviewer's wording may come first.
	if !strings.Contains(prompt, "REVIEW FINDING LEDGER") || !strings.Contains(strings.ToLower(prompt), "- f1 [major] nil map write in foo") || strings.Contains(prompt, "rename x") {
		t.Fatalf("re-review prompt lacks the unresolved ledger finding:\n%s", prompt)
	}
	if !strings.Contains(prompt, "CHANGED SINCE PRIOR REVIEW") || !strings.Contains(prompt, "fixed Foo") {
		t.Fatalf("re-review prompt lacks the changed-since summary or handoff:\n%s", prompt)
	}
	if !strings.Contains(res.Content, "F1 accepted, restated [blocker]") || !strings.Contains(res.Content, "- F1 [blocker]") || strings.Contains(res.Content, "F3") {
		t.Fatalf("restatement did not keep its id:\n%s", res.Content)
	}
	var items []finding
	for _, ev := range rec.events {
		if ev.Type == event.ReviewSubmitted && ev.Data["reviewer"] == "r1" {
			items = ev.Data["finding_items"].([]finding)
		}
	}
	if len(items) != 1 || items[0].ID != "F1" || items[0].Disposition != dispositionAccepted || !items[0].Restated {
		t.Fatalf("review event lacks ledger identity: %+v", items)
	}
}

// A persistent evidence gate the coordinator defers is no longer carried as
// unresolved; at the round limit the breaker refuses further rounds and a
// commit until a decision, and in_review records the remaining gate.
func TestReviewBreakerPersistentEvidenceGateInReview(t *testing.T) {
	gate := `{"verdict":"revise","summary":"needs device","findings":[{"severity":"major","message":"No on-device verification of the iOS change"}]}`
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", gate), call("submit_review", gate), call("submit_review", gate),
	}}
	d, rec, run := ledgerSession(t, 3, r1)
	run(spawnReviewers(d), map[string]any{"task_id": "1"})
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "dispositions": []any{
		map[string]any{"id": "F1", "disposition": "deferred", "note": "needs the user's device"},
	}}); res.IsError {
		t.Fatal(res.Content)
	}
	res := run(reReview(d), map[string]any{"task_id": "0001"})
	prompt := lastUser(r1)
	if !strings.Contains(prompt, "No unresolved accepted blocker/major findings") || !strings.Contains(prompt, "- F1 deferred:") {
		t.Fatalf("deferred gate still carried as unresolved:\n%s", prompt)
	}
	if !strings.Contains(res.Content, "Restated settled findings") || !strings.Contains(res.Content, "F1 (deferred)") || strings.Contains(res.Content, "CIRCUIT BREAKER") {
		t.Fatalf("round 2 note:\n%s", res.Content)
	}
	res = run(reReview(d), map[string]any{"task_id": "0001"})
	if !strings.Contains(res.Content, "REVIEW CIRCUIT BREAKER: 3 review rounds") || strings.Contains(res.Content, "then re_review") {
		t.Fatalf("breaker did not trip at the limit:\n%s", res.Content)
	}
	for name, tool := range map[string]*gollama.Tool{"re_review": reReview(d), "spawn_reviewers": spawnReviewers(d), "send_to_implementer": sendToImplementer(d)} {
		if res := run(tool, map[string]any{"task_id": "0001", "instructions": "again"}); !res.IsError || !strings.Contains(res.Content, "review circuit breaker") {
			t.Fatalf("%s was not refused: %s", name, res.Content)
		}
	}
	if r1.i != 3 {
		t.Fatalf("reviewer ran %d times, want 3", r1.i)
	}
	if refusal := d.commitBreakerRefusal("0001"); refusal == "" {
		t.Fatal("commit allowed without a breaker decision")
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "in_review"}); !res.IsError {
		t.Fatalf("decision without a reason accepted: %s", res.Content)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "in_review", "reason": "code reviewed; awaiting on-device use"}); res.IsError {
		t.Fatal(res.Content)
	}
	task, _ := d.Docs.Get("0001")
	if task.Status != docs.StatusInReview || !strings.Contains(task.Body, "review breaker after 3 rounds: in_review") ||
		!strings.Contains(task.Body, "F1 [major, deferred] No on-device verification") {
		t.Fatalf("in_review decision not recorded:\n%s %s", task.Status, task.Body)
	}
	found := false
	for _, ev := range rec.events {
		if ev.Type == event.DecisionMade && ev.Data["decision"] == "review breaker: in_review" && ev.Data["rounds"] == 3 {
			found = true
		}
	}
	if !found {
		t.Fatal("missing breaker decision event")
	}
}

// Mixed verdicts count as an unaccepted round; a finding whose reviewer then
// accepts without restating it becomes fixed, and an all-accept round never
// trips the breaker.
func TestReviewLedgerMixedVerdicts(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"accept","summary":"ok"}`),
		call("submit_review", `{"verdict":"accept","summary":"ok"}`),
	}}
	r2 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"revise","summary":"bug","findings":[{"severity":"major","message":"race in Bar"}]}`),
		call("submit_review", `{"verdict":"accept","summary":"fixed"}`),
	}}
	d, _, run := ledgerSession(t, 1, r1, r2)
	res := run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	if !strings.Contains(res.Content, "1/2 reviewers accept") || !strings.Contains(res.Content, "REVIEW CIRCUIT BREAKER: 1 review rounds") {
		t.Fatalf("mixed round:\n%s", res.Content)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "continue", "reason": "fix the race with a mutex"}); res.IsError {
		t.Fatal(res.Content)
	}
	res = run(reReview(d), map[string]any{"task_id": "0001"})
	if !strings.Contains(res.Content, "All reviewers accept") || !strings.Contains(res.Content, "Fixed this round: F1") || strings.Contains(res.Content, "CIRCUIT BREAKER") {
		t.Fatalf("accepted round:\n%s", res.Content)
	}
	if refusal := d.commitBreakerRefusal("0001"); refusal != "" {
		t.Fatalf("commit refused after acceptance: %s", refusal)
	}
}

// A reviewer whose provider fails is reported unavailable, not as an unknown
// verdict; a round with no available reviewer is not counted.
func TestReviewUnavailableReviewerIsNotAFinding(t *testing.T) {
	down := failingTurner{err: errors.New("review backend unavailable")}
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{call("submit_review", `{"verdict":"accept","summary":"ok"}`)}}
	d, rec, run := ledgerSession(t, 1, r1, down)
	res := run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	if !strings.Contains(res.Content, "1/2 reviewers accept, 1 unavailable") || !strings.Contains(res.Content, "--- r2/m: unavailable ---") ||
		!strings.Contains(res.Content, "All available reviewers accept") || strings.Contains(res.Content, "unknown") || strings.Contains(res.Content, "CIRCUIT BREAKER") {
		t.Fatalf("unavailable slot:\n%s", res.Content)
	}
	for _, ev := range rec.events {
		if ev.Type == event.ReviewSubmitted && ev.Data["reviewer"] == "r2" && ev.Data["verdict"] != verdictUnavailable {
			t.Fatalf("unavailable review event: %+v", ev.Data)
		}
	}

	d, _, run = ledgerSession(t, 1, down)
	res = run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	if !strings.Contains(res.Content, "No reviewer was available") || strings.Contains(res.Content, "REVIEW LEDGER") {
		t.Fatalf("all-unavailable round:\n%s", res.Content)
	}
	if refusal := d.breakerRefusal("re_review", "0001"); refusal != "" {
		t.Fatalf("an unavailable round tripped the breaker: %s", refusal)
	}
}

// commit needs no accepted blocker/major finding; split needs the new task and
// allows one more round; block sets the status.
func TestReviewBreakerCommitSplitAndBlock(t *testing.T) {
	revise := func(msg string) *gollama.ResponseMessageGenerate {
		return call("submit_review", `{"verdict":"revise","summary":"no","findings":[{"severity":"major","message":"`+msg+`"}]}`)
	}
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{revise("parser drops escapes"), revise("parser drops escapes"), revise("parser drops escapes")}}
	d, _, run := ledgerSession(t, 1, r1)
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "commit", "reason": "criteria met"})
	if !res.IsError || !strings.Contains(res.Content, "F1") {
		t.Fatalf("commit decision with an accepted major finding: %s", res.Content)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "split", "reason": "escapes are separate"}); !res.IsError {
		t.Fatalf("split without a task: %s", res.Content)
	}
	sub, err := d.Docs.Create("escape handling", "## Work log\n", 2, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "split", "reason": "escapes are separate", "split_task_id": sub.ID,
		"dispositions": []any{map[string]any{"id": "F1", "disposition": "deferred", "note": "moved to " + sub.ID}}}); res.IsError {
		t.Fatal(res.Content)
	}
	if refusal := d.breakerRefusal("re_review", "0001"); refusal != "" {
		t.Fatalf("split did not allow another round: %s", refusal)
	}
	if res := run(reReview(d), map[string]any{"task_id": "0001"}); !strings.Contains(res.Content, "REVIEW CIRCUIT BREAKER: 2 review rounds") {
		t.Fatalf("breaker did not trip again after the extra round:\n%s", res.Content)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "commit", "reason": "remaining scope met"}); res.IsError {
		t.Fatal(res.Content)
	}
	if refusal := d.commitBreakerRefusal("0001"); refusal != "" {
		t.Fatalf("commit refused after a commit decision: %s", refusal)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "block", "reason": "upstream API removed"}); res.IsError {
		t.Fatal(res.Content)
	}
	task, _ := d.Docs.Get("0001")
	if task.Status != docs.StatusBlocked || !strings.Contains(task.Body, "BLOCKED — upstream API removed") {
		t.Fatalf("block decision: %s\n%s", task.Status, task.Body)
	}
	if refusal := d.commitBreakerRefusal("0001"); refusal == "" {
		t.Fatal("commit allowed after a later block decision")
	}
	if r1.i != 2 {
		t.Fatalf("reviewer ran %d times", r1.i)
	}
}

// A finding whose reviewer goes unavailable stays unresolved: the other
// reviewer's acceptance is not commit permission, and at the limit commit
// needs a decision.
func TestReviewLedgerPriorDissentSurvivesOutage(t *testing.T) {
	calls := 0
	dissent := turnerFunc(func() (*gollama.ResponseMessageGenerate, error) {
		calls++
		if calls == 1 {
			return call("submit_review", `{"verdict":"revise","summary":"defect","findings":[{"severity":"major","message":"rows deleted"}]}`), nil
		}
		return nil, errors.New("review backend unavailable")
	})
	approver := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"accept","summary":"ok"}`), call("submit_review", `{"verdict":"accept","summary":"ok"}`),
	}}
	d, _, run := ledgerSession(t, 2, dissent, approver)
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	res := run(reReview(d), map[string]any{"task_id": "0001"})
	if strings.Contains(res.Content, "may commit") || !strings.Contains(res.Content, "earlier unresolved accepted findings remain (F1)") ||
		!strings.Contains(res.Content, "REVIEW CIRCUIT BREAKER") {
		t.Fatalf("outage turned dissent into acceptance:\n%s", res.Content)
	}
	if d.commitBreakerRefusal("0001") == "" {
		t.Fatal("commit allowed with an unresolved finding at the limit")
	}
}

// A second review round of a task cannot start while one is running, so
// overlapping rounds are never counted as one.
func TestReviewRoundsDoNotOverlap(t *testing.T) {
	first := newBlockingTurner(call("submit_review", `{"verdict":"revise","summary":"no"}`))
	d, _, run := ledgerSession(t, 2, first)
	d.Jobs = jobs.NewRegistry()
	if res := run(spawnReviewers(d), map[string]any{"task_id": "0001", "background": true}); res.IsError {
		t.Fatal(res.Content)
	}
	<-first.started
	d.mu.Lock()
	job := d.reviewJob
	d.mu.Unlock()
	for name, tool := range map[string]*gollama.Tool{"spawn_reviewers": spawnReviewers(d), "review_decision": reviewDecision(d)} {
		if res := run(tool, map[string]any{"task_id": "0001", "decision": "continue", "reason": "x"}); !res.IsError {
			t.Fatalf("%s ran during a review round: %s", name, res.Content)
		}
	}
	close(first.release)
	waitJobDone(t, job)
	if round, refusal := d.beginReviewRound("re_review", "0001"); refusal != "" || round != 2 {
		t.Fatalf("after the round: round %d refusal %q", round, refusal)
	}
	d.abortReviewRound("0001")
}

// Retained reviewers and the review ledger stay with their task.
func TestReReviewRefusesAnotherTask(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{call("submit_review", `{"verdict":"revise","summary":"no","findings":[{"severity":"major","message":"A defect"}]}`)}}
	d, _, run := ledgerSession(t, 1, r1)
	other, err := d.Docs.Create("other", "## Work log\n", 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	if res := run(reReview(d), map[string]any{"task_id": other.ID}); !res.IsError || !strings.Contains(res.Content, "review task 0001") {
		t.Fatalf("re_review of another task: %s", res.Content)
	}
}

// A fresh re-review keeps the ledger and delta when the coordinator's handoff
// is long; the narrative is trimmed instead.
func TestFreshReReviewKeepsLedgerAndDeltaUnderLongHandoff(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"revise","summary":"no","findings":[{"severity":"major","message":"A defect"}]}`),
		call("submit_review", `{"verdict":"accept","summary":"ok"}`),
	}}
	d, _, run := ledgerSession(t, 3, r1)
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	run(reReview(d), map[string]any{"task_id": "0001", "context_mode": "fresh", "handoff": strings.Repeat("Verification narrative. ", 1300)})
	prompt := lastUser(r1)
	if !strings.Contains(prompt, "- F1 [major] A defect") || !strings.Contains(prompt, "CHANGED SINCE PRIOR REVIEW") || !strings.Contains(prompt, "Verification narrative.") {
		t.Fatalf("fresh handoff lost the ledger or delta:\n%.2000s", prompt)
	}
}

// continue and split extend reviewing, not commit permission; a repeated
// continue or split is refused, and extensions are bounded.
func TestReviewBreakerExtensionsAreBounded(t *testing.T) {
	revise := call("submit_review", `{"verdict":"revise","summary":"no","findings":[{"severity":"major","message":"A defect"},{"severity":"major","message":"B defect"}]}`)
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{revise, revise, revise}}
	d, rec, run := ledgerSession(t, 1, r1)
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "commit", "reason": "criteria met",
		"dispositions": []any{map[string]any{"id": "F1", "disposition": "deferred", "note": "later"}}})
	if !res.IsError || !strings.Contains(d.ledgerReviewerSection("0001"), "- F1 [major]") {
		t.Fatalf("refused commit changed the ledger: %s\n%s", res.Content, d.ledgerReviewerSection("0001"))
	}
	for _, ev := range rec.events {
		if ev.Type == event.DecisionMade {
			t.Fatalf("refused decision emitted %+v", ev.Data)
		}
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "continue", "reason": "use a mutex"}); res.IsError {
		t.Fatal(res.Content)
	}
	if d.commitBreakerRefusal("0001") == "" {
		t.Fatal("continue unlocked commit")
	}
	run(reReview(d), map[string]any{"task_id": "0001"})
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "continue", "reason": "Use a mutex."}); !res.IsError {
		t.Fatalf("repeated continue accepted: %s", res.Content)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "continue", "reason": "use channels"}); !res.IsError || !strings.Contains(res.Content, "only commit, in_review, or block remain") {
		t.Fatalf("extension beyond the limit: %s", res.Content)
	}
}

type turnerFunc func() (*gollama.ResponseMessageGenerate, error)

func (f turnerFunc) TurnCtx(context.Context, gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	return f()
}

// Reopening a disputed finding revokes an earlier commit decision.
func TestReviewBreakerReopenedFindingRevokesCommitDecision(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{call("submit_review", `{"verdict":"revise","summary":"no","findings":[{"severity":"major","message":"A defect"}]}`)}}
	d, _, run := ledgerSession(t, 1, r1)
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	mark := func(disp string) []any {
		return []any{map[string]any{"id": "F1", "disposition": disp, "note": "weighed the evidence"}}
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "decision": "commit", "reason": "criteria met", "dispositions": mark("disputed")}); res.IsError || d.commitBreakerRefusal("0001") != "" {
		t.Fatalf("commit decision: %s", res.Content)
	}
	if res := run(reviewDecision(d), map[string]any{"task_id": "0001", "dispositions": mark("accepted")}); res.IsError {
		t.Fatal(res.Content)
	}
	if d.commitBreakerRefusal("0001") == "" {
		t.Fatal("commit decision survived reopening F1")
	}
}

// A replacement reviewer, even with the same label, does not fix a finding by
// silence, and an unresolved finding keeps a ready_to_deploy round from
// being recorded as deploy readiness.
func TestReplacementReviewerMustResolveExplicitly(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{call("submit_review", `{"verdict":"revise","summary":"no","findings":[{"severity":"major","message":"A defect"}]}`)}}
	d, _, run := ledgerSession(t, 3, r1)
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	replacement := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"ready_to_deploy","summary":"run it","pending_criteria":["measure production"]}`),
		call("submit_review", `{"verdict":"accept","summary":"verified","resolved":["F1"]}`),
	}}
	d.ReviewTier = func(string) ReviewPlan {
		return ReviewPlan{Tier: "other", Specs: []AgentSpec{{Name: "other", Label: "r1", Model: "other",
			NewClient: func(string) engine.Turner { return replacement }}}}
	}
	res := run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	if strings.Contains(res.Content, "Fixed this round: F1") || !strings.Contains(res.Content, "earlier unresolved accepted findings remain (F1)") ||
		strings.Contains(res.Content, "Ready to deploy") {
		t.Fatalf("replacement reviewer cleared F1 by silence:\n%s", res.Content)
	}
	if note := d.deployFollowUpNote("0001", d.reviewDiff("0001")); note != "" {
		t.Fatalf("unresolved finding recorded deploy readiness:\n%s", note)
	}
	res = run(reReview(d), map[string]any{"task_id": "0001"})
	if !strings.Contains(res.Content, "Fixed this round: F1") || !strings.Contains(res.Content, "All reviewers accept") {
		t.Fatalf("explicit resolution:\n%s", res.Content)
	}
}

// Reopening a finding after an accepted round withdraws the acceptance: at
// the limit both gates close again.
func TestReviewBreakerReopenAfterAcceptedRound(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"revise","summary":"no","findings":[{"severity":"major","message":"A defect"}]}`),
		call("submit_review", `{"verdict":"accept","summary":"ok","resolved":["F1"]}`),
	}}
	d, _, run := ledgerSession(t, 2, r1)
	run(spawnReviewers(d), map[string]any{"task_id": "0001"})
	if res := run(reReview(d), map[string]any{"task_id": "0001"}); !strings.Contains(res.Content, "Fixed this round: F1") || d.commitBreakerRefusal("0001") != "" {
		t.Fatal(res.Content)
	}
	run(reviewDecision(d), map[string]any{"task_id": "0001", "dispositions": []any{map[string]any{"id": "F1", "disposition": "accepted", "note": "the failing case was missed"}}})
	if d.commitBreakerRefusal("0001") == "" || d.breakerRefusal("re_review", "0001") == "" {
		t.Fatal("reopening F1 after an accepted round left the gates open")
	}
}

// A later finding on a ready-to-deploy snapshot cancels the follow-up's
// evidence-only shortcut, and ready and accept verdicts on different
// snapshots are no accepted round.
func TestReviewReadinessFollowsLedger(t *testing.T) {
	r1 := &scripted{resp: []*gollama.ResponseMessageGenerate{
		call("submit_review", `{"verdict":"ready_to_deploy","summary":"run next","pending_criteria":["run load test"]}`),
		call("submit_review", `{"verdict":"revise","summary":"defect","findings":[{"severity":"major","message":"deletes wrong rows"}]}`),
	}}
	d, _, run := ledgerSession(t, 3, r1)
	if res := run(spawnReviewers(d), map[string]any{"task_id": "0001"}); !strings.Contains(res.Content, "Ready to deploy") {
		t.Fatal(res.Content)
	}
	run(reReview(d), map[string]any{"task_id": "0001"})
	note := d.deployFollowUpNote("0001", d.reviewDiff("0001"))
	if strings.Contains(note, "need not re-review") || !strings.Contains(note, "Unresolved accepted findings remain since then (F1") {
		t.Fatalf("follow-up ignores the unresolved finding:\n%s", note)
	}

	d, _, _ = ledgerSession(t, 1)
	round, refusal := d.beginReviewRound("spawn_reviewers", "0001")
	if refusal != "" {
		t.Fatal(refusal)
	}
	results := []reviewResult{
		{slot: "slot1", rv: review{Verdict: verdictReadyToDeploy, SnapshotID: "tree1", bound: true, PendingCriteria: []string{"run load test"}}},
		{slot: "slot2", rv: review{Verdict: "accept", SnapshotID: "tree2", bound: true}},
	}
	if ledger := d.ledgerFinishRound("0001", round, results); !ledger.tripped || d.commitBreakerRefusal("0001") == "" {
		t.Fatal("ready and accept verdicts on different snapshots counted as acceptance")
	}
}
