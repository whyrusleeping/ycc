package subpool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/subusage"
)

var t0 = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// fixture is a router over mutable accounts, usage snapshots and clock.
type fixture struct {
	mu          sync.Mutex
	accounts    []AccountPolicy
	usage       map[string]subusage.Account
	now         time.Time
	invalidated []string
	r           *Router
}

func newFixture(accounts ...AccountPolicy) *fixture {
	f := &fixture{accounts: accounts, usage: map[string]subusage.Account{}, now: t0}
	f.r = &Router{
		Accounts: func(string) []AccountPolicy {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]AccountPolicy(nil), f.accounts...)
		},
		Usage: func(_, id string) (subusage.Account, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			a, ok := f.usage[id]
			return a, ok
		},
		InvalidateUsage: func(_, id string, _ time.Time) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.invalidated = append(f.invalidated, id)
		},
		Now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.now
		},
	}
	return f
}

func acct(id string, soft, hard float64) AccountPolicy {
	return AccountPolicy{Provider: "anthropic", ID: id, HasCreds: true, SoftLimit: soft, HardLimit: hard}
}

func (f *fixture) setUsed(id string, pct float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage[id] = subusage.Account{Windows: []subusage.Window{{ID: "seven_day", UsedPercent: pct, ResetsAt: t0.Add(24 * time.Hour)}}}
}

func (f *fixture) pick(t *testing.T, pinned string, failover bool) (string, bool, string) {
	t.Helper()
	id, switched, reason, err := f.r.Pick("anthropic", "claude-opus-4-8", pinned, failover, nil)
	if err != nil {
		t.Fatalf("Pick(%q): %v", pinned, err)
	}
	return id, switched, reason
}

func TestSevenDayUtilization(t *testing.T) {
	w := func(id string, pct float64, reset time.Time, secs int64) subusage.Window {
		return subusage.Window{ID: id, UsedPercent: pct, ResetsAt: reset, WindowSeconds: secs}
	}
	future, past := t0.Add(time.Hour), t0.Add(-time.Hour)
	week := int64(7 * 24 * 3600)
	anthropic := subusage.Account{Windows: []subusage.Window{
		w("five_hour", 99, future, 5*3600),
		w("seven_day", 40, future, week),
		w("seven_day_opus", 70, future.Add(time.Hour), week),
		w("seven_day_sonnet", 20, future, week),
	}}
	for _, tc := range []struct {
		name  string
		acct  subusage.Account
		model string
		pct   float64
		known bool
	}{
		{"opus takes its family window", anthropic, "claude-opus-4-8", 70, true},
		{"sonnet ignores the opus window", anthropic, "claude-sonnet-4-6", 40, true},
		{"5h window never counts", subusage.Account{Windows: []subusage.Window{w("five_hour", 99, future, 5*3600)}}, "claude-opus-4-8", 0, false},
		{"expired windows are ignored", subusage.Account{Windows: []subusage.Window{w("seven_day", 90, past, week), w("seven_day_opus", 30, future, week)}}, "claude-opus-4-8", 30, true},
		{"generic weekly window", subusage.Account{Windows: []subusage.Window{w("primary", 90, future, 5*3600), w("secondary", 55, future, week)}}, "gpt-6", 55, true},
		{"no telemetry", subusage.Account{}, "claude-opus-4-8", 0, false},
	} {
		pct, _, known := SevenDayUtilization(tc.acct, tc.model, t0)
		if pct != tc.pct || known != tc.known {
			t.Errorf("%s: got %v/%v, want %v/%v", tc.name, pct, known, tc.pct, tc.known)
		}
	}
	if _, reset, _ := SevenDayUtilization(anthropic, "claude-opus-4-8", t0); !reset.Equal(future.Add(time.Hour)) {
		t.Errorf("reset of the binding window = %v", reset)
	}
}

