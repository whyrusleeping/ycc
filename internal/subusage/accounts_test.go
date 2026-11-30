package subusage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// accountFetcher reports a distinct utilization per account and counts calls.
type accountFetcher struct {
	mu    sync.Mutex
	calls map[string]int
	gate  chan struct{} // when set, each fetch waits for it
	used  map[string]float64
}

func (f *accountFetcher) Fetch(ctx context.Context, provider string) (Account, error) {
	return f.FetchAccount(ctx, provider, "default")
}

func (f *accountFetcher) FetchAccount(ctx context.Context, provider, id string) (Account, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[id]++
	used := f.used[id]
	f.mu.Unlock()
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return Account{}, ctx.Err()
		}
	}
	return Account{Windows: []Window{{ID: "seven_day", UsedPercent: used}}}, nil
}

func (f *accountFetcher) count(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[id]
}

func TestServiceTracksAccountsIndependently(t *testing.T) {
	ff := &accountFetcher{used: map[string]float64{"default": 10, "a": 20, "b": 30}, gate: make(chan struct{})}
	s := NewService(ff)
	targets := []Target{{Provider: "anthropic", AccountID: "b", Label: "B"}, {Provider: "anthropic", AccountID: "a"}, {Provider: "anthropic"}}
	done := make(chan []Account)
	go func() { done <- s.GetAccounts(context.Background(), targets, false) }()
	// All three fetches must be in flight at once before any is released.
	deadline := time.After(5 * time.Second)
	for ff.count("a")+ff.count("b")+ff.count("default") < 3 {
		select {
		case <-deadline:
			t.Fatal("account fetches were not concurrent")
		case <-time.After(time.Millisecond):
		}
	}
	close(ff.gate)
	got := <-done
	for i, want := range []struct {
		id    string
		used  float64
		label string
	}{{"b", 30, "B"}, {"a", 20, ""}, {"default", 10, ""}} {
		if got[i].AccountID != want.id || got[i].Windows[0].UsedPercent != want.used || got[i].Label != want.label || got[i].State != "fresh" {
			t.Fatalf("report %d = %+v, want %+v", i, got[i], want)
		}
	}
	if snap, ok := s.Snapshot("anthropic", "a"); !ok || snap.Windows[0].UsedPercent != 20 {
		t.Fatalf("Snapshot(a) = %+v, %v", snap, ok)
	}
	if _, ok := s.Snapshot("anthropic", "c"); ok {
		t.Fatal("Snapshot fetched or invented an unknown account")
	}
	s.GetAccounts(context.Background(), targets, false)
	if ff.count("a") != 1 || ff.count("b") != 1 {
		t.Fatal("cached accounts were refetched within the TTL")
	}
	s.Invalidate("anthropic", "a")
	s.GetAccounts(context.Background(), targets, false)
	if ff.count("a") != 2 || ff.count("b") != 1 || ff.count("default") != 1 {
		t.Fatalf("Invalidate(a) refetched %v", ff.calls)
	}
}

// A fetcher without per-account support must never have its default account's
// allowance reported as a named account's.
func TestServiceNamedAccountNeedsAccountFetcher(t *testing.T) {
	s := NewService(&fakeFetcher{value: Account{Windows: []Window{{ID: "seven_day", UsedPercent: 99}}}})
	got := s.GetAccounts(context.Background(), []Target{{Provider: "anthropic", AccountID: "work"}}, false)
	if got[0].State != "unavailable" || len(got[0].Windows) != 0 {
		t.Fatalf("named account report = %+v", got[0])
	}
}

func TestHTTPFetcherAccountToken(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		w.Write([]byte(`{"seven_day":{"utilization":5}}`))
	}))
	defer srv.Close()
	f := NewHTTPFetcher()
	f.AnthropicURL = srv.URL
	f.AnthropicToken = func(context.Context) (string, error) { return "tok-default", nil }
	f.AnthropicTokenFor = func(_ context.Context, id string) (string, error) { return "tok-" + id, nil }
	for _, id := range []string{"work", "", "default"} {
		if _, err := f.FetchAccount(context.Background(), "anthropic", id); err != nil {
			t.Fatal(err)
		}
	}
	if fmt.Sprint(seen) != "[Bearer tok-work Bearer tok-default Bearer tok-default]" {
		t.Fatalf("credentials sent = %v", seen)
	}
	if _, err := f.FetchAccount(context.Background(), "openai", "work"); err == nil {
		t.Fatal("named openai account accepted")
	}
}

