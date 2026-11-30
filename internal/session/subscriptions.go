package session

import (
	"context"
	"fmt"
	"time"

	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/subpool"
	"github.com/whyrusleeping/ycc/internal/subusage"
)

// Pooled subscription accounts. The coordinator keeps its account across
// turns, mode transitions, reopens and forks, so its prompt cache survives;
// each subagent client draws its own account round-robin and keeps it for its
// loop's life, retained follow-ups included.

// buildTimeout bounds credential resolution while building a backend.
const buildTimeout = 30 * time.Second

// replayCoordSubscriptions returns the coordinator's latest recorded account
// per provider.
func replayCoordSubscriptions(events []event.Event) map[string]string {
	out := map[string]string{}
	for _, ev := range events {
		if ev.Actor != "" && ev.Actor != "coordinator" {
			continue
		}
		provider, id := str(ev.Data, "provider"), ""
		switch ev.Type {
		case event.SubscriptionAssigned:
			id = str(ev.Data, "account_id")
		case event.SubscriptionSwitched:
			id = str(ev.Data, "to_account_id")
		}
		if provider != "" && id != "" {
			out[provider] = id
		}
	}
	return out
}

// buildCoordinatorClient builds the coordinator's backend on the account the
// session holds for its provider, and releases the client it replaces.
func (s *Session) buildCoordinatorClient(name string) (engine.Turner, string, error) {
	s.mu.Lock()
	initial := s.coordSubscriptions[s.reg.BackendFor(name)]
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()
	client, model, err := s.reg.BuildWithOptions(ctx, name, config.BuildOptions{
		InitialAccount:    initial,
		OnAccountAssigned: s.subscriptionAssigned("coordinator"),
	})
	if err != nil {
		return nil, "", err
	}
	s.clientsMu.Lock()
	prev := s.coordClient
	if s.clientsReleased {
		prev = client
	} else {
		s.coordClient = client
	}
	s.clientsMu.Unlock()
	engine.ReleaseClient(prev)
	return client, model, nil
}

// subagentClient builds a subagent's backend; its account is its own.
func (s *Session) subagentClient(name, actor string) engine.Turner {
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()
	c, _, err := s.reg.BuildWithOptions(ctx, name, config.BuildOptions{OnAccountAssigned: s.subscriptionAssigned(actor)})
	if err != nil {
		return failedTurner{err: fmt.Errorf("build backend %q: %w", name, err)}
	}
	if r, ok := c.(engine.Releaser); ok {
		s.clientsMu.Lock()
		released := s.clientsReleased
		if !released {
			s.subagentClients = append(s.subagentClients, r)
		}
		s.clientsMu.Unlock()
		if released {
			r.Release()
		}
	}
	return c
}

// releaseClients ends the account leases of every backend built for the
// session; any built later is released as it is built. Subagent loops that
// were replaced released theirs already (Release is idempotent).
func (s *Session) releaseClients() {
	s.clientsMu.Lock()
	coord, subagents := s.coordClient, s.subagentClients
	s.coordClient, s.subagentClients, s.clientsReleased = nil, nil, true
	s.clientsMu.Unlock()
	engine.ReleaseClient(coord)
	for _, r := range subagents {
		r.Release()
	}
}

// subscriptionRecord is a subscription event, with the session notice a
// mid-session switch adds.
type subscriptionRecord struct {
	actor  string
	typ    event.Type
	data   map[string]any
	notice string
}