func TestPickRoundRobinPrefersKnownHeadroom(t *testing.T) {
	f := newFixture(acct("a", 0, 0), acct("b", 0, 0), acct("c", 0, 0))
	var got []string
	for range 4 {
		id, _, _ := f.pick(t, "", false)
		got = append(got, id)
	}
	if fmt.Sprint(got) != "[a b c a]" {
		t.Fatalf("unknown-usage rotation = %v", got)
	}
	// Known headroom beats unknown utilization; over-soft accounts are skipped.
	f = newFixture(acct("a", 50, 0), acct("b", 50, 0), acct("c", 50, 0), acct("d", 50, 0))
	f.setUsed("a", 10)
	f.setUsed("c", 60)
	f.setUsed("d", 20)
	got = nil
	for range 4 {
		id, _, _ := f.pick(t, "", false)
		got = append(got, id)
	}
	if fmt.Sprint(got) != "[a d a d]" {
		t.Fatalf("tiered rotation = %v", got)
	}
	f.setUsed("a", 50)
	f.setUsed("d", 50)
	if id, _, _ := f.pick(t, "", false); id != "b" {
		t.Fatalf("fail-open fallback picked %q, want the account without telemetry", id)
	}
}

func TestPinnedSessionsHonorSoftAndHardLimits(t *testing.T) {
	f := newFixture(acct("a", 50, 90), acct("b", 50, 90))
	f.setUsed("a", 70)
	f.setUsed("b", 60)
	// Between soft and hard: the pinned session keeps its account.
	if id, switched, _ := f.pick(t, "a", false); id != "a" || switched {
		t.Fatalf("pinned between limits moved to %q", id)
	}
	// A new assignment finds every account past its soft limit.
	_, _, _, err := f.r.Pick("anthropic", "claude-opus-4-8", "", false, nil)
	var pe *PoolExhaustedError
	if !errors.As(err, &pe) || pe.AtSoftLimit != 2 || !pe.EarliestReset.Equal(t0.Add(24*time.Hour)) {
		t.Fatalf("new assignment err = %v (%+v)", err, pe)
	}
	// Past the hard limit the pinned session must move, and may land on an
	// account that is only past its soft limit.
	f.setUsed("a", 95)
	if ok, reason := f.r.CheckPinned("anthropic", "a", "claude-opus-4-8"); ok || reason != StateHardLimit {
		t.Fatalf("CheckPinned = %v, %q", ok, reason)
	}
	if id, switched, reason := f.pick(t, "a", false); id != "b" || !switched || reason != StateHardLimit {
		t.Fatalf("hard-limited pin -> %q switched=%v reason=%q", id, switched, reason)
	}
	f.setUsed("b", 90)
	_, _, _, err = f.r.Pick("anthropic", "claude-opus-4-8", "a", false, nil)
	if !errors.As(err, &pe) || pe.AtHardLimit != 2 {
		t.Fatalf("all hard-limited err = %v", err)
	}
}

