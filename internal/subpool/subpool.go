// Package subpool routes model turns across a provider's pool of OAuth
// subscription accounts. Selection prefers higher-priority accounts first and
// round-robins among accounts of equal priority that are enabled, logged in,
// not cooling down after a rate limit, and below their configured 7-day
// utilization bounds:
//
//   - priority (default 0) orders tiers from highest to lowest; accounts with
//     equal priority share assignments round-robin.
//   - soft_limit stops new assignments to an account; a session already pinned
//     there stays (switching would forfeit its prompt cache).
//   - hard_limit moves even pinned sessions elsewhere.
//
// Usage telemetry is best-effort, so an account whose utilization is unknown
// remains eligible (fail open), ranked after accounts of the same priority
// known to have headroom.
package subpool

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/subusage"
)

// AccountPolicy is one account's configuration and credential presence.
// Priority orders tiers (higher first; default 0); limits are 7-day
// utilization percentages (0 means unset).
type AccountPolicy struct {
	Provider, ID, Label, Email string
	Disabled, HasCreds         bool
	Priority                   int
	SoftLimit, HardLimit       float64
}

// Account states reported by Status and CheckPinned.
const (
	StateActive        = "active"
	StateSoftLimit     = "soft_limit"
	StateHardLimit     = "hard_limit"
	StateCooldown      = "cooldown"
	StateAuthFailed    = "auth_failed"
	StateDisabled      = "disabled"
	StateNoCredentials = "no_credentials"
	StateRemoved       = "removed"
)

// DefaultCooldown applies when a rate limit carries no reset time.
const DefaultCooldown = 5 * time.Minute

// Router selects accounts. Accounts and Usage must be set; the zero value of
// the other fields is usable.
type Router struct {
	// Accounts lists a provider's accounts in a stable order.
	Accounts func(provider string) []AccountPolicy
	// Usage returns the cached allowance snapshot for an account without
	// blocking on the network.
	Usage func(provider, accountID string) (subusage.Account, bool)
	// InvalidateUsage, when set, is told once per reset about an account whose
	// cached snapshot holds a window that reset at resetAt.
	InvalidateUsage func(provider, accountID string, resetAt time.Time)
	// Now defaults to time.Now.
	Now func() time.Time

	mu      sync.Mutex
	state   map[key]*accountState
	nextIdx map[priorityKey]int
	// invalidated is the latest window reset already reported to
	// InvalidateUsage per account, so repeated turns report it only once.
	invalidated map[key]time.Time
}

type key struct{ provider, id string }

type priorityKey struct {
	provider string
	priority int
}

type accountState struct {
	authFailed    bool
	authErr       string
	cooldownUntil time.Time
	leases        int
}

func (r *Router) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// stateLocked returns the runtime state for an account, creating it. Callers
// hold r.mu.
func (r *Router) stateLocked(provider, id string) *accountState {
	if r.state == nil {
		r.state = map[key]*accountState{}
	}
	k := key{provider, id}
	st := r.state[k]
	if st == nil {
		st = &accountState{}
		r.state[k] = st
	}
	return st
}

// SevenDayUtilization returns the highest utilization among acct's live 7-day
// windows that apply to modelID: Anthropic's overall seven_day window plus the
// model-family window (seven_day_opus/_sonnet/_haiku), or, for providers
// without Anthropic window ids, any window of six days or longer. Windows
// whose reset time has passed are ignored.
func SevenDayUtilization(acct subusage.Account, modelID string, now time.Time) (usedPct float64, resetsAt time.Time, known bool) {
	usedPct, resetsAt, known, _ = sevenDay(acct, modelID, now)
	return usedPct, resetsAt, known
}

