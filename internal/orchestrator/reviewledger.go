package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/tools"
)

// A task's review ledger keeps every reviewer finding of this session under a
// stable id with a disposition, so later rounds carry only the unresolved
// accepted blocker/major findings and reviewers stop restating settled ones.
// It also runs the review-round circuit breaker (spec §10).

// Finding dispositions. A new finding is accepted until the coordinator
// disputes, defers or merges it, or a later round shows it fixed.
const (
	dispositionAccepted  = "accepted"
	dispositionDisputed  = "disputed"
	dispositionFixed     = "fixed"
	dispositionDeferred  = "deferred"
	dispositionDuplicate = "duplicate"
)

// verdictUnavailable marks a reviewer slot whose run failed (provider outage,
// cancellation): it produced no review, not a finding.
const verdictUnavailable = "unavailable"

// Circuit-breaker decisions recorded with review_decision.
const (
	breakerCommit   = "commit"
	breakerInReview = "in_review"
	breakerSplit    = "split"
	breakerBlock    = "block"
	breakerContinue = "continue"
)

type ledgerFinding struct {
	id, severity, message string
	disposition, note     string
	reviewers             []string // display labels, for humans
	slots                 []string // reviewer slots that raised it
	firstRound, lastRound int
	restated              int // later raisings of the same finding
}

// unresolved reports whether f still needs a revision: an accepted
// blocker/major finding.
func (f *ledgerFinding) unresolved() bool {
	return f.disposition == dispositionAccepted && blockingSeverity(f.severity)
}

type reviewLedger struct {
	findings []*ledgerFinding
	byID     map[string]*ledgerFinding
	byKey    map[string]*ledgerFinding
	// rounds counts review rounds with at least one available reviewer;
	// verdictsAccepted says whether the latest one's verdicts accept: every
	// available reviewer accepted, or the round is ready to deploy one
	// snapshot (see accepted). inFlight reserves the round being reviewed.
	rounds           int
	verdictsAccepted bool
	inFlight         bool
	// limit is the round count continue and split decisions allow; below the
	// cap it is unused. extensions counts those decisions, and continueReason
	// and splits keep them from repeating.
	limit          int
	extensions     int
	continueReason string
	splits         []string
	// decision is the latest circuit-breaker decision, recorded after round
	// decisionRound.
	decision      string
	decisionRound int
	// fixedNow and restatedNow name findings the latest round fixed or
	// restated, for the coordinator's round note.
	fixedNow, restatedNow []string
}

func blockingSeverity(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "blocker", "major", "critical":
		return true
	}
	return false
}

var severityRank = map[string]int{"nit": 1, "suggestion": 1, "minor": 2, "major": 3, "critical": 4, "blocker": 4}

// findingKey normalizes a finding message so a verbatim or lightly reworded
// restatement (case, punctuation, spacing) matches the original.
func findingKey(message string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(message) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
		} else {
			space = true
		}
	}
	return b.String()
}

// reviewLedgerFor returns taskID's ledger, creating it; d.mu must be held.
func (d *Deps) reviewLedgerFor(taskID string) *reviewLedger {
	if d.ledgers == nil {
		d.ledgers = map[string]*reviewLedger{}
	}
	l := d.ledgers[taskID]
	if l == nil {
		l = &reviewLedger{byID: map[string]*ledgerFinding{}, byKey: map[string]*ledgerFinding{}}
		d.ledgers[taskID] = l
	}
	return l
}

// breakerLimit is the round count after which an unaccepted round trips the
// breaker; 0 disables it.
func (l *reviewLedger) breakerLimit(cap int) int {
	if cap <= 0 {
		return 0
	}
	return max(cap, l.limit)
}

// tripped reports whether the breaker refuses another ordinary review or
// revision round: the round limit is reached and the latest round was not
// accepted.
func (l *reviewLedger) tripped(cap int) bool {
	limit := l.breakerLimit(cap)
	return limit > 0 && l.rounds >= limit && !l.accepted()
}

