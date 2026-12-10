package session

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/workstream"
)

// SessionSummary is a read-only digest of one session — live or persisted on
// disk — derived by reducing its event log. It is the row type
// returned by ListSessionHistory so the session browser and cost views can
// enumerate every session for a project, not just the live ones.
type SessionSummary struct {
	ID string
	// Origin is empty for unproven legacy logs; never inferred from prompt or mode.
	// HumanFollowUp is narrower than HumanParticipated: a real user message (not
	// the launch echo, nor a question answer) reached this session. Turns copied
	// into a fork belong to its parent; a manual launch alone is not one.
	Origin            string
	HumanParticipated bool
	HumanFollowUp     bool
	Mode              string
	Status            event.Status
	Workspace         string
	Title             string
	StartedAt         time.Time
	LastActivity      time.Time
	FocusTasks        []string
	ModelUsage        []ModelUsage
	TotalTokens       int64
	// ContextTokens is the coarse prompt-size estimate (context_tokens_est)
	// from the newest coordinator model_turn — how full the session's active
	// context is, as opposed to cumulative spend. Subagent turns are ignored
	// because they run isolated histories. Zero means the log predates the
	// telemetry (or no coordinator turn completed yet).
	ContextTokens int64
	Turns         int
	ToolCalls     int
	Live          bool
	// Waiting is true for an unanswered human question. Persisted-only rows
	// retain unresolved gates across process loss; live rows use the current
	// in-memory gate instead of potentially stale log state.
	Waiting bool
	// AwaitingJobs is true when a live idle session will still be resumed by
	// delegated work (Session.AwaitingJobs). Only ever set on live rows: jobs do
	// not survive a daemon restart.
	AwaitingJobs bool
	FollowUp     bool
	FollowUpAt   time.Time
	// ReadThrough is the user's shared read mark (MarkSessionsRead), else the
	// workspace's read baseline; zero when no read state exists yet.
	ReadThrough time.Time
	// WorkstreamID names the workstream whose tree this session ran in (its
	// work or integration session); empty for the project's own sessions.
	WorkstreamID string
	// Commits are the session's commit_made records, in log order.
	Commits []SessionCommit
	// ForkedFrom is the session this one was forked from (its last
	// session_forked marker); empty for sessions that are not forks.
	ForkedFrom string
	// TurnEndedAt is when the latest coordinator turn ended (idle reply or
	// error), zero while a newer turn is under way; ReplyPreview is one line of
	// that reply. ToRevisit applies the done marks (MarkSessionDone).
	TurnEndedAt  time.Time
	TurnEndSeq   int
	ReplyPreview string
	ToRevisit    bool
	// turnAwaitsJobs: the turn end was a progress report (awaiting_jobs).
	turnAwaitsJobs bool
}

// SessionCommit is one commit a session recorded (commit_made): its sha, the
// task it completed (if any), the message subject, and when it was recorded.
type SessionCommit struct {
	SHA     string
	Task    string
	Subject string
	At      time.Time
}

// ModelUsage is the total recorded token usage for one logical model name in a
// session. Rows are ordered by token count descending, then model name ascending,
// so every client can present the same compact summary without re-sorting.
type ModelUsage struct {
	Model  string
	Tokens int64
}

// scanSessionHistory scans a workspace's persisted session logs at
// <workspace>/.ycc/sessions/*/events.jsonl, reduces each into a SessionSummary,
// and returns the rows (unsorted). It is deliberately tolerant of partial or
// corrupt logs: an unreadable directory is skipped with a logged warning, a
// malformed JSONL line is skipped (keeping the surrounding good events), and a
// directory yielding no usable events is dropped — none of these crash the scan.
// Only a real glob error surfaces as a returned error.
func scanSessionHistory(workspace string) ([]SessionSummary, error) {
	glob := filepath.Join(workspace, ".ycc", "sessions", "*", "events.jsonl")
	paths, err := filepath.Glob(glob)
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)

	var out []SessionSummary
	for _, path := range paths {
		evs, _ := readSummaryEventsTolerantResult(path)
		if len(evs) != 0 {
			out = append(out, reduceSessionSummary(workspace, path, evs))
		}
	}
	return out, nil
}

