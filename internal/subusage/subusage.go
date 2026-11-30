// Package subusage fetches and caches best-effort provider-side subscription
// allowance per (provider, account). The provider-internal endpoints are
// unofficial and fail open: a missing or stale snapshot must never block a
// model turn. Cached snapshots, refreshed by a background poller and by passive
// observation of rate-limit response headers, inform subscription pool
// routing (internal/subpool).
package subusage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/antigravity"
	"github.com/whyrusleeping/ycc/internal/googleauth"
	"github.com/whyrusleeping/ycc/internal/llmhttp"
	"github.com/whyrusleeping/ycc/internal/openaiauth"
)

const (
	anthropicUsageURL = "https://api.anthropic.com/api/oauth/usage"
	openAIUsageURL    = "https://chatgpt.com/backend-api/wham/usage"
)

// Window is one provider-side rolling allowance bucket.
type Window struct {
	ID            string
	Label         string
	UsedPercent   float64
	ResetsAt      time.Time
	WindowSeconds int64
}

// Account is one OAuth provider account's allowance snapshot.
type Account struct {
	Provider  string
	AccountID string
	Label     string
	Email     string
	Plan      string
	Models    []string
	Windows   []Window
	State     string // fresh | stale | unavailable
	FetchedAt time.Time
	Message   string
}

// Target names one subscription account to report on.
type Target struct {
	Provider  string
	AccountID string // "" means the default account
	Label     string
	Email     string
	Models    []string
}

// Fetcher obtains a live snapshot. Implementations must not return credentials
// or include them in errors.
type Fetcher interface {
	Fetch(context.Context, string) (Account, error)
}

// AccountFetcher is implemented by fetchers that can report on named accounts.
type AccountFetcher interface {
	FetchAccount(ctx context.Context, provider, accountID string) (Account, error)
}

// HTTPFetcher talks to the provider-internal endpoints used by their official
// coding clients. Function fields make credential access and HTTP testable
// without exposing either over the daemon API.
type HTTPFetcher struct {
	Client            *http.Client
	AnthropicURL      string
	OpenAIURL         string
	AnthropicToken    func(context.Context) (string, error)
	AnthropicTokenFor func(ctx context.Context, accountID string) (string, error)
	OpenAICredentials func(context.Context) (string, string, error)
	GoogleQuota       func(context.Context) (antigravity.QuotaSummary, error)
}

// NewHTTPFetcher returns the production fetcher.
func NewHTTPFetcher() *HTTPFetcher {
	return &HTTPFetcher{
		Client:            &http.Client{CheckRedirect: llmhttp.CheckRedirect},
		AnthropicURL:      anthropicUsageURL,
		OpenAIURL:         openAIUsageURL,
		AnthropicToken:    anthropicauth.AccessToken,
		AnthropicTokenFor: anthropicauth.AccessTokenFor,
		OpenAICredentials: openaiauth.AccessToken,
		GoogleQuota: func(ctx context.Context) (antigravity.QuotaSummary, error) {
			return antigravity.RetrieveQuotaSummary(ctx, "", &http.Client{CheckRedirect: llmhttp.CheckRedirect}, googleauth.AccessToken)
		},
	}
}

// Fetch obtains a snapshot of a provider's default account.
func (f *HTTPFetcher) Fetch(ctx context.Context, provider string) (Account, error) {
	return f.FetchAccount(ctx, provider, defaultAccount)
}

// FetchAccount obtains a snapshot of one account. Only Anthropic stores named
// accounts; the other providers have a single default login.
func (f *HTTPFetcher) FetchAccount(ctx context.Context, provider, accountID string) (Account, error) {
	accountID = normalizeAccount(accountID)
	if provider != "anthropic" && accountID != defaultAccount {
		return Account{}, fmt.Errorf("named subscription accounts are unsupported for %s", provider)
	}
	switch provider {
	case "anthropic":
		return f.fetchAnthropic(ctx, accountID)
	case "openai":
		return f.fetchOpenAI(ctx)
	case "gemini":
		return f.fetchGoogle(ctx)
	default:
		return Account{}, fmt.Errorf("subscription usage is unsupported for %s", provider)
	}
}

func (f *HTTPFetcher) anthropicToken(ctx context.Context, accountID string) (string, error) {
	if accountID == defaultAccount && f.AnthropicToken != nil {
		return f.AnthropicToken(ctx)
	}
	if f.AnthropicTokenFor == nil {
		return "", errors.New("no token source")
	}
	return f.AnthropicTokenFor(ctx, accountID)
}

