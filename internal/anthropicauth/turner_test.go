package anthropicauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
)

type captureTurner struct {
	turnOpts   gollama.RequestOptions
	streamOpts gollama.RequestOptions
	delta      string
	err        error
}

func (c *captureTurner) TurnCtx(_ context.Context, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	c.turnOpts = opts
	return nil, c.err
}

func (c *captureTurner) TurnStreamCtx(_ context.Context, opts gollama.RequestOptions, onDelta func(string)) (*gollama.ResponseMessageGenerate, error) {
	c.streamOpts = opts
	if c.delta != "" {
		onDelta(c.delta)
	}
	return nil, c.err
}

func wantBlocks(prompt string) []gollama.SystemBlock {
	return []gollama.SystemBlock{
		{Text: BillingSystemPrefix},
		{Text: AgentSystemPrefix},
		{Text: prompt, Cache: true},
	}
}

func TestPrefixSystemString(t *testing.T) {
	opts := gollama.RequestOptions{System: "You are ycc."}
	got := PrefixSystem(opts)
	if got.System != "" {
		t.Fatalf("System = %q, want empty after promotion", got.System)
	}
	if want := wantBlocks("You are ycc."); !reflect.DeepEqual(got.SystemBlocks, want) {
		t.Fatalf("SystemBlocks = %#v, want %#v", got.SystemBlocks, want)
	}
	// The input value and repeated wrapping are stable.
	if opts.System != "You are ycc." || len(opts.SystemBlocks) != 0 {
		t.Fatalf("input mutated: %#v", opts)
	}
	if twice := PrefixSystem(got); !reflect.DeepEqual(twice.SystemBlocks, got.SystemBlocks) {
		t.Fatalf("PrefixSystem is not idempotent: %#v", twice.SystemBlocks)
	}
}

func TestPrefixSystemPreservesExistingBlocks(t *testing.T) {
	original := []gollama.SystemBlock{{Text: "static", Cache: true}, {Text: "dynamic"}}
	got := PrefixSystem(gollama.RequestOptions{System: "ignored by gollama precedence", SystemBlocks: original})
	want := []gollama.SystemBlock{{Text: BillingSystemPrefix}, {Text: AgentSystemPrefix}, original[0], original[1]}
	if !reflect.DeepEqual(got.SystemBlocks, want) || got.System != "" {
		t.Fatalf("got System=%q blocks=%#v, want blocks=%#v", got.System, got.SystemBlocks, want)
	}
}

func TestTurnerPrefixesStreamingAndNonStreaming(t *testing.T) {
	inner := &captureTurner{delta: "live", err: errors.New("stop")}
	turner := NewTurner(inner)
	opts := gollama.RequestOptions{System: "You are ycc."}
	if _, err := turner.TurnCtx(context.Background(), opts); !errors.Is(err, inner.err) {
		t.Fatalf("Turn error = %v", err)
	}
	var delta string
	if _, err := turner.TurnStreamCtx(context.Background(), opts, func(s string) { delta = s }); !errors.Is(err, inner.err) {
		t.Fatalf("TurnStream error = %v", err)
	}
	if delta != "live" {
		t.Fatalf("delta = %q", delta)
	}
	want := wantBlocks("You are ycc.")
	if !reflect.DeepEqual(inner.turnOpts.SystemBlocks, want) {
		t.Fatalf("Turn blocks = %#v", inner.turnOpts.SystemBlocks)
	}
	if !reflect.DeepEqual(inner.streamOpts.SystemBlocks, want) {
		t.Fatalf("TurnStream blocks = %#v", inner.streamOpts.SystemBlocks)
	}
}

// scriptedTurner replies with the queued outcome for each call, recording the
// bearer credential the transport carried at that moment.
type scriptedTurner struct {
	token   *string
	replies []error
	seen    []string
	deltas  int
}

func (s *scriptedTurner) next() error {
	s.seen = append(s.seen, *s.token)
	if len(s.replies) == 0 {
		return nil
	}
	err := s.replies[0]
	s.replies = s.replies[1:]
	return err
}