// accepted reports whether the task's review stands accepted: the latest
// round's verdicts accept and no unresolved accepted blocker/major finding
// remains, so a prior dissent survives its reviewer's outage and a finding
// reopened after the round withdraws the acceptance.
func (l *reviewLedger) accepted() bool {
	return l.verdictsAccepted && len(l.unresolvedIDs()) == 0
}

// commitGated reports whether commit needs a recorded commit decision: the
// configured cap is reached without acceptance, and no commit decision
// follows the latest round. A continue or split grant does not lift it.
func (l *reviewLedger) commitGated(cap int) bool {
	if cap <= 0 || l.rounds < cap || l.accepted() {
		return false
	}
	// A commit decision holds only while no finding was reopened since.
	return l.decision != breakerCommit || l.decisionRound != l.rounds || len(l.unresolvedIDs()) > 0
}

// unresolvedIDs lists the unresolved accepted blocker/major findings.
func (l *reviewLedger) unresolvedIDs() []string {
	var ids []string
	for _, f := range l.findings {
		if f.unresolved() {
			ids = append(ids, f.id)
		}
	}
	return ids
}

// recordFinding adds or matches one reviewer finding of round and annotates
// f with its ledger id and disposition; d.mu must be held.
func (l *reviewLedger) recordFinding(round int, reviewer, slot string, f *finding) {
	var entry *ledgerFinding
	if id := strings.ToUpper(strings.TrimSpace(f.ID)); id != "" {
		entry = l.byID[id]
	}
	key := findingKey(f.Message)
	if entry == nil && key != "" {
		entry = l.byKey[key]
	}
	severity := strings.ToLower(strings.TrimSpace(f.Severity))
	if severity == "" {
		severity = "unknown"
	}
	if entry == nil {
		entry = &ledgerFinding{id: fmt.Sprintf("F%d", len(l.findings)+1), severity: severity, message: f.Message,
			disposition: dispositionAccepted, firstRound: round, lastRound: round, reviewers: []string{reviewer}, slots: []string{slot}}
		l.findings = append(l.findings, entry)
		l.byID[entry.id] = entry
	} else {
		if entry.lastRound < round {
			// The latest restatement describes the current snapshot.
			entry.restated++
			entry.message = f.Message
			l.restatedNow = append(l.restatedNow, entry.id)
		}
		entry.lastRound = round
		if severityRank[severity] > severityRank[entry.severity] {
			entry.severity = severity
		}
		if !slices.Contains(entry.reviewers, reviewer) {
			entry.reviewers = append(entry.reviewers, reviewer)
		}
		if !slices.Contains(entry.slots, slot) {
			entry.slots = append(entry.slots, slot)
		}
		if entry.disposition == dispositionFixed {
			// Raised again after it was fixed: a regression or an unfinished fix.
			entry.disposition, entry.note = dispositionAccepted, fmt.Sprintf("reopened in round %d", round)
		}
	}
	if key != "" {
		l.byKey[key] = entry
	}
	f.ID, f.Disposition, f.Restated = entry.id, entry.disposition, entry.firstRound < round
}

// beginRound clears the per-round notes; d.mu must be held.
func (l *reviewLedger) beginRound() {
	l.fixedNow, l.restatedNow = nil, nil
}

// recordReview applies one available review of round to the ledger: its
// findings and the prior findings it reports resolved. d.mu must be held.
func (l *reviewLedger) recordReview(round int, reviewer, slot string, rv *review) {
	for i := range rv.Findings {
		l.recordFinding(round, reviewer, slot, &rv.Findings[i])
	}
	for _, id := range rv.Resolved {
		if f := l.byID[strings.ToUpper(strings.TrimSpace(id))]; f != nil && f.disposition == dispositionAccepted && f.lastRound < round {
			f.disposition, f.note = dispositionFixed, fmt.Sprintf("%s verified it fixed in round %d", reviewer, round)
			l.fixedNow = append(l.fixedNow, f.id)
		}
	}
}

