// Package notify implements the daemon-side push notifier: best-effort,
// asynchronous notifications that reach out to the user when an agent needs
// them — a question was asked, a session went idle with a final report, a
// session errored, a work-loop run finished (digest), an implementer subagent
// reported blocked, a workstream merged/needs attention, or an external alert
// arrived through the Alertmanager intake.
//
// Two sinks exist: an ntfy.sh-compatible webhook and native APNs pushes to the
// iOS devices registered with the daemon. Either, both or neither may be
// configured.
//
// Delivery is fire-and-forget: Send never blocks the caller and never returns an
// error; a failed delivery is only logged. The notifier is intentionally trivial
// to disable — with no sink configured New yields a nil *Notifier, and every
// method is nil-receiver-safe so callers need no guards.
package notify

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/llmhttp"
)

// Event kinds. These mirror config.NotifyEventKinds and are the values accepted
// in the notify.events allow-list.
const (
	KindQuestion  = "question"
	KindIdle      = "idle"
	KindError     = "error"
	KindDigest    = "digest"
	KindBlocked   = "blocked"
	KindAttention = "attention"
	KindMerged    = "merged"
	KindAlert     = "alert"
)

// Priorities, named as ntfy names them. APNs maps urgent and high to
// time-sensitive, default to active and low to passive.
const (
	PriorityLow     = "low"
	PriorityDefault = "default"
	PriorityHigh    = "high"
	PriorityUrgent  = "urgent"
)

// sendTimeout bounds a single delivery so a slow/hung endpoint can never leak
// a goroutine forever.
const sendTimeout = 15 * time.Second

// Message is one notification as every sink renders it.
type Message struct {
	Kind      string
	Project   string
	SessionID string
	Title     string
	Body      string // short text; APNs shows it as is
	Priority  string
	Sound     bool   // APNs plays the default sound
	Link      string // ycc:// route opened on tap
	// webhookBody, when set, replaces Body in the webhook POST (session events
	// keep their "project · session" footer there).
	webhookBody string
}

// Notifier delivers best-effort notifications. Construct with New; a nil
// *Notifier is valid and disables all notifications (every method is nil-safe).
type Notifier struct {
	url    string
	auth   string
	events map[string]bool // nil/empty => all kinds enabled
	muted  map[string]bool // projects with every kind silenced
	client *http.Client
	apns   *apnsSink
	wg     sync.WaitGroup // tracks in-flight sends so tests can Flush
}

// New builds a Notifier from config and the push-device registry. It returns
// nil (notifications disabled) when neither the webhook URL nor APNs is
// configured. Inline Auth takes precedence over the environment variable named
// by AuthEnv. An empty Events list enables every kind; a non-empty list enables
// only the listed kinds. An APNs configuration whose key cannot be resolved or
// parsed is logged and skipped, leaving the webhook working.
func New(cfg config.Notify, devices *Devices) *Notifier {
	var apns *apnsSink
	if cfg.APNs.Enabled() && devices == nil {
		log.Printf("ycc: notify: APNs disabled: no push device registry")
	} else if cfg.APNs.Enabled() {
		sink, err := newAPNsSink(APNsConfig{
			KeyID:  cfg.APNs.KeyID,
			TeamID: cfg.APNs.TeamID,
			Topic:  cfg.APNs.TopicOrDefault(),
			Key:    cfg.APNs.Key(),
		}, devices)
		if err != nil {
			log.Printf("ycc: notify: APNs disabled: %v", err)
		} else {
			apns = sink
		}
	}
	if cfg.URL == "" && apns == nil {
		return nil
	}
	auth := cfg.Auth
	if auth == "" && cfg.AuthEnv != "" {
		auth = os.Getenv(cfg.AuthEnv)
	}
	n := &Notifier{
		url:    cfg.URL,
		auth:   auth,
		apns:   apns,
		client: &http.Client{Timeout: sendTimeout, CheckRedirect: llmhttp.CheckRedirect},
	}
	if len(cfg.Events) > 0 {
		n.events = make(map[string]bool, len(cfg.Events))
		for _, k := range cfg.Events {
			n.events[k] = true
		}
	}
	if len(cfg.MuteProjects) > 0 {
		n.muted = make(map[string]bool, len(cfg.MuteProjects))
		for _, p := range cfg.MuteProjects {
			n.muted[p] = true
		}
	}
	return n
}

