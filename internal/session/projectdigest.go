package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/whyrusleeping/ycc/internal/docs"
)

// The "Since you last looked" digest (spec §18.5) summarizes what changed in a
// project's backlog and work loop since the user last looked, from daemon state
// alone (no model turn). Task files record only a day-granular `updated`, so
// the daemon keeps a status journal beside the event logs: for each task, its
// status and when it entered it. Each digest request scans the backlog and
// dates a status the journal has not seen by its file's mtime, clamped to the
// interval since the previous scan. The seen mark, shared by every client like
// session read marks, is the default baseline.

const projectDigestFile = "project-digest.json"

// projectDigestDefaultWindow is the baseline before the first seen mark.
const projectDigestDefaultWindow = 24 * time.Hour

// digestJournalEntry is one task's journal entry: its status and when it
// entered it, and, while it is an open owner task, when it became one.
type digestJournalEntry struct {
	Status     docs.Status `json:"status"`
	Since      time.Time   `json:"since"`
	OwnerSince time.Time   `json:"owner_since,omitempty"`
}

type projectDigestState struct {
	SeenThrough time.Time                     `json:"seen_through,omitempty"`
	ScannedAt   time.Time                     `json:"scanned_at,omitempty"`
	Tasks       map[string]digestJournalEntry `json:"tasks"`
}

// DigestTask is one task row of a project digest.
type DigestTask struct {
	ID        string
	Title     string
	Status    string
	// When the task entered Status, or for OwnerTasks when it became an open
	// owner task (estimated, see above).
	ChangedAt time.Time
	Owner     bool
}

// DigestLoop summarizes the project's latest work loop.
type DigestLoop struct {
	State       string
	Outcome     string
	StartedAt   time.Time
	FinishedAt  time.Time
	SessionsRun int
	Completed   int
	Blocked     int
	InReview    int
}

// ProjectDigest is what changed in a project after Since.
type ProjectDigest struct {
	Since       time.Time // the baseline used
	AsOf        time.Time // daemon time of the scan; MarkProjectDigestSeen takes it
	SeenThrough time.Time // the project's seen mark; zero before the first
	Changed     bool      // anything below changed after Since
	Completed   []DigestTask
	Blocked     []DigestTask
	InReview    []DigestTask
	// OwnerTasks lists every open owner task; ChangedAt after Since marks new
	// ones.
	OwnerTasks []DigestTask
	// Loop is the latest work loop while it is active or when it started or
	// finished after Since; nil otherwise.
	Loop *DigestLoop
}

// observeTaskStatuses updates the journal from the current backlog and reports
// whether it changed. mtime gives each task file's modification time (zero when
// unknown). A status the journal already holds keeps its date, as does an
// owner task that stays open. A new status, or a task newly an open owner
// task, is dated by the file's mtime (in milliseconds, like every stamp here),
// kept within (floor, now]: floor is the later of the previous scan and the seen
// mark, both made by scans that still saw the old state, and now (this scan's
// as_of) is after floor. On the first scan the mtime is instead capped at the
// end of the task's `updated` day, so a fresh clone, whose files all share one
// mtime, does not read as all new.
func observeTaskStatuses(state *projectDigestState, tasks []*docs.Task, mtime func(*docs.Task) time.Time, now time.Time) bool {
	changed := false
	firstScan := state.ScannedAt.IsZero()
	floor := laterOf(state.ScannedAt, state.SeenThrough)
	date := func(t *docs.Task) time.Time {
		at := mtime(t).UTC().Truncate(time.Millisecond)
		if at.IsZero() || at.After(now) {
			at = now
		}
		if firstScan {
			if day, err := time.ParseInLocation("2006-01-02", t.Updated, time.UTC); err == nil {
				if end := day.Add(24 * time.Hour); end.Before(at) {
					at = end
				}
			}
		} else if !at.After(floor) {
			at = floor.Add(time.Millisecond)
		}
		return at
	}
	seen := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		seen[t.ID] = true
		entry, ok := state.Tasks[t.ID]
		openOwner := t.IsOwnerTask() && t.Status != docs.StatusDone
		statusChanged := !ok || entry.Status != t.Status
		ownerChanged := openOwner == entry.OwnerSince.IsZero()
		if !statusChanged && !ownerChanged {
			continue
		}
		at := date(t)
		if statusChanged {
			entry.Status, entry.Since = t.Status, at
		}
		if !openOwner {
			entry.OwnerSince = time.Time{}
		} else if entry.OwnerSince.IsZero() {
			entry.OwnerSince = at
		}
		state.Tasks[t.ID] = entry
		changed = true
	}
	for id := range state.Tasks {
		if !seen[id] {
			delete(state.Tasks, id)
			changed = true
		}
	}
	state.ScannedAt = now
	return changed
}