func (f *HTTPFetcher) fetchAnthropic(ctx context.Context, accountID string) (Account, error) {
	token, err := f.anthropicToken(ctx, accountID)
	if err != nil {
		return Account{}, errors.New("subscription credentials unavailable")
	}
	var payload map[string]json.RawMessage
	if err := f.getJSON(ctx, f.AnthropicURL, token, "", &payload, true); err != nil {
		return Account{}, err
	}
	type bucketPayload struct {
		Utilization *float64 `json:"utilization"`
		ResetsAt    string   `json:"resets_at"`
	}
	buckets := map[string]bucketPayload{}
	keys := make([]string, 0, len(payload))
	for key, raw := range payload {
		var bucket bucketPayload
		if json.Unmarshal(raw, &bucket) == nil && bucket.Utilization != nil {
			keys = append(keys, key)
			buckets[key] = bucket
		}
	}
	sort.Slice(keys, func(i, j int) bool { return anthropicRank(keys[i]) < anthropicRank(keys[j]) })
	out := Account{Provider: "anthropic"}
	for _, key := range keys {
		bucket := buckets[key]
		reset, _ := time.Parse(time.RFC3339, bucket.ResetsAt)
		out.Windows = append(out.Windows, Window{
			ID: key, Label: anthropicLabel(key), UsedPercent: clamp(*bucket.Utilization),
			ResetsAt: reset, WindowSeconds: inferredAnthropicWindow(key),
		})
	}
	if len(out.Windows) == 0 {
		return Account{}, errors.New("provider returned no subscription usage windows")
	}
	return out, nil
}

func anthropicRank(key string) string {
	switch key {
	case "five_hour":
		return "0"
	case "seven_day":
		return "1"
	case "seven_day_opus":
		return "2"
	case "seven_day_sonnet":
		return "3"
	default:
		return "9" + key
	}
}

func anthropicLabel(key string) string {
	switch key {
	case "five_hour":
		return "5 hour"
	case "seven_day":
		return "7 day"
	case "seven_day_opus":
		return "7 day · Opus"
	case "seven_day_sonnet":
		return "7 day · Sonnet"
	default:
		return strings.ReplaceAll(key, "_", " ")
	}
}

func inferredAnthropicWindow(key string) int64 {
	if key == "five_hour" {
		return 5 * 60 * 60
	}
	if strings.HasPrefix(key, "seven_day") {
		return 7 * 24 * 60 * 60
	}
	return 0
}

type openAIWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

type openAIRateLimit struct {
	Primary   *openAIWindow `json:"primary_window"`
	Secondary *openAIWindow `json:"secondary_window"`
}

type openAIExtra struct {
	LimitName      string          `json:"limit_name"`
	MeteredFeature string          `json:"metered_feature"`
	RateLimit      openAIRateLimit `json:"rate_limit"`
}

type openAIPayload struct {
	PlanType             string          `json:"plan_type"`
	RateLimit            openAIRateLimit `json:"rate_limit"`
	AdditionalRateLimits []openAIExtra   `json:"additional_rate_limits"`
}

func (f *HTTPFetcher) fetchOpenAI(ctx context.Context) (Account, error) {
	token, accountID, err := f.OpenAICredentials(ctx)
	if err != nil {
		return Account{}, errors.New("subscription credentials unavailable")
	}
	var payload openAIPayload
	if err := f.getJSON(ctx, f.OpenAIURL, token, accountID, &payload, false); err != nil {
		return Account{}, err
	}
	out := Account{Provider: "openai", Plan: payload.PlanType}
	appendOpenAIWindows := func(prefix string, limits openAIRateLimit) {
		if limits.Primary != nil {
			out.Windows = append(out.Windows, mapOpenAIWindow(prefix+"primary", prefix, limits.Primary))
		}
		if limits.Secondary != nil {
			out.Windows = append(out.Windows, mapOpenAIWindow(prefix+"secondary", prefix, limits.Secondary))
		}
	}
	appendOpenAIWindows("", payload.RateLimit)
	for _, extra := range payload.AdditionalRateLimits {
		label := extra.LimitName
		if label == "" {
			label = extra.MeteredFeature
		}
		if label != "" {
			label += " · "
		}
		appendOpenAIWindows(label, extra.RateLimit)
	}
	if len(out.Windows) == 0 {
		return Account{}, errors.New("provider returned no subscription usage windows")
	}
	return out, nil
}

