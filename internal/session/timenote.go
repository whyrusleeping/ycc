package session

import (
	"context"
	"fmt"
	"time"

	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/tools"
)

// timeGapThreshold is how long after the coordinator's previous model turn
// ended a checkpoint must fall before the next turn is told the current time:
// a resume after a job notification, an answered question, a reopen or a
// long tool call. Shorter gaps get no note, so ordinary turns stay unchanged.
const timeGapThreshold = 5 * time.Minute

// timeNotes is the coordinator's timing context (spec §7.3): the end of its
// latest model turn, which turn end a gap note was already given for, and
// queued deadline warnings. It is folded incrementally from the durable log,
// so a reopened session measures the gap from its last recorded turn.
type timeNotes struct {
	cursor    int
	lastTurn  time.Time // end of the coordinator's latest model turn
	notedTurn time.Time // lastTurn value a gap note was already delivered for
	deadlines []string  // queued deadline warnings (watch runs)
}

// queueDeadlineNote holds a deadline warning for the coordinator's next
// checkpoint. Like coordination notices, it never wakes an idle session.
func (s *Session) queueDeadlineNote(text string) {
	s.timeMu.Lock()
	defer s.timeMu.Unlock()
	s.timing.deadlines = append(s.timing.deadlines, text)
}

// drainTimeNotes returns the timing notes owed at this checkpoint, recording
// each as a system-actor time_note so replay places it where the live loop
// posts it. All timing information enters as tail messages; the system prompt
// and earlier turns are never changed, so provider prompt caches stay valid.
// Checkpoints inside a tool-call batch deliver nothing: their messages are
// posted only when the batch ends, so the stated time could be stale by the
// time the next request is built; the between-turn checkpoint delivers them.
func (s *Session) drainTimeNotes(ctx context.Context, now time.Time) ([]string, error) {
	if engine.InToolBatch(ctx) {
		return nil, nil
	}
	s.timeMu.Lock()
	defer s.timeMu.Unlock()
	if s.log != nil {
		var evs []event.Event
		evs, s.timing.cursor = s.log.SnapshotFrom(s.timing.cursor)
		for _, ev := range evs {
			switch {
			case ev.Type == event.ModelTurn && ev.Actor == "coordinator":
				s.timing.lastTurn = ev.TS
			case ev.Type == event.TimeNote && str(ev.Data, "kind") == "gap":
				s.timing.notedTurn = s.timing.lastTurn
			}
		}
	}
	var out []string
	emit := func(kind, text string, extra map[string]any) error {
		data := map[string]any{"kind": kind, "text": text}
		for k, v := range extra {
			data[k] = v
		}
		s.emitter.EmitAs("system", event.TimeNote, data)
		if err := s.logFailure(); err != nil {
			return fmt.Errorf("session event log failed: %w", err)
		}
		out = append(out, text)
		return nil
	}
	last := s.timing.lastTurn
	if gap := now.Sub(last); !last.IsZero() && gap >= timeGapThreshold && !last.Equal(s.timing.notedTurn) {
		text := gapNoteText(now, gap)
		if err := emit("gap", text, map[string]any{"gap_ms": gap.Milliseconds()}); err != nil {
			return nil, err
		}
		s.timing.notedTurn = last
	}
	pending := s.timing.deadlines
	s.timing.deadlines = nil
	for _, text := range pending {
		if err := emit("watch_deadline", text, nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// gapNoteText tells the coordinator the current time after a long gap.
func gapNoteText(now time.Time, gap time.Duration) string {
	return fmt.Sprintf("[time] It is now %s; %s have passed since your previous turn ended.",
		now.UTC().Format("2006-01-02 15:04 UTC"), tools.FormatElapsed(gap))
}