func (s *scriptedTurner) TurnCtx(context.Context, gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	return nil, s.next()
}

func (s *scriptedTurner) TurnStreamCtx(_ context.Context, _ gollama.RequestOptions, onDelta func(string)) (*gollama.ResponseMessageGenerate, error) {
	err := s.next()
	if err == nil {
		s.deltas++
		onDelta("live")
	}
	return nil, err
}

// oauthFixture wires a scripted client to a token source over a mutable stored
// token, standing in for the secrets store that other ycc processes share.
type oauthFixture struct {
	inner    *scriptedTurner
	turner   *Turner
	stored   string // what the "secrets store" currently holds
	onDisk   string // bearer installed on the transport
	refresh  func(stale string) string
	refreshN int
}

func newOAuthFixture(t *testing.T, stored string, replies ...error) *oauthFixture {
	t.Helper()
	f := &oauthFixture{stored: stored}
	f.inner = &scriptedTurner{token: &f.onDisk, replies: replies}
	f.turner = NewOAuthTurner(f.inner, TokenSource{
		Token: func(context.Context) (string, error) { return f.stored, nil },
		Refresh: func(_ context.Context, stale string) (string, error) {
			f.refreshN++
			if f.refresh == nil {
				return stale, nil
			}
			f.stored = f.refresh(stale)
			return f.stored, nil
		},
		Apply: func(tok string) { f.onDisk = tok },
	})
	return f
}

func revoked() error {
	return errors.New(`API returned non-200 status code 401: {"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked."},"request_id":null}`)
}

// A session outlives the token it was built with: every turn must install
// whatever credential the shared store currently holds, so a refresh performed
// by another process is picked up instead of sending a dead token.
func TestOAuthTurnerResolvesTokenEveryTurn(t *testing.T) {
	f := newOAuthFixture(t, "tok-1", nil, nil, nil)
	if _, err := f.turner.TurnCtx(context.Background(), gollama.RequestOptions{System: "sys"}); err != nil {
		t.Fatal(err)
	}
	f.stored = "tok-2" // another ycc process refreshed underneath us
	if _, err := f.turner.TurnCtx(context.Background(), gollama.RequestOptions{System: "sys"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.turner.TurnStreamCtx(context.Background(), gollama.RequestOptions{System: "sys"}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"tok-1", "tok-2", "tok-2"}; !reflect.DeepEqual(f.inner.seen, want) {
		t.Fatalf("tokens sent = %v, want %v", f.inner.seen, want)
	}
	if f.refreshN != 0 {
		t.Fatalf("forced %d refreshes on healthy turns", f.refreshN)
	}
	// The system prefix still applies on the refreshing path.
	if f.inner.deltas != 1 {
		t.Fatalf("stream delta count = %d", f.inner.deltas)
	}
}

// The rotation can also land mid-turn, after the token was resolved: a revoked
// 401 is recovered with one forced refresh and one retry, not a dead session.
func TestOAuthTurnerRetriesOnceAfterRevoked(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*oauthFixture) error
	}{
		{"turn", func(f *oauthFixture) error {
			_, err := f.turner.TurnCtx(context.Background(), gollama.RequestOptions{System: "sys"})
			return err
		}},
		{"stream", func(f *oauthFixture) error {
			_, err := f.turner.TurnStreamCtx(context.Background(), gollama.RequestOptions{System: "sys"}, func(string) {})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOAuthFixture(t, "tok-revoked", revoked(), nil)
			f.refresh = func(string) string { return "tok-fresh" }
			if err := tc.run(f); err != nil {
				t.Fatalf("turn not recovered: %v", err)
			}
			if want := []string{"tok-revoked", "tok-fresh"}; !reflect.DeepEqual(f.inner.seen, want) {
				t.Fatalf("tokens sent = %v, want %v", f.inner.seen, want)
			}
			if f.refreshN != 1 {
				t.Fatalf("forced refreshes = %d, want 1", f.refreshN)
			}
		})
	}
}