func mapOpenAIWindow(id, prefix string, in *openAIWindow) Window {
	reset := time.Time{}
	if in.ResetAt > 0 {
		reset = time.Unix(in.ResetAt, 0)
	} else if in.ResetAfterSeconds > 0 {
		reset = time.Now().Add(time.Duration(in.ResetAfterSeconds) * time.Second)
	}
	label := windowLabel(in.LimitWindowSeconds)
	if prefix != "" {
		label = prefix + label
	}
	return Window{ID: id, Label: label, UsedPercent: clamp(in.UsedPercent), ResetsAt: reset, WindowSeconds: in.LimitWindowSeconds}
}

func windowLabel(seconds int64) string {
	if seconds <= 0 {
		return "Allowance"
	}
	if seconds%(24*60*60) == 0 {
		return fmt.Sprintf("%d day", seconds/(24*60*60))
	}
	return fmt.Sprintf("%d hour", max(int64(1), seconds/(60*60)))
}

// fetchGoogle maps Antigravity's quota groups (models sharing a 5-hour and a
// weekly allowance) to windows labelled "<group> · <window>".
func (f *HTTPFetcher) fetchGoogle(ctx context.Context) (Account, error) {
	summary, err := f.GoogleQuota(ctx)
	if err != nil {
		if errors.Is(err, googleauth.ErrNoLogin) {
			return Account{}, errors.New("subscription credentials unavailable")
		}
		return Account{}, errors.New("subscription usage request failed")
	}
	out := Account{Provider: "gemini"}
	for _, group := range summary.Groups {
		buckets := append([]antigravity.QuotaBucket(nil), group.Buckets...)
		sort.SliceStable(buckets, func(i, j int) bool {
			return googleWindowSeconds(buckets[i].Window) < googleWindowSeconds(buckets[j].Window)
		})
		for _, bucket := range buckets {
			if bucket.Disabled || bucket.RemainingFraction == nil {
				continue
			}
			seconds := googleWindowSeconds(bucket.Window)
			label := windowLabel(seconds)
			if seconds == 0 && bucket.DisplayName != "" {
				label = bucket.DisplayName
			}
			if group.DisplayName != "" {
				label = group.DisplayName + " · " + label
			}
			reset, _ := time.Parse(time.RFC3339, bucket.ResetTime)
			out.Windows = append(out.Windows, Window{
				ID: bucket.BucketID, Label: label, UsedPercent: clamp((1 - *bucket.RemainingFraction) * 100),
				ResetsAt: reset, WindowSeconds: seconds,
			})
		}
	}
	if len(out.Windows) == 0 {
		return Account{}, errors.New("provider returned no subscription usage windows")
	}
	return out, nil
}

// googleWindowSeconds maps a quota bucket's window ("5h", "weekly") to its
// length, 0 when unknown.
func googleWindowSeconds(window string) int64 {
	switch window {
	case "daily":
		return 24 * 60 * 60
	case "weekly":
		return 7 * 24 * 60 * 60
	}
	if d, err := time.ParseDuration(window); err == nil && d > 0 {
		return int64(d / time.Second)
	}
	return 0
}