// deriveProjectDigest builds the digest from the journal, the backlog and the
// latest work loop (nil when none has run): what changed in (since, now], now
// being the scan's as_of. A loop event after now waits for the next digest, so
// marking this one seen cannot repeat or hide it.
func deriveProjectDigest(state projectDigestState, tasks []*docs.Task, loop *WorkLoop, since, now time.Time) ProjectDigest {
	out := ProjectDigest{Since: since, AsOf: now, SeenThrough: state.SeenThrough}
	inWindow := func(t time.Time) bool { return t.After(since) && !t.After(now) }
	for _, t := range tasks {
		entry, ok := state.Tasks[t.ID]
		if !ok {
			continue
		}
		row := DigestTask{ID: t.ID, Title: t.Title, Status: string(t.Status), ChangedAt: entry.Since, Owner: t.IsOwnerTask()}
		if !entry.OwnerSince.IsZero() {
			owner := row
			owner.ChangedAt = entry.OwnerSince
			out.OwnerTasks = append(out.OwnerTasks, owner)
			if inWindow(entry.OwnerSince) {
				out.Changed = true
			}
		}
		if !inWindow(entry.Since) {
			continue
		}
		switch t.Status {
		case docs.StatusDone:
			out.Completed = append(out.Completed, row)
		case docs.StatusBlocked:
			out.Blocked = append(out.Blocked, row)
		case docs.StatusInReview:
			out.InReview = append(out.InReview, row)
		default:
			continue
		}
		out.Changed = true
	}
	for _, list := range [][]DigestTask{out.Completed, out.Blocked, out.InReview, out.OwnerTasks} {
		sort.SliceStable(list, func(i, j int) bool {
			if !list[i].ChangedAt.Equal(list[j].ChangedAt) {
				return list[i].ChangedAt.After(list[j].ChangedAt)
			}
			return list[i].ID > list[j].ID
		})
	}
	// The loop as it stood at as_of: one started later waits, and one that
	// finished later is still running.
	if loop != nil && !loop.StartedAt.After(now) {
		state, outcome, finishedAt := loop.State, loop.Outcome, loop.FinishedAt
		if finishedAt.After(now) {
			state, outcome, finishedAt = "running", "", time.Time{}
		}
		active := state != "finished"
		started := inWindow(loop.StartedAt)
		finished := !finishedAt.IsZero() && inWindow(finishedAt)
		if active || started || finished {
			out.Loop = &DigestLoop{
				State: state, Outcome: outcome,
				StartedAt: loop.StartedAt, FinishedAt: finishedAt,
				SessionsRun: loop.SessionsRun,
				Completed:   len(loop.Completed), Blocked: len(loop.Blocked), InReview: len(loop.InReview),
			}
		}
		if started || finished {
			out.Changed = true
		}
	}
	return out
}

func loadProjectDigestState(workspace string) projectDigestState {
	state := projectDigestState{Tasks: map[string]digestJournalEntry{}}
	data, err := os.ReadFile(filepath.Join(workspace, ".ycc", projectDigestFile))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("ycc: project digest: %v", err)
		}
		return state
	}
	if err := json.Unmarshal(data, &state); err != nil {
		// The journal is a convenience; an unreadable one starts over.
		log.Printf("ycc: project digest: replacing unreadable file: %v", err)
		return projectDigestState{Tasks: map[string]digestJournalEntry{}}
	}
	if state.Tasks == nil {
		state.Tasks = map[string]digestJournalEntry{}
	}
	return state
}

// ProjectDigest scans the project's backlog into its status journal and
// returns what changed after since; a zero since uses the project's seen mark,
// or the last 24 hours before the first mark.
func (m *Manager) ProjectDigest(project string, since time.Time) (ProjectDigest, error) {
	workspace, err := m.resolveProjectWorkspace(project)
	if err != nil {
		return ProjectDigest{}, err
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return ProjectDigest{}, err
	}
	// The lock covers the scan, and now is taken before it, so a change the
	// scan misses postdates this digest's as_of and every earlier scan.
	m.projectDigestMu.Lock()
	defer m.projectDigestMu.Unlock()
	state := loadProjectDigestState(workspace)
	// as_of must follow the previous scan and the seen mark, so a change dated
	// just after them still falls within this digest.
	now := time.Now().UTC().Truncate(time.Millisecond)
	for floor := laterOf(state.ScannedAt, state.SeenThrough); !now.After(floor) && floor.Sub(now) < time.Second; {
		time.Sleep(time.Millisecond)
		now = time.Now().UTC().Truncate(time.Millisecond)
	}
	store := m.backlogStore(workspace)
	tasks, err := store.ListMetadata()
	if err != nil {
		return ProjectDigest{}, fmt.Errorf("read backlog: %w", err)
	}
	loop, err := m.GetWorkLoop(project)
	if err != nil {
		return ProjectDigest{}, err
	}
	// Only a changed journal is written: an older ScannedAt on disk merely
	// loosens the clamp for later changes. A failed write costs precision only.
	if observeTaskStatuses(&state, tasks, fileMtime, now) {
		if err := writeWorkspaceJSON(workspace, projectDigestFile, state); err != nil {
			log.Printf("ycc: project digest: %v", err)
		}
	}
	if since.IsZero() {
		since = state.SeenThrough
	}
	if since.IsZero() {
		since = now.Add(-projectDigestDefaultWindow)
	}
	return deriveProjectDigest(state, tasks, loop, since.UTC(), now), nil
}

// MarkProjectDigestSeen advances the project's seen mark to t. The mark only
// moves forward and is clamped to now. It returns the resulting mark.
func (m *Manager) MarkProjectDigestSeen(project string, t time.Time) (time.Time, error) {
	workspace, err := m.resolveProjectWorkspace(project)
	if err != nil {
		return time.Time{}, err
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return time.Time{}, err
	}
	m.projectDigestMu.Lock()
	defer m.projectDigestMu.Unlock()
	now := time.Now().UTC().Truncate(time.Millisecond)
	t = t.UTC().Truncate(time.Millisecond)
	if t.After(now) {
		t = now
	}
	state := loadProjectDigestState(workspace)
	if !t.After(state.SeenThrough) {
		return state.SeenThrough, nil
	}
	state.SeenThrough = t
	if err := writeWorkspaceJSON(workspace, projectDigestFile, state); err != nil {
		return time.Time{}, err
	}
	return t, nil
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func fileMtime(t *docs.Task) time.Time {
	if t.Path == "" {
		return time.Time{}
	}
	info, err := os.Stat(t.Path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}
