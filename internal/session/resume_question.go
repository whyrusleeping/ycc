package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/whyrusleeping/gollama"

	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/orchestrator"
	"github.com/whyrusleeping/ycc/internal/workstream"
)

// A human ask_user question must survive the live process that asked it. When a
// session is closed or the daemon restarts while the coordinator is blocked in
// ask_user, the log ends with tool_call(ask_user) + question_asked and no answer.
// Reopening such a session restores that exact question as a live pending gate —
// without re-emitting question_asked, since the durable log already holds it —
// instead of handing the model a "(no result recorded)" placeholder and letting
// it guess or re-ask. The user's answer is then recorded exactly like a live one
// (question_answered + the ask_user tool_result) and the model continues from it.

// ErrNoPendingQuestion reports that a session has no question awaiting an answer
// (live or restorable from its persisted log).
var ErrNoPendingQuestion = errors.New("no pending question")

// resumableQuestion is a trailing unanswered human ask_user question found in a
// persisted log.
type resumableQuestion struct {
	callID    string // raw recorded ask_user tool_call id
	index     int    // the call's position among its turn's recorded tool calls
	batch     bool   // asked via the `questions` list form
	askSeq    int64  // the question_asked event's seq
	questions []orchestrator.Question

	// Filled in by Reopen once the replayed history's synthetic placeholder for
	// callID is located and the interaction gate is armed.
	historyCallID string
	wait          func(context.Context) ([]string, error)
}

// findResumableQuestion returns the question the log's coordinator conversation
// is still blocked on, or nil. It is deliberately strict: the last coordinator
// tool call must be ask_user with no recorded result, followed by its (non-auto)
// question_asked, with no later answer, model turn, tool activity, or user
// message. Confirm gates (question_asked raised by another tool) are not
// restored — their tool re-validates on its own terms.
func findResumableQuestion(events []event.Event) *resumableQuestion {
	gate := pendingAskUser(events)
	if gate == nil {
		return nil
	}
	q := parseAskedQuestion(gate.asked.Data)
	if q != nil {
		q.callID, q.index, q.askSeq = gate.callID, gate.index, int64(gate.asked.Seq)
	}
	return q
}

type askUserGate struct {
	asked  *event.Event
	callID string
	index  int
}

// pendingAskUser identifies an outstanding ask_user by its event envelope and
// call metadata alone, so history can use the same rule without loading prompts.
func pendingAskUser(events []event.Event) *askUserGate {
	var (
		q            *askUserGate
		lastCallID   string
		lastCallName string
		lastResolved bool
		lastIndex    int
		turnCalls    int
	)
	for i := range events {
		ev := &events[i]
		switch ev.Type {
		case event.ToolCall:
			if ev.Actor != "coordinator" {
				continue
			}
			lastCallID, lastCallName, lastResolved = str(ev.Data, "id"), str(ev.Data, "name"), false
			lastIndex = turnCalls
			turnCalls++
			q = nil
		case event.ToolResult:
			if ev.Actor != "coordinator" {
				continue
			}
			if id := str(ev.Data, "id"); id == "" || id == lastCallID {
				lastResolved = true
			}
			q = nil
		case event.QuestionAsked:
			if ev.Actor != "coordinator" {
				continue
			}
			q = nil
			if b, _ := ev.Data["auto"].(bool); b || lastCallName != "ask_user" || lastResolved || lastCallID == "" {
				continue
			}
			q = &askUserGate{asked: ev, callID: lastCallID, index: lastIndex}
		case event.QuestionAnswered, event.ModelTurn, event.ContextViewChanged:
			if ev.Actor == "coordinator" {
				q = nil
				if ev.Type == event.ModelTurn {
					turnCalls = 0
				}
			}
		case event.UserInput, event.UserInputDelivered, event.JobNotified, event.BudgetExceeded, event.CoordinationNotice, event.RestartContext, event.TimeNote, event.SessionForked:
			q = nil
		}
	}
	return q
}

// parseAskedQuestion rebuilds the asked question(s) from a question_asked payload
// (single {"question","options"} or batch {"questions":[...]}).
func parseAskedQuestion(data map[string]any) *resumableQuestion {
	if raw, ok := data["questions"].([]any); ok {
		var qs []orchestrator.Question
		for _, item := range raw {
			qm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if p := str(qm, "question"); p != "" {
				qs = append(qs, orchestrator.Question{Prompt: p, Options: strList(qm["options"])})
			}
		}
		if len(qs) == 0 {
			return nil
		}
		return &resumableQuestion{batch: true, questions: qs}
	}
	p := str(data, "question")
	if p == "" {
		return nil
	}
	return &resumableQuestion{questions: []orchestrator.Question{{Prompt: p, Options: strList(data["options"])}}}
}