// finishRound closes a round after every reviewer finished. A round where
// every slot was unavailable produced no review and is not counted. A prior
// accepted finding none of whose reviewer slots restated it in a round they
// all reviewed with a structured verdict counts as fixed; a replacement
// reviewer (a new slot) must list it in resolved instead.
func (l *reviewLedger) finishRound(round int, results []reviewResult) {
	reviewed := map[string]bool{}
	for _, r := range results {
		switch r.rv.Verdict {
		case "accept", verdictReadyToDeploy, "revise":
			reviewed[r.slot] = true
		}
	}
	o := summarizeReviewRound(results)
	if o.available == 0 {
		return
	}
	l.rounds = round
	for _, f := range l.findings {
		if f.disposition != dispositionAccepted || f.lastRound >= round {
			continue
		}
		all := true
		for _, slot := range f.slots {
			all = all && reviewed[slot]
		}
		if all {
			f.disposition, f.note = dispositionFixed, fmt.Sprintf("not restated by its reviewers in round %d", round)
			l.fixedNow = append(l.fixedNow, f.id)
		}
	}
	// Ready-to-deploy verdicts accept only as a valid ready round: bound
	// reviews of one snapshot.
	l.verdictsAccepted = o.accepts == o.available || o.readyToDeploy()
}

func clip(s string, n int) string {
	s = singleLine(s)
	if len(s) <= n {
		return s
	}
	return validUTF8Prefix(s, n) + "…"
}

// reviewerSection is the ledger as reviewers of a later round see it: the
// unresolved accepted blocker/major findings to verify, and the settled ones
// not to restate. It is "" before any counted round. d.mu must be held.
func (l *reviewLedger) reviewerSection(taskID string) string {
	if l.rounds == 0 || len(l.findings) == 0 {
		return ""
	}
	var open, settled strings.Builder
	for _, f := range l.findings {
		switch {
		case f.unresolved():
			fmt.Fprintf(&open, "- %s [%s] %s\n", f.id, f.severity, clip(f.message, 400))
		case f.disposition != dispositionAccepted:
			fmt.Fprintf(&settled, "- %s %s: %s", f.id, f.disposition, clip(f.message, 160))
			if f.note != "" {
				fmt.Fprintf(&settled, " (%s)", clip(f.note, 160))
			}
			settled.WriteString("\n")
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "REVIEW FINDING LEDGER (task %s, after review round %d):\n", taskID, l.rounds)
	if open.Len() > 0 {
		b.WriteString("Unresolved accepted blocker/major findings: verify each in this snapshot; restate a remaining one with its id, or list it in resolved once fixed.\n")
		b.WriteString(open.String())
	} else {
		b.WriteString("No unresolved accepted blocker/major findings.\n")
	}
	if settled.Len() > 0 {
		b.WriteString("Settled findings: do not restate one unless this snapshot regresses it or you have new evidence (then use its id).\n")
		b.WriteString(settled.String())
	}
	const maxSection, marker = 8 * 1024, "\n…[ledger truncated]"
	if b.Len() > maxSection {
		return validUTF8Prefix(b.String(), maxSection-len(marker)) + marker
	}
	return b.String()
}

// coordinatorNote summarizes the round for the coordinator: the ledger state
// and the breaker's next step. d.mu must be held.
func (l *reviewLedger) coordinatorNote(taskID string, cap int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nREVIEW LEDGER task %s: %d counted review round(s)", taskID, l.rounds)
	if limit := l.breakerLimit(cap); limit > 0 {
		fmt.Fprintf(&b, ", round limit %d", limit)
	}
	b.WriteString(".\n")
	var unresolved []string
	counts := map[string]int{}
	for _, f := range l.findings {
		counts[f.disposition]++
		if f.unresolved() {
			unresolved = append(unresolved, fmt.Sprintf("%s [%s] %s", f.id, f.severity, clip(f.message, 200)))
		}
	}
	if len(unresolved) > 0 {
		b.WriteString("Unresolved accepted blocker/major findings:\n- " + strings.Join(unresolved, "\n- ") + "\n")
	}
	if len(l.fixedNow) > 0 {
		b.WriteString("Fixed this round: " + strings.Join(l.fixedNow, ", ") + "\n")
	}
	var settled []string
	for _, id := range l.restatedNow {
		if f := l.byID[id]; f != nil && f.disposition != dispositionAccepted && !slices.Contains(settled, id) {
			settled = append(settled, id+" ("+f.disposition+")")
		}
	}
	if len(settled) > 0 {
		b.WriteString("Restated settled findings (no revision needed unless you reconsider them): " + strings.Join(settled, ", ") + "\n")
	}
	var parts []string
	for _, disp := range []string{dispositionAccepted, dispositionFixed, dispositionDisputed, dispositionDeferred, dispositionDuplicate} {
		if counts[disp] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[disp], disp))
		}
	}
	if len(parts) > 0 {
		b.WriteString("Ledger totals: " + strings.Join(parts, ", ") + ". Record findings you reject or postpone with review_decision dispositions (disputed, deferred, duplicate); later rounds then stop carrying them.\n")
	}
	if l.tripped(cap) {
		fmt.Fprintf(&b, "REVIEW CIRCUIT BREAKER: %d review rounds without acceptance (limit %d). Do not start another ordinary revision round: "+
			"re_review, spawn_reviewers, spawn_implementer and send_to_implementer for this task are refused, and commit needs a commit "+
			"decision, until review_decision records commit (criteria met; dispute or defer the remaining findings first), in_review "+
			"(remaining findings or an evidence gate this session cannot close), split (a tractable subproblem moved to a new task), "+
			"block (a genuine external blocker), or continue (one more round with a stated change of approach).", l.rounds, l.breakerLimit(cap))
	}
	return strings.TrimRight(b.String(), "\n")
}