// Enabled reports whether notifications for the given kind would be delivered
// (notifier configured and the kind not muted). Nil-safe.
func (n *Notifier) Enabled(kind string) bool {
	if n == nil {
		return false
	}
	if n.events == nil {
		return true
	}
	return n.events[kind]
}

// EnabledFor reports whether a notification of kind for project would be
// delivered: Enabled and the project not muted. Nil-safe.
func (n *Notifier) EnabledFor(kind, project string) bool {
	return n.Enabled(kind) && !n.muted[project]
}

// APNsEnabled reports whether native iOS pushes are configured. Nil-safe.
func (n *Notifier) APNsEnabled() bool { return n != nil && n.apns != nil }

// Send delivers a best-effort notification for a session event. It returns
// immediately; delivery runs on background goroutines and never blocks the
// caller or surfaces an error (failures are logged). A no-op when the notifier
// is nil or the kind or project is muted.
func (n *Notifier) Send(kind, project, sessionID, line string) {
	if !n.EnabledFor(kind, project) {
		return
	}
	priority := PriorityDefault
	switch kind {
	case KindQuestion, KindError, KindBlocked, KindAttention:
		priority = PriorityHigh
	}
	body := line
	if body == "" {
		body = kind
	}
	msg := Message{
		Kind:        kind,
		Project:     project,
		SessionID:   sessionID,
		Title:       fmt.Sprintf("ycc %s: %s", project, kind),
		Body:        body,
		Priority:    priority,
		Sound:       true,
		webhookBody: body + fmt.Sprintf("\n%s · session %s", project, sessionID),
	}
	// Deep-link the notification tap straight to the session (iOS ycc://
	// scheme). Any notification carrying a session id links to it — including
	// a digest routed via the Notify RPC with the loop-driver session's id.
	if sessionID != "" {
		msg.Link = "ycc://session/" + sessionID
	}
	n.deliver(msg)
}

// Deliver sends a fully formed message (external alerts) to every sink,
// subject to the same kind and project mutes as Send. It reports whether the
// message was handed to a sink. Nil-safe and non-blocking.
func (n *Notifier) Deliver(msg Message) bool {
	if !n.EnabledFor(msg.Kind, msg.Project) {
		return false
	}
	n.deliver(msg)
	return true
}

func (n *Notifier) deliver(msg Message) {
	if n.url != "" {
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			n.postWebhook(msg)
		}()
	}
	if n.apns != nil {
		n.apns.send(msg, &n.wg)
	}
}

func (n *Notifier) postWebhook(msg Message) {
	body := msg.webhookBody
	if body == "" {
		body = msg.Body
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader([]byte(body)))
	if err != nil {
		log.Printf("ycc: notify: invalid webhook request for %s", webhookOrigin(n.url))
		return
	}
	req.Header.Set("Title", msg.Title)
	req.Header.Set("Priority", msg.Priority)
	req.Header.Set("Tags", msg.Kind)
	if msg.Link != "" {
		req.Header.Set("Click", msg.Link)
	}
	if n.auth != "" {
		req.Header.Set("Authorization", n.auth)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		// http.Client errors include the full URL; do not log them.
		log.Printf("ycc: notify: POST %s: request failed", webhookOrigin(n.url))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Printf("ycc: notify: POST %s: unexpected status %d", webhookOrigin(n.url), resp.StatusCode)
	}
}

// webhookOrigin deliberately omits userinfo, path and query (often credentials).
func webhookOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[invalid origin]"
	}
	return u.Scheme + "://" + u.Host
}

// Flush blocks until all in-flight sends have completed. Nil-safe. Intended for
// tests (and graceful shutdown) that need deterministic delivery.
func (n *Notifier) Flush() {
	if n == nil {
		return
	}
	n.wg.Wait()
}
