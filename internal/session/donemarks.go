package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whyrusleeping/ycc/internal/event"
)

// Done marks settle "To revisit" sessions: the user's own sessions whose
// latest coordinator turn ended (by a reply or an error) after the session's
// mark. They live beside the read marks, outside the event logs, because
// settling a session is not session activity.
//
// BaselineAt is recorded when the file is first written, which is the first
// history listing of a project with sessions: turns that ended before it are
// never listed, so the feature does not surface old history.
type sessionDoneMarks struct {
	BaselineAt time.Time            `json:"baseline_at"`
	Sessions   map[string]time.Time `json:"sessions"`
}

const doneMarksFile = "session-done-marks.json"

var errCorruptDoneMarks = errors.New("corrupt session done marks")

func loadSessionDoneMarks(workspace string) (sessionDoneMarks, bool, error) {
	out := sessionDoneMarks{Sessions: map[string]time.Time{}}
	data, err := os.ReadFile(filepath.Join(workspace, ".ycc", doneMarksFile))
	if errors.Is(err, os.ErrNotExist) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	var parsed sessionDoneMarks
	if err := json.Unmarshal(data, &parsed); err != nil || parsed.BaselineAt.IsZero() {
		return out, false, fmt.Errorf("%w: %v", errCorruptDoneMarks, err)
	}
	if parsed.Sessions == nil {
		parsed.Sessions = map[string]time.Time{}
	}
	return parsed, true, nil
}

// loadOrInitDoneMarks returns the workspace's done marks, writing a fresh
// baseline when the file is missing or corrupt (done marks are a convenience;
// a corrupt file must not leave them unwritable). Callers hold doneMarkMu.
// ok is false when no usable state exists, so nothing is to revisit.
func loadOrInitDoneMarks(workspace string, create bool) (state sessionDoneMarks, ok bool) {
	state, exists, err := loadSessionDoneMarks(workspace)
	if exists {
		return state, true
	}
	if err != nil && !errors.Is(err, errCorruptDoneMarks) {
		log.Printf("ycc: session done marks: %v", err)
		return state, false
	}
	if err != nil {
		log.Printf("ycc: session done marks: replacing unreadable file: %v", err)
	} else if !create {
		return state, false
	}
	state = sessionDoneMarks{BaselineAt: time.Now().UTC().Truncate(time.Millisecond), Sessions: map[string]time.Time{}}
	if err := writeWorkspaceJSON(workspace, doneMarksFile, state); err != nil {
		log.Printf("ycc: session done marks: %v", err)
		return state, false
	}
	return state, true
}

// doneThrough is the effective mark: the later of the session's mark and the
// baseline.
func (d sessionDoneMarks) doneThrough(id string) time.Time {
	if t, ok := d.Sessions[id]; ok && t.After(d.BaselineAt) {
		return t
	}
	return d.BaselineAt
}

// toRevisit applies the To revisit rule to a fully overlaid summary.
func (d sessionDoneMarks) toRevisit(s SessionSummary) bool {
	if s.TurnEndedAt.IsZero() || !userOwnedSession(s) || s.Waiting || s.AwaitingJobs {
		return false
	}
	// A persisted progress report (its own jobs were still running) is not
	// a finished turn; for live rows the job overlay above decides.
	if !s.Live && s.turnAwaitsJobs {
		return false
	}
	if s.Status == event.StatusRunning || s.Status == event.StatusPaused {
		return false
	}
	return s.TurnEndedAt.After(d.doneThrough(s.ID))
}

// userOwnedSession is the clients' Manual filter: a user-launched chat, a work
// session the user sent a follow-up message to, or a watch run the user
// answered or messaged.
func userOwnedSession(s SessionSummary) bool {
	return s.Mode == "chat" && s.Origin == OriginUser ||
		s.Mode == "work" && s.HumanFollowUp ||
		s.Origin == OriginWatch && s.HumanParticipated
}

// turnEnd is the end of a session's latest coordinator turn: the event's
// time and seq, one line of its reply, and whether it was a progress report
// while the session's own jobs still ran (session_idle.awaiting_jobs).
type turnEnd struct {
	at         time.Time
	seq        int
	preview    string
	awaitsJobs bool
}

