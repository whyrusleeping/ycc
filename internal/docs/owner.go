package docs

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// AssigneeOwner marks a task as the human owner's: an action only the user can
// take (buy a service, create an account, run sudo on a host, give a verdict).
// Agent tasks that need it list it in depends_on.
const AssigneeOwner = "owner"

// ErrOwnerCompletionNeedsNote refuses a plain status change to done on an open
// owner task: the user completes it with an outcome note (CompleteOwner).
var ErrOwnerCompletionNeedsNote = errors.New("an owner task is completed with an outcome note, not a plain status change")

// ErrOwnerTaskFinalization refuses an agent's task finalization (commit) of an
// owner task: the user completes it, and its recorded outcome note must stay.
var ErrOwnerTaskFinalization = errors.New("an owner task is completed by the user with an outcome note, not by an agent commit; commit its file with another task (paths) instead")

// IsOwnerTask reports whether the task is assigned to the human owner.
func (t *Task) IsOwnerTask() bool { return t.Assignee == AssigneeOwner }

// ParseAssignee validates an assignee value: "owner", or empty for an agent task.
func ParseAssignee(s string) (string, error) {
	switch s = strings.TrimSpace(s); s {
	case "", AssigneeOwner:
		return s, nil
	default:
		return "", fmt.Errorf("invalid assignee %q (want %q, or empty for an agent task)", s, AssigneeOwner)
	}
}

// SectionContent returns the trimmed content of body's "## <name>" sections
// (case-insensitive), joined by blank lines; empty when absent.
func SectionContent(body, name string) string { return collectSectionContent(body, name) }

const ownerSummaryMaxRunes = 240

var (
	mdLinkRe    = regexp.MustCompile(`!?\[([^\]]+)\]\([^)]+\)`)
	mdOrdListRe = regexp.MustCompile(`^\d+\.\s+`)
)

// OwnerSummary extracts a short plain-text excerpt of an owner task's body for
// "Your tasks" cards. It prefers the Description section when present and skips
// Work log / Outcome sections otherwise.
func OwnerSummary(body string) string {
	src := SectionContent(body, "Description")
	if src == "" {
		var kept []string
		skip := false
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "## ") {
				heading := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
				skip = heading == "work log" || heading == "outcome"
				continue
			}
			if !skip {
				kept = append(kept, line)
			}
		}
		src = strings.Join(kept, "\n")
	}
	var parts []string
	for _, line := range strings.Split(src, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "```") || s == "---" || s == "***" {
			continue
		}
		for strings.HasPrefix(s, ">") {
			s = strings.TrimSpace(strings.TrimPrefix(s, ">"))
		}
		for _, prefix := range []string{"- ", "* ", "+ "} {
			if strings.HasPrefix(s, prefix) {
				s = strings.TrimSpace(strings.TrimPrefix(s, prefix))
				break
			}
		}
		s = mdOrdListRe.ReplaceAllString(s, "")
		s = mdLinkRe.ReplaceAllString(s, "$1")
		s = strings.NewReplacer("`", "", "**", "", "__", "").Replace(s)
		s = strings.Join(strings.Fields(s), " ")
		if s != "" {
			parts = append(parts, s)
		}
	}
	text := strings.Join(parts, " ")
	runes := []rune(text)
	if len(runes) <= ownerSummaryMaxRunes {
		return text
	}
	cut := ownerSummaryMaxRunes - 1
	for i := cut; i > ownerSummaryMaxRunes-40 && i > 0; i-- {
		if runes[i] == ' ' {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(runes[:cut]), " ,;:-") + "…"
}

// CompleteOwner marks an owner task done, recording the user's note as its
// Outcome section so dependents' agents can read what was done.
func (s *Store) CompleteOwner(id, note string) (*Task, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, fmt.Errorf("an outcome note is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.getLocked(id)
	if err != nil {
		return nil, err
	}
	if !t.IsOwnerTask() {
		return nil, fmt.Errorf("task %s is not an owner task", t.ID)
	}
	if t.Status == StatusDone {
		return nil, fmt.Errorf("task %s is already done", t.ID)
	}
	t.RecordOwnerOutcome(note)
	t.Updated = time.Now().Format("2006-01-02")
	if err := s.write(t); err != nil {
		return nil, err
	}
	return t, nil
}

// RecordOwnerOutcome marks t done with the user's note as its Outcome section.
// The caller has checked that note is not blank.
func (t *Task) RecordOwnerOutcome(note string) {
	t.Status = StatusDone
	t.Body = upsertSection(t.Body, "## Outcome", demoteHeadings(strings.TrimSpace(note)))
}

// demoteHeadings turns the note's level-1 and level-2 Markdown headings into
// level-3 ones, so a heading inside the note does not end its Outcome section.
func demoteHeadings(note string) string {
	lines := strings.Split(note, "\n")
	for i, line := range lines {
		// The same whitespace rule the section reader uses (collectSectionContent).
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") || strings.HasPrefix(trimmed, "## ") || trimmed == "#" || trimmed == "##" {
			lines[i] = "### " + strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
		}
	}
	return strings.Join(lines, "\n")
}

// OwnerItem is one open owner task with the open tasks waiting on it.
type OwnerItem struct {
	Task *Task
	// Unblocks lists the open tasks that depend on Task directly or through
	// other open tasks, in id order.
	Unblocks []*Task
}

// OwnerQueue returns the open (not done) owner tasks among tasks, each with
// the open tasks it unblocks, ordered by that count (most first), then
// priority and id.
func OwnerQueue(tasks []*Task) []OwnerItem {
	dependents := map[string][]*Task{}
	for _, t := range tasks {
		if t.Status == StatusDone {
			continue
		}
		for _, dep := range t.DependsOn {
			dep = NormalizeID(dep)
			dependents[dep] = append(dependents[dep], t)
		}
	}
	var out []OwnerItem
	for _, t := range tasks {
		if !t.IsOwnerTask() || t.Status == StatusDone {
			continue
		}
		seen := map[string]bool{t.ID: true}
		var unblocks []*Task
		queue := []string{t.ID}
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			for _, d := range dependents[id] {
				if !seen[d.ID] {
					seen[d.ID] = true
					unblocks = append(unblocks, d)
					queue = append(queue, d.ID)
				}
			}
		}
		sort.Slice(unblocks, func(i, j int) bool { return unblocks[i].ID < unblocks[j].ID })
		out = append(out, OwnerItem{Task: t, Unblocks: unblocks})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if len(a.Unblocks) != len(b.Unblocks) {
			return len(a.Unblocks) > len(b.Unblocks)
		}
		if a.Task.Priority != b.Task.Priority {
			return a.Task.Priority < b.Task.Priority
		}
		return a.Task.ID < b.Task.ID
	})
	return out
}