func reduceSessionSummary(workspace, path string, evs []event.Event) SessionSummary {
	id := filepath.Base(filepath.Dir(path))
	proj := event.Reduce(evs)
	// Match the live history row after a PM-to-work handoff, even once stopped.
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type == event.ModeChanged {
			if mode, _ := evs[i].Data["to"].(string); mode != "" {
				proj.Mode = mode
				break
			}
		}
	}
	models, totalTokens := sessionModelUsage(evs)
	var participation sessionParticipation
	participation.consume(evs)
	ws := proj.Workspace
	if ws == "" {
		ws = workspace
	}
	end := sessionTurnEnd(evs)
	return SessionSummary{
		ID:                id,
		Origin:            participation.origin,
		HumanParticipated: participation.human,
		HumanFollowUp:     participation.followUp,
		Mode:              proj.Mode,
		Status:            proj.Status,
		Workspace:         ws,
		Title:             deriveTitle(evs),
		StartedAt:         evs[0].TS,
		LastActivity:      evs[len(evs)-1].TS,
		FocusTasks:        focusTasks(evs),
		ModelUsage:        models,
		TotalTokens:       totalTokens,
		ContextTokens:     sessionContextTokens(evs),
		Turns:             proj.Turns,
		ToolCalls:         proj.ToolCalls,
		Waiting:           sessionWaitingInput(evs),
		Commits:           sessionCommits(evs),
		ForkedFrom:        forkedFrom(evs),
		TurnEndedAt:       end.at,
		TurnEndSeq:        end.seq,
		ReplyPreview:      end.preview,
		turnAwaitsJobs:    end.awaitsJobs,
	}
}

// forkedFrom names the direct parent of a fork: a fork of a fork copies its
// parent's marker too, so the last marker wins.
func forkedFrom(evs []event.Event) string {
	parent := ""
	for _, ev := range evs {
		if ev.Type == event.SessionForked {
			if p, _ := ev.Data["parent"].(string); p != "" {
				parent = p
			}
		}
	}
	return parent
}

func sessionCommits(evs []event.Event) []SessionCommit {
	var out []SessionCommit
	for _, ev := range evs {
		if ev.Type == event.SessionForked {
			// Commits before a fork marker were made by the parent.
			out = nil
			continue
		}
		if ev.Type != event.CommitMade {
			continue
		}
		sha, _ := ev.Data["sha"].(string)
		if sha = strings.TrimSpace(sha); sha == "" {
			continue
		}
		task, _ := ev.Data["task"].(string)
		msg, _ := ev.Data["message"].(string)
		subject, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
		out = append(out, SessionCommit{SHA: sha, Task: task, Subject: strings.TrimSpace(subject), At: ev.TS})
	}
	return out
}

// sessionWaitingInput tracks human gates without loading question payloads.
// Automatic asks are assumptions, never pending human input (even if the process
// dies before their immediate auto answer is recorded). Later coordinator
// activity abandons an unresolved gate, just as findResumableQuestion does for
// ask_user. In particular a cancelled Confirm is declined by its tool result,
// not left waiting forever. Lifecycle markers do not answer a question: a
// trailing ask_user remains restorable across stop/error/reopen.
func sessionWaitingInput(evs []event.Event) bool {
	waiting := false
	for _, ev := range evs {
		switch ev.Type {
		case event.UserInput, event.UserInputDelivered, event.JobNotified, event.BudgetExceeded, event.CoordinationNotice, event.RestartContext, event.TimeNote, event.SessionForked:
			waiting = false
		default:
			// Subagents may keep working while the coordinator waits for a human.
			// Empty actors are accepted for older logs.
			if ev.Actor != "" && ev.Actor != "coordinator" {
				continue
			}
			switch ev.Type {
			case event.QuestionAsked:
				auto, _ := ev.Data["auto"].(bool)
				waiting = !auto
			case event.QuestionAnswered, event.ToolCall, event.ToolResult, event.ModelTurn, event.ContextViewChanged:
				waiting = false
			}
		}
	}
	return waiting
}