// beginReviewRound reserves the next review round of taskID for tool and
// returns its number, or a refusal: the breaker tripped, or another round of
// the task is still running. Every reservation ends with ledgerFinishRound or
// abortReviewRound.
func (d *Deps) beginReviewRound(tool, taskID string) (int, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.reviewLedgerFor(taskID)
	if l.inFlight {
		return 0, fmt.Sprintf("%s: a review round of task %s is still running; wait for its verdicts first", tool, taskID)
	}
	if refusal := l.breakerRefusal(tool, taskID, d.ReviewRoundCap); refusal != "" {
		return 0, refusal
	}
	l.inFlight = true
	l.beginRound()
	return l.rounds + 1, ""
}

// abortReviewRound releases a reservation whose round did not run.
func (d *Deps) abortReviewRound(taskID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reviewLedgerFor(taskID).inFlight = false
}

// ledgerRecordReview applies one finished review to taskID's ledger.
func (d *Deps) ledgerRecordReview(taskID string, round int, reviewer, slot string, rv *review) {
	if rv.Verdict == verdictUnavailable {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reviewLedgerFor(taskID).recordReview(round, reviewer, slot, rv)
}

// ledgerRound is a finished round's ledger note for the coordinator, whether
// the circuit breaker tripped, and the unresolved accepted blocker/major
// findings left.
type ledgerRound struct {
	note       string
	tripped    bool
	unresolved []string
}

// ledgerFinishRound closes the round, releases its reservation, and
// summarizes it for the coordinator.
func (d *Deps) ledgerFinishRound(taskID string, round int, results []reviewResult) ledgerRound {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.reviewLedgerFor(taskID)
	l.inFlight = false
	l.finishRound(round, results)
	if l.rounds == 0 {
		return ledgerRound{}
	}
	return ledgerRound{note: l.coordinatorNote(taskID, d.ReviewRoundCap), tripped: l.tripped(d.ReviewRoundCap), unresolved: l.unresolvedIDs()}
}

// ledgerReviewerSection is taskID's ledger for reviewers ("" before a round).
func (d *Deps) ledgerReviewerSection(taskID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if l := d.ledgers[taskID]; l != nil {
		return l.reviewerSection(taskID)
	}
	return ""
}

// ledgerUnresolved lists taskID's unresolved accepted blocker/major findings.
func (d *Deps) ledgerUnresolved(taskID string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if l := d.ledgers[taskID]; l != nil {
		return l.unresolvedIDs()
	}
	return nil
}

// ledgerImplementerSection lists taskID's unresolved accepted blocker/major
// findings for a revision handoff, or "".
func (d *Deps) ledgerImplementerSection(taskID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.ledgers[taskID]
	if l == nil {
		return ""
	}
	var b strings.Builder
	for _, f := range l.findings {
		if f.unresolved() {
			fmt.Fprintf(&b, "- %s [%s] %s\n", f.id, f.severity, clip(f.message, 400))
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return validUTF8Prefix("Unresolved accepted review findings (review ledger):\n"+b.String(), 8*1024)
}

func (l *reviewLedger) breakerRefusal(tool, taskID string, cap int) string {
	if !l.tripped(cap) {
		return ""
	}
	return fmt.Sprintf("%s: review circuit breaker for task %s: %d review rounds without acceptance (limit %d). "+
		"Record a decision with review_decision first: commit, in_review, split, block, or continue (one more round with a stated change of approach).",
		tool, taskID, l.rounds, l.breakerLimit(cap))
}

// breakerRefusal is the error for a tool that would start another ordinary
// revision round on a task whose breaker tripped, or "".
func (d *Deps) breakerRefusal(tool, taskID string) string {
	taskID = canonicalTaskID(d, taskID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if l := d.ledgers[taskID]; l != nil {
		return l.breakerRefusal(tool, taskID, d.ReviewRoundCap)
	}
	return ""
}

// commitBreakerRefusal refuses the commit of a task that reached the round cap
// without acceptance unless review_decision recorded commit after its latest
// round.
func (d *Deps) commitBreakerRefusal(taskID string) string {
	taskID = canonicalTaskID(d, taskID)
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.ledgers[taskID]
	if l == nil || !l.commitGated(d.ReviewRoundCap) {
		return ""
	}
	return fmt.Sprintf("review circuit breaker for task %s: %d review rounds without acceptance; record review_decision decision=commit "+
		"(after disputing or deferring the remaining findings) before committing", taskID, l.rounds)
}

func reviewDecision(d *Deps) *gollama.Tool {
	dispositions := []string{dispositionAccepted, dispositionDisputed, dispositionFixed, dispositionDeferred, dispositionDuplicate}
	decisions := []string{breakerCommit, breakerInReview, breakerSplit, breakerBlock, breakerContinue}
	return &gollama.Tool{
		Name: "review_decision",
		Description: "Update this task's review finding ledger and record review circuit-breaker decisions. dispositions " +
			"mark ledger findings (ids from review results) disputed, deferred, duplicate, fixed, or accepted, each with a note; " +
			"only unresolved accepted blocker/major findings are carried to later rounds. After the review-round limit without " +
			"acceptance, re_review, spawn_reviewers, spawn_implementer and send_to_implementer are refused, and commit needs a " +
			"commit decision. Decisions: commit (criteria met; no accepted blocker/major finding remains), in_review (sets the " +
			"status and records remaining findings or the evidence gate; unattended runs use it only for gates this session " +
			"cannot close, never for the round count alone), block (genuine external blocker; sets the status), split (names a " +
			"new task already created for the subproblem) or continue (a changed approach, not a repeat); split and continue " +
			"each allow one more round, up to the limit again in total.",
		Params: tools.Obj(map[string]any{
			"task_id": tools.StrProp("task id"),
			"dispositions": map[string]any{
				"type":        "array",
				"description": "ledger findings to mark",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":          tools.StrProp("ledger finding id, e.g. F2"),
						"disposition": map[string]any{"type": "string", "enum": dispositions},
						"note":        tools.StrProp("why: the counter-evidence, the follow-up task, or the finding it duplicates"),
					},
					"required": []string{"id", "disposition", "note"},
				},
			},
			"decision":      map[string]any{"type": "string", "enum": decisions, "description": "circuit-breaker decision"},
			"reason":        tools.StrProp("required with decision: the criteria evidence, remaining findings or gate, blocker, or changed approach"),
			"split_task_id": tools.StrProp("split only: the task created for the subproblem"),
		}, "task_id"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			raw, _ := tools.GetString(params, "task_id")
			t, err := d.Docs.Get(raw)
			if err != nil {
				return tools.ErrResult("review_decision: %v", err), nil
			}
			decision, _ := tools.GetString(params, "decision")
			reason, _ := tools.GetString(params, "reason")
			reason = strings.TrimSpace(reason)
			splitID, _ := tools.GetString(params, "split_task_id")
			marks := tools.GetMapSlice(params, "dispositions")
			if decision == "" && len(marks) == 0 {
				return tools.ErrResult("review_decision: supply dispositions or a decision"), nil
			}
			if decision != "" && !slices.Contains(decisions, decision) {
				return tools.ErrResult("review_decision: unknown decision %q", decision), nil
			}
			if decision != "" && reason == "" {
				return tools.ErrResult("review_decision: a decision needs a reason"), nil
			}
			var split *docs.Task
			if decision == breakerSplit {
				if split, err = d.Docs.Get(splitID); err != nil || split.ID == t.ID || split.Status == docs.StatusDone {
					return tools.ErrResult("review_decision: split needs split_task_id naming an open task created for the subproblem"), nil
				}
			}
			if holder := d.claimFocus(t.ID); holder != "" {
				return heldError("review_decision", t.ID, holder), nil
			}

			d.mu.Lock()
			l := d.ledgers[t.ID]
			fail := func(format string, args ...any) (*gollama.ToolResult, error) {
				d.mu.Unlock()
				return tools.ErrResult("review_decision: "+format, args...), nil
			}
			if l == nil || l.rounds == 0 {
				return fail("task %s has no counted review round in this session", t.ID)
			}
			if l.inFlight {
				return fail("a review round of task %s is still running; wait for its verdicts first", t.ID)
			}
			// Validate the whole call against the projected dispositions before
			// changing anything, so a refused decision leaves the ledger as it was.
			type mark struct {
				f          *ledgerFinding
				disp, note string
			}
			var pending []mark
			projected := map[*ledgerFinding]string{}
			for _, m := range marks {
				id, _ := tools.GetString(m, "id")
				disp, _ := tools.GetString(m, "disposition")
				note, _ := tools.GetString(m, "note")
				f := l.byID[strings.ToUpper(strings.TrimSpace(id))]
				switch {
				case f == nil:
					return fail("unknown finding id %q", id)
				case !slices.Contains(dispositions, disp):
					return fail("unknown disposition %q for %s", disp, f.id)
				case strings.TrimSpace(note) == "":
					return fail("%s needs a note", f.id)
				}
				pending = append(pending, mark{f, disp, strings.TrimSpace(note)})
				projected[f] = disp
			}
			var unresolved, remaining []string
			for _, f := range l.findings {
				disp := f.disposition
				if p, ok := projected[f]; ok {
					disp = p
				}
				if disp == dispositionAccepted && blockingSeverity(f.severity) {
					unresolved = append(unresolved, f.id)
				}
				if disp != dispositionFixed && disp != dispositionDuplicate && blockingSeverity(f.severity) {
					remaining = append(remaining, fmt.Sprintf("%s [%s, %s] %s", f.id, f.severity, disp, clip(f.message, 160)))
				}
			}
			cap := d.ReviewRoundCap
			switch decision {
			case breakerCommit:
				if len(unresolved) > 0 {
					return fail("commit needs no accepted blocker/major finding; dispute, defer, or fix %s first (nothing was changed)", strings.Join(unresolved, ", "))
				}
			case breakerContinue, breakerSplit:
				switch {
				case !l.tripped(cap):
					return fail("%s extends a tripped review circuit breaker; task %s has not reached its round limit without acceptance", decision, t.ID)
				case l.extensions >= cap:
					return fail("task %s already had %d extra review rounds; only commit, in_review, or block remain", t.ID, l.extensions)
				case decision == breakerContinue && findingKey(reason) == findingKey(l.continueReason):
					return fail("continue needs a changed approach, not the previous continue's reason")
				case decision == breakerSplit && slices.Contains(l.splits, split.ID):
					return fail("task %s was already split into %s; name a new task", t.ID, split.ID)
				}
			}
			for _, m := range pending {
				m.f.disposition, m.f.note = m.disp, m.note
			}
			rounds, limitBefore := l.rounds, l.breakerLimit(cap)
			if decision != "" {
				l.decision, l.decisionRound = decision, l.rounds
				switch decision {
				case breakerContinue:
					l.limit, l.continueReason = l.rounds+1, reason
					l.extensions++
				case breakerSplit:
					l.limit = l.rounds + 1
					l.splits = append(l.splits, split.ID)
					l.extensions++
				}
			}
			d.mu.Unlock()

			for _, m := range pending {
				d.Emitter.Emit(event.DecisionMade, map[string]any{"task": t.ID, "decision": "finding " + m.disp,
					"finding": m.f.id, "note": m.note})
			}
			if decision == "" {
				return tools.OkResult(fmt.Sprintf("ledger updated for task %s; unresolved accepted blocker/major: %s",
					t.ID, orNone(unresolved))), nil
			}
			data := map[string]any{"task": t.ID, "decision": "review breaker: " + decision, "reason": reason,
				"rounds": rounds, "round_limit": limitBefore, "remaining": remaining}
			if split != nil {
				data["split_task"] = split.ID
			}
			d.Emitter.Emit(event.DecisionMade, data)
			out := fmt.Sprintf("recorded review decision %s for task %s after %d review round(s)", decision, t.ID, rounds)
			logLine := ""
			var status docs.Status
			switch decision {
			case breakerCommit:
				out += "; commit is allowed"
			case breakerContinue:
				out += "; one more review round is allowed (commit still needs acceptance or a commit decision)"
			case breakerSplit:
				logLine = fmt.Sprintf("review breaker after %d rounds: split into %s — %s", rounds, split.ID, singleLine(reason))
				out += "; one more review round is allowed for the remaining scope (commit still needs acceptance or a commit decision)"
			case breakerInReview:
				status = docs.StatusInReview
				logLine = fmt.Sprintf("review breaker after %d rounds: in_review — %s", rounds, singleLine(reason))
			case breakerBlock:
				status = docs.StatusBlocked
				logLine = fmt.Sprintf("review breaker after %d rounds: BLOCKED — %s", rounds, singleLine(reason))
			}
			if logLine != "" && len(remaining) > 0 && decision != breakerSplit {
				logLine += ". Remaining findings: " + strings.Join(remaining, "; ")
			}
			if logLine != "" {
				if _, err := d.Docs.AppendWorkLog(t.ID, logLine); err != nil {
					return tools.ErrResult("review_decision: decision recorded, but the work log was not: %v", err), nil
				}
			}
			if status != "" {
				if _, err := d.Docs.UpdateChecked(t.ID, func(task *docs.Task) error { task.Status = status; return nil }); err != nil {
					return tools.ErrResult("review_decision: decision recorded, but the status was not set: %v", err), nil
				}
				d.Emitter.Emit(event.DocUpdated, map[string]any{"task": t.ID, "status": string(status)})
				out += fmt.Sprintf("; task %s -> %s with the remaining findings in its work log", t.ID, status)
			}
			return tools.OkResult(out), nil
		},
	}
}

func orNone(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}
