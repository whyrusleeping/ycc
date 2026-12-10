package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/subpool"
	"github.com/whyrusleeping/ycc/internal/subusage"
)

const anthropicProvider = "anthropic"

// BuildOptions tunes how BuildWithOptions assigns a pooled Claude subscription
// client (an auth = "oauth" anthropic model without a subscription pin) its
// account. Other models ignore it.
type BuildOptions struct {
	// InitialAccount is the account the client keeps while it stays eligible
	// (replayed from a session log, or inherited by a fork). Empty picks the
	// next account round-robin.
	InitialAccount string
	// OnAccountAssigned is called when the client takes its first account
	// (prevAccount == "") or moves to another one, with the reason the previous
	// account became unusable. Keeping InitialAccount is not reported. It runs
	// on the turn's path, so it must be fast.
	OnAccountAssigned func(provider, prevAccount, newAccount, reason string)
}

// SetSubscriptionPool installs the daemon's shared subscription router and
// usage service. Without one, the registry routes over a private router that
// has no usage telemetry.
func (r *Registry) SetSubscriptionPool(pool *subpool.Router, usage *subusage.Service) {
	r.subMu.Lock()
	defer r.subMu.Unlock()
	r.subPool, r.subUsage = pool, usage
}

// SubscriptionPool returns the router pooled subscription clients use.
func (r *Registry) SubscriptionPool() *subpool.Router {
	pool, _ := r.subscriptionPool()
	return pool
}

// SubscriptionUsage returns the shared usage service, or nil when none is set.
func (r *Registry) SubscriptionUsage() *subusage.Service {
	_, usage := r.subscriptionPool()
	return usage
}

func (r *Registry) subscriptionPool() (*subpool.Router, *subusage.Service) {
	r.subMu.Lock()
	defer r.subMu.Unlock()
	return r.poolLocked(), r.subUsage
}

// poolLocked returns the router, creating a private one if none is set.
// Callers hold subMu.
func (r *Registry) poolLocked() *subpool.Router {
	if r.subPool == nil {
		r.subPool = r.NewSubscriptionPool(nil)
	}
	return r.subPool
}

// NewSubscriptionPool returns a router over this registry's live account list,
// judging utilization by usage's cached snapshots when usage is non-nil.
func (r *Registry) NewSubscriptionPool(usage *subusage.Service) *subpool.Router {
	pool := &subpool.Router{Accounts: func(provider string) []subpool.AccountPolicy {
		accounts := r.SubscriptionAccounts(provider)
		out := make([]subpool.AccountPolicy, len(accounts))
		for i, a := range accounts {
			out[i] = subpool.AccountPolicy{
				Provider: a.Provider, ID: a.ID, Label: a.Label, Email: a.Email,
				Disabled: a.Disabled, HasCreds: a.HasCreds, Priority: a.Priority, SoftLimit: a.SoftLimit, HardLimit: a.HardLimit,
			}
		}
		return out
	}}
	if usage != nil {
		pool.Usage = usage.Snapshot
		pool.InvalidateUsage = usage.InvalidateIfBefore
	}
	return pool
}