// sessionTurnEnd finds the end of the latest coordinator turn: its idle
// report or error. Any later sign of a new turn (input, a coordinator model
// turn or tool call, a resume, a fork marker) means none has ended since.
func sessionTurnEnd(evs []event.Event) turnEnd {
	var end turnEnd
	for _, ev := range evs {
		coordinator := ev.Actor == "" || ev.Actor == "coordinator"
		switch ev.Type {
		case event.UserInput, event.UserInputDelivered, event.Resumed, event.SessionForked:
			end = turnEnd{}
		case event.ModelTurn, event.ToolCall:
			if coordinator {
				end = turnEnd{}
			}
		case event.SessionIdle:
			if coordinator {
				report, _ := ev.Data["report"].(string)
				awaits, _ := ev.Data["awaiting_jobs"].(bool)
				end = turnEnd{at: ev.TS, seq: ev.Seq, preview: replyPreview(report), awaitsJobs: awaits}
			}
		case event.SessionError:
			if coordinator {
				msg, _ := ev.Data["msg"].(string)
				end = turnEnd{at: ev.TS, seq: ev.Seq, preview: replyPreview("Error: " + msg)}
			}
		}
	}
	return end
}

// replyPreview flattens a markdown reply to one plain line.
func replyPreview(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		line = strings.TrimSpace(line)
		line = strings.TrimLeft(line, "#>")
		line = strings.TrimSpace(line)
		for _, bullet := range []string{"- ", "* ", "+ "} {
			line = strings.TrimPrefix(line, bullet)
		}
		lines[i] = line
	}
	flat := strings.Join(lines, " ")
	flat = strings.NewReplacer("**", "", "__", "", "`", "").Replace(flat)
	return truncateTitle(flat)
}

// SessionDoneMark is the result of MarkSessionDone: the session's explicit
// mark before and after the call (zero when it had none).
type SessionDoneMark struct {
	Previous time.Time
	Current  time.Time
}

// MarkSessionDone settles a session through the given turn-end stamp (kept
// at full precision). Marks only move forward and are clamped to now, so a Done sent from a stale list
// does not settle a later reply; Done also advances the read mark to the
// stamp. With restore (Undo) the mark is set to through exactly, and a zero
// through removes it; the read mark is left alone.
func (m *Manager) MarkSessionDone(project, id string, through time.Time, restore bool) (SessionDoneMark, error) {
	workspace, err := m.resolveProjectWorkspace(project)
	if err != nil {
		return SessionDoneMark{}, err
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return SessionDoneMark{}, err
	}
	if !m.sessionInWorkspace(project, workspace, id) {
		return SessionDoneMark{}, fmt.Errorf("%w %q", ErrUnknownSession, id)
	}
	if through.IsZero() && !restore {
		return SessionDoneMark{}, errors.New("done_through is required")
	}
	// Full precision: a stamp just before a later reply in the same
	// millisecond must not settle it.
	now := time.Now().UTC()
	through = through.UTC()
	if through.After(now) {
		through = now
	}

	m.doneMarkMu.Lock()
	state, ok := loadOrInitDoneMarks(workspace, true)
	if !ok {
		m.doneMarkMu.Unlock()
		return SessionDoneMark{}, errors.New("session done marks are unavailable")
	}
	var out SessionDoneMark
	out.Previous = state.Sessions[id]
	switch {
	case restore && through.IsZero():
		delete(state.Sessions, id)
	case restore || through.After(out.Previous):
		state.Sessions[id] = through
	}
	out.Current = state.Sessions[id]
	var writeErr error
	if !out.Current.Equal(out.Previous) {
		writeErr = writeWorkspaceJSON(workspace, doneMarksFile, state)
	}
	m.doneMarkMu.Unlock()
	if writeErr != nil {
		return SessionDoneMark{}, writeErr
	}
	if !restore {
		if _, err := m.MarkSessionsRead(project, []SessionReadMark{{SessionID: id, ReadThrough: through}}); err != nil {
			log.Printf("ycc: session done: read mark: %v", err)
		}
	}
	return out, nil
}