// sessionParticipation uses explicit launch/echo metadata, not prompt contents.
// New unmarked user_input events are human messages, even when queued/image-only
// or accepted before the launch echo. Legacy first inputs remain unproven.
//
// followUp counts only those messages (never answers or the launch origin) and
// restarts at each session_forked marker: the copied prefix is the parent's.
// Only a user's send reaches a fork after its marker, so a first input there
// counts even when the prefix holds no proven opening (a legacy parent forked
// at its opening turn).
type sessionParticipation struct {
	origin       string
	started      bool
	knownOrigin  bool
	openingSeen  bool
	unmarkedSeen bool
	human        bool
	forked       bool
	followUp     bool
}

func knownSessionOrigin(origin string) bool {
	switch origin {
	case OriginUser, OriginWorkLoop, OriginMemoryGroom, OriginAutomation, OriginWatch:
		return true
	default:
		return false
	}
}

func (p *sessionParticipation) consume(evs []event.Event) {
	for _, ev := range evs {
		switch ev.Type {
		case event.SessionStarted:
			if !p.started {
				p.origin, _ = ev.Data["origin"].(string)
				p.started = true
				p.knownOrigin = knownSessionOrigin(p.origin)
				p.human = p.human || p.origin == OriginUser || p.knownOrigin && p.unmarkedSeen
				p.followUp = p.followUp || p.knownOrigin && p.unmarkedSeen
			}
		case event.SessionForked:
			p.forked = true
			p.followUp = false
		case event.UserInput:
			opening, _ := ev.Data["opening"].(bool)
			if !opening {
				p.human = p.human || p.knownOrigin || p.openingSeen
				p.followUp = p.followUp || p.knownOrigin || p.openingSeen || p.forked
				p.unmarkedSeen = true
			}
			p.openingSeen = true
		case event.QuestionAnswered:
			auto, _ := ev.Data["auto"].(bool)
			p.human = p.human || !auto
		}
	}
}

// liveParticipation reads only new durable events. It also covers the brief
// launch-before-session_started window without manufacturing a legacy origin.
func (s *Session) liveParticipation() (origin string, human, followUp bool) {
	s.participationMu.Lock()
	defer s.participationMu.Unlock()
	if s.log != nil {
		evs, cursor := s.log.SnapshotFrom(s.participationCursor)
		s.participation.consume(evs)
		s.participationCursor = cursor
	}
	origin = s.participation.origin
	if !s.participation.started {
		origin = s.origin
	}
	return origin, s.participation.human || origin == OriginUser, s.participation.followUp
}

// readEventsTolerant reads a session log line by line, skipping (with a logged
// warning) a file it can't open or any line that fails to parse, so a partial
// or corrupt log still yields its good events instead of failing the whole scan.
func readEventsTolerant(path string) []event.Event {
	evs, _ := readEventsTolerantResult(path)
	return evs
}

// readEventsTolerantResult additionally reports whether the reduction is safe
// to cache. Open, scanner, and malformed-line failures still return any usable
// events for tolerant display, but their partial result is not cached.
func readEventsTolerantResult(path string) ([]event.Event, bool) {
	return readHistoryEvents(path, func(line []byte, ev *event.Event) error {
		return json.Unmarshal(line, ev)
	})
}