// sevenDay additionally reports the latest reset among matching windows that
// had expired (zero if none).
func sevenDay(acct subusage.Account, modelID string, now time.Time) (usedPct float64, resetsAt time.Time, known bool, expired time.Time) {
	model := strings.ToLower(modelID)
	anthropic := false
	for _, w := range acct.Windows {
		if strings.HasPrefix(w.ID, "seven_day") {
			anthropic = true
			break
		}
	}
	for _, w := range acct.Windows {
		var applies bool
		if anthropic {
			family, _ := strings.CutPrefix(w.ID, "seven_day_")
			applies = w.ID == "seven_day" || w.ID != family && (family == "opus" || family == "sonnet" || family == "haiku") && strings.Contains(model, family)
		} else {
			applies = w.WindowSeconds >= 6*24*3600
		}
		if !applies {
			continue
		}
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			if w.ResetsAt.After(expired) {
				expired = w.ResetsAt
			}
			continue
		}
		if !known || w.UsedPercent > usedPct {
			usedPct, resetsAt, known = w.UsedPercent, w.ResetsAt, true
		}
	}
	return usedPct, resetsAt, known, expired
}

// candidate is one account evaluated for a turn.
type candidate struct {
	AccountPolicy
	blocked  string // non-empty: why the account cannot take turns at all
	cooldown time.Time
	pct      float64
	reset    time.Time
	known    bool
	expired  time.Time // latest reset of an applicable window that has passed
}

func effectiveSoftLimit(p AccountPolicy) float64 {
	switch {
	case p.SoftLimit > 0:
		return p.SoftLimit
	case p.HardLimit > 0:
		return p.HardLimit
	}
	return 101
}

func (c candidate) atHardLimit() bool {
	return c.HardLimit > 0 && c.known && c.pct >= c.HardLimit
}

// evaluate snapshots the provider's accounts and their usage. It calls the
// injected functions without holding r.mu.
func (r *Router) evaluate(provider, modelID string, now time.Time) []candidate {
	policies := r.Accounts(provider)
	out := make([]candidate, len(policies))
	for i, p := range policies {
		c := candidate{AccountPolicy: p}
		if r.Usage != nil {
			if acct, ok := r.Usage(provider, p.ID); ok {
				c.pct, c.reset, c.known, c.expired = sevenDay(acct, modelID, now)
			}
		}
		out[i] = c
	}
	r.invalidateExpired(provider, out)
	return out
}

// invalidateExpired reports each newly passed window reset once.
func (r *Router) invalidateExpired(provider string, cands []candidate) {
	if r.InvalidateUsage == nil {
		return
	}
	var due []candidate
	r.mu.Lock()
	for _, c := range cands {
		k := key{provider, c.ID}
		if c.expired.IsZero() || !c.expired.After(r.invalidated[k]) {
			continue
		}
		if r.invalidated == nil {
			r.invalidated = map[key]time.Time{}
		}
		r.invalidated[k] = c.expired
		due = append(due, c)
	}
	r.mu.Unlock()
	for _, c := range due {
		r.InvalidateUsage(provider, c.ID, c.expired)
	}
}

// applyStateLocked fills in runtime state. Callers hold r.mu.
func (r *Router) applyStateLocked(provider string, cands []candidate, now time.Time) {
	for i := range cands {
		c := &cands[i]
		st := r.stateLocked(provider, c.ID)
		switch {
		case c.Disabled:
			c.blocked = StateDisabled
		case !c.HasCreds:
			c.blocked = StateNoCredentials
		case st.authFailed:
			c.blocked = StateAuthFailed
		case st.cooldownUntil.After(now):
			c.blocked, c.cooldown = StateCooldown, st.cooldownUntil
		}
	}
}

// CheckPinned reports whether a session already assigned to accountID may
// keep using it. An account between its soft and hard limits stays usable.
func (r *Router) CheckPinned(provider, accountID, modelID string) (ok bool, reason string) {
	now := r.now()
	cands := r.evaluate(provider, modelID, now)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyStateLocked(provider, cands, now)
	return checkPinned(cands, accountID)
}

func checkPinned(cands []candidate, accountID string) (bool, string) {
	for _, c := range cands {
		if c.ID != accountID {
			continue
		}
		if c.blocked != "" {
			return false, c.blocked
		}
		if c.atHardLimit() {
			return false, StateHardLimit
		}
		return true, ""
	}
	return false, StateRemoved
}