func TestRecordHeaders(t *testing.T) {
	s := NewService(&accountFetcher{})
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	s.RecordHeaders("anthropic", "work", http.Header{"X-Other": {"1"}}, now)
	s.RecordHeaders("anthropic", "work", http.Header{"Anthropic-Ratelimit-Unified-7d-Utilization": {"+Inf"}}, now)
	if _, ok := s.Snapshot("anthropic", "work"); ok {
		t.Fatal("response without unified headers created a snapshot")
	}
	s.mu.Lock()
	s.cache[accountKey{"anthropic", "work"}] = Account{Provider: "anthropic", AccountID: "work", State: "stale", Windows: []Window{
		{ID: "seven_day", UsedPercent: 10, ResetsAt: now.Add(time.Hour)},
		{ID: "seven_day_opus", UsedPercent: 50},
	}}
	s.mu.Unlock()
	before, _ := s.Snapshot("anthropic", "work")
	reset7d := now.Add(48 * time.Hour).Truncate(time.Second)
	h := http.Header{}
	h.Set("anthropic-ratelimit-unified-7d-utilization", "0.42")
	h.Set("anthropic-ratelimit-unified-7d-reset", fmt.Sprint(reset7d.Unix()))
	h.Set("anthropic-ratelimit-unified-5h-utilization", "37.5")
	h.Set("anthropic-ratelimit-unified-5h-reset", now.Add(2*time.Hour).Format(time.RFC3339))
	s.RecordHeaders("anthropic", "work", h, now)
	got, _ := s.Snapshot("anthropic", "work")
	if got.State != "fresh" || !got.FetchedAt.Equal(now) || len(got.Windows) != 3 {
		t.Fatalf("snapshot = %+v", got)
	}
	byID := map[string]Window{}
	for _, w := range got.Windows {
		byID[w.ID] = w
	}
	if w := byID["seven_day"]; w.UsedPercent != 42 || !w.ResetsAt.Equal(reset7d) {
		t.Fatalf("seven_day = %+v", w)
	}
	if w := byID["five_hour"]; w.UsedPercent != 37.5 || !w.ResetsAt.Equal(now.Add(2*time.Hour)) || w.WindowSeconds != 5*3600 {
		t.Fatalf("five_hour = %+v", w)
	}
	if byID["seven_day_opus"].UsedPercent != 50 {
		t.Fatal("unrelated window lost")
	}
	if before.Windows[0].UsedPercent != 10 {
		t.Fatal("RecordHeaders mutated a snapshot already handed out")
	}
}

func TestPollerLifecycle(t *testing.T) {
	var clock atomic.Int64
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clock.Store(start.UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	ff := &accountFetcher{}
	s := NewService(ff)
	s.now = now
	s.pollTick = time.Millisecond
	targets := func() []Target { return []Target{{Provider: "anthropic", AccountID: "busy"}, {Provider: "openai"}} }
	active := func(p string) bool { return p == "anthropic" }
	waitFor := func(id string, n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for ff.count(id) < n {
			if time.Now().After(deadline) {
				t.Fatalf("account %s fetched %d times, want %d", id, ff.count(id), n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	stop := s.StartPoller(context.Background(), targets, active)
	waitFor("busy", 1)
	waitFor("default", 1)
	// Past the active cadence, only the active provider is refreshed.
	clock.Store(start.Add(2 * time.Minute).UnixNano())
	waitFor("busy", 2)
	time.Sleep(20 * time.Millisecond)
	if ff.count("default") != 1 || ff.count("busy") != 2 {
		t.Fatalf("calls = %v", ff.calls)
	}
	// A cached window that has just reset forces a prompt refresh.
	s.mu.Lock()
	acct := s.cache[accountKey{"openai", "default"}]
	acct.Windows = []Window{{ID: "secondary", ResetsAt: start.Add(3 * time.Minute)}}
	s.cache[accountKey{"openai", "default"}] = acct
	s.mu.Unlock()
	clock.Store(start.Add(3 * time.Minute).UnixNano())
	waitFor("default", 2)
	stop()
	after := ff.count("busy") + ff.count("default")
	clock.Store(start.Add(time.Hour).UnixNano())
	time.Sleep(20 * time.Millisecond)
	if ff.count("busy")+ff.count("default") != after {
		t.Fatal("poller kept fetching after stop")
	}

	// A poller started on a cancelled context never fetches.
	done, cancelled := context.WithCancel(context.Background())
	cancelled()
	idle := &accountFetcher{}
	NewService(idle).StartPoller(done, targets, active)()
	if len(idle.calls) != 0 {
		t.Fatalf("cancelled poller fetched %v", idle.calls)
	}

	// Cancelling the parent context also stops it.
	ctx, cancel := context.WithCancel(context.Background())
	stop = s.StartPoller(ctx, targets, active)
	cancel()
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not exit on context cancel")
	}
}