func readHistoryEvents(path string, decode func([]byte, *event.Event) error) ([]event.Event, bool) {
	f, err := os.Open(path)
	if err != nil {
		log.Printf("ycc: session history: skipping %s: %v", path, err)
		return nil, false
	}
	defer f.Close()

	var out []event.Event
	cacheable := true
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev event.Event
		if err := decode(line, &ev); err != nil {
			log.Printf("ycc: session history: skipping corrupt line in %s: %v", path, err)
			cacheable = false
			continue
		}
		out = append(out, ev)
	}
	if err := sc.Err(); err != nil {
		log.Printf("ycc: session history: read error in %s: %v", path, err)
		return out, false
	}
	return out, cacheable
}

// deriveTitle uses the first user_input as the session title unless it is one
// of the canned mode or work-loop kickoffs (or is absent). In that case, the first task focus
// is more useful: its id and optional title identify the work the session chose.
// Custom user prompts remain authoritative even when the session later focuses
// a task.
func deriveTitle(evs []event.Event) string {
	var opening string
	for _, ev := range evs {
		if ev.Type != event.UserInput {
			continue
		}
		text, _ := ev.Data["text"].(string)
		if text = strings.TrimSpace(text); text != "" {
			opening = text
			break
		}
	}

	if opening == "" || isDefaultPrompt(opening) {
		for _, ev := range evs {
			if ev.Type != event.TaskFocus {
				continue
			}
			task, _ := ev.Data["task"].(string)
			if task = strings.TrimSpace(task); task == "" {
				continue
			}
			title, _ := ev.Data["title"].(string)
			if title = strings.TrimSpace(title); title != "" {
				return truncateTitle(task + " — " + title)
			}
			return truncateTitle(task)
		}
	}

	return truncateTitle(opening)
}

func isDefaultPrompt(prompt string) bool {
	prompt = strings.TrimSpace(prompt)
	if prompt == strings.TrimSpace(workLoopPrompt) ||
		strings.HasPrefix(prompt, "Work on the backlog as one session of an unattended work loop.") {
		return true
	}
	for _, mode := range []string{"work", "chat", "pm"} {
		if prompt == strings.TrimSpace(defaultPrompt(mode)) {
			return true
		}
	}
	return false
}

// focusTasks collects the distinct, non-empty task ids from task_focus events,
// preserving first-seen order, so a summary lists every task the session worked.
func focusTasks(evs []event.Event) []string {
	var tasks []string
	seen := map[string]bool{}
	for _, ev := range evs {
		if ev.Type != event.TaskFocus {
			continue
		}
		task, _ := ev.Data["task"].(string)
		if task == "" || seen[task] {
			continue
		}
		seen[task] = true
		tasks = append(tasks, task)
	}
	return tasks
}

// sessionModelUsage totals every recorded model_turn, regardless of actor, while
// grouping named turns by logical model_name. Unnamed usage contributes to the
// session total but cannot produce a useful model row. Missing, zero, negative,
// or malformed usage is omitted so old and partial logs do not fabricate data.
func sessionModelUsage(evs []event.Event) ([]ModelUsage, int64) {
	byModel := make(map[string]int64)
	var total int64
	for _, ev := range evs {
		if ev.Type == event.SessionForked {
			// The parent accounts for the turns copied before a fork marker.
			byModel = make(map[string]int64)
			total = 0
			continue
		}
		if ev.Type != event.ModelTurn {
			continue
		}
		tokens := modelTurnTokens(ev.Data["usage"])
		if tokens <= 0 {
			continue
		}
		total += tokens
		model, _ := ev.Data["model_name"].(string)
		if model = strings.TrimSpace(model); model != "" {
			byModel[model] += tokens
		}
	}
	models := make([]ModelUsage, 0, len(byModel))
	for model, tokens := range byModel {
		models = append(models, ModelUsage{Model: model, Tokens: tokens})
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Tokens != models[j].Tokens {
			return models[i].Tokens > models[j].Tokens
		}
		return models[i].Model < models[j].Model
	})
	return models, total
}

