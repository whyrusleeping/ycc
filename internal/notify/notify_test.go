package notify

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/whyrusleeping/ycc/internal/config"
)

// capture records one received webhook request.
type capture struct {
	body     string
	title    string
	priority string
	tags     string
	auth     string
	click    string
}

// sink is an httptest server that records every received notification.
type sink struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []capture
}

func newSink(t *testing.T) *sink {
	t.Helper()
	s := &sink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, capture{
			body:     string(b),
			title:    r.Header.Get("Title"),
			priority: r.Header.Get("Priority"),
			tags:     r.Header.Get("Tags"),
			auth:     r.Header.Get("Authorization"),
			click:    r.Header.Get("Click"),
		})
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *sink) all() []capture {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capture, len(s.reqs))
	copy(out, s.reqs)
	return out
}

func TestSendPostsBodyAndHeaders(t *testing.T) {
	s := newSink(t)
	n := New(config.Notify{URL: s.URL, Auth: "Bearer tk_abc"}, nil)
	if n == nil {
		t.Fatal("New returned nil for a configured URL")
	}
	n.Send(KindQuestion, "myproj", "sess123", "should I refactor the parser?")
	n.Flush()

	got := s.all()
	if len(got) != 1 {
		t.Fatalf("want 1 request, got %d", len(got))
	}
	r := got[0]
	if r.title != "ycc myproj: question" {
		t.Errorf("title = %q", r.title)
	}
	if r.priority != "high" {
		t.Errorf("priority = %q, want high", r.priority)
	}
	if r.tags != "question" {
		t.Errorf("tags = %q, want question", r.tags)
	}
	if r.auth != "Bearer tk_abc" {
		t.Errorf("auth = %q", r.auth)
	}
	if r.click != "ycc://session/sess123" {
		t.Errorf("click = %q, want ycc://session/sess123", r.click)
	}
	for _, want := range []string{"should I refactor the parser?", "myproj", "sess123"} {
		if !strings.Contains(r.body, want) {
			t.Errorf("body %q missing %q", r.body, want)
		}
	}
}

func TestAuthEnvAndInlinePrecedence(t *testing.T) {
	t.Setenv("YCC_TEST_NOTIFY_AUTH", "Bearer from-env")
	n := New(config.Notify{URL: "https://example.invalid", AuthEnv: "YCC_TEST_NOTIFY_AUTH"}, nil)
	if got := n.auth; got != "Bearer from-env" {
		t.Fatalf("auth from AuthEnv = %q, want %q", got, "Bearer from-env")
	}

	n = New(config.Notify{
		URL:     "https://example.invalid",
		Auth:    "Bearer inline",
		AuthEnv: "YCC_TEST_NOTIFY_AUTH",
	}, nil)
	if got := n.auth; got != "Bearer inline" {
		t.Fatalf("inline Auth precedence = %q, want %q", got, "Bearer inline")
	}
}

func TestPriorityDefaultForIdleAndDigest(t *testing.T) {
	s := newSink(t)
	n := New(config.Notify{URL: s.URL}, nil)
	n.Send(KindIdle, "p", "s", "done")
	n.Send(KindDigest, "p", "", "loop finished") // no session id: no deep link
	n.Flush()
	got := s.all()
	if len(got) != 2 {
		t.Fatalf("want 2 requests, got %d", len(got))
	}
	for _, r := range got {
		if r.priority != "default" {
			t.Errorf("priority = %q, want default", r.priority)
		}
		if r.auth != "" {
			t.Errorf("auth = %q, want empty when unset", r.auth)
		}
		if r.tags == KindDigest && r.click != "" {
			t.Errorf("digest click = %q, want empty (no session id supplied)", r.click)
		}
	}
}

func TestEventMuting(t *testing.T) {
	s := newSink(t)
	// Only questions + digests enabled.
	n := New(config.Notify{URL: s.URL, Events: []string{"question", "digest"}}, nil)
	if !n.Enabled(KindQuestion) || !n.Enabled(KindDigest) {
		t.Fatal("question/digest should be enabled")
	}
	if n.Enabled(KindIdle) || n.Enabled(KindError) || n.Enabled(KindBlocked) {
		t.Fatal("idle/error/blocked should be muted")
	}
	n.Send(KindIdle, "p", "s", "muted")
	n.Send(KindError, "p", "s", "muted")
	n.Send(KindQuestion, "p", "s", "delivered")
	n.Flush()
	got := s.all()
	if len(got) != 1 {
		t.Fatalf("want 1 delivered (only question), got %d", len(got))
	}
	if got[0].tags != "question" {
		t.Errorf("delivered wrong kind: %q", got[0].tags)
	}
}

func TestEmptyURLDisables(t *testing.T) {
	if n := New(config.Notify{}, nil); n != nil {
		t.Fatal("empty URL should yield a nil notifier")
	}
}