// Pick chooses the account for a turn. A usable pinned account is kept.
// Otherwise accounts are scanned by priority (highest first) and round-robin
// within each priority level, preferring known headroom below the soft limit
// over unknown utilization within that level; during failover (or when the pin
// is unusable), if no priority level has an account below its soft limit or
// with unknown utilization, an account between its soft and hard limits is
// accepted as a last resort (again highest priority first). switched reports a
// move away from pinned, with the reason the pin was unusable. Accounts in
// exclude are skipped. When nothing is eligible the error is a
// *PoolExhaustedError.
func (r *Router) Pick(provider, modelID, pinned string, isFailover bool, exclude map[string]bool) (accountID string, switched bool, reason string, err error) {
	now := r.now()
	cands := r.evaluate(provider, modelID, now)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyStateLocked(provider, cands, now)
	if pinned != "" {
		ok, why := checkPinned(cands, pinned)
		if ok && !exclude[pinned] {
			return pinned, false, "", nil
		}
		reason, isFailover = why, true
	}
	n := len(cands)
	if r.nextIdx == nil {
		r.nextIdx = map[priorityKey]int{}
	}
	priorities := distinctPrioritiesDesc(cands)
	pick := func(priority int, match func(candidate) bool) (string, bool) {
		pk := priorityKey{provider, priority}
		start := r.nextIdx[pk]
		for j := 0; j < n; j++ {
			i := (start + j) % n
			c := cands[i]
			if c.Priority != priority || c.ID == pinned || exclude[c.ID] || c.blocked != "" || !match(c) {
				continue
			}
			r.nextIdx[pk] = (i + 1) % n
			return c.ID, true
		}
		return "", false
	}
	belowSoft := func(c candidate) bool { return c.known && c.pct < effectiveSoftLimit(c.AccountPolicy) }
	unknown := func(c candidate) bool { return !c.known }
	for _, p := range priorities {
		if id, ok := pick(p, belowSoft); ok {
			return id, pinned != "" && id != pinned, reason, nil
		}
		if id, ok := pick(p, unknown); ok {
			return id, pinned != "" && id != pinned, reason, nil
		}
	}
	if isFailover {
		belowHard := func(c candidate) bool { return c.known && !c.atHardLimit() }
		for _, p := range priorities {
			if id, ok := pick(p, belowHard); ok {
				return id, pinned != "" && id != pinned, reason, nil
			}
		}
	}
	return "", false, reason, exhausted(provider, cands)
}

func distinctPrioritiesDesc(cands []candidate) []int {
	if len(cands) == 0 {
		return nil
	}
	out := make([]int, len(cands))
	for i, c := range cands {
		out[i] = c.Priority
	}
	slices.SortFunc(out, func(a, b int) int { return cmp.Compare(b, a) })
	return slices.Compact(out)
}

func exhausted(provider string, cands []candidate) *PoolExhaustedError {
	e := &PoolExhaustedError{Provider: provider, Total: len(cands)}
	earliest := func(t time.Time) {
		if !t.IsZero() && (e.EarliestReset.IsZero() || t.Before(e.EarliestReset)) {
			e.EarliestReset = t
		}
	}
	for _, c := range cands {
		switch {
		case c.blocked == StateDisabled:
			e.Disabled++
		case c.blocked == StateNoCredentials:
			e.NoCreds++
		case c.blocked == StateAuthFailed:
			e.AuthFailed++
		case c.blocked == StateCooldown:
			e.InCooldown++
			earliest(c.cooldown)
		case c.atHardLimit():
			e.AtHardLimit++
			earliest(c.reset)
		case c.known && c.pct >= effectiveSoftLimit(c.AccountPolicy):
			e.AtSoftLimit++
			earliest(c.reset)
		}
	}
	return e
}

// PoolExhaustedError reports that no account in a provider's pool can take a
// turn. It classifies itself for the engine: a rate limit (not retried by the
// loop, with the earliest known reset) when accounts are only temporarily
// unavailable, otherwise an authentication failure.
type PoolExhaustedError struct {
	Provider                                    string
	Total, AtSoftLimit, AtHardLimit, InCooldown int
	AuthFailed, Disabled, NoCreds               int
	EarliestReset                               time.Time
}

func (e *PoolExhaustedError) temporary() bool {
	return e.AtSoftLimit+e.AtHardLimit+e.InCooldown > 0
}