func (f *HTTPFetcher) getJSON(ctx context.Context, url, token, accountID string, out any, anthropic bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errors.New("building subscription usage request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "ycc")
	if anthropic {
		req.Header.Set("anthropic-beta", anthropicauth.BetaHeader)
		req.Header.Set("x-app", anthropicauth.AppHeader)
	} else if accountID != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}
	client := f.Client
	if client == nil {
		client = &http.Client{CheckRedirect: llmhttp.CheckRedirect}
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("subscription usage request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("subscription usage request returned HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return errors.New("provider returned invalid subscription usage data")
	}
	return nil
}

func clamp(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

const defaultAccount = anthropicauth.DefaultAccountID

func normalizeAccount(id string) string {
	if id == "" {
		return defaultAccount
	}
	return id
}

type accountKey struct{ provider, accountID string }

// fetchConcurrency bounds simultaneous provider usage requests.
const fetchConcurrency = 4

// Service applies cache, timeout, stale-on-error, and account/model association.
type Service struct {
	mu          sync.Mutex
	fetcher     Fetcher
	ttl         time.Duration
	timeout     time.Duration
	now         func() time.Time
	cache       map[accountKey]Account
	lastAttempt map[accountKey]time.Time

	// Poller cadence: an account is refreshed every pollActive while its
	// provider has running sessions and every pollIdle otherwise; due accounts
	// are checked every pollTick.
	pollActive, pollIdle, pollTick time.Duration
}

// NewService constructs a subscription usage service with production defaults.
func NewService(fetcher Fetcher) *Service {
	if fetcher == nil {
		fetcher = NewHTTPFetcher()
	}
	return &Service{
		fetcher: fetcher, ttl: time.Minute, timeout: 5 * time.Second, now: time.Now,
		cache: map[accountKey]Account{}, lastAttempt: map[accountKey]time.Time{},
		pollActive: time.Minute, pollIdle: 5 * time.Minute, pollTick: 15 * time.Second,
	}
}

// Get returns one report per provider's default account. models maps provider
// names to the logical model names sharing that OAuth account.
func (s *Service) Get(ctx context.Context, models map[string][]string, refresh bool) []Account {
	providers := make([]string, 0, len(models))
	for provider := range models {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	targets := make([]Target, 0, len(providers))
	for _, provider := range providers {
		targets = append(targets, Target{Provider: provider, AccountID: defaultAccount, Models: models[provider]})
	}
	return s.GetAccounts(ctx, targets, refresh)
}

// GetAccounts returns one report per target, in target order. Accounts whose
// cache is older than the TTL are fetched concurrently.
func (s *Service) GetAccounts(ctx context.Context, targets []Target, _ bool) []Account {
	out := make([]Account, len(targets))
	s.each(targets, func(i int, t Target) { out[i] = s.get(ctx, t, false) })
	return out
}

// each runs fn for every target with bounded concurrency and waits for all.
func (s *Service) each(targets []Target, fn func(int, Target)) {
	sem := make(chan struct{}, fetchConcurrency)
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			fn(i, t)
		}()
	}
	wg.Wait()
}

// annotate attaches the target's identity and models to a report.
func annotate(a Account, t Target, key accountKey) Account {
	a.Provider, a.AccountID = key.provider, key.accountID
	if t.Label != "" {
		a.Label = t.Label
	}
	if t.Email != "" {
		a.Email = t.Email
	}
	a.Models = append([]string(nil), t.Models...)
	sort.Strings(a.Models)
	return a
}

// get serves t from cache unless it is older than the TTL (or force is set),
// then fetches; a failed fetch serves the last snapshot marked stale.
func (s *Service) get(ctx context.Context, t Target, force bool) Account {
	key := accountKey{t.Provider, normalizeAccount(t.AccountID)}
	now := s.now()
	s.mu.Lock()
	cached, ok := s.cache[key]
	lastAttempt := s.lastAttempt[key]
	if !force && !lastAttempt.IsZero() && now.Sub(lastAttempt) < s.ttl {
		s.mu.Unlock()
		if ok {
			return annotate(cached, t, key)
		}
		return annotate(Account{State: "unavailable", Message: "subscription allowance temporarily unavailable"}, t, key)
	}
	s.lastAttempt[key] = now
	s.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, s.timeout)
	var fresh Account
	var err error
	if af, ok := s.fetcher.(AccountFetcher); ok {
		fresh, err = af.FetchAccount(fetchCtx, key.provider, key.accountID)
	} else if key.accountID == defaultAccount {
		fresh, err = s.fetcher.Fetch(fetchCtx, key.provider)
	} else {
		err = errors.New("named subscription accounts are unsupported")
	}
	cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		fresh = annotate(fresh, t, key)
		fresh.State = "fresh"
		fresh.FetchedAt = now
		fresh.Message = ""
		s.cache[key] = fresh
		return fresh
	}
	// Re-read: passive header updates may have landed during the fetch.
	if cached, ok = s.cache[key]; ok {
		cached.State = "stale"
		cached.Message = "refresh failed; showing last known allowance"
		s.cache[key] = cached
		return annotate(cached, t, key)
	}
	return annotate(Account{State: "unavailable", Message: err.Error()}, t, key)
}

// Snapshot returns the cached report for an account without fetching. Callers
// must treat the returned Windows slice as read-only.
func (s *Service) Snapshot(provider, accountID string) (Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.cache[accountKey{provider, normalizeAccount(accountID)}]
	return a, ok
}