// buildAnthropicSubscription wraps c, an Anthropic client whose subscription
// headers are set, with a per-turn live OAuth credential. A model pinned to a
// subscription uses that account only; any other draws its account from the
// pool, keeping it while eligible.
func (r *Registry) buildAnthropicSubscription(ctx context.Context, m Model, c *gollama.Client, hc *http.Client, redacted *credentialClient, opts BuildOptions) (engine.Turner, error) {
	pool, usage := r.subscriptionPool()
	apply := func(token string) {
		c.SetBearerToken(token)
		redacted.setKey(token)
	}
	if id := m.Subscription; id != "" {
		// Failing over would bill a subscription the operator did not choose
		// for this model.
		tok, err := anthropicauth.AccessTokenFor(ctx, id)
		if err != nil {
			return nil, err
		}
		apply(tok)
		observeUsage(hc, usage, func() string { return id })
		return anthropicauth.NewOAuthTurner(redacted, anthropicauth.TokenSource{
			Token: func(ctx context.Context) (string, error) { return anthropicauth.AccessTokenFor(ctx, id) },
			Refresh: func(ctx context.Context, stale string) (string, error) {
				return anthropicauth.ForceRefreshFor(ctx, id, stale)
			},
			Apply: apply,
		}), nil
	}
	if len(anthropicauth.ListAccounts()) == 0 {
		return nil, errors.New("no Anthropic subscription credentials stored; run `ycc login anthropic`")
	}
	acct := &poolAccount{r: r, pool: pool, model: m.Model, pinned: opts.InitialAccount, onAssigned: opts.OnAccountAssigned}
	// Acquiring now keeps a missing or rejected login a Build-time error and
	// gives sessions started back to back distinct accounts.
	_, tok, err := acct.acquire(ctx, nil)
	if err != nil {
		return nil, err
	}
	apply(tok)
	observeUsage(hc, usage, acct.current)
	turner := anthropicauth.NewPooledOAuthTurner(redacted, anthropicauth.PoolTokenSource{
		Acquire:   acct.acquire,
		Refresh:   anthropicauth.ForceRefreshFor,
		Apply:     apply,
		OnSuccess: r.recordSuccess,
		OnAuthFailure: func(id string, _ error) {
			r.recordAuthFailure(id, "the provider rejected the subscription credential")
		},
		OnRateLimit: func(id string, resetAt time.Time) { pool.RecordRateLimit(anthropicProvider, id, resetAt) },
	})
	return &pooledClient{Turner: turner, acct: acct}, nil
}

// pooledClient is a pooled subscription client; Release ends its lease.
type pooledClient struct {
	*anthropicauth.Turner
	acct *poolAccount
}

func (c *pooledClient) Release() { c.acct.release() }

// poolAccount is one pooled client's account assignment. Its turns are
// serialized by the Turner, so acquire never runs concurrently with itself.
type poolAccount struct {
	r          *Registry
	pool       *subpool.Router
	model      string
	onAssigned func(provider, prev, next, reason string)

	mu       sync.Mutex
	pinned   string
	lease    func() // nil while no lease is held
	released bool
}

func (a *poolAccount) current() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pinned
}

// acquire picks the account for a turn, skipping exclude, and resolves its
// access token. An account whose stored login cannot supply a token leaves
// rotation and the next one is tried.
func (a *poolAccount) acquire(ctx context.Context, exclude map[string]bool) (accountID, token string, err error) {
	a.r.retryAuthFailures()
	pinned := a.current()
	skip := maps.Clone(exclude)
	var tokenErr error
	for ctx.Err() == nil {
		id, _, reason, err := a.pool.Pick(anthropicProvider, a.model, pinned, len(skip) > 0, skip)
		if err != nil {
			// When only logins failed, their error says what to do.
			var exhausted *subpool.PoolExhaustedError
			if tokenErr != nil && errors.As(err, &exhausted) && exhausted.AtSoftLimit+exhausted.AtHardLimit+exhausted.InCooldown == 0 {
				return "", "", tokenErr
			}
			return "", "", err
		}
		tok, err := anthropicauth.AccessTokenFor(ctx, id)
		if err == nil {
			a.assign(id, reason)
			return id, tok, nil
		}
		if ctx.Err() != nil {
			break
		}
		// The status shown to clients is categorical: token errors can carry
		// provider response text and local paths. The turn still gets err.
		a.r.recordAuthFailure(id, "the stored login could not provide an access token; reconnect the account")
		if tokenErr == nil {
			tokenErr = err
		}
		if skip == nil {
			skip = map[string]bool{}
		}
		skip[id] = true
	}
	return "", "", ctx.Err()
}

// assign pins id, moving the lease to it, and reports a change.
func (a *poolAccount) assign(id, reason string) {
	a.mu.Lock()
	prev := a.pinned
	var drop func()
	if (id != prev || a.lease == nil) && !a.released {
		drop, a.lease = a.lease, a.pool.LeaseGuard(anthropicProvider, id)
	}
	a.pinned = id
	a.mu.Unlock()
	if drop != nil {
		drop()
	}
	if id != prev && a.onAssigned != nil {
		a.onAssigned(anthropicProvider, prev, id, reason)
	}
}

func (a *poolAccount) release() {
	a.mu.Lock()
	drop := a.lease
	a.lease, a.released = nil, true
	a.mu.Unlock()
	if drop != nil {
		drop()
	}
}