func (e *PoolExhaustedError) Error() string {
	if e.Total == 0 {
		return fmt.Sprintf("no %s subscription accounts are configured", e.Provider)
	}
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{
		{e.AtSoftLimit, "at soft limit"}, {e.AtHardLimit, "at hard limit"}, {e.InCooldown, "rate limited"},
		{e.AuthFailed, "authentication failed"}, {e.Disabled, "disabled"}, {e.NoCreds, "not logged in"},
	} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	msg := fmt.Sprintf("no %s subscription account is available (%d accounts", e.Provider, e.Total)
	if len(parts) > 0 {
		msg += ": " + strings.Join(parts, ", ")
	}
	msg += ")"
	if e.temporary() && !e.EarliestReset.IsZero() {
		msg += "; earliest reset " + e.EarliestReset.UTC().Format(time.RFC3339)
	}
	return msg
}

// APIErrorInfo implements the engine's self-classification hook.
func (e *PoolExhaustedError) APIErrorInfo(now time.Time) engine.APIErrorInfo {
	if !e.temporary() {
		return engine.APIErrorInfo{Kind: engine.KindAuth, Code: "subscription_pool_exhausted", Message: e.Error()}
	}
	info := engine.APIErrorInfo{Kind: engine.KindRateLimit, Code: "subscription_pool_exhausted", Message: e.Error()}
	if !e.EarliestReset.IsZero() {
		info.RetryAfter, info.HasRetryAfter = max(e.EarliestReset.Sub(now), 0), true
	}
	return info
}

// RecordSuccess notes a completed turn, clearing a recorded auth failure.
func (r *Router) RecordSuccess(provider, accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.stateLocked(provider, accountID)
	st.authFailed, st.authErr = false, ""
}

// RecordAuthFailure takes an account out of rotation until ClearAccountState
// (a re-login) or a later success.
func (r *Router) RecordAuthFailure(provider, accountID, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.stateLocked(provider, accountID)
	st.authFailed, st.authErr = true, msg
}

// RecordRateLimit cools an account down until resetAt (DefaultCooldown from
// now when the provider gave no usable reset time).
func (r *Router) RecordRateLimit(provider, accountID string, resetAt time.Time) {
	now := r.now()
	if !resetAt.After(now) {
		resetAt = now.Add(DefaultCooldown)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.stateLocked(provider, accountID)
	if resetAt.After(st.cooldownUntil) {
		st.cooldownUntil = resetAt
	}
}

// ClearAccountState forgets auth failures and cooldowns (after a re-login or
// re-enable). Active leases are kept.
func (r *Router) ClearAccountState(provider, accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.stateLocked(provider, accountID)
	st.authFailed, st.authErr, st.cooldownUntil = false, "", time.Time{}
}

// LeaseGuard counts a session or agent as assigned to an account until the
// returned release function is called; release is idempotent.
func (r *Router) LeaseGuard(provider, accountID string) (release func()) {
	r.mu.Lock()
	r.stateLocked(provider, accountID).leases++
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			r.stateLocked(provider, accountID).leases--
			r.mu.Unlock()
		})
	}
}

// AccountStatus is an account's routing status for display.
type AccountStatus struct {
	State         string
	CooldownUntil time.Time
	ActiveLeases  int
	Message       string
}

// Status reports an account's routing state, judging utilization by the
// overall 7-day window.
func (r *Router) Status(provider, accountID string) AccountStatus {
	now := r.now()
	cands := r.evaluate(provider, "", now)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyStateLocked(provider, cands, now)
	st := r.state[key{provider, accountID}]
	if st == nil {
		st = &accountState{}
	}
	out := AccountStatus{State: StateRemoved, ActiveLeases: st.leases}
	for _, c := range cands {
		if c.ID != accountID {
			continue
		}
		switch {
		case c.blocked == StateAuthFailed:
			out.State, out.Message = c.blocked, st.authErr
		case c.blocked == StateCooldown:
			out.State, out.CooldownUntil = c.blocked, c.cooldown
		case c.blocked != "":
			out.State = c.blocked
		case c.atHardLimit():
			out.State = StateHardLimit
		case c.known && c.SoftLimit > 0 && c.pct >= c.SoftLimit:
			out.State = StateSoftLimit
		default:
			out.State = StateActive
		}
	}
	return out
}
