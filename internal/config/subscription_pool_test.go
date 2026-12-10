package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/subusage"
)

func saveAccount(t *testing.T, id string, flow int) {
	t.Helper()
	if err := anthropicauth.SaveAccount(id, &anthropicauth.Credentials{
		AccessToken: "sk-ant-oat01-" + id, RefreshToken: "rt-" + id, ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: flow,
	}); err != nil {
		t.Fatal(err)
	}
}

// poolStub answers /v1/messages, rejecting accounts in exhausted with
// Anthropic's unified-limiter 429 and reporting each account's 7-day
// utilization in the response headers.
type poolStub struct {
	mu        sync.Mutex
	exhausted map[string]bool
	seen      []string // account of each request
}

func (p *poolStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	acct := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat01-")
	p.mu.Lock()
	p.seen = append(p.seen, acct)
	rejected := p.exhausted[acct]
	p.mu.Unlock()
	w.Header().Set("anthropic-ratelimit-unified-7d-utilization", "0.42")
	if rejected {
		w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"usage limit reached"}}`)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant",
		"content": []map[string]any{{"type": "text", "text": "ok"}}, "model": "claude-opus-4-8",
		"stop_reason": "end_turn", "usage": map[string]int{"input_tokens": 1, "output_tokens": 1},
	})
}

func (p *poolStub) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

type assignment struct{ prev, next, reason string }

func buildPooled(t *testing.T, reg *Registry, initial string, got *[]assignment) engine.Turner {
	t.Helper()
	c, _, err := reg.BuildWithOptions(context.Background(), "sub", BuildOptions{
		InitialAccount: initial,
		OnAccountAssigned: func(provider, prev, next, reason string) {
			if provider != "anthropic" {
				t.Errorf("provider = %q", provider)
			}
			*got = append(*got, assignment{prev, next, reason})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func turn(c engine.Turner) error {
	_, err := c.TurnCtx(context.Background(), gollama.RequestOptions{Model: "claude-opus-4-8", Messages: []gollama.Message{{Role: "user", Content: "hi"}}})
	return err
}

// Clients built back to back take accounts round-robin and report the
// assignment at Build time; a client given the account its session already
// holds keeps it without a report. Each turn runs on the client's account.
func TestPooledClientsRoundRobinAndKeepInitialAccount(t *testing.T) {
	isolateSecrets(t)
	saveAccount(t, "a", anthropicauth.FlowVersion)
	saveAccount(t, "b", anthropicauth.FlowVersion)
	stub := &poolStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	reg := NewRegistry(&Config{Models: map[string]Model{
		"sub": {Backend: "anthropic", BaseURL: srv.URL, Model: "claude-opus-4-8", Auth: "oauth"},
	}})

	var first, second, resumed []assignment
	c1 := buildPooled(t, reg, "", &first)
	c2 := buildPooled(t, reg, "", &second)
	c3 := buildPooled(t, reg, "a", &resumed)
	if len(first) != 1 || first[0] != (assignment{"", "a", ""}) || len(second) != 1 || second[0] != (assignment{"", "b", ""}) {
		t.Fatalf("assignments = %+v, %+v; want a then b", first, second)
	}
	if len(resumed) != 0 {
		t.Fatalf("keeping the initial account was reported: %+v", resumed)
	}
	for _, c := range []engine.Turner{c1, c2, c3} {
		if err := turn(c); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(stub.requests(), ","); got != "a,b,a" {
		t.Fatalf("request accounts = %s, want a,b,a", got)
	}
	if n := reg.SubscriptionPool().Status("anthropic", "a").ActiveLeases; n != 2 {
		t.Fatalf("account a leases = %d, want 2", n)
	}
	engine.ReleaseClient(c1)
	engine.ReleaseClient(c1)
	if n := reg.SubscriptionPool().Status("anthropic", "a").ActiveLeases; n != 1 {
		t.Fatalf("account a leases after release = %d, want 1", n)
	}
}

// A stored login that cannot supply a token (here a legacy credential) is
// skipped when assigning; with no usable login at all, Build fails with the
// login's own remedy.
func TestPooledBuildSkipsUnusableLogin(t *testing.T) {
	isolateSecrets(t)
	saveAccount(t, "a", 0)
	reg := NewRegistry(&Config{Models: map[string]Model{
		"sub": {Backend: "anthropic", BaseURL: "http://127.0.0.1:1", Model: "claude-opus-4-8", Auth: "oauth"},
	}})
	if _, _, err := reg.Build("sub"); err == nil || !strings.Contains(err.Error(), "ycc login anthropic --account a") {
		t.Fatalf("Build error = %v, want the account's login remedy", err)
	}
	saveAccount(t, "b", anthropicauth.FlowVersion)
	var got []assignment
	buildPooled(t, reg, "", &got)
	if len(got) != 1 || got[0].next != "b" {
		t.Fatalf("assignments = %+v, want b", got)
	}
}

// An exhausted allowance moves the session to another account: the switch is
// reported with its reason, the lease follows it, and response headers update
// usage for the account each request used.
func TestPooledClientFailsOverAndObservesUsage(t *testing.T) {
	isolateSecrets(t)
	saveAccount(t, "a", anthropicauth.FlowVersion)
	saveAccount(t, "b", anthropicauth.FlowVersion)
	stub := &poolStub{exhausted: map[string]bool{"a": true}}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	reg := NewRegistry(&Config{Models: map[string]Model{
		"sub": {Backend: "anthropic", BaseURL: srv.URL, Model: "claude-opus-4-8", Auth: "oauth"},
	}})
	usage := subusage.NewService(nil)
	reg.SetSubscriptionPool(reg.NewSubscriptionPool(usage), usage)

	var got []assignment
	c := buildPooled(t, reg, "a", &got)
	if err := turn(c); err != nil {
		t.Fatalf("turn after failover: %v", err)
	}
	if want := []assignment{{"a", "b", "cooldown"}}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("assignments = %+v, want %+v", got, want)
	}
	pool := reg.SubscriptionPool()
	if a, b := pool.Status("anthropic", "a"), pool.Status("anthropic", "b"); a.ActiveLeases != 0 || b.ActiveLeases != 1 || a.State != "cooldown" {
		t.Fatalf("status a=%+v b=%+v", a, b)
	}
	for _, id := range []string{"a", "b"} {
		snap, ok := usage.Snapshot("anthropic", id)
		if !ok || len(snap.Windows) != 1 || snap.Windows[0].ID != "seven_day" || snap.Windows[0].UsedPercent != 42 {
			t.Fatalf("usage for %s = %+v ok=%v", id, snap, ok)
		}
	}
	engine.ReleaseClient(c)
	if n := pool.Status("anthropic", "b").ActiveLeases; n != 0 {
		t.Fatalf("leases after release = %d", n)
	}
}

// A model pinned to a subscription never fails over to another account.
func TestPinnedSubscriptionDoesNotFailOver(t *testing.T) {
	isolateSecrets(t)
	saveAccount(t, "a", anthropicauth.FlowVersion)
	saveAccount(t, "b", anthropicauth.FlowVersion)
	stub := &poolStub{exhausted: map[string]bool{"b": true}}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	reg := NewRegistry(&Config{Models: map[string]Model{
		"sub": {Backend: "anthropic", BaseURL: srv.URL, Model: "claude-opus-4-8", Auth: "oauth", Subscription: "b"},
	}})
	var got []assignment
	c := buildPooled(t, reg, "a", &got)
	if err := turn(c); err == nil {
		t.Fatal("pinned turn succeeded on another account")
	}
	if seen := strings.Join(stub.requests(), ","); seen != "b" || len(got) != 0 {
		t.Fatalf("requests = %s, assignments = %+v; want only b", seen, got)
	}
}

// Higher-priority accounts are used first; equal-priority accounts round-robin.
func TestPooledClientsRespectPriority(t *testing.T) {
	isolateSecrets(t)
	saveAccount(t, "a", anthropicauth.FlowVersion)
	saveAccount(t, "b", anthropicauth.FlowVersion)
	saveAccount(t, "c", anthropicauth.FlowVersion)
	stub := &poolStub{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	reg := NewRegistry(&Config{
		Models: map[string]Model{
			"sub": {Backend: "anthropic", BaseURL: srv.URL, Model: "claude-opus-4-8", Auth: "oauth"},
		},
		Subscriptions: map[string]map[string]SubscriptionAccount{"anthropic": {
			"b": {Priority: 10},
			"c": {Priority: 10},
		}},
	})
	var a1, a2, a3 []assignment
	c1 := buildPooled(t, reg, "", &a1)
	c2 := buildPooled(t, reg, "", &a2)
	c3 := buildPooled(t, reg, "", &a3)
	for _, c := range []engine.Turner{c1, c2, c3} {
		if err := turn(c); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(stub.requests(), ","); got != "b,c,b" {
		t.Fatalf("request accounts = %s, want b,c,b", got)
	}
}