// sessionContextTokens returns the context_tokens_est recorded on the newest
// coordinator model_turn (actor empty or "coordinator"), or 0 when no such
// telemetry exists. Subagent (implementer/reviewer/agent) turns are skipped:
// they run isolated histories, so their context size says nothing about the
// session's own conversation. Turns without the field (older logs) are also
// skipped rather than clearing a previously known value.
func sessionContextTokens(evs []event.Event) int64 {
	for i := len(evs) - 1; i >= 0; i-- {
		ev := evs[i]
		if ev.Type != event.ModelTurn {
			continue
		}
		if ev.Actor != "" && ev.Actor != "coordinator" {
			continue
		}
		if tokens, ok := integerField(ev.Data["context_tokens_est"]); ok && tokens >= 0 {
			return tokens
		}
	}
	return 0
}

// integerField coerces the numeric encodings a reduced event field can arrive
// in (in-memory int, JSON float64/Number) into an int64.
func integerField(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case json.Number:
		value, err := n.Int64()
		return value, err == nil
	}
	return 0, false
}

func modelTurnTokens(v any) int64 {
	switch usage := v.(type) {
	case event.Usage:
		return int64(usage.Total)
	case *event.Usage:
		if usage != nil {
			return int64(usage.Total)
		}
	case map[string]any:
		switch total := usage["total"].(type) {
		case float64:
			return int64(total)
		case int:
			return int64(total)
		case int64:
			return total
		case json.Number:
			value, _ := total.Int64()
			return value
		}
	}
	return 0
}

// truncateTitle collapses whitespace/newlines to a single line and truncates to
// ~160 runes with an ellipsis, returning "" for empty/whitespace-only input.
func truncateTitle(s string) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if s == "" {
		return ""
	}
	const max = 160
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

type sessionSummaryCacheEntry struct {
	info    os.FileInfo
	summary SessionSummary
}

func cloneSessionSummary(s SessionSummary) SessionSummary {
	s.FocusTasks = append([]string(nil), s.FocusTasks...)
	s.ModelUsage = append([]ModelUsage(nil), s.ModelUsage...)
	s.Commits = append([]SessionCommit(nil), s.Commits...)
	return s
}