// Recovery is attempted once. When it cannot produce a different credential the
// caller sees the provider's own rejection, which carries the actionable hint.
func TestOAuthTurnerReportsUnrecoverableRevocation(t *testing.T) {
	f := newOAuthFixture(t, "tok-revoked", revoked(), revoked())
	err := func() error {
		_, err := f.turner.TurnCtx(context.Background(), gollama.RequestOptions{System: "sys"})
		return err
	}()
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("err = %v, want the provider rejection", err)
	}
	if len(f.inner.seen) != 1 || f.refreshN != 1 {
		t.Fatalf("attempts = %v, refreshes = %d; want one of each", f.inner.seen, f.refreshN)
	}
}

// A rejection that is not about the credential must not burn a refresh.
func TestOAuthTurnerDoesNotRefreshOnOtherErrors(t *testing.T) {
	f := newOAuthFixture(t, "tok", errors.New("API returned non-200 status code 429: rate_limit_error"))
	if _, err := f.turner.TurnCtx(context.Background(), gollama.RequestOptions{System: "sys"}); err == nil {
		t.Fatal("want the rate-limit error")
	}
	if f.refreshN != 0 || len(f.inner.seen) != 1 {
		t.Fatalf("refreshes = %d, attempts = %v", f.refreshN, f.inner.seen)
	}
}