// Invalidate makes the next Get or poller pass fetch the account immediately
// (after a re-login or a window reset). The last snapshot is kept for display.
func (s *Service) Invalidate(provider, accountID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lastAttempt, accountKey{provider, normalizeAccount(accountID)})
}

// Forget drops everything cached for an account, its last snapshot included,
// so a removed or newly logged-in account never shows another login's usage.
func (s *Service) Forget(provider, accountID string) {
	key := accountKey{provider, normalizeAccount(accountID)}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cache, key)
	delete(s.lastAttempt, key)
}

// InvalidateIfBefore is Invalidate for a window that reset at resetAt: it has
// no effect once a fetch has been attempted since that reset, so repeated
// reports of the same reset cannot defeat the TTL.
func (s *Service) InvalidateIfBefore(provider, accountID string, resetAt time.Time) {
	key := accountKey{provider, normalizeAccount(accountID)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastAttempt[key].Before(resetAt) {
		delete(s.lastAttempt, key)
	}
}

// unifiedWindows maps Anthropic's unified rate-limit response headers to the
// /api/oauth/usage window ids they describe.
var unifiedWindows = []struct{ header, id string }{
	{"anthropic-ratelimit-unified-5h", "five_hour"},
	{"anthropic-ratelimit-unified-7d", "seven_day"},
}

// RecordHeaders merges the allowance reported by a model response's unified
// rate-limit headers into the account's cached snapshot. Header utilization is
// a 0..1 fraction (values above 1 are taken as percentages already); resets
// are unix seconds or RFC 3339. Responses without these headers change nothing.
func (s *Service) RecordHeaders(provider, accountID string, h http.Header, now time.Time) {
	var updates []Window
	for _, u := range unifiedWindows {
		raw := strings.TrimSpace(h.Get(u.header + "-utilization"))
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if v <= 1 {
			v *= 100
		}
		updates = append(updates, Window{
			ID: u.id, Label: anthropicLabel(u.id), UsedPercent: clamp(v),
			ResetsAt: parseReset(h.Get(u.header + "-reset")), WindowSeconds: inferredAnthropicWindow(u.id),
		})
	}
	if len(updates) == 0 {
		return
	}
	key := accountKey{provider, normalizeAccount(accountID)}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.cache[key]
	if !ok {
		a = Account{Provider: provider, AccountID: key.accountID}
	}
	// Copy on write: Snapshot callers may still hold the previous slice.
	windows := append([]Window(nil), a.Windows...)
	for _, w := range updates {
		i := slices.IndexFunc(windows, func(x Window) bool { return x.ID == w.ID })
		if i < 0 {
			windows = append(windows, w)
			continue
		}
		windows[i].UsedPercent = w.UsedPercent
		if !w.ResetsAt.IsZero() {
			windows[i].ResetsAt = w.ResetsAt
		}
	}
	sort.SliceStable(windows, func(i, j int) bool { return anthropicRank(windows[i].ID) < anthropicRank(windows[j].ID) })
	a.Windows, a.State, a.FetchedAt, a.Message = windows, "fresh", now, ""
	s.cache[key] = a
}

func parseReset(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		return time.Unix(n, 0)
	}
	t, _ := time.Parse(time.RFC3339, raw)
	return t
}

// StartPoller keeps the targets' snapshots warm in the background until ctx is
// cancelled or the returned stop function is called; stop waits for the
// poller to exit. targets is re-evaluated every pass, so a caller returns no
// targets while routing does not need telemetry. An account is also refreshed
// promptly once one of its cached windows has reset.
func (s *Service) StartPoller(ctx context.Context, targets func() []Target, active func(provider string) bool) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		ticker := time.NewTicker(s.pollTick)
		defer ticker.Stop()
		for ctx.Err() == nil {
			var due []Target
			for _, t := range targets() {
				if s.due(t, active != nil && active(t.Provider)) {
					due = append(due, t)
				}
			}
			s.each(due, func(_ int, t Target) { s.get(ctx, t, true) })
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

func (s *Service) due(t Target, active bool) bool {
	key := accountKey{t.Provider, normalizeAccount(t.AccountID)}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.lastAttempt[key]
	if last.IsZero() {
		return true
	}
	interval := s.pollIdle
	if active {
		interval = s.pollActive
	}
	if now.Sub(last) >= interval {
		return true
	}
	// A window that reset since the last attempt makes the snapshot misleading.
	for _, w := range s.cache[key].Windows {
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) && last.Before(w.ResetsAt) {
			return true
		}
	}
	return false
}