func sameSessionLogVersion(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

// scanSessionHistoryCached reduces only logs whose file identity, size, or
// modification time changed. A log that changes while it is being read still
// contributes its best-effort summary to this call but is not cached.
func (m *Manager) scanSessionHistoryCached(workspace string) ([]SessionSummary, error) {
	glob := filepath.Join(workspace, ".ycc", "sessions", "*", "events.jsonl")
	paths, err := filepath.Glob(glob)
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	seen := make(map[string]bool, len(paths))

	var out []SessionSummary
	for _, path := range paths {
		seen[path] = true
		before, err := os.Stat(path)
		if err != nil {
			log.Printf("ycc: session history: skipping %s: %v", path, err)
			m.historyCacheMu.Lock()
			delete(m.historyCache, path)
			m.historyCacheMu.Unlock()
			continue
		}

		m.historyCacheMu.Lock()
		cached, ok := m.historyCache[path]
		m.historyCacheMu.Unlock()
		if ok && sameSessionLogVersion(cached.info, before) {
			out = append(out, cloneSessionSummary(cached.summary))
			continue
		}

		evs, complete := readSummaryEventsTolerantResult(path)
		after, statErr := os.Stat(path)
		stable := complete && statErr == nil && sameSessionLogVersion(before, after)
		if len(evs) == 0 {
			m.historyCacheMu.Lock()
			delete(m.historyCache, path)
			m.historyCacheMu.Unlock()
			continue
		}

		summary := reduceSessionSummary(workspace, path, evs)
		out = append(out, summary)
		m.historyCacheMu.Lock()
		if stable {
			if m.historyCache == nil {
				m.historyCache = make(map[string]sessionSummaryCacheEntry)
			}
			m.historyCache[path] = sessionSummaryCacheEntry{
				info:    after,
				summary: cloneSessionSummary(summary),
			}
		} else {
			delete(m.historyCache, path)
		}
		m.historyCacheMu.Unlock()
	}

	// A glob is the source of truth for removals. Keep entries for other
	// workspaces while dropping logs that disappeared from this workspace.
	sessionsDir := filepath.Join(workspace, ".ycc", "sessions") + string(os.PathSeparator)
	m.historyCacheMu.Lock()
	for path := range m.historyCache {
		if strings.HasPrefix(path, sessionsDir) && !seen[path] {
			delete(m.historyCache, path)
		}
	}
	m.historyCacheMu.Unlock()
	return out, nil
}

// ListSessionHistory enumerates all sessions for a project — both live (from the
// manager map) and persisted on-disk logs — and returns their summaries sorted
// most-recent first. The project may be omitted only when the
// daemon has one project; unknown or ambiguous selection returns
// ErrUnknownProject. Live sessions override their on-disk snapshot (live
// status/mode win, Live=true), and a live session with no disk snapshot yet is
// still included.
func (m *Manager) ListSessionHistory(project string) ([]SessionSummary, error) {
	ws, err := m.resolveProjectWorkspace(project)
	if err != nil {
		return nil, err
	}
	absWS, err := filepath.Abs(ws)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace: %w", err)
	}

	summaries, err := m.scanSessionHistoryCached(absWS)
	if err != nil {
		return nil, err
	}

	// Index by id so live sessions can override their on-disk snapshot.
	byID := make(map[string]int, len(summaries))
	for i, s := range summaries {
		byID[s.ID] = i
	}

	// An in-flight workstream's sessions keep their logs in its worktree until
	// merge/discard preserves them here; list them with the project.
	owners, worktrees := m.workstreamSessionOwners(absWS)
	for wt, wsID := range worktrees {
		rows, err := m.scanSessionHistoryCached(wt)
		if err != nil {
			log.Printf("ycc: session history: skipping workstream %s: %v", wsID, err)
			continue
		}
		for _, row := range rows {
			if _, dup := byID[row.ID]; dup {
				continue
			}
			owners[row.ID] = wsID
			byID[row.ID] = len(summaries)
			summaries = append(summaries, row)
		}
	}

	// Snapshot the live sessions for this workspace under lock, then read their
	// state outside it: the job-continuation check consults the job registry and
	// must not nest inside the manager lock.
	m.mu.Lock()
	var liveSessions []*Session
	for _, s := range m.sessions {
		if s.Workspace == absWS {
			liveSessions = append(liveSessions, s)
		} else if wsID, ok := worktrees[s.Workspace]; ok {
			owners[s.ID] = wsID
			liveSessions = append(liveSessions, s)
		}
	}
	m.mu.Unlock()
	type liveInfo struct {
		id        string
		workspace string
		mode      string
		status    event.Status
		waiting   bool
		awaiting  bool
		origin    string
		human     bool
		followUp  bool
	}
	live := make([]liveInfo, 0, len(liveSessions))
	for _, s := range liveSessions {
		status, awaiting := s.StatusWithJobContinuation()
		origin, human, followUp := s.liveParticipation()
		live = append(live, liveInfo{id: s.ID, workspace: s.Workspace, mode: s.Mode, status: status, waiting: s.PendingQuestion(), awaiting: awaiting, origin: origin, human: human, followUp: followUp})
	}

	now := time.Now()
	for _, li := range live {
		if idx, ok := byID[li.id]; ok {
			summaries[idx].Status = li.status
			summaries[idx].Mode = li.mode
			summaries[idx].Live = true
			summaries[idx].Waiting = li.waiting
			summaries[idx].AwaitingJobs = li.awaiting
			summaries[idx].Origin = li.origin
			summaries[idx].HumanParticipated = li.human
			summaries[idx].HumanFollowUp = li.followUp
			continue
		}
		// Live session with no on-disk snapshot yet (log just opened): include it
		// with best-effort timestamps so it is still enumerable.
		summaries = append(summaries, SessionSummary{
			ID:                li.id,
			Origin:            li.origin,
			HumanParticipated: li.human,
			HumanFollowUp:     li.followUp,
			Mode:              li.mode,
			Status:            li.status,
			Workspace:         li.workspace,
			StartedAt:         now,
			LastActivity:      now,
			Live:              true,
			Waiting:           li.waiting,
			AwaitingJobs:      li.awaiting,
		})
	}
	for i := range summaries {
		summaries[i].WorkstreamID = owners[summaries[i].ID]
	}

	// A persisted log can end without a terminal event when its owning daemon is
	// killed or crashes. Reduction correctly leaves such a log at running, but if
	// it has no matching in-memory session it cannot actually be running now.
	// Normalize that orphaned display state while preserving running for rows the
	// live overlay above confirmed are active.
	for i := range summaries {
		if !summaries[i].Live && summaries[i].Status == event.StatusRunning {
			summaries[i].Status = event.StatusStopped
		}
	}

	// Bookmarks are separate from the event-log cache so toggles are immediately
	// visible without invalidating or re-reducing logs. A corrupt bookmark file
	// must not hide the history itself: list without bookmarks (SetSessionFollowUp
	// still refuses to overwrite the file).
	m.followUpMu.Lock()
	followUps, err := loadSessionFollowUps(absWS)
	m.followUpMu.Unlock()
	if err != nil {
		log.Printf("ycc: session history: ignoring follow-up bookmarks: %v", err)
		followUps = sessionFollowUps{}
	}
	for i := range summaries {
		entry, ok := followUps.Sessions[summaries[i].ID]
		summaries[i].FollowUp = ok
		summaries[i].FollowUpAt = entry.FlaggedAt
	}
	m.readMarkMu.Lock()
	readMarks, _, err := loadSessionReadMarks(absWS)
	m.readMarkMu.Unlock()
	if err != nil {
		log.Printf("ycc: session history: ignoring read marks: %v", err)
	}
	for i := range summaries {
		summaries[i].ReadThrough = readMarks.readThrough(summaries[i].ID)
	}
	// The first listing of a project with sessions records the done baseline.
	m.doneMarkMu.Lock()
	doneMarks, doneOK := loadOrInitDoneMarks(absWS, len(summaries) > 0)
	m.doneMarkMu.Unlock()
	for i := range summaries {
		summaries[i].ToRevisit = doneOK && doneMarks.toRevisit(summaries[i])
	}

	sort.Slice(summaries, func(i, j int) bool {
		return historyBefore(summaries[i], summaries[j])
	})
	return summaries, nil
}