func TestFailureStateAndExhaustion(t *testing.T) {
	f := newFixture(acct("a", 0, 0), acct("b", 0, 0))
	f.r.RecordAuthFailure("anthropic", "a", "token revoked")
	if id, switched, reason := f.pick(t, "a", false); id != "b" || !switched || reason != StateAuthFailed {
		t.Fatalf("auth-failed pin -> %q, %v, %q", id, switched, reason)
	}
	if st := f.r.Status("anthropic", "a"); st.State != StateAuthFailed || st.Message != "token revoked" {
		t.Fatalf("Status(a) = %+v", st)
	}
	reset := t0.Add(2 * time.Hour)
	f.r.RecordRateLimit("anthropic", "b", reset)
	_, _, _, err := f.r.Pick("anthropic", "claude-opus-4-8", "b", true, nil)
	var pe *PoolExhaustedError
	if !errors.As(err, &pe) || pe.AuthFailed != 1 || pe.InCooldown != 1 || !pe.EarliestReset.Equal(reset) {
		t.Fatalf("err = %v (%+v)", err, pe)
	}
	// The engine sees a non-retryable rate limit carrying the reset time.
	info := engine.ClassifyAPIErrorAt(fmt.Errorf("turn: %w", err), t0)
	if info.Kind != engine.KindRateLimit || info.Retryable || !info.HasRetryAfter || info.RetryAfter != 2*time.Hour {
		t.Fatalf("classification = %+v", info)
	}
	// Cooldowns expire with the clock; re-login clears auth failures.
	f.mu.Lock()
	f.now = reset
	f.mu.Unlock()
	if id, _, _ := f.pick(t, "", false); id != "b" {
		t.Fatalf("picked %q after cooldown", id)
	}
	f.r.ClearAccountState("anthropic", "a")
	if ok, _ := f.r.CheckPinned("anthropic", "a", ""); !ok {
		t.Fatal("ClearAccountState did not restore the account")
	}
	// A rate limit without a reset time cools down for DefaultCooldown.
	f.r.RecordRateLimit("anthropic", "a", time.Time{})
	if st := f.r.Status("anthropic", "a"); st.State != StateCooldown || !st.CooldownUntil.Equal(reset.Add(DefaultCooldown)) {
		t.Fatalf("Status(a) = %+v", st)
	}

	// Nothing temporary: the pool error is an authentication failure.
	f = newFixture(acct("a", 0, 0), AccountPolicy{Provider: "anthropic", ID: "b"}, AccountPolicy{Provider: "anthropic", ID: "c", HasCreds: true, Disabled: true})
	f.r.RecordAuthFailure("anthropic", "a", "")
	_, _, _, err = f.r.Pick("anthropic", "", "", false, nil)
	if !errors.As(err, &pe) || pe.NoCreds != 1 || pe.Disabled != 1 || pe.AuthFailed != 1 {
		t.Fatalf("err = %v", err)
	}
	if info := engine.ClassifyAPIError(err); info.Kind != engine.KindAuth || info.Retryable {
		t.Fatalf("classification = %+v", info)
	}
	for id, want := range map[string]string{"b": StateNoCredentials, "c": StateDisabled, "gone": StateRemoved} {
		if ok, reason := f.r.CheckPinned("anthropic", id, ""); ok || reason != want {
			t.Errorf("CheckPinned(%s) = %v, %q; want %q", id, ok, reason, want)
		}
	}
}

func TestPickHonorsExcludeAndInvalidatesResetWindows(t *testing.T) {
	f := newFixture(acct("a", 0, 0), acct("b", 0, 0))
	if id, _, _, err := f.r.Pick("anthropic", "", "a", true, map[string]bool{"a": true}); err != nil || id != "b" {
		t.Fatalf("excluded pin -> %q, %v", id, err)
	}
	// Reactive failover still reports why the pin was left.
	f.r.RecordRateLimit("anthropic", "a", time.Time{})
	if _, switched, reason, _ := f.r.Pick("anthropic", "", "a", true, map[string]bool{"a": true}); !switched || reason != StateCooldown {
		t.Fatalf("failover reason = %q, switched = %v", reason, switched)
	}
	f.r.ClearAccountState("anthropic", "a")
	if _, _, _, err := f.r.Pick("anthropic", "", "", false, map[string]bool{"a": true, "b": true}); err == nil {
		t.Fatal("picked an excluded account")
	}
	f.mu.Lock()
	f.usage["a"] = subusage.Account{Windows: []subusage.Window{{ID: "seven_day", UsedPercent: 100, ResetsAt: t0.Add(-time.Minute)}}}
	f.mu.Unlock()
	if ok, _ := f.r.CheckPinned("anthropic", "a", ""); !ok {
		t.Fatal("a reset window still blocks the account")
	}
	// Every later turn sees the same passed reset; it is reported only once.
	for range 3 {
		f.r.Pick("anthropic", "", "", false, nil)
		f.r.Status("anthropic", "a")
	}
	if fmt.Sprint(f.invalidated) != "[a]" {
		t.Fatalf("invalidated = %v", f.invalidated)
	}
	// A later reset is reported again.
	f.mu.Lock()
	f.usage["a"] = subusage.Account{Windows: []subusage.Window{{ID: "seven_day", UsedPercent: 100, ResetsAt: t0}}}
	f.mu.Unlock()
	f.r.CheckPinned("anthropic", "a", "")
	if fmt.Sprint(f.invalidated) != "[a a]" {
		t.Fatalf("invalidated = %v", f.invalidated)
	}
}

