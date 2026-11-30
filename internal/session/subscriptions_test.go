package session

import (
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/project"
)

// subscriptionTestManager serves an unreachable Claude subscription model from
// two stored accounts, a and b.
func subscriptionTestManager(t *testing.T) (*Manager, *config.Registry) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, id := range []string{"a", "b"} {
		if err := anthropicauth.SaveAccount(id, &anthropicauth.Credentials{
			AccessToken: "sk-ant-oat01-" + id, RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: anthropicauth.FlowVersion,
		}); err != nil {
			t.Fatal(err)
		}
	}
	reg := config.NewRegistry(&config.Config{
		Models: map[string]config.Model{
			"claude": {Backend: "anthropic", BaseURL: "http://127.0.0.1:1", Model: "claude-opus-4-8", Auth: "oauth"},
		},
		Roles: config.Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
	})
	m := NewManager(reg, t.TempDir())
	m.SetProjects(project.NewMemory())
	return m, reg
}

func subscriptionEvents(s *Session) []event.Event {
	var out []event.Event
	for _, ev := range s.Log().Snapshot() {
		if ev.Type == event.SubscriptionAssigned || ev.Type == event.SubscriptionSwitched {
			out = append(out, ev)
		}
	}
	return out
}

func leases(reg *config.Registry, id string) int {
	return reg.SubscriptionPool().Status("anthropic", id).ActiveLeases
}

// A new session's coordinator takes the next account and records it after
// session_started; a subagent takes its own account without moving the
// coordinator's; reopening keeps the recorded account without recording it
// again, and stopping ends the lease.
func TestCoordinatorSubscriptionIsStickyAcrossReopen(t *testing.T) {
	m, reg := subscriptionTestManager(t)
	s, err := m.Start(Config{Workspace: t.TempDir(), Mode: "chat", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID
	assigned := waitForSessionEvent(t, s, event.SubscriptionAssigned)
	if assigned.Actor != "coordinator" || assigned.Data["account_id"] != "a" {
		t.Fatalf("assignment = %+v, want coordinator on a", assigned)
	}
	if first := s.Log().Snapshot()[0]; first.Type != event.SessionStarted {
		t.Fatalf("first event = %s, want session_started", first.Type)
	}

	impl := s.deps.Implementer.NewClient("implementer")
	evs := subscriptionEvents(s)
	if len(evs) != 2 || evs[1].Actor != "implementer" || evs[1].Data["account_id"] != "b" {
		t.Fatalf("subagent assignment = %+v, want implementer on b", evs)
	}
	if got := replayCoordSubscriptions(s.Log().Snapshot()); got["anthropic"] != "a" {
		t.Fatalf("replayed coordinator account = %v, want a", got)
	}
	engine.ReleaseClient(impl)

	if err := m.Stop(id); err != nil {
		t.Fatal(err)
	}
	if n := leases(reg, "a"); n != 0 {
		t.Fatalf("leases on a after stop = %d", n)
	}
	reopened, err := m.Reopen("", id)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(id)
	if n := leases(reg, "a"); n != 1 {
		t.Fatalf("leases on a after reopen = %d, want 1", n)
	}
	if evs := subscriptionEvents(reopened); len(evs) != 2 {
		t.Fatalf("reopen re-recorded its account: %+v", evs)
	}
}

// A reopened coordinator whose account became ineligible moves to another
// one, recording the switch and a visible notice.
func TestReopenSwitchesFromIneligibleSubscription(t *testing.T) {
	m, reg := subscriptionTestManager(t)
	s, err := m.Start(Config{Workspace: t.TempDir(), Mode: "chat", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID
	waitForSessionEvent(t, s, event.SubscriptionAssigned)
	if err := m.Stop(id); err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertSubscriptionAccount("anthropic", "a", config.SubscriptionAccount{Disabled: true}); err != nil {
		t.Fatal(err)
	}
	reopened, err := m.Reopen("", id)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(id)
	switched := waitForSessionEvent(t, reopened, event.SubscriptionSwitched)
	if switched.Data["from_account_id"] != "a" || switched.Data["to_account_id"] != "b" || switched.Data["reason"] != "disabled" {
		t.Fatalf("switch = %+v", switched.Data)
	}
	if marker := waitForSessionEvent(t, reopened, event.SessionReopened); marker.Seq > switched.Seq {
		t.Fatalf("switch (seq %d) recorded before session_reopened (seq %d)", switched.Seq, marker.Seq)
	}
	var notice string
	for _, ev := range reopened.Log().Snapshot() {
		if ev.Type == event.SessionNotice {
			notice, _ = ev.Data["msg"].(string)
		}
	}
	if !strings.Contains(notice, "from a to b (disabled)") {
		t.Fatalf("notice = %q", notice)
	}
	if got := replayCoordSubscriptions(reopened.Log().Snapshot()); got["anthropic"] != "b" {
		t.Fatalf("replayed coordinator account = %v, want b", got)
	}
}

// A fork resumes on its parent's account, not the next one round-robin.
func TestForkInheritsCoordinatorSubscription(t *testing.T) {
	m, reg := subscriptionTestManager(t)
	s, err := m.Start(Config{Workspace: t.TempDir(), Mode: "chat", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionEvent(t, s, event.SubscriptionAssigned)
	opening := waitForSessionEvent(t, s, event.UserInput)
	if err := m.Stop(s.ID); err != nil {
		t.Fatal(err)
	}
	fork, err := m.ForkSession("", s.ID, opening.Seq)
	if err != nil {
		t.Fatal(err)
	}
	forked, err := m.Reopen("", fork.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(fork.SessionID)
	if n := leases(reg, "a"); n != 1 {
		t.Fatalf("fork leases on a = %d, want the parent's account", n)
	}
	if n := leases(reg, "b"); n != 0 {
		t.Fatalf("fork took the next account (b leases = %d)", n)
	}
	if evs := subscriptionEvents(forked); len(evs) != 1 {
		t.Fatalf("fork recorded a new assignment: %+v", evs)
	}
}

// A backend built after the session released its clients (a tool call still
// unwinding after Stop) gives its lease back at once.
func TestClientBuiltAfterTeardownIsReleased(t *testing.T) {
	m, reg := subscriptionTestManager(t)
	s, err := m.Start(Config{Workspace: t.TempDir(), Mode: "chat", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionEvent(t, s, event.SubscriptionAssigned)
	if err := m.Stop(s.ID); err != nil {
		t.Fatal(err)
	}
	s.deps.Implementer.NewClient("implementer")
	if _, _, err := s.buildCoordinatorClient("claude"); err != nil {
		t.Fatal(err)
	}
	if a, b := leases(reg, "a"), leases(reg, "b"); a != 0 || b != 0 {
		t.Fatalf("leases after teardown: a=%d b=%d", a, b)
	}
}