func strList(v any) []string {
	switch l := v.(type) {
	case []string:
		return append([]string(nil), l...)
	case []any:
		var out []string
		for _, x := range l {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// placeholderCallID finds the replayed history's synthetic result for the
// restored toolName call on the trailing assistant turn and returns its
// (canonicalized) tool-call id, or "" when the history does not have the
// expected shape — in which case the call is not restored and reopen keeps
// its ordinary behavior. The call is matched by index, its position among the
// turn's recorded tool calls, which replay keeps; replay may rewrite ids a
// backend would reject (so a raw id can even equal another call's rewritten
// id), so the raw id is used only when the index does not name a toolName
// call, and failing that the turn's last toolName call.
func placeholderCallID(history []gollama.Message, toolName, rawID string, index int) string {
	ai := -1
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "assistant" {
			ai = i
			break
		}
	}
	if ai < 0 {
		return ""
	}
	calls := history[ai].ToolCalls
	id := ""
	if index >= 0 && index < len(calls) && calls[index].Function.Name == toolName {
		id = calls[index].ID
	}
	if id == "" {
		for _, c := range calls {
			if c.Function.Name == toolName && c.ID == rawID {
				id = c.ID
				break
			}
		}
	}
	if id == "" {
		for _, c := range calls {
			if c.Function.Name == toolName {
				id = c.ID
			}
		}
	}
	if id == "" {
		return ""
	}
	for _, m := range history[ai+1:] {
		if m.Role == "tool" && m.ToolCallID == id && m.Content == engine.DanglingToolResult {
			return id
		}
	}
	return ""
}

// restoreQuestion arms the restored question on the session's interaction gate.
// Called by Reopen before the session is registered, so an answer RPC racing
// the run goroutine's start can never see "no pending question".
func (s *Session) restoreQuestion(rq *resumableQuestion, history []gollama.Message) bool {
	if rq == nil || s.inter == nil || s.inter.unattended {
		return false
	}
	rq.historyCallID = placeholderCallID(history, "ask_user", rq.callID, rq.index)
	if rq.historyCallID == "" {
		return false
	}
	rq.wait = s.inter.restore(rq.questions, rq.batch, rq.askSeq)
	s.resumeQuestion = rq
	return true
}

// awaitRestoredQuestion blocks the reopened run until the restored question is
// answered, records the ask_user tool result, and swaps the answer into the
// model history in place of the replay placeholder. It returns false when the
// session is cancelled or its log fails first.
func (s *Session) awaitRestoredQuestion(rq *resumableQuestion) bool {
	s.setStatus(event.StatusRunning)
	answers, err := rq.wait(s.ctx)
	if err != nil || s.logFailure() != nil {
		return false
	}
	result := ""
	if rq.batch {
		result = orchestrator.FormatAskManyAnswers(rq.questions, answers)
	} else if len(answers) > 0 {
		result = answers[0]
	}
	s.emitter.Emit(event.ToolResult, map[string]any{
		"name":     "ask_user",
		"result":   result,
		"error":    false,
		"id":       rq.callID,
		"restored": true,
	})
	if s.logFailure() != nil {
		return false
	}
	loop := s.currentLoop()
	h := loop.History()
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Role == "tool" && h[i].ToolCallID == rq.historyCallID {
			h[i].Content = result
			loop.SetHistory(h)
			break
		}
	}
	return true
}

// ReopenForAnswer reopens a persisted (not live) session so an answer RPC can
// reach the question its log is still blocked on — the case where the daemon
// restarted while the coordinator waited in ask_user. Answer RPCs carry no
// project, so the owning project is located by session id. A session whose log
// does not end in a restorable question is NOT reopened (ErrNoPendingQuestion):
// answering never resumes a finished transcript as a side effect.
func (m *Manager) ReopenForAnswer(id string) (*Session, error) {
	if s, ok := m.Get(id); ok {
		return s, nil
	}
	project, ok := m.persistedSessionProject(id)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownSession, id)
	}
	events, err := m.SessionTranscript(project, id)
	if err != nil {
		return nil, err
	}
	if findResumableQuestion(events) == nil {
		return nil, fmt.Errorf("session %s: %w", id, ErrNoPendingQuestion)
	}
	s, err := m.Reopen(project, id)
	if err != nil {
		return nil, err
	}
	if !s.PendingQuestion() {
		return nil, fmt.Errorf("session %s: %w", id, ErrNoPendingQuestion)
	}
	return s, nil
}

// ReopenForInput returns the live session that user input should reach. Whether
// the daemon still holds a session is a backend detail: one that is no longer
// live (idle-reaped, stopped, or lost to a daemon restart) or whose live
// instance fail-stopped on its event log is reopened from its persisted log, so
// typing into an opened session simply continues it. Input RPCs carry no
// project, so the owning project is located by session id.
func (m *Manager) ReopenForInput(id string) (*Session, error) {
	live, ok := m.Get(id)
	if ok && live.logFailure() == nil {
		return live, nil
	}
	project, found := m.persistedSessionProject(id)
	if !found {
		if ok {
			return live, nil
		}
		return nil, fmt.Errorf("%w %q", ErrUnknownSession, id)
	}
	return m.Reopen(project, id)
}

// persistedSessionProject names the registered project that holds a persisted
// log for session id: in its root workspace, or in an in-flight workstream's
// worktree.
func (m *Manager) persistedSessionProject(id string) (string, bool) {
	if id == "" || id == "." || filepath.Base(id) != id {
		return "", false
	}
	for _, p := range m.projects.List() {
		logPath := filepath.Join(p.Path, ".ycc", "sessions", id, "events.jsonl")
		if _, err := os.Stat(logPath); err == nil {
			return p.Name, true
		}
	}
	// A finished workstream or integrate-agent session's log is still in its
	// in-flight workstream's worktree.
	if m.workstreams != nil {
		for _, ws := range m.workstreams.List() {
			if (ws.SessionID == id || ws.IntegrateSessionID == id) && ws.Status.InFlight() {
				if _, ok := m.projects.Resolve(ws.Project); ok {
					return ws.Project, true
				}
			}
		}
		// So is one the workstream never recorded (an integration session a
		// crash left before its id was stored), found by its log there.
		for _, ws := range m.workstreams.List() {
			if !ws.Status.InFlight() || workstream.VerifyUnderRoot(m.worktreesRoot, ws.WorktreePath) != nil {
				continue
			}
			if nonEmptyLog(filepath.Join(ws.WorktreePath, ".ycc", "sessions", id, "events.jsonl")) != nil {
				continue
			}
			if _, ok := m.projects.Resolve(ws.Project); ok {
				return ws.Project, true
			}
		}
	}
	return "", false
}
