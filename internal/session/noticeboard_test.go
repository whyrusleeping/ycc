package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/orchestrator"
	"github.com/whyrusleeping/ycc/internal/project"
)

func boardDigests(s *Session) []event.Event {
	var out []event.Event
	for _, ev := range eventsOf(s, event.CoordinationNotice) {
		if strings.HasPrefix(fmt.Sprint(ev.Data["text"]), "[project notice board]") {
			out = append(out, ev)
		}
	}
	return out
}

// The notice board end to end: intents and notices show in the listings,
// reach other running sessions only at their next checkpoint, replay
// identically, and are gone once cleared, expired, or the session ends.
func TestNoticeBoardIntentsNoticesAndDigests(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	sessionGitAt(t, ws, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	stub, bodies := writeStub(t, ws)
	m := NewManager(stubRegistry(t, stub.URL), ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)

	// Off: no board, no digest, no footer section.
	off, err := m.Start(Config{Project: "proj", Mode: "chat", Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, off, 1)
	if off.deps.Board != nil || off.board != nil {
		t.Fatal("notice board offered with the setting off")
	}
	if err := m.SetSessionCoordination("proj", true); err != nil {
		t.Fatal(err)
	}

	a, err := m.Start(Config{Project: "proj", Mode: "chat", Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, a, 1)
	if len(boardDigests(a)) != 0 {
		t.Fatal("empty board produced an opening digest")
	}
	reg, system := orchestrator.BuildMode("work", a.deps, false)
	names := map[string]bool{}
	for _, def := range reg.APIDefs() {
		names[def.Function.Name] = true
	}
	for _, name := range []string{"list_sessions", "notice"} {
		if !names[name] {
			t.Fatalf("work mode lacks %s", name)
		}
	}
	for _, name := range []string{"set_intent", "post_notice", "clear_notice"} {
		if names[name] {
			t.Fatalf("work mode still offers %s", name)
		}
	}
	if !strings.Contains(system, "PROJECT NOTICE BOARD") {
		t.Fatal("coordinator prompt lacks the notice board guidance")
	}

	// Intent and notice from A.
	if _, err := a.board.SetIntent("deploying normalize-v2\nto cubey;\u202e avoid restarts"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.board.post("Tests A and B are red on master", "master tests", 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	notices := m.activeNotices(ws, time.Now())
	if len(notices) != 1 || notices[0].ID != "n1" || notices[0].SessionID != a.ID || notices[0].Actor != "coordinator" ||
		notices[0].Subject != "master tests" || notices[0].ExpiresAt.Sub(notices[0].PostedAt) != 2*time.Hour {
		t.Fatalf("recorded notice = %+v", notices)
	}
	if posted := eventsOf(a, event.NoticePosted); len(posted) != 1 || posted[0].Data["id"] != "n1" {
		t.Fatalf("poster's log lacks notice_posted: %+v", posted)
	}
	// A new session opens with the board and A's intent.
	b, err := m.Start(Config{Project: "proj", Mode: "chat", Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, b, 1)
	opening := boardDigests(b)
	if len(opening) != 1 || opening[0].Actor != "system" {
		t.Fatalf("opening digests = %+v", opening)
	}
	text := fmt.Sprint(opening[0].Data["text"])
	for _, want := range []string{"n1 [master tests] \"Tests A and B are red on master\"", "session " + a.ID,
		a.ID + ": \"deploying normalize-v2 to cubey; avoid restarts\"", "not an authorization"} {
		if !strings.Contains(text, want) {
			t.Fatalf("opening digest lacks %q:\n%s", want, text)
		}
	}
	found := false
	for _, body := range bodies() {
		found = found || strings.Contains(body, "Tests A and B are red on master")
	}
	if !found {
		t.Fatal("the model never saw the opening digest")
	}
	// Listings: list_sessions and the list_backlog footer; watch-run context
	// lists intents with the sessions and gets notices as its opening digest.
	for name, got := range map[string]string{
		"list_sessions": func() string { out, _ := m.listSessionsFor(ws, b.ID, "", time.Now()); return out }(),
		"footer":        m.otherSessionsNote(ws, b.ID, time.Now()),
	} {
		if !strings.Contains(got, "notice: \"deploying normalize-v2 to cubey; avoid restarts\"") || !strings.Contains(got, "n1 [master tests]") {
			t.Fatalf("%s lacks the intent or notice:\n%s", name, got)
		}
	}
	if got := m.watchActivitySnapshot(ws); !strings.Contains(got, "notice: \"deploying normalize-v2") {
		t.Fatalf("watch-run context lacks the intent:\n%s", got)
	}

	// B posts while A is idle: A is not woken, and hears of it at its next
	// checkpoint only. A pending question on A is untouched.
	answered := make(chan string, 1)
	go func() {
		ans, _ := a.inter.Ask(context.Background(), "Restart the service?", []string{"yes", "no"})
		answered <- ans
	}()
	waitFor(t, a.PendingQuestion)
	if _, err := b.board.post("Measuring until 08:26; don't restart the service", "cubey", time.Hour); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := len(eventsOf(a, event.SessionIdle)); got != 1 || len(boardDigests(a)) != 0 || !a.PendingQuestion() {
		t.Fatalf("notice woke A or touched its question: idles=%d digests=%d pending=%v", got, len(boardDigests(a)), a.PendingQuestion())
	}
	if !a.inter.Answer("no") || <-answered != "no" {
		t.Fatal("the question was not left for the user to answer")
	}
	// B's session notice reaches A as A's next run starts.
	if _, err := b.board.SetIntent("reviewing 0640"); err != nil {
		t.Fatal(err)
	}
	if err := a.SendInput("hello again"); err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, a, 2)
	digests := boardDigests(a)
	if len(digests) != 1 || !strings.Contains(fmt.Sprint(digests[0].Data["text"]), "- new: n2 [cubey]") ||
		!strings.Contains(fmt.Sprint(digests[0].Data["text"]), "session notice set by "+b.ID+": \"reviewing 0640\"") ||
		strings.Contains(fmt.Sprint(digests[0].Data["text"]), "n1 ") {
		t.Fatalf("A's checkpoint digests = %+v", digests)
	}
	var replayed []string
	for _, msg := range engine.ReplayHistory(a.Log().Snapshot()) {
		if msg.Role == "user" && strings.HasPrefix(msg.Content, "[project notice board]") {
			replayed = append(replayed, msg.Content)
		}
	}
	if len(replayed) != 1 || replayed[0] != digests[0].Data["text"] {
		t.Fatalf("replayed digests = %q", replayed)
	}

	// A clears B's notice; B hears of the clear, A (who cleared it) does not.
	if _, err := a.board.Clear("n2", "measurement finished"); err != nil {
		t.Fatal(err)
	}
	if got := m.activeNotices(ws, time.Now()); len(got) != 1 || got[0].ID != "n1" {
		t.Fatalf("active after clear = %+v", got)
	}
	if texts, _ := b.drainBoardDigest(time.Now()); len(texts) != 1 || !strings.Contains(texts[0], "cleared: n2") ||
		!strings.Contains(texts[0], "by session "+a.ID+": measurement finished") {
		t.Fatalf("B's clear digest = %q", texts)
	}
	if texts, _ := a.drainBoardDigest(time.Now()); texts != nil {
		t.Fatalf("clearer was told of its own clear: %q", texts)
	}
	// Expiry is silent and drops the notice everywhere.
	later := time.Now().Add(3 * time.Hour)
	if texts, _ := b.drainBoardDigest(later); texts != nil {
		t.Fatalf("expiry produced a digest: %q", texts)
	}
	if section := m.boardSection(ws, later); section != "" {
		t.Fatalf("expired notice still listed:\n%s", section)
	}

	// Reopen: nothing pending is restored; the reopened session starts from
	// the current board, without expired or cleared notices (or its own).
	if _, err := b.board.post("Deploying build 42", "cubey", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := b.board.post("Build 43 is next", "cubey", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(a.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, live := m.Get(a.ID); return !live })
	if note := m.otherSessionsNote(ws, b.ID, time.Now()); strings.Contains(note, "intent:") {
		t.Fatalf("ended session's intent still listed:\n%s", note)
	}
	ra, err := m.Reopen("proj", a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if texts, err := ra.drainBoardDigest(time.Now().Add(2 * time.Minute)); err != nil || len(texts) != 1 ||
		!strings.Contains(texts[0], "n4 [cubey]") || strings.Contains(texts[0], "n1 ") || strings.Contains(texts[0], "n2 ") || strings.Contains(texts[0], "n3 ") {
		t.Fatalf("reopened session's first digest = %q %v", texts, err)
	}

	// The user clears through the RPC path; the board records it.
	if err := m.ClearProjectNotice("proj", "n4", "superseded"); err != nil {
		t.Fatal(err)
	}
	if texts, _ := ra.drainBoardDigest(time.Now()); len(texts) != 1 || !strings.Contains(texts[0], "cleared: n4 \"Build 43 is next\", by the user: superseded") {
		t.Fatalf("user clear digest = %q", texts)
	}
	// The user posts through the RPC path, outside the per-session caps.
	if _, err := m.PostProjectNotice("proj", "x", "", 30*time.Second); err == nil {
		t.Fatal("user notice with a too-short expiry was accepted")
	}
	for i := 0; i < noticeMaxActive+1; i++ {
		if _, err := m.PostProjectNotice("proj", fmt.Sprintf("Deploy freeze %d", i), "cubey", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.activeNotices(ws, time.Now()); got[len(got)-1].SessionID != "" || got[len(got)-1].Actor != "user" {
		t.Fatalf("user notice recorded as %+v", got[len(got)-1])
	}
	if texts, _ := ra.drainBoardDigest(time.Now()); len(texts) != 1 || !strings.Contains(texts[0], "\"Deploy freeze 0\", posted by the user") {
		t.Fatalf("user post digest = %q", texts)
	}

	// Off again: tools report disabled, nothing is delivered or listed.
	if err := m.SetSessionCoordination("proj", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.board.post("x", "", time.Hour); !errors.Is(err, orchestrator.ErrCoordinationDisabled) {
		t.Fatalf("post with the setting off: %v", err)
	}
	if _, err := b.board.SetIntent("x"); !errors.Is(err, orchestrator.ErrCoordinationDisabled) {
		t.Fatalf("session notice with the setting off: %v", err)
	}
	if _, err := m.PostProjectNotice("proj", "x", "", time.Hour); !errors.Is(err, orchestrator.ErrCoordinationDisabled) {
		t.Fatalf("user post with the setting off: %v", err)
	}
	fresh := &Session{ID: "s_new", board: ra.board, coordinationOn: func() bool { return m.coordinationEnabled(ws) }}
	if texts, _ := fresh.drainBoardDigest(time.Now()); texts != nil {
		t.Fatalf("digest with the setting off: %q", texts)
	}
	if note := m.otherSessionsNote(ws, "", time.Now()); strings.Contains(note, "notice board") {
		t.Fatalf("footer lists the board with the setting off:\n%s", note)
	}
	if notices, intents, err := m.ProjectNoticeBoard("proj"); err != nil || notices != nil || intents != nil {
		t.Fatalf("RPC board with the setting off: %v %v %v", notices, intents, err)
	}
}

// Text is sanitized and bounded, expiry is required and bounded, and a session
// has caps on active notices and hourly posts; the board persists.
func TestNoticeBoardCaps(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	m := &Manager{}
	now := time.Date(2026, 11, 20, 5, 0, 0, 0, time.UTC)
	post := func(session, text string, d time.Duration, at time.Time) (Notice, error) {
		return m.postNotice(ws, Notice{Text: text, SessionID: session, Actor: "coordinator"}, d, at)
	}
	for _, tc := range []struct {
		text string
		d    time.Duration
	}{
		{" \n\t ", time.Hour},
		{strings.Repeat("é", noticeMaxText+1), time.Hour},
		{"ok", 30 * time.Second},
		{"ok", 25 * time.Hour},
	} {
		if _, err := post("s1", tc.text, tc.d, now); err == nil {
			t.Fatalf("post(%q, %s) accepted", tc.text, tc.d)
		}
	}
	if _, err := m.postNotice(ws, Notice{Text: "ok", Subject: strings.Repeat("x", noticeMaxSubject+1)}, time.Hour, now); err == nil {
		t.Fatal("over-long subject accepted")
	}
	n, err := post("s1", "line one\r\nline\x1b two", time.Hour, now)
	if err != nil || n.Text != "line one line two" {
		t.Fatalf("sanitized text = %q, %v", n.Text, err)
	}
	for i := 0; i < noticeMaxActive-1; i++ {
		if _, err := post("s1", "more", time.Hour, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := post("s1", "one too many", time.Hour, now); err == nil || !strings.Contains(err.Error(), "active notices") {
		t.Fatalf("active cap: %v", err)
	}
	if _, err := post("s2", "another session", time.Hour, now); err != nil {
		t.Fatalf("cap leaked across sessions: %v", err)
	}
	// Clearing frees an active slot but not the hourly budget.
	for i := 0; i < noticeMaxPerHour-noticeMaxActive; i++ {
		if _, err := m.clearNotice(ws, fmt.Sprintf("n%d", i+1), "s1", "done", now); err != nil {
			t.Fatal(err)
		}
		if _, err := post("s1", "again", time.Hour, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.clearNotice(ws, "n5", "s1", "done", now); err != nil {
		t.Fatal(err)
	}
	if _, err := post("s1", "rate", time.Hour, now.Add(30*time.Minute)); err == nil || !strings.Contains(err.Error(), "last hour") {
		t.Fatalf("hourly cap: %v", err)
	}
	if _, err := post("s1", "next hour", time.Hour, now.Add(61*time.Minute)); err != nil {
		t.Fatalf("hourly cap did not roll over: %v", err)
	}
	if _, err := m.clearNotice(ws, "n1", "s2", "again", now); !errors.Is(err, ErrUnknownNotice) {
		t.Fatalf("clearing a cleared notice: %v", err)
	}
	if _, err := m.clearNotice(ws, "n6", "s2", strings.Repeat("r", noticeMaxReason+1), now); err == nil {
		t.Fatal("over-long reason accepted")
	}

	// The board persists outside the worktree, and a fresh manager reads it.
	if _, err := os.Stat(noticesPath(ws)); err != nil {
		t.Fatal(err)
	}
	if got := sessionGitAt(t, ws, "status", "--porcelain", "--untracked-files=all"); strings.TrimSpace(got) != "" {
		t.Fatalf("board left files in the worktree: %s", got)
	}
	reloaded := (&Manager{}).activeNotices(ws, now.Add(61*time.Minute))
	if len(reloaded) == 0 || reloaded[len(reloaded)-1].Text != "next hour" {
		t.Fatalf("reloaded board = %+v", reloaded)
	}
}

// A digest is bounded; changes it leaves out stay pending for the next
// checkpoint, and a clear just before expiry is still reported.
func TestNoticeBoardDigestOverflowAndLateClear(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	m := &Manager{}
	s, _ := newSteerSession()
	s.board = &sessionBoard{m: m, s: s, primary: ws}
	s.coordinationOn = func() bool { return true }
	s.boardOpened, s.boardSeen = true, map[string]bool{}
	now := time.Now()
	total := boardDigestMaxLines + 2
	for i := 0; i < total; i++ {
		n, err := m.postNotice(ws, Notice{Text: fmt.Sprintf("notice %d", i), SessionID: fmt.Sprint("p", i), Actor: "coordinator"}, time.Hour, now)
		if err != nil {
			t.Fatal(err)
		}
		s.boardSeen[n.ID] = true
		if _, err := m.clearNotice(ws, n.ID, "user", "done", now.Add(59*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.drainBoardDigest(now.Add(61 * time.Minute))
	if err != nil || len(first) != 1 || strings.Count(first[0], "- cleared:") != boardDigestMaxLines ||
		!strings.Contains(first[0], "2 more changes follow") {
		t.Fatalf("first digest err=%v: %q", err, first)
	}
	second, err := s.drainBoardDigest(now.Add(62 * time.Minute))
	if err != nil || len(second) != 1 || strings.Count(second[0], "- cleared:") != 2 {
		t.Fatalf("second digest err=%v: %q", err, second)
	}
	if third, _ := s.drainBoardDigest(now.Add(63 * time.Minute)); third != nil {
		t.Fatalf("third digest = %q", third)
	}
}

// Agent session and timed notices accept the raised bounds and soft-clip
// over-long text/subject with a note instead of dropping the coordination
// signal; the user RPC still rejects over-long text strictly.
func TestNoticeBoardSoftClipping(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	m := NewManager(nil, ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)
	if err := m.SetSessionCoordination("proj", true); err != nil {
		t.Fatal(err)
	}
	s := newStopSession(t)
	s.ID, s.Workspace = "s_clip", ws
	s.board = &sessionBoard{m: m, s: s, primary: ws}

	// Within raised bounds: accepted without clipping.
	okIntent := strings.Repeat("a", 250)
	res, err := s.board.SetIntent(okIntent)
	if err != nil || strings.Contains(res, "clipped") {
		t.Fatalf("250-char intent: res=%q err=%v", res, err)
	}
	if got, _ := s.intent(); got != okIntent {
		t.Fatalf("stored intent len = %d, want 250", len(got))
	}

	// Over-long multi-byte intent: clipped cleanly to intentMaxText runes with a note.
	longIntent := strings.Repeat("é", intentMaxText+23)
	res, err = s.board.SetIntent(longIntent)
	if err != nil || !strings.Contains(res, "clipped from") {
		t.Fatalf("over-long intent: res=%q err=%v", res, err)
	}
	if got, _ := s.intent(); utf8.RuneCountInString(got) != intentMaxText || !strings.HasSuffix(got, "…") {
		t.Fatalf("clipped intent runes=%d suffix=%q", utf8.RuneCountInString(got), got[len(got)-3:])
	}

	// Within raised notice bound (400 <= 500): accepted unclipped.
	okNotice := strings.Repeat("b", 400)
	res, err = s.board.post(okNotice, "subj", time.Hour)
	if err != nil || strings.Contains(res, "clipped") {
		t.Fatalf("400-char notice: res=%q err=%v", res, err)
	}

	// Over-long notice text and subject: clipped and posted with a note.
	longNotice := strings.Repeat("é", noticeMaxText+11)
	longSubj := strings.Repeat("s", noticeMaxSubject+5)
	res, err = s.board.post(longNotice, longSubj, time.Hour)
	if err != nil || !strings.Contains(res, "text clipped from") || !strings.Contains(res, "subject clipped from") {
		t.Fatalf("over-long notice: res=%q err=%v", res, err)
	}
	active := m.activeNotices(ws, time.Now())
	if len(active) != 2 {
		t.Fatalf("active notices = %d, want 2", len(active))
	}
	last := active[1]
	if utf8.RuneCountInString(last.Text) != noticeMaxText || !strings.HasSuffix(last.Text, "…") {
		t.Fatalf("clipped notice text runes=%d", utf8.RuneCountInString(last.Text))
	}
	if utf8.RuneCountInString(last.Subject) != noticeMaxSubject || !strings.HasSuffix(last.Subject, "…") {
		t.Fatalf("clipped notice subject runes=%d", utf8.RuneCountInString(last.Subject))
	}

	// Empty text and out-of-range expiry still fail on agent timed notices.
	if _, err := s.board.post("   ", "", time.Hour); err == nil {
		t.Fatal("empty notice accepted")
	}
	if _, err := s.board.post("valid", "", 30*time.Second); err == nil {
		t.Fatal("too-short expiry accepted")
	}

	// User RPC still enforces noticeMaxText strictly.
	if _, err := m.PostProjectNotice("proj", strings.Repeat("u", noticeMaxText+1), "", time.Hour); err == nil {
		t.Fatal("user RPC accepted over-long notice")
	}
}

// Intent changes by other sessions reach running coordinators at the first
// checkpoint of their next run, not mid-turn; unchanged, cleared, and ended
// intents stay silent.
func TestNoticeBoardIntentUpdatesInDigests(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	m := NewManager(nil, ws)
	m.SetProjects(project.NewMemory())
	t.Cleanup(m.ReclaimAll)
	mk := func(id string) *Session {
		s := newStopSession(t)
		s.ID, s.Workspace = id, ws
		s.board = &sessionBoard{m: m, s: s, primary: ws}
		s.coordinationOn = func() bool { return true }
		m.mu.Lock()
		m.sessions[id] = s
		m.mu.Unlock()
		return s
	}
	a := mk("s_a")
	b := mk("s_b")
	now := time.Now()

	// Opening checkpoint with no intents or notices produces nothing, but marks opened.
	if texts, err := a.drainBoardDigest(now); err != nil || texts != nil {
		t.Fatalf("empty opening = %q %v", texts, err)
	}

	// B sets an intent after A opened: A's mid-turn checkpoints stay quiet,
	// even beside a timed notice, and A hears of it as its next run starts.
	if _, err := b.declareIntent("redesigning discovery with owner"); err != nil {
		t.Fatal(err)
	}
	if texts, err := a.drainBoardDigest(now); err != nil || texts != nil {
		t.Fatalf("mid-turn intent digest = %q %v", texts, err)
	}
	if _, err := m.postNotice(ws, Notice{Text: "cubey is down for maintenance", Subject: "cubey", SessionID: b.ID, Actor: "coordinator"}, time.Hour, now); err != nil {
		t.Fatal(err)
	}
	if texts, err := a.drainBoardDigest(now); err != nil || len(texts) != 1 || !strings.Contains(texts[0], "- new: n1 [cubey]") ||
		strings.Contains(texts[0], "session notice") {
		t.Fatalf("mid-turn timed digest = %q %v", texts, err)
	}
	a.markBoardRunStart()
	texts, err := a.drainBoardDigest(now)
	if err != nil || len(texts) != 1 || !strings.Contains(texts[0], `session notice set by s_b: "redesigning discovery with owner"`) {
		t.Fatalf("intent set digest = %q %v", texts, err)
	}
	evs := boardDigests(a)
	if len(evs) != 2 || evs[1].Data["intents"] == nil {
		t.Fatalf("coordination_notice lacks intents metadata: %+v", evs)
	}

	// Unchanged intent produces no digest.
	a.markBoardRunStart()
	if texts, err := a.drainBoardDigest(now); err != nil || texts != nil {
		t.Fatalf("unchanged intent digest = %q %v", texts, err)
	}

	// B updates its intent: A hears of the update.
	if _, err := b.declareIntent("coordinating overlap on 0515"); err != nil {
		t.Fatal(err)
	}
	a.markBoardRunStart()
	texts, err = a.drainBoardDigest(now)
	if err != nil || len(texts) != 1 || !strings.Contains(texts[0], `session notice updated by s_b: "coordinating overlap on 0515"`) {
		t.Fatalf("intent updated digest = %q %v", texts, err)
	}

	// B clears its intent: silent.
	if _, err := b.declareIntent(""); err != nil {
		t.Fatal(err)
	}
	a.markBoardRunStart()
	if texts, err := a.drainBoardDigest(now); err != nil || texts != nil {
		t.Fatalf("cleared intent produced digest = %q %v", texts, err)
	}

	// B sets a fresh intent again: reported as set.
	if _, err := b.declareIntent("back on 0515"); err != nil {
		t.Fatal(err)
	}
	a.markBoardRunStart()
	texts, err = a.drainBoardDigest(now)
	if err != nil || len(texts) != 1 || !strings.Contains(texts[0], `session notice set by s_b: "back on 0515"`) {
		t.Fatalf("re-set intent digest = %q %v", texts, err)
	}

	// B ends: silent.
	m.mu.Lock()
	delete(m.sessions, b.ID)
	m.mu.Unlock()
	a.markBoardRunStart()
	if texts, err := a.drainBoardDigest(now); err != nil || texts != nil {
		t.Fatalf("ended session produced digest = %q %v", texts, err)
	}
}

// A session whose history holds calls of the retired set_intent, post_notice
// and clear_notice tools, with their notice_posted / notice_cleared and
// coordination_notice events, reopens and replays them without restoring the
// retired tools; it offers the unified notice tool instead.
func TestReopenReplaysRetiredNoticeTools(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	m := NewManager(testRegistry(), ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)
	if err := m.SetSessionCoordination("proj", true); err != nil {
		t.Fatal(err)
	}
	id := "s_retired_notice_tools"
	call := func(seq int, name, callID, args, result string) []event.Event {
		return []event.Event{
			{Seq: seq, TS: ts(seq), Actor: "coordinator", Type: event.ToolCall, Data: map[string]any{"name": name, "args": args, "id": callID}},
			{Seq: seq + 1, TS: ts(seq + 1), Actor: "coordinator", Type: event.ToolResult, Data: map[string]any{"name": name, "id": callID, "result": result}},
		}
	}
	events := []event.Event{
		{Seq: 1, TS: ts(1), Type: event.SessionStarted, Data: map[string]any{"mode": "work", "workspace": ws}},
		{Seq: 2, TS: ts(2), Actor: "user", Type: event.UserInput, Data: map[string]any{"text": "deploy and tell the others"}},
		{Seq: 3, TS: ts(3), Actor: "system", Type: event.CoordinationNotice, Data: map[string]any{
			"text": "[project notice board] The current notice board and other sessions' intents in this project.\nIntents of other live sessions:\n- s_x: \"web work\" (set 10:00 UTC)\n" + boardFraming,
		}},
		{Seq: 4, TS: ts(4), Actor: "coordinator", Type: event.ModelTurn, Data: map[string]any{"text": "announcing"}},
	}
	events = append(events, call(5, "set_intent", "call_i", `{"text":"deploying"}`, "Intent set.")...)
	events = append(events, call(7, "post_notice", "call_p", `{"text":"deploy window","expires_in":"1h"}`, "Posted notice n1")...)
	events = append(events, event.Event{Seq: 9, TS: ts(9), Actor: "coordinator", Type: event.NoticePosted, Data: map[string]any{"id": "n1", "text": "deploy window"}})
	events = append(events, call(10, "clear_notice", "call_c", `{"id":"n1","reason":"done"}`, "Cleared notice n1 (posted by session s_retired_notice_tools).")...)
	events = append(events,
		event.Event{Seq: 12, TS: ts(12), Actor: "coordinator", Type: event.NoticeCleared, Data: map[string]any{"id": "n1", "reason": "done"}},
		event.Event{Seq: 13, TS: ts(13), Actor: "coordinator", Type: event.ModelTurn, Data: map[string]any{"text": "deployed"}},
		event.Event{Seq: 14, TS: ts(14), Type: event.SessionIdle, Data: map[string]any{"report": "deployed"}},
	)
	writeSession(t, ws, id, events)

	sess, err := m.Reopen("", id)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer sess.Stop()
	loop := sess.currentLoop()
	got := loop.History()
	if want := engine.ReplayHistory(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("history mismatch:\n got=%+v\nwant=%+v", got, want)
	}
	answered := map[string]bool{}
	for _, msg := range got {
		if msg.Role == "tool" {
			answered[msg.ToolCallID] = true
		}
	}
	for _, callID := range []string{"call_i", "call_p", "call_c"} {
		if !answered[callID] {
			t.Fatalf("replayed history lost %s: %+v", callID, got)
		}
	}
	names := map[string]bool{}
	for _, def := range loop.Tools.APIDefs() {
		if def.Function != nil {
			names[def.Function.Name] = true
		}
	}
	if !names["notice"] || names["set_intent"] || names["post_notice"] || names["clear_notice"] {
		t.Fatalf("reopened work session tools: notice %v, set_intent %v, post_notice %v, clear_notice %v",
			names["notice"], names["set_intent"], names["post_notice"], names["clear_notice"])
	}
}

// post posts a plain timed notice.
func (b *sessionBoard) post(text, subject string, expiresIn time.Duration) (string, error) {
	return b.Post(orchestrator.NoticePost{Text: text, Subject: subject, ExpiresIn: expiresIn})
}

// A post can supersede earlier notices (any poster's), freeing their room;
// its result lists other active notices sharing its subject or tasks; the
// project bounds its active notices; an addressed notice reaches only the
// sessions it names and those focused on its tasks, while list_sessions shows
// it to all.
func TestNoticeBoardSupersedeBoundAndAddressing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	m := NewManager(nil, ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)
	if err := m.SetSessionCoordination("proj", true); err != nil {
		t.Fatal(err)
	}
	mk := func(id string) *Session {
		s := newStopSession(t)
		s.ID, s.Workspace = id, ws
		s.board = &sessionBoard{m: m, s: s, primary: ws}
		s.coordinationOn = func() bool { return true }
		m.mu.Lock()
		m.sessions[id] = s
		m.mu.Unlock()
		return s
	}
	a, b, c := mk("s_a"), mk("s_b"), mk("s_c")
	now := time.Now()
	for _, s := range []*Session{a, b, c} {
		if texts, err := s.drainBoardDigest(now); err != nil || texts != nil {
			t.Fatalf("empty opening = %q %v", texts, err)
		}
	}
	b.emitter.Emit(event.TaskFocus, map[string]any{"task": "612"})

	// Supersede: B replaces A's release notice; A and C hear of the clear.
	if _, err := a.board.post("normalize-v2 release 6 is live on cubey", "cubey normalize-v2", 3*time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{b, c} {
		if texts, _ := s.drainBoardDigest(now); len(texts) != 1 || !strings.Contains(texts[0], "- new: n1") {
			t.Fatalf("%s digest = %q", s.ID, texts)
		}
	}
	res, err := b.board.post("normalize-v2 release 7 is live on cubey", "Cubey normalize-v2", 3*time.Hour)
	if err != nil || !strings.Contains(res, "sharing its subject or tasks") || !strings.Contains(res, "- n1 [cubey normalize-v2]") {
		t.Fatalf("related listing = %q %v", res, err)
	}
	res, err = b.board.Post(orchestrator.NoticePost{Text: "normalize-v2 release 8 is live on cubey", Subject: "cubey normalize-v2",
		ExpiresIn: 3 * time.Hour, Supersedes: []string{"n1", "n2", "n9"}})
	if err != nil || !strings.Contains(res, "Superseded (cleared): n1, n2.") || !strings.Contains(res, "Not active, so not superseded: n9.") ||
		strings.Contains(res, "sharing its subject") {
		t.Fatalf("supersede result = %q %v", res, err)
	}
	if got := m.activeNotices(ws, now); len(got) != 1 || got[0].ID != "n3" {
		t.Fatalf("active after supersede = %+v", got)
	}
	if posted := eventsOf(b, event.NoticePosted); len(posted) != 2 || fmt.Sprint(posted[1].Data["supersedes"]) != "[n1 n2]" {
		t.Fatalf("notice_posted = %+v", posted)
	}
	if texts, _ := a.drainBoardDigest(now); len(texts) != 1 || !strings.Contains(texts[0], "cleared: n1") ||
		!strings.Contains(texts[0], "by session s_b: superseded by n3") || !strings.Contains(texts[0], "- new: n3") {
		t.Fatalf("A's supersede digest = %q", texts)
	}
	if texts, _ := b.drainBoardDigest(now); texts != nil {
		t.Fatalf("the superseding session was told of its own clears: %q", texts)
	}

	// Superseding frees a session's own room: B holds n3 and posts two more,
	// then replaces one at its cap of three.
	for i := 0; i < noticeMaxActive-1; i++ {
		if _, err := b.board.post(fmt.Sprintf("status %d", i), "", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.board.post("one more", "cubey normalize-v2", time.Hour); err == nil || !strings.Contains(err.Error(), "supersedes") ||
		!strings.Contains(err.Error(), "- n3 [cubey normalize-v2]") {
		t.Fatalf("session cap: %v", err)
	}
	if _, err := b.board.Post(orchestrator.NoticePost{Text: "status 2", ExpiresIn: time.Hour, Supersedes: []string{"n5"}}); err != nil {
		t.Fatalf("superseding at the session cap: %v", err)
	}

	// Addressing: to a task (normalized) and to a session; unknown targets
	// are refused.
	for _, to := range [][]string{{"s_nobody"}, {"s_a"}, {"not a task"}} {
		if _, err := a.board.Post(orchestrator.NoticePost{Text: "x", ExpiresIn: time.Hour, To: to}); err == nil {
			t.Fatalf("to %q accepted", to)
		}
	}
	res, err = a.board.Post(orchestrator.NoticePost{Text: "commit took 0612's hunks of spec.md; please check", ExpiresIn: time.Hour, To: []string{"612"}})
	if err != nil || !strings.Contains(res, "Only the sessions it names, or those focused on its tasks (0612), get it") {
		t.Fatalf("addressed post = %q %v", res, err)
	}
	if _, err := a.board.Post(orchestrator.NoticePost{Text: "C: your tests are red", ExpiresIn: time.Hour, To: []string{"s_c"}}); err != nil {
		t.Fatal(err)
	}
	bText, _ := b.drainBoardDigest(now)
	cText, _ := c.drainBoardDigest(now)
	if len(bText) != 1 || !strings.Contains(bText[0], "for 0612 \"commit took") || strings.Contains(bText[0], "your tests are red") {
		t.Fatalf("B's addressed digest = %q", bText)
	}
	if len(cText) != 1 || !strings.Contains(cText[0], "for s_c \"C: your tests are red\"") || strings.Contains(cText[0], "commit took") {
		t.Fatalf("C's addressed digest = %q", cText)
	}
	// C takes up 0612 later and then gets the notice addressed to it.
	c.emitter.Emit(event.TaskFocus, map[string]any{"task": "0612"})
	if cText, _ := c.drainBoardDigest(now); len(cText) != 1 || !strings.Contains(cText[0], "commit took") {
		t.Fatalf("C's digest after focusing 0612 = %q", cText)
	}
	if out, _ := m.listSessionsFor(ws, b.ID, "", now); !strings.Contains(out, "for s_c \"C: your tests are red\"") {
		t.Fatalf("list_sessions hides an addressed notice:\n%s", out)
	}

	// The project bound: past it a post is refused, with the related notices,
	// unless it supersedes one; the user is bound too.
	for i := 0; len(m.activeNotices(ws, now)) < noticeMaxProjectActive; i++ {
		if _, err := m.PostProjectNotice("proj", fmt.Sprintf("user %d", i), "cubey normalize-v2", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.PostProjectNotice("proj", "over", "", time.Hour); err == nil || !strings.Contains(err.Error(), "the limit is 12") {
		t.Fatalf("user post past the project bound: %v", err)
	}
	_, err = c.board.post("release 9", "cubey normalize-v2", time.Hour)
	if err == nil || !strings.Contains(err.Error(), "active timed notices (the limit is") || !strings.Contains(err.Error(), "- n3 [cubey normalize-v2]") {
		t.Fatalf("session post past the project bound: %v", err)
	}
	if _, err := c.board.Post(orchestrator.NoticePost{Text: "release 9", Subject: "cubey normalize-v2", ExpiresIn: time.Hour, Supersedes: []string{"n3"}}); err != nil {
		t.Fatalf("superseding post at the project bound: %v", err)
	}
}

// A notice records its poster's most recently focused tasks, so a task taken
// up again relates the new post to the earlier notice about it.
func TestRecentFocusTasks(t *testing.T) {
	var evs []event.Event
	for _, task := range []string{"11", "0012", "0013", "0014", "0011", "", "0013"} {
		evs = append(evs, event.Event{Type: event.TaskFocus, Data: map[string]any{"task": task}})
	}
	evs = append(evs, event.Event{Type: event.ToolCall})
	if got := recentFocusTasks(evs, 3); !reflect.DeepEqual(got, []string{"0014", "0011", "0013"}) {
		t.Fatalf("recentFocusTasks = %q", got)
	}
	earlier := Notice{ID: "n1", Tasks: []string{"0011"}}
	if !(Notice{Tasks: recentFocusTasks(evs, 3)}).relatedTo(earlier) {
		t.Fatal("refocused task not related")
	}
}

// Committing a task clears the committing session's notice and lists, without
// clearing, its own active timed notices that name the task in their tasks
// or to.
func TestWorkDoneClearsSessionNoticeAndListsTaskNotices(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	m := NewManager(nil, ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)
	if err := m.SetSessionCoordination("proj", true); err != nil {
		t.Fatal(err)
	}
	mk := func(id string) *Session {
		s := newStopSession(t)
		s.ID, s.Workspace = id, ws
		s.board = &sessionBoard{m: m, s: s, primary: ws}
		s.coordinationOn = func() bool { return true }
		m.mu.Lock()
		m.sessions[id] = s
		m.mu.Unlock()
		return s
	}
	a, b := mk("s_a"), mk("s_b")
	post := func(s *Session, text string, to ...string) {
		t.Helper()
		if _, err := s.board.Post(orchestrator.NoticePost{Text: text, ExpiresIn: time.Hour, To: to}); err != nil {
			t.Fatal(err)
		}
	}
	post(a, "0001 needs the cubey restart first", "1") // n1: a's, to 0001
	post(a, "master tests are red")                    // n2: a's, unrelated
	post(b, "b also touches 0001", "0001")             // n3: another session's
	a.emitter.Emit(event.TaskFocus, map[string]any{"task": "3"})
	post(a, "deploying for 0003") // n4: a's, tasks [0003]
	if _, err := a.declareIntent("Implementing 0001"); err != nil {
		t.Fatal(err)
	}

	notes := a.workDone("0001")
	if len(notes) != 2 || !strings.Contains(notes[0], `session notice cleared (it was "Implementing 0001")`) ||
		!strings.Contains(notes[1], "- n1 ") || strings.Contains(notes[1], "n2") || strings.Contains(notes[1], "n3") || strings.Contains(notes[1], "n4") {
		t.Fatalf("workDone(0001) notes = %q", notes)
	}
	if text, _ := a.intent(); text != "" {
		t.Fatalf("session notice after commit = %q", text)
	}
	if got := m.activeNotices(ws, time.Now()); len(got) != 4 {
		t.Fatalf("timed notices cleared: active %+v", got)
	}
	if notes := a.workDone("3"); len(notes) != 1 || !strings.Contains(notes[0], "task 0003") || !strings.Contains(notes[0], "- n4 ") {
		t.Fatalf("workDone(3) notes = %q", notes)
	}
	if notes := a.workDone(""); notes != nil {
		t.Fatalf("finish without a session notice: notes %q", notes)
	}
}

// A work session that finishes clears its session notice; a chat session
// that ends its turn and waits for the user keeps it.
func TestSessionNoticeClearedOnWorkFinishKeptOnChatIdle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		mode string
		last [2]string
		want string
	}{
		{"work", [2]string{"finish", `{"report":"done"}`}, ""},
		{"chat", [2]string{"", "Which option should I take?"}, "Implementing 0001"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ws := t.TempDir()
			sessionGitAt(t, ws, "init", "-q")
			sessionGitAt(t, ws, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
			stub := scriptedToolStub(t, []*[2]string{{"notice", `{"text":"Implementing 0001"}`}, &tc.last})
			m := NewManager(stubRegistry(t, stub.URL), ws)
			m.SetProjects(project.NewMemory())
			if _, err := m.AddProject(ws, "proj"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.ReclaimAll)
			if err := m.SetSessionCoordination("proj", true); err != nil {
				t.Fatal(err)
			}
			s, err := m.Start(Config{Project: "proj", Mode: tc.mode, Prompt: "go"})
			if err != nil {
				t.Fatal(err)
			}
			waitIdleCount(t, s, 1)
			if text, _ := s.intent(); text != tc.want {
				t.Fatalf("session notice after the %s turn = %q, want %q", tc.mode, text, tc.want)
			}
			if tc.mode == "work" {
				ev, ok := s.Log().LastByActor("coordinator", event.ToolResult)
				if !ok || ev.Data["name"] != "finish" || !strings.Contains(fmt.Sprint(ev.Data["result"]), "session notice cleared") {
					t.Fatalf("finish result = %+v", ev.Data)
				}
			}
		})
	}
}

// A quiet session's notice lapses after intentIdleExpiry: it drops out of
// session listings, notice-board deliveries and ListProjectNotices' intents,
// while a quiet session with a running job or a held lease keeps it shown.
// Notices set on an earlier day or 12 hours ago show their date.
func TestSessionNoticesLapseWhenQuietAndShowTheirDate(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	m := NewManager(nil, ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)
	if err := m.SetSessionCoordination("proj", true); err != nil {
		t.Fatal(err)
	}
	mk := func(id, intent string) *Session {
		s := newStopSession(t)
		s.ID, s.Workspace, s.Mode = id, ws, "chat"
		s.board = &sessionBoard{m: m, s: s, primary: ws}
		s.coordinationOn = func() bool { return true }
		s.deps = &orchestrator.Deps{Jobs: jobs.NewRegistry()}
		m.mu.Lock()
		m.sessions[id] = s
		m.mu.Unlock()
		s.emitter.Emit(event.Narration, map[string]any{"msg": "started"})
		if intent != "" {
			if _, err := s.declareIntent(intent); err != nil {
				t.Fatal(err)
			}
		}
		s.mu.Lock()
		s.status = event.StatusIdle
		s.mu.Unlock()
		return s
	}
	quiet, leased, busy := mk("s_quiet", "quiet work"), mk("s_leased", "deploying"), mk("s_busy", "soaking")
	viewer := mk("s_viewer", "")
	if _, _, err := m.acquireLease(leased, ws, "cubey:normalize-v2", "deploy", 24*time.Hour, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	job, ok := busy.deps.Jobs.TryStartTracked("bash", "soak", "coordinator")
	if !ok {
		t.Fatal("job did not start")
	}
	t.Cleanup(func() {
		job.Finish(jobs.Done, "done")
		job.ExecutionComplete()
	})
	shown := func(now time.Time) (listed, intents []string) {
		for _, ls := range m.liveSessions(ws, viewer.ID, now, false) {
			if ls.Intent != "" {
				listed = append(listed, ls.ID)
			}
		}
		for _, in := range m.sessionIntents(ws, viewer.ID, now) {
			intents = append(intents, in.SessionID)
		}
		return listed, intents
	}
	all := []string{"s_busy", "s_leased", "s_quiet"}
	if listed, intents := shown(time.Now().Add(intentIdleExpiry - time.Minute)); !reflect.DeepEqual(listed, all) || !reflect.DeepEqual(intents, all) {
		t.Fatalf("before the cutoff: listed %v, intents %v", listed, intents)
	}
	later := time.Now().Add(intentIdleExpiry + time.Minute)
	kept := []string{"s_busy", "s_leased"}
	if listed, intents := shown(later); !reflect.DeepEqual(listed, kept) || !reflect.DeepEqual(intents, kept) {
		t.Fatalf("after the cutoff: listed %v, intents %v", listed, intents)
	}
	for _, ls := range m.liveSessions(ws, viewer.ID, later, false) {
		if ls.ID == quiet.ID {
			t.Fatalf("the quiet session with a lapsed notice is still listed: %+v", ls)
		}
	}
	if footer := m.otherSessionsNote(ws, viewer.ID, later); strings.Contains(footer, "quiet work") || !strings.Contains(footer, "deploying") {
		t.Fatalf("list_backlog footer after the cutoff:\n%s", footer)
	}
	digest, err := viewer.drainBoardDigest(later)
	if err != nil || len(digest) != 1 || strings.Contains(digest[0], "quiet work") || !strings.Contains(digest[0], "soaking") {
		t.Fatalf("opening digest after the cutoff: %q, %v", digest, err)
	}
	// Activity brings the notice back.
	quiet.emitter.Emit(event.Narration, map[string]any{"msg": "back"})
	if _, intents := shown(time.Now().Add(time.Minute)); !reflect.DeepEqual(intents, all) {
		t.Fatalf("after new activity: intents %v", intents)
	}

	// Cross-day and old notices show their date; recent same-day ones the time.
	now := time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)
	for at, want := range map[time.Time]string{
		time.Date(2026, 12, 2, 1, 41, 0, 0, time.UTC):                  "01:41 UTC",
		time.Date(2026, 12, 1, 23, 50, 0, 0, time.UTC):                 "2026-12-01 23:50 UTC",
		time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC):                 "2026-11-30 10:00 UTC",
		time.Date(2026, 12, 2, 21, 0, 0, 0, time.UTC):                  "21:00 UTC",
		time.Date(2026, 12, 2, 23, 0, 0, 0, time.FixedZone("x", 3600)): "22:00 UTC",
	} {
		if got := setTimeText(at, now); got != want {
			t.Errorf("setTimeText(%s) = %q, want %q", at, got, want)
		}
	}
	if got := setTimeText(now.Add(-12*time.Hour-time.Minute), now.Add(23*time.Hour)); got != "2026-12-01 21:29 UTC" {
		t.Errorf("12-hour-old notice = %q", got)
	}
	leased.noticeMu.Lock()
	leased.intentAt = time.Now().Add(-26 * time.Hour)
	leased.noticeMu.Unlock()
	day := leased.intentAt.UTC().Format("2006-01-02")
	if got := m.otherSessionsNote(ws, viewer.ID, time.Now()); !strings.Contains(got, `notice: "deploying" (set `+day) {
		t.Fatalf("listing of a day-old notice lacks its date:\n%s", got)
	}
	fresh := mk("s_fresh", "")
	if digest, err := fresh.drainBoardDigest(time.Now()); err != nil || len(digest) != 1 || !strings.Contains(digest[0], `"deploying" (set `+day) {
		t.Fatalf("opening digest of a day-old notice: %q, %v", digest, err)
	}
}

// Any successful commit clears the committing session's notice, a chat commit
// without a task included, and the commit result says so; a notice set after
// the commit stays.
func TestChatCommitClearsSessionNoticeAndANewOneStays(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	sessionGitAt(t, ws, "config", "user.name", "t")
	sessionGitAt(t, ws, "config", "user.email", "t@example.invalid")
	sessionGitAt(t, ws, "commit", "-q", "--allow-empty", "-m", "init")
	stub := scriptedToolStub(t, []*[2]string{
		{"notice", `{"text":"Implementing the greeting"}`},
		{"Write", `{"file_path":"greeting.txt","content":"hello\n"}`},
		{"commit", `{"message":"add greeting"}`},
		{"notice", `{"text":"Following up on the greeting"}`},
		{"", "Committed."},
	})
	m := NewManager(stubRegistry(t, stub.URL), ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)
	if err := m.SetSessionCoordination("proj", true); err != nil {
		t.Fatal(err)
	}
	s, err := m.Start(Config{Project: "proj", Mode: "chat", Prompt: "add a greeting"})
	if err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, s, 1)
	var commitResult string
	for _, ev := range eventsOf(s, event.ToolResult) {
		if ev.Data["name"] == "commit" {
			commitResult = fmt.Sprint(ev.Data["result"])
		}
	}
	if !strings.Contains(commitResult, "committed ") || !strings.Contains(commitResult, `session notice cleared (it was "Implementing the greeting")`) {
		t.Fatalf("commit result = %q", commitResult)
	}
	if text, _ := s.intent(); text != "Following up on the greeting" {
		t.Fatalf("session notice after the commit and a new notice = %q", text)
	}
}