// ErrInvalidHistoryCursor indicates an invalid or unusable history keyset.
var ErrInvalidHistoryCursor = errors.New("invalid session history cursor")

// workstreamSessionOwners maps the recorded sessions of every workstream of
// the project at absWS (any status, so preserved logs stay marked) to their
// workstream id, and returns the in-flight worktrees under the daemon's root
// with the workstream each belongs to.
func (m *Manager) workstreamSessionOwners(absWS string) (owners map[string]string, worktrees map[string]string) {
	owners, worktrees = map[string]string{}, map[string]string{}
	if m.workstreams == nil {
		return owners, worktrees
	}
	for _, ws := range m.workstreams.List() {
		primary, ok := m.projects.Resolve(ws.Project)
		if !ok {
			continue
		}
		if p, err := filepath.Abs(primary); err != nil || p != absWS {
			continue
		}
		for _, id := range []string{ws.SessionID, ws.IntegrateSessionID} {
			if id != "" {
				owners[id] = ws.ID
			}
		}
		if ws.Status.InFlight() && workstream.VerifyUnderRoot(m.worktreesRoot, ws.WorktreePath) == nil {
			worktrees[filepath.Clean(ws.WorktreePath)] = ws.ID
		}
	}
	return owners, worktrees
}

// ListSessionHistoryPage applies a keyset after the live overlay and sort. A
// refreshed first page discovers rows whose activity moved ahead of the cursor.
// Pinned contains live and follow-up-flagged rows outside the first bounded
// page only, so clients can surface them without paging.
func (m *Manager) ListSessionHistoryPage(project string, limit int, cursor string) (page, pinned []SessionSummary, next string, err error) {
	return m.ListSessionHistoryPagePinning(project, limit, cursor, HistoryPins{})
}

