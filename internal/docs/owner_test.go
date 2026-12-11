package docs

import (
	"errors"
	"strings"
	"testing"
)

// An owner task is never work-loop eligible, and completing it with a note
// makes its dependents eligible through the ordinary dependency gate.
func TestOwnerTaskEligibilityAndCompletion(t *testing.T) {
	s := NewStore(t.TempDir())
	owner, err := s.CreateFrom(Task{Title: "Buy the proxy plan", Priority: 2, Assignee: AssigneeOwner})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := s.CreateFrom(Task{Title: "Scrape with the proxy", Priority: 2, DependsOn: []string{owner.ID}})
	if err != nil {
		t.Fatal(err)
	}
	eligibility := func() (o, a TaskEligibility) {
		tasks, err := s.ListMetadata()
		if err != nil {
			t.Fatal(err)
		}
		byID := StatusByID(tasks)
		for _, task := range tasks {
			switch task.ID {
			case owner.ID:
				o = EligibilityFor(task, byID)
			case agent.ID:
				a = EligibilityFor(task, byID)
			}
		}
		return o, a
	}
	for _, status := range []Status{StatusTodo, StatusInProgress} {
		if _, err := s.Update(owner.ID, func(t *Task) { t.Status = status }); err != nil {
			t.Fatal(err)
		}
		o, a := eligibility()
		if o.Actionable || o.Gate != EligibilityOwner {
			t.Fatalf("%s owner task eligibility = %+v, want the owner gate", status, o)
		}
		if a.Actionable || a.DependenciesSatisfied {
			t.Fatalf("dependent eligibility = %+v, want blocked on the owner task", a)
		}
	}

	if _, err := s.CompleteOwner(agent.ID, "done"); err == nil {
		t.Fatal("CompleteOwner on an agent task succeeded")
	}
	if _, err := s.CompleteOwner(owner.ID, "  "); err == nil {
		t.Fatal("CompleteOwner without a note succeeded")
	}
	if _, err := s.CompleteOwner(owner.ID, "Bought the plan; key in PROXY_KEY (ycc token set PROXY_KEY)."); err != nil {
		t.Fatal(err)
	}
	done, err := s.Get(owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusDone || done.Assignee != AssigneeOwner || !strings.Contains(done.Body, "## Outcome\n\nBought the plan") {
		t.Fatalf("completed owner task = %+v\n%s", done, done.Body)
	}
	if _, a := eligibility(); !a.Actionable {
		t.Fatalf("dependent eligibility after owner completion = %+v, want actionable", a)
	}

	// A heading in the note stays inside the Outcome section dependents read.
	verdict, err := s.CreateFrom(Task{Title: "Give a verdict", Assignee: AssigneeOwner})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareCompletion(verdict.ID, "agent summary", "feat: x"); !errors.Is(err, ErrOwnerTaskFinalization) {
		t.Fatalf("agent completion of an open owner task: %v, want ErrOwnerTaskFinalization", err)
	}
	if _, err := s.CompleteOwner(verdict.ID, "Results:\n\t## Verdict\nApproved to proceed."); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(verdict.ID)
	if err != nil {
		t.Fatal(err)
	}
	if note := SectionContent(got.Body, "outcome"); note != "Results:\n### Verdict\nApproved to proceed." {
		t.Fatalf("outcome read back = %q", note)
	}
	// Nor may an agent commit replace a done owner task's recorded note.
	if _, err := s.PrepareCompletion(verdict.ID, "agent summary", "feat: x"); !errors.Is(err, ErrOwnerTaskFinalization) {
		t.Fatalf("agent completion of a done owner task: %v, want ErrOwnerTaskFinalization", err)
	}
}

func TestOwnerQueueCountsTransitiveOpenDependents(t *testing.T) {
	tasks := []*Task{
		{ID: "0001", Title: "verdict", Status: StatusTodo, Priority: 1, Assignee: AssigneeOwner},
		{ID: "0002", Title: "account", Status: StatusTodo, Priority: 3, Assignee: AssigneeOwner},
		{ID: "0003", Title: "done owner", Status: StatusDone, Assignee: AssigneeOwner},
		{ID: "0004", Title: "pilot", Status: StatusTodo, DependsOn: []string{"0002"}},
		{ID: "0005", Title: "design", Status: StatusBlocked, DependsOn: []string{"4"}},
		{ID: "0006", Title: "shipped", Status: StatusDone, DependsOn: []string{"0002"}},
		{ID: "0007", Title: "check", Status: StatusTodo, DependsOn: []string{"0001", "0004"}},
	}
	q := OwnerQueue(tasks)
	if len(q) != 2 {
		t.Fatalf("queue = %+v, want the two open owner tasks", q)
	}
	ids := func(ts []*Task) string {
		var out []string
		for _, t := range ts {
			out = append(out, t.ID)
		}
		return strings.Join(out, ",")
	}
	if q[0].Task.ID != "0002" || ids(q[0].Unblocks) != "0004,0005,0007" {
		t.Fatalf("first = %s unblocks %s, want 0002 unblocking 0004,0005,0007", q[0].Task.ID, ids(q[0].Unblocks))
	}
	if q[1].Task.ID != "0001" || ids(q[1].Unblocks) != "0007" {
		t.Fatalf("second = %s unblocks %s, want 0001 unblocking 0007", q[1].Task.ID, ids(q[1].Unblocks))
	}
}

func TestOwnerSummary(t *testing.T) {
	body := "## Description\n\nPick a **route** for [0882](0882-driver.md):\n- Option A: `proxy`\n- Option B: skip it\n\n## Work log\n- 2026-12-10: filed\n"
	if got := OwnerSummary(body); got != "Pick a route for 0882: Option A: proxy Option B: skip it" {
		t.Fatalf("description summary = %q", got)
	}
	fallback := "Plug in a wired peer on `eth0`.\n\n## Work log\n- 2026-12-10: waiting\n"
	if got := OwnerSummary(fallback); got != "Plug in a wired peer on eth0." {
		t.Fatalf("fallback summary = %q", got)
	}
	long := strings.Repeat("word ", 70)
	got := OwnerSummary(long)
	if !strings.HasSuffix(got, "…") || len([]rune(got)) > ownerSummaryMaxRunes {
		t.Fatalf("truncated summary len=%d: %q", len([]rune(got)), got)
	}
}