type staleFetcher struct{ calls atomic.Int32 }

func (f *staleFetcher) Fetch(context.Context, string) (subusage.Account, error) {
	f.calls.Add(1)
	// The provider still reports a window whose reset has passed.
	return subusage.Account{Windows: []subusage.Window{{ID: "seven_day", UsedPercent: 100, ResetsAt: time.Now().Add(-time.Minute)}}}, nil
}

// Turns routed after a window reset must not turn every Pick into a usage
// fetch: the usage TTL still applies once a post-reset fetch was attempted.
func TestResetInvalidationKeepsUsageTTL(t *testing.T) {
	sf := &staleFetcher{}
	svc := subusage.NewService(sf)
	targets := []subusage.Target{{Provider: "anthropic"}}
	svc.GetAccounts(context.Background(), targets, false)
	r := &Router{
		Accounts:        func(string) []AccountPolicy { return []AccountPolicy{acct("default", 0, 0)} },
		Usage:           svc.Snapshot,
		InvalidateUsage: svc.InvalidateIfBefore,
	}
	for range 5 {
		if _, _, _, err := r.Pick("anthropic", "", "", false, nil); err != nil {
			t.Fatal(err)
		}
		r.invalidated = nil // even without the router's dedupe
		svc.GetAccounts(context.Background(), targets, false)
	}
	if n := sf.calls.Load(); n != 1 {
		t.Fatalf("usage fetched %d times within the TTL", n)
	}
}

func TestLeasesAndConcurrentPicks(t *testing.T) {
	f := newFixture(acct("a", 0, 0), acct("b", 0, 0), acct("c", 0, 0), acct("d", 0, 0))
	release := f.r.LeaseGuard("anthropic", "a")
	f.r.LeaseGuard("anthropic", "a")
	release()
	release()
	if st := f.r.Status("anthropic", "a"); st.ActiveLeases != 1 || st.State != StateActive {
		t.Fatalf("Status(a) = %+v", st)
	}
	if st := f.r.Status("anthropic", "gone"); st.State != StateRemoved || f.r.state[key{"anthropic", "gone"}] != nil {
		t.Fatalf("Status of an unknown account = %+v (or allocated state)", st)
	}
	var mu sync.Mutex
	counts := map[string]int{}
	var wg sync.WaitGroup
	for range 400 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, _, _, err := f.r.Pick("anthropic", "", "", false, nil)
			if err != nil {
				t.Error(err)
				return
			}
			f.r.RecordSuccess("anthropic", id)
			mu.Lock()
			counts[id]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, id := range []string{"a", "b", "c", "d"} {
		if counts[id] != 100 {
			t.Fatalf("round robin under concurrency = %v", counts)
		}
	}
}

func acctPri(id string, priority int, soft, hard float64) AccountPolicy {
	a := acct(id, soft, hard)
	a.Priority = priority
	return a
}