// HistoryPins selects the rows a first history page pins beyond itself, on
// top of the live and follow-up-flagged rows it always pins.
type HistoryPins struct {
	// ToRevisit pins to-revisit rows (for clients showing To revisit).
	ToRevisit bool
	// Waiting pins rows waiting on a human question, live or restorable (for
	// the iOS "Needs you" queue).
	Waiting bool
}

// ListSessionHistoryPagePinning is ListSessionHistoryPage that also pins the
// rows pins selects.
func (m *Manager) ListSessionHistoryPagePinning(project string, limit int, cursor string, pins HistoryPins) (page, pinned []SessionSummary, next string, err error) {
	if limit < 0 || (limit == 0 && cursor != "") {
		return nil, nil, "", ErrInvalidHistoryCursor
	}
	var key SessionSummary
	if cursor != "" {
		var raw []string
		data, decodeErr := base64.RawURLEncoding.DecodeString(cursor)
		if decodeErr != nil || json.Unmarshal(data, &raw) != nil || len(raw) != 3 || raw[2] == "" {
			return nil, nil, "", ErrInvalidHistoryCursor
		}
		key.LastActivity, err = time.Parse(time.RFC3339Nano, raw[0])
		if err != nil {
			return nil, nil, "", ErrInvalidHistoryCursor
		}
		key.StartedAt, err = time.Parse(time.RFC3339Nano, raw[1])
		if err != nil {
			return nil, nil, "", ErrInvalidHistoryCursor
		}
		key.ID = raw[2]
	}
	all, err := m.ListSessionHistory(project)
	if err != nil {
		return nil, nil, "", err
	}
	if limit == 0 {
		return all, nil, "", nil
	}
	if limit > 500 {
		limit = 500
	}
	start := 0
	if cursor != "" {
		start = sort.Search(len(all), func(i int) bool { return historyAfter(all[i], key) })
	}
	end := start + limit
	if end > len(all) {
		end = len(all)
	}
	page = all[start:end]
	if end < len(all) {
		last := page[len(page)-1]
		data, _ := json.Marshal([]string{
			last.LastActivity.Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z07:00"),
			last.StartedAt.Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z07:00"), last.ID,
		})
		next = base64.RawURLEncoding.EncodeToString(data)
	}
	if cursor == "" {
		for _, row := range all[end:] {
			if row.Live || row.FollowUp || pins.ToRevisit && row.ToRevisit || pins.Waiting && row.Waiting {
				pinned = append(pinned, row)
			}
		}
	}
	return page, pinned, next, nil
}

// historyBefore matches the millisecond-precision timestamps sent to clients.
// Sub-millisecond differences must not shift a row across a client's frontier.
func historyBefore(a, b SessionSummary) bool {
	activityA, activityB := a.LastActivity.Truncate(time.Millisecond), b.LastActivity.Truncate(time.Millisecond)
	if !activityA.Equal(activityB) {
		return activityA.After(activityB)
	}
	startA, startB := a.StartedAt.Truncate(time.Millisecond), b.StartedAt.Truncate(time.Millisecond)
	if !startA.Equal(startB) {
		return startA.After(startB)
	}
	return a.ID < b.ID
}

func historyAfter(row, key SessionSummary) bool { return historyBefore(key, row) }