func TestOAuthTurnerTokenResolutionUsesTurnContext(t *testing.T) {
	started := make(chan struct{})
	inner := &captureTurner{}
	turner := NewOAuthTurner(inner, TokenSource{
		Token: func(ctx context.Context) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
		Refresh: func(context.Context, string) (string, error) { return "", nil },
		Apply:   func(string) {},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := turner.TurnCtx(ctx, gollama.RequestOptions{})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("token resolution did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("turn error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("token resolution did not stop promptly")
	}
}

func TestIsRevokedCredential(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{revoked(), true},
		{errors.New(`status code 401: {"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired."}}`), true},
		{errors.New(`status code 401: {"type":"error","error":{"type":"authentication_error","message":"x-api-key header is required"}}`), false},
		{errors.New(`status code 403: {"type":"error","error":{"type":"permission_error","message":"token revoked"}}`), false},
		{errors.New("status code 429: rate_limit_error"), false},
	} {
		if got := IsRevokedCredential(tc.err); got != tc.want {
			t.Errorf("IsRevokedCredential(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// poolStep is one scripted provider reply; emit streams a delta first.
type poolStep struct {
	err  error
	emit bool
}

type poolInner struct {
	token *string
	steps []poolStep
	seen  []string
}

func (p *poolInner) next() poolStep {
	p.seen = append(p.seen, *p.token)
	if len(p.steps) == 0 {
		return poolStep{}
	}
	s := p.steps[0]
	p.steps = p.steps[1:]
	return s
}

func (p *poolInner) TurnCtx(context.Context, gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error) {
	return nil, p.next().err
}

func (p *poolInner) TurnStreamCtx(_ context.Context, _ gollama.RequestOptions, onDelta func(string)) (*gollama.ResponseMessageGenerate, error) {
	s := p.next()
	if s.emit {
		onDelta("partial")
	}
	return nil, s.err
}

var errPoolEmpty = errors.New("no subscription account is available")

// poolFixture stands in for the account router: accounts are tried in order,
// the pin sticks while usable, and outcomes are recorded as events.
type poolFixture struct {
	inner     *poolInner
	turner    *Turner
	onWire    string
	accounts  []string
	unusable  map[string]bool   // e.g. past its hard limit
	refreshed map[string]string // account -> token a forced refresh yields ("" fails)
	pinned    string
	events    []string
}

func newPoolFixture(accounts []string, steps ...poolStep) *poolFixture {
	f := &poolFixture{accounts: accounts, unusable: map[string]bool{}, refreshed: map[string]string{}}
	f.inner = &poolInner{token: &f.onWire, steps: steps}
	f.turner = NewPooledOAuthTurner(f.inner, PoolTokenSource{
		Acquire: func(_ context.Context, exclude map[string]bool) (string, string, error) {
			if f.pinned != "" && !exclude[f.pinned] && !f.unusable[f.pinned] {
				return f.pinned, "tok-" + f.pinned, nil
			}
			for _, a := range f.accounts {
				if !exclude[a] && !f.unusable[a] {
					f.pinned = a
					return a, "tok-" + a, nil
				}
			}
			return "", "", errPoolEmpty
		},
		Refresh: func(_ context.Context, acct, stale string) (string, error) {
			f.events = append(f.events, "refresh:"+acct)
			if tok := f.refreshed[acct]; tok != "" {
				return tok, nil
			}
			return "", errors.New("refresh rejected")
		},
		Apply:         func(tok string) { f.onWire = tok },
		OnSuccess:     func(acct string) { f.events = append(f.events, "ok:"+acct) },
		OnAuthFailure: func(acct string, err error) { f.events = append(f.events, "auth:"+acct) },
		OnRateLimit: func(acct string, reset time.Time) {
			ev := "limit:" + acct
			if !reset.IsZero() {
				ev += fmt.Sprintf("@%.0fm", time.Until(reset).Minutes())
			}
			f.events = append(f.events, ev)
		},
	})
	return f
}

func (f *poolFixture) turn(stream bool) error {
	var err error
	if stream {
		_, err = f.turner.TurnStreamCtx(context.Background(), gollama.RequestOptions{System: "sys"}, func(string) {})
	} else {
		_, err = f.turner.TurnCtx(context.Background(), gollama.RequestOptions{System: "sys"})
	}
	return err
}

func (f *poolFixture) expect(t *testing.T, seen, events string) {
	t.Helper()
	if got := fmt.Sprint(f.inner.seen); got != seen {
		t.Errorf("tokens sent = %s, want %s", got, seen)
	}
	if got := fmt.Sprint(f.events); got != events {
		t.Errorf("events = %s, want %s", got, events)
	}
}

func rateLimited(retryAfter string, header ...string) error {
	h := http.Header{}
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	for i := 0; i+1 < len(header); i += 2 {
		h.Set(header[i], header[i+1])
	}
	return &gollama.APIError{StatusCode: 429, Body: `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit."}}`, Header: h}
}

func TestPooledTurnerStaysOnPinnedAccount(t *testing.T) {
	f := newPoolFixture([]string{"a", "b"})
	for range 3 {
		if err := f.turn(true); err != nil {
			t.Fatal(err)
		}
	}
	f.expect(t, "[tok-a tok-a tok-a]", "[ok:a ok:a ok:a]")
}

func TestPooledTurnerSwitchesBeforeTurnWhenPinUnusable(t *testing.T) {
	f := newPoolFixture([]string{"a", "b"})
	if err := f.turn(false); err != nil {
		t.Fatal(err)
	}
	f.unusable["a"] = true // e.g. a crossed its hard limit between turns
	if err := f.turn(false); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "[tok-a tok-b]", "[ok:a ok:b]")
}

func TestPooledTurnerFailsOverOnPersistentAuthRejection(t *testing.T) {
	for _, stream := range []bool{false, true} {
		// The forced refresh fails: give up on a, finish the turn on b.
		f := newPoolFixture([]string{"a", "b"}, poolStep{err: revoked()})
		if err := f.turn(stream); err != nil {
			t.Fatal(err)
		}
		f.expect(t, "[tok-a tok-b]", "[refresh:a auth:a ok:b]")

		// The refresh yields a new token that is rejected too.
		f = newPoolFixture([]string{"a", "b"}, poolStep{err: revoked()}, poolStep{err: errors.New("status code 401: authentication_error invalid bearer token")})
		f.refreshed["a"] = "tok-a2"
		if err := f.turn(stream); err != nil {
			t.Fatal(err)
		}
		f.expect(t, "[tok-a tok-a2 tok-b]", "[refresh:a auth:a ok:b]")

		// A successful refresh keeps the turn on a.
		f = newPoolFixture([]string{"a", "b"}, poolStep{err: revoked()})
		f.refreshed["a"] = "tok-a2"
		if err := f.turn(stream); err != nil {
			t.Fatal(err)
		}
		f.expect(t, "[tok-a tok-a2]", "[refresh:a ok:a]")
	}
}

func TestPooledTurnerFailsOverOnExhaustedQuota(t *testing.T) {
	f := newPoolFixture([]string{"a", "b"}, poolStep{err: rateLimited("3600")})
	if err := f.turn(true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "[tok-a tok-b]", "[limit:a@60m ok:b]")

	// Anthropic's unified limiter rejection counts even without Retry-After.
	reset := time.Now().Add(2 * time.Hour).Unix()
	f = newPoolFixture([]string{"a", "b"}, poolStep{err: rateLimited("", "anthropic-ratelimit-unified-status", "rejected", "anthropic-ratelimit-unified-reset", fmt.Sprint(reset))})
	if err := f.turn(false); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "[tok-a tok-b]", "[limit:a@120m ok:b]")
}

// Transient failures go back to the engine's retry loop on the same account,
// which keeps the prompt cache warm.
func TestPooledTurnerLeavesTransientFailuresToEngine(t *testing.T) {
	for name, err := range map[string]error{
		"burst 429":  rateLimited("2"),
		"bare 429":   rateLimited(""),
		"overloaded": &gollama.APIError{StatusCode: 529, Body: `{"type":"error","error":{"type":"overloaded_error"}}`},
		"server":     errors.New("API returned non-200 status code 500: boom"),
	} {
		f := newPoolFixture([]string{"a", "b"}, poolStep{err: err})
		if got := f.turn(true); got != err {
			t.Errorf("%s: err = %v, want the provider error unchanged", name, got)
		}
		if fmt.Sprint(f.inner.seen) != "[tok-a]" || len(f.events) != 0 {
			t.Errorf("%s: tokens = %v, events = %v", name, f.inner.seen, f.events)
		}
	}
}

func TestPooledTurnerNeverFailsOverAfterOutput(t *testing.T) {
	quota := rateLimited("3600")
	f := newPoolFixture([]string{"a", "b"}, poolStep{err: quota, emit: true})
	if err := f.turn(true); err != quota {
		t.Fatalf("err = %v", err)
	}
	f.expect(t, "[tok-a]", "[]")
}

func TestPooledTurnerSingleAccountReturnsProviderError(t *testing.T) {
	quota := rateLimited("3600")
	f := newPoolFixture([]string{"a"}, poolStep{err: quota})
	if err := f.turn(false); err != quota {
		t.Fatalf("err = %v, want the provider's rate limit", err)
	}
	f.expect(t, "[tok-a]", "[limit:a@60m]")

	f = newPoolFixture([]string{"a"}, poolStep{err: revoked()})
	if err := f.turn(false); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("err = %v, want the provider's rejection", err)
	}

	// With several accounts exhausted the pool's summary is the useful error.
	f = newPoolFixture([]string{"a", "b"}, poolStep{err: quota}, poolStep{err: quota})
	if err := f.turn(false); !errors.Is(err, errPoolEmpty) {
		t.Fatalf("err = %v, want the pool error", err)
	}
	f.expect(t, "[tok-a tok-b]", "[limit:a@60m limit:b@60m]")
}

// Cancelling the turn while failing over reports the cancellation, not the
// first account's provider error.
func TestPooledTurnerFailoverHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := newPoolFixture([]string{"a"}, poolStep{err: rateLimited("3600")})
	f.turner.pool.OnRateLimit = func(string, time.Time) { cancel() }
	if _, err := f.turner.TurnCtx(ctx, gollama.RequestOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestPooledTurnerAcceptsNilDeltaCallback(t *testing.T) {
	f := newPoolFixture([]string{"a"}, poolStep{emit: true})
	if _, err := f.turner.TurnStreamCtx(context.Background(), gollama.RequestOptions{}, nil); err != nil {
		t.Fatal(err)
	}
}