// authRetryInterval returns an account that left rotation for an
// authentication failure even though its stored login is unchanged: the
// failure may have been a refresh cut short by the network.
const authRetryInterval = subpool.DefaultCooldown

// authFailure is an account out of rotation for an authentication failure.
type authFailure struct {
	login string // loginFingerprint when it failed
	at    time.Time
}

// loginFingerprint identifies an account's stored login without retaining it.
func loginFingerprint(id string) string {
	creds, ok := anthropicauth.LoadAccount(id)
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(creds.AccessToken + "\x00" + creds.RefreshToken))
	return hex.EncodeToString(sum[:])
}

// recordAuthFailure takes id out of rotation. The router's state and
// authFailures change together under subMu, so a concurrent
// retryAuthFailures cannot leave them disagreeing.
func (r *Registry) recordAuthFailure(id, msg string) {
	f := authFailure{login: loginFingerprint(id), at: time.Now()}
	r.subMu.Lock()
	defer r.subMu.Unlock()
	r.poolLocked().RecordAuthFailure(anthropicProvider, id, msg)
	if r.authFailures == nil {
		r.authFailures = map[string]authFailure{}
	}
	r.authFailures[id] = f
}

func (r *Registry) recordSuccess(id string) {
	r.subMu.Lock()
	defer r.subMu.Unlock()
	r.poolLocked().RecordSuccess(anthropicProvider, id)
	delete(r.authFailures, id)
}

// retryAuthFailures returns accounts to rotation once their login changed
// (a re-login, possibly by another process) or authRetryInterval passed.
func (r *Registry) retryAuthFailures() {
	r.subMu.Lock()
	failures := maps.Clone(r.authFailures)
	r.subMu.Unlock()
	for id, f := range failures {
		// Read the secrets store outside subMu.
		if time.Since(f.at) < authRetryInterval && loginFingerprint(id) == f.login {
			continue
		}
		r.subMu.Lock()
		if r.authFailures[id] == f {
			delete(r.authFailures, id)
			// RecordSuccess clears only the auth failure, not a cooldown.
			r.poolLocked().RecordSuccess(anthropicProvider, id)
		}
		r.subMu.Unlock()
	}
}

// SubscriptionAccountStatus reports an account's routing state, first
// returning to rotation an account whose failed login has since changed.
func (r *Registry) SubscriptionAccountStatus(provider, id string) subpool.AccountStatus {
	if provider == anthropicProvider {
		r.retryAuthFailures()
	}
	return r.SubscriptionPool().Status(provider, id)
}

// ClearSubscriptionAccountState returns an account to rotation after a
// re-enable: it forgets the account's auth failure and cooldown and makes its
// next usage report fetch afresh, keeping the last snapshot for display.
func (r *Registry) ClearSubscriptionAccountState(provider, id string) {
	if usage := r.clearAccountState(provider, id); usage != nil {
		usage.Invalidate(provider, id)
	}
}

// ForgetSubscriptionAccountState is ClearSubscriptionAccountState for an
// account whose login was removed or replaced: its cached usage, which may
// belong to another login, is dropped too.
func (r *Registry) ForgetSubscriptionAccountState(provider, id string) {
	if usage := r.clearAccountState(provider, id); usage != nil {
		usage.Forget(provider, id)
	}
}

// clearAccountState forgets an account's routing failures and returns the
// usage service, if any.
func (r *Registry) clearAccountState(provider, id string) *subusage.Service {
	r.subMu.Lock()
	defer r.subMu.Unlock()
	r.poolLocked().ClearAccountState(provider, id)
	if provider == anthropicProvider {
		delete(r.authFailures, id)
	}
	return r.subUsage
}

// usageObserver passes every model response's rate-limit headers, rejections
// included, to the usage service for the account the request was made with.
type usageObserver struct {
	next    http.RoundTripper
	usage   *subusage.Service
	account func() string
}

func (o *usageObserver) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := o.next.RoundTrip(req)
	if resp != nil {
		o.usage.RecordHeaders(anthropicProvider, o.account(), resp.Header, time.Now())
	}
	return resp, err
}

func observeUsage(hc *http.Client, usage *subusage.Service, account func() string) {
	if usage == nil {
		return
	}
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	hc.Transport = &usageObserver{next: next, usage: usage, account: account}
}