func TestPickPriorityOrderingAndEqualRoundRobin(t *testing.T) {
	// Interleaved slice order verifies selection follows Priority, not input order.
	f := newFixture(
		acctPri("low1", -1, 80, 95),
		acctPri("high1", 10, 80, 95),
		acctPri("mid1", 0, 80, 95),
		acctPri("high2", 10, 80, 95),
		acctPri("mid2", 0, 80, 95),
	)
	for _, id := range []string{"low1", "high1", "mid1", "high2", "mid2"} {
		f.setUsed(id, 10)
	}

	// Highest priority tier round-robins exclusively while eligible.
	var got []string
	for range 4 {
		id, _, _ := f.pick(t, "", false)
		got = append(got, id)
	}
	if fmt.Sprint(got) != "[high1 high2 high1 high2]" {
		t.Fatalf("high-priority rotation = %v", got)
	}

	// One high-priority account at soft limit -> remaining high-priority account takes all traffic.
	f.setUsed("high1", 80)
	got = nil
	for range 3 {
		id, _, _ := f.pick(t, "", false)
		got = append(got, id)
	}
	if fmt.Sprint(got) != "[high2 high2 high2]" {
		t.Fatalf("single remaining high-priority = %v", got)
	}

	// Both high-priority accounts unavailable (soft limit + cooldown) -> spills to mid tier round-robin.
	f.r.RecordRateLimit("anthropic", "high2", t0.Add(10*time.Minute))
	got = nil
	for range 4 {
		id, _, _ := f.pick(t, "", false)
		got = append(got, id)
	}
	if fmt.Sprint(got) != "[mid1 mid2 mid1 mid2]" {
		t.Fatalf("mid-priority fallback rotation = %v", got)
	}

	// Mid tier also unavailable -> spills to negative-priority backup.
	f.setUsed("mid1", 80)
	f.setUsed("mid2", 80)
	if id, _, _ := f.pick(t, "", false); id != "low1" {
		t.Fatalf("low-priority fallback = %q, want low1", id)
	}

	// Once a high-priority account recovers (cooldown passes), new picks return to it.
	f.now = t0.Add(15 * time.Minute)
	if id, _, _ := f.pick(t, "", false); id != "high2" {
		t.Fatalf("after recovery = %q, want high2", id)
	}
}

func TestPickPriorityUnknownTelemetryAndFailover(t *testing.T) {
	// Unknown usage at higher priority beats known headroom at lower priority (fail open),
	// while known headroom still beats unknown usage within the same priority.
	f := newFixture(
		acctPri("primary-unknown", 10, 80, 95),
		acctPri("primary-known", 10, 80, 95),
		acctPri("backup", 0, 80, 95),
	)
	f.setUsed("primary-known", 20)
	f.setUsed("backup", 10)
	if id, _, _ := f.pick(t, "", false); id != "primary-known" {
		t.Fatalf("same-priority known vs unknown = %q, want primary-known", id)
	}
	// Once primary-known hits soft limit, primary-unknown (still priority 10) is chosen before backup (priority 0).
	f.setUsed("primary-known", 80)
	if id, _, _ := f.pick(t, "", false); id != "primary-unknown" {
		t.Fatalf("higher-priority unknown vs lower-priority known = %q, want primary-unknown", id)
	}

	// Pinned lower-priority account stays pinned while eligible (preserves prompt cache).
	if id, switched, _ := f.pick(t, "backup", false); id != "backup" || switched {
		t.Fatalf("pinned backup = %q (switched=%v), want backup unchanged", id, switched)
	}

	// When backup hits hard limit, failover moves to highest-priority eligible account.
	f.setUsed("backup", 95)
	if id, switched, why := f.pick(t, "backup", false); id != "primary-unknown" || !switched || why != StateHardLimit {
		t.Fatalf("failover from hard-limited backup = %q/%v/%q, want primary-unknown/true/hard_limit", id, switched, why)
	}

	// Failover last-resort (between soft and hard): lower priority below soft still beats higher priority above soft.
	f2 := newFixture(
		acctPri("p10", 10, 80, 95),
		acctPri("p5", 5, 80, 95),
		acctPri("p0", 0, 80, 95),
	)
	f2.setUsed("p10", 85)
	f2.setUsed("p5", 85)
	f2.setUsed("p0", 20)
	if id, _, _ := f2.pick(t, "", true); id != "p0" {
		t.Fatalf("failover with lower-priority headroom = %q, want p0", id)
	}
	// Once all accounts are between soft and hard, failover picks highest priority first.
	f2.setUsed("p0", 85)
	if id, _, _ := f2.pick(t, "", true); id != "p10" {
		t.Fatalf("failover all above soft = %q, want p10", id)
	}
}