// subscriptionAssigned records actor's account assignments. Account ids and
// labels are configuration, never credentials.
func (s *Session) subscriptionAssigned(actor string) func(provider, prev, next, reason string) {
	return func(provider, prev, next, reason string) {
		rec := subscriptionRecord{actor: actor}
		if prev == "" {
			rec.typ = event.SubscriptionAssigned
			rec.data = map[string]any{"provider": provider, "account_id": next}
			if acct, ok := s.reg.GetSubscriptionAccount(provider, next); ok && acct.Label != "" {
				rec.data["label"] = acct.Label
			}
		} else {
			rec.typ = event.SubscriptionSwitched
			rec.data = map[string]any{"provider": provider, "from_account_id": prev, "to_account_id": next, "reason": reason}
			rec.notice = fmt.Sprintf("Switched %s subscription from %s to %s", provider, prev, next)
			if reason != "" {
				rec.notice += " (" + reason + ")"
			}
			if actor != "coordinator" {
				rec.notice = actor + ": " + rec.notice
			}
		}
		s.mu.Lock()
		if actor == "coordinator" {
			if s.coordSubscriptions == nil {
				s.coordSubscriptions = map[string]string{}
			}
			s.coordSubscriptions[provider] = next
		}
		// The coordinator is assigned while it is built, before the session's
		// lifecycle marker is recorded; flushSubscriptions records it after.
		if !s.subscriptionsLive {
			s.pendingSubscriptions = append(s.pendingSubscriptions, rec)
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.emitSubscription(rec)
	}
}

// flushSubscriptions records the assignments held back until the session's
// lifecycle marker (session_started, or session_reopened), then records later
// ones as they come. Assignments made while it drains queue behind the rest,
// so order is kept; s.mu is never held across an emit, whose failure handler
// takes it.
func (s *Session) flushSubscriptions() {
	for {
		s.mu.Lock()
		pending := s.pendingSubscriptions
		s.pendingSubscriptions = nil
		if len(pending) == 0 {
			s.subscriptionsLive = true
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		for _, rec := range pending {
			s.emitSubscription(rec)
		}
	}
}

func (s *Session) emitSubscription(rec subscriptionRecord) {
	s.emitter.EmitAs(rec.actor, rec.typ, rec.data)
	if rec.notice != "" {
		s.emitter.Emit(event.SessionNotice, map[string]any{"msg": rec.notice, "level": "info"})
	}
}

// SubscriptionActive reports whether a working live session's coordinator
// runs on provider's subscription pool, so its usage is worth polling more
// often.
func (m *Manager) SubscriptionActive(provider string) bool {
	for _, s := range m.List() {
		s.mu.Lock()
		_, used := s.coordSubscriptions[provider]
		s.mu.Unlock()
		if used && s.activelyWorking() {
			return true
		}
	}
	return false
}

// SubscriptionUsage returns the registry's shared subscription usage service,
// or nil when none is set.
func (m *Manager) SubscriptionUsage() *subusage.Service { return m.reg.SubscriptionUsage() }

// SubscriptionAccounts lists provider's configured and logged-in accounts.
func (m *Manager) SubscriptionAccounts(provider string) []config.SubscriptionAccountConfig {
	return m.reg.SubscriptionAccounts(provider)
}

// GetSubscriptionAccount returns one merged account record.
func (m *Manager) GetSubscriptionAccount(provider, id string) (config.SubscriptionAccountConfig, bool) {
	return m.reg.GetSubscriptionAccount(provider, id)
}

// UpsertSubscriptionAccount stores and persists an account's settings.
func (m *Manager) UpsertSubscriptionAccount(provider, id string, acct config.SubscriptionAccount) error {
	return m.reg.UpsertSubscriptionAccount(provider, id, acct)
}

// RemoveSubscriptionAccount deletes an account's settings from ycc.toml.
func (m *Manager) RemoveSubscriptionAccount(provider, id string) error {
	return m.reg.RemoveSubscriptionAccount(provider, id)
}

// SubscriptionAccountStatus reports an account's routing state.
func (m *Manager) SubscriptionAccountStatus(provider, id string) subpool.AccountStatus {
	return m.reg.SubscriptionAccountStatus(provider, id)
}

// ClearSubscriptionAccountState returns an account to rotation and refetches
// its usage.
func (m *Manager) ClearSubscriptionAccountState(provider, id string) {
	m.reg.ClearSubscriptionAccountState(provider, id)
}

// ForgetSubscriptionAccountState returns an account to rotation and drops its
// cached usage, after its login was removed or replaced.
func (m *Manager) ForgetSubscriptionAccountState(provider, id string) {
	m.reg.ForgetSubscriptionAccountState(provider, id)
}
