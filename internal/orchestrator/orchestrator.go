// Package orchestrator builds coordinator, implementer, and reviewer agents and
// their tools. It manages task focus, delegation, review, revision, and commit.
package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/git"
	"github.com/whyrusleeping/ycc/internal/harnessreport"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/jobshim"
	"github.com/whyrusleeping/ycc/internal/sandbox"
	"github.com/whyrusleeping/ycc/internal/tools"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

const maxDiffChars = 16000

const maxRevisionHandoffBytes = 32 * 1024

// AgentSpec describes how to build a subagent's backend.
type AgentSpec struct {
	Name string // logical model name (used for usage attribution / pricing)
	// NewClient builds a backend for the agent whose events carry actor.
	NewClient func(actor string) engine.Turner
	Model     string
	Backend   string // logical backend family (e.g. "anthropic"); labels usage events
	// Label distinguishes reviewer roles that may use the same model.
	Label string
	// Focus is optional role guidance appended to the reviewer's system prompt.
	Focus string
	// Thinking fields carry the model's reasoning settings; zero disables them.
	Thinking        string
	Effort          string
	ThinkingDisplay string
	// ContextWindow and ContextSafeFraction budget retained input context. They
	// are independent of the per-turn output cap in Deps.MaxTok.
	ContextWindow       int
	ContextSafeFraction float64
}

// label returns the agent's display/actor label, defaulting to its model name.
func (s AgentSpec) label() string {
	if strings.TrimSpace(s.Label) != "" {
		return s.Label
	}
	return s.Name
}

// Question is one prompt in a batch ask_user call, with its own optional set of
// suggested answers.
type Question struct {
	Prompt  string
	Options []string
}

// Asker lets the coordinator ask the user a question. Implemented by the session.
type Asker interface {
	Ask(ctx context.Context, question string, options []string) (string, error)
	// AskMany poses several questions in a single round-trip, each with its own
	// optional set of suggested answers. The returned slice is parallel to the
	// input: answers[i] is the answer to questions[i]. Internal unattended runs
	// auto-answer rather than waiting with no client attached.
	AskMany(ctx context.Context, questions []Question) ([]string, error)
	// Confirm asks the user a yes/no question for a high-impact, hard-to-reverse
	// action (e.g. starting the work pipeline). It requires a real human answer;
	// when none is available it returns (false, nil), declining safely.
	Confirm(ctx context.Context, question string) (bool, error)
}

// ReviewPlan is the resolved review approach for one spawn_reviewers call: which
// reviewer agents to spawn, or (SelfReview) that the coordinator reviews the
// change itself (the 'self-review' tier). It is produced by Deps.ReviewTier.
type ReviewPlan struct {
	Err        error       // requested independent review cannot run
	Tier       string      // effective tier name used
	SelfReview bool        // self-review tier: coordinator self-reviews; no agents spawned
	Specs      []AgentSpec // reviewer agents to spawn (empty when SelfReview)
	Requested  string      // tier the coordinator requested (for auditing)
	Fallback   bool        // requested tier was unknown; degraded to default
}

// ReviewTierInfo describes a review tier exposed by spawn_reviewers.
type ReviewTierInfo struct {
	Name        string
	Description string   // "when to pick me" guidance
	Default     bool     // this is the configured default tier
	SelfReview  bool     // coordinator self-reviews; no reviewer agent
	Reviewers   []string // human-readable reviewer line-up ("readability (claude)", …)
}

// Deps is everything the coordinator tools need to orchestrate a work session.
// It also holds the live subagent handles and their resolved slots so revision
// rounds can either retain conversation context or replace it deliberately.
type Deps struct {
	Workspace string
	// Env contains extra KEY=VALUE entries inherited by every agent shell in
	// this session (used by per-project worktree bootstrap configuration).
	Env  []string
	Docs *docs.Store
	// HeldTasks maps backlog task ids to another live session actively working
	// on them. Nil-safe: when unset no task is held.
	HeldTasks func() map[string]string
	// ClaimTask atomically claims a task for this session: it returns the id of
	// another live session that holds the task (same rule as HeldTasks), or
	// calls record, which makes the task this session's focus, and returns "".
	// Claims in one workspace are serialized so two sessions cannot both win.
	// Nil-safe: when unset every claim succeeds.
	ClaimTask func(taskID string, record func()) (holder string)
	// SetIntent, when set on a session without the notice board (Board nil),
	// gives a work coordinator the session-scoped notice tool alone: work-loop
	// sessions declare session notices even with session coordination off.
	SetIntent func(text string) (string, error)
	// OtherSessions describes the project's other live sessions for
	// list_backlog. Nil-safe: when unset nothing is appended.
	OtherSessions func() string
	// ListSessions backs the list_sessions tool: the project's other
	// sessions, or with a path that path's claimants. While the project's
	// session coordination is off it lists only exclusive lease holders, and
	// returns ErrCoordinationDisabled when there are none or for a path.
	ListSessions func(path string) (string, error)
	// Board backs the experimental notice board's notice tool (session
	// notices, timed notices and their clearing) for coordinators. Set under the same
	// condition as ListSessions.
	Board NoticeBoard
	// WorkDone, when set, runs when this session's work completes: after a
	// commit tool call commits (taskID canonical when it finalized a task,
	// "" for a chat commit without one) and when a work-mode coordinator
	// calls finish (taskID ""). It clears the session notice and returns
	// notes for the tool result (spec §7.3).
	WorkDone func(taskID string) []string
	// Leases backs the exclusive lease tools (acquire_lease, release_lease)
	// for coordinators. Unlike Board it does not depend on session
	// coordination. Nil-safe: when unset the tools are not offered.
	Leases Leases
	Repo   *git.Repo
	// Baseline is captured when the session is assembled, before coordinator or
	// worker tools can mutate the task tree. All review and commit scope derives
	// from this immutable snapshot. BaselineErr records why a resumed legacy or
	// damaged session cannot safely reconstruct ownership.
	Baseline    *git.Baseline
	BaselineErr error
	Emitter     *event.Emitter // coordinator emitter (actor "coordinator")
	// MemorySource resolves runtime-owned provenance from the durable session
	// log. It is not exposed as a model-supplied remember parameter.
	MemorySource func(docs.MemoryKind) docs.MemoryProvenance
	// MemoryPressure, when set, is told that active project memory is at/over
	// its soft budget (after a remember write, or when one was refused). The
	// daemon uses it to schedule automatic grooming; it returns a status sentence
	// for the model (e.g. "an automatic memory-groom session … is running") or ""
	// when nothing was arranged, in which case the store's own advice is shown.
	MemoryPressure func(activeBytes int) string
	// WatchReport records a watch run's report (watch mode only) and returns a
	// confirmation for the model.
	WatchReport func(WatchReport) (string, error)
	// ReportProblem, when set (unattended sessions and watch runs), gives the
	// coordinator report_problem: it records a validated harness problem report
	// and returns a confirmation for the model.
	ReportProblem func(harnessreport.Report) (string, error)

	Implementer AgentSpec
	Reviewers   []AgentSpec
	Asker       Asker
	MaxTok      int
	MaxTurns    int // per-Run tool-call turn cap; 0 => engine default backstop
	// Retry is the subagent retry policy; zero uses the engine default.
	Retry engine.RetryPolicy
	// PromptCacheScope prefixes each subagent loop's prompt-cache routing key
	// ("<scope>/<actor>", see engine.Loop.PromptCacheKey); normally the session
	// id. Empty lets every loop derive its own random key.
	PromptCacheScope string
	// ReviewTier resolves a tier name to reviewer agents or coordinator self-review.
	// When nil, spawn_reviewers uses the configured reviewer fan-out.
	ReviewTier func(name string) ReviewPlan
	// ResolveAgent resolves any configured logical model for a generic chat
	// subagent. It is session-owned so live thinking overrides are honored.
	ResolveAgent func(name string) (AgentSpec, error)
	// AgentModels describes enabled logical models for the generic spawn tool.
	AgentModels func() []ModelCatalogEntry
	// DisableGenericAgents omits spawn_agent/send_to_agent when the session's
	// explicit generic-agent model allowlist is empty.
	DisableGenericAgents bool
	// ReviewRoundCap is the review-round circuit breaker's limit: after that
	// many counted review rounds of a task without acceptance, further review
	// and revision rounds wait for a review_decision (spec §10). Zero disables
	// it.
	ReviewRoundCap int

	// ReviewTiers lists the review tiers available in this project so the
	// spawn_reviewers tool description can name them (custom tiers included).
	// Nil-safe: when unset the description falls back to the built-in blurb.
	ReviewTiers func() []ReviewTierInfo

	// WriteRoots are configured extra writable roots outside the workspace,
	// passed through to tool workspaces so Write/Edit can target them (e.g.
	// sibling projects). Reads are unrestricted; writes default to the
	// workspace plus these roots.
	WriteRoots []string

	// WorkImplementation defaults to direct; explicit delegate uses an implementer.
	// Both strategies retain independent review.
	WorkImplementation string

	// Jobs is the session-scoped background-job registry (docs/design/async-jobs.md).
	// When set it enables background bash plus job discovery, progress, retained
	// result, wait, and cancellation tools; the session kills all jobs on end.
	Jobs *jobs.Registry
	// JobSupervisor, when set, runs background Bash out of process (see
	// tools.Workspace.JobSupervisor).
	JobSupervisor *jobshim.Session
	// OutputDir is the session's Bash output-file directory, given to every
	// agent workspace (see tools.Workspace.OutputDir). Empty keeps the
	// over-budget Bash results of every agent preview-only.
	OutputDir string
	// InputWake is the coordinator workspace's tools.Workspace.InputWake: it lets
	// a user message cut the coordinator's blocking wait short. Nil disables it.
	InputWake func() <-chan struct{}
	// ShellWaitCap is the coordinator workspace's tools.Workspace.ShellWaitCap
	// (work-loop sessions only). Zero leaves wait uncapped.
	ShellWaitCap time.Duration

	// Ownership is shared by every session in the daemon. CoordinatorToken is
	// scoped to this session's direct mutations; delegated mutators use child tokens.
	Ownership        *workspacelease.Service
	CoordinatorToken *workspacelease.Token

	// planOnly is a chat session's plan-only guardrail (see SetPlanOnly).
	planOnly atomic.Bool

	mu          sync.Mutex
	impl        *engine.Loop
	implSpec    AgentSpec // resolved slot used by impl; retained across fresh revisions
	implRound   int       // completed/attempted implementer runs, including the initial run
	implJob     *jobs.Job // live/last background implementer job (nil if last spawn was foreground)
	implToken   *workspacelease.Token
	implRunning bool   // Loop.Run has not returned, even if kill_job made implJob terminal
	implReport  string // latest compact implementation/verification report for fresh continuation
	reviewers   []*reviewerHandle
	reviewJob   *jobs.Job // live/last background reviewers job
	// reviewPaths are the files the coordinator named for review
	// (spawn_reviewers/re_review paths), kept for later rounds.
	reviewPaths  []string
	deployReady  *deployReadiness         // latest ready-to-deploy review round, if any
	ledgers      map[string]*reviewLedger // canonical task id -> review finding ledger
	reviewerSeq  int                      // numbers reviewer slots (reviewerHandle.slot)
	reviewTask   string                   // canonical task the retained reviewers review
	implTask     string                   // canonical task the retained implementer works on
	genericSeq   int
	genericAgent map[string]*genericAgentHandle // stable agent id -> retained loop
	focus        string                         // backlog task currently in focus; guarded by mu
	// candidateFailed is the snapshot tree whose pre-review candidate check
	// last failed; asking for its review again proceeds (candidate.go).
	candidateFailed string
	// coordinatorReceipts are the daemon-verified receipts of candidate
	// commands (candidate.go), newest last and bounded.
	coordinatorReceipts []tools.CoordinatorReceipt
	candidate           candidateTree // the session's candidate tree; own lock
}

type genericAgentHandle struct {
	id          string
	spec        AgentSpec
	loop        *engine.Loop
	job         *jobs.Job
	round       int
	mutates     bool
	writeAccess bool
	token       *workspacelease.Token
	running     bool // Run may still be unwinding after kill_job marks job killed
}

// claimFocus makes taskID the session's focus unless another live session
// holds it, in which case it returns that session's id and records nothing.
func (d *Deps) claimFocus(taskID string) (holder string) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return ""
	}
	if d.ClaimTask == nil {
		d.emitFocus(id)
		return ""
	}
	return d.ClaimTask(id, func() { d.emitFocus(id) })
}

// onBacklogEdit is the work-session Write/Edit hook for a backlog task file. A
// session editing a task's file is working on that task, so the edit records a
// doc_updated event for it (the session's own change, which loop progress
// counts) and claims it like update_task does. The edit has already landed, so
// a refused claim only returns a notice naming the holder.
func (d *Deps) onBacklogEdit(em *event.Emitter, path string) string {
	if d.Docs == nil {
		return ""
	}
	id := d.Docs.TaskIDForPath(path)
	if id == "" {
		return ""
	}
	data := map[string]any{"task": id}
	if rel, err := filepath.Rel(d.Workspace, path); err == nil {
		data["path"] = filepath.ToSlash(rel)
	}
	em.Emit(event.DocUpdated, data)
	if holder := d.claimFocus(id); holder != "" {
		return fmt.Sprintf("notice: task %s is held by live session %s, which is working on it; this edit did not make it your focus. "+
			"Leave the task to that session unless the edit was deliberate coordination.", id, holder)
	}
	return ""
}

// heldError is the tool error for a claim refused because holder holds the task.
func heldError(tool, taskID, holder string) *gollama.ToolResult {
	return tools.ErrResult("%s: task %s is held by live session %s, which is working on it; leave it to that session and choose another task",
		tool, strings.TrimSpace(taskID), holder)
}

// emitFocus records a task_focus event when the active task changes. Re-focusing
// the same task is a no-op. Callers that may contend with other sessions go
// through claimFocus.
func (d *Deps) emitFocus(taskID string) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return
	}
	d.mu.Lock()
	if d.focus == id {
		d.mu.Unlock()
		return
	}
	d.focus = id
	d.mu.Unlock()
	// Best-effort: carry the task's title so UIs can label the focus without a
	// backlog lookup of their own. A failed lookup just omits it.
	data := map[string]any{"task": id}
	if d.Docs != nil {
		if t, err := d.Docs.Get(id); err == nil && strings.TrimSpace(t.Title) != "" {
			data["title"] = strings.TrimSpace(t.Title)
		}
	}
	d.Emitter.Emit(event.TaskFocus, data)
}

func (d *Deps) mutationToken(owner string) *workspacelease.Token {
	if d.Ownership == nil {
		return nil
	}
	return d.Ownership.Child(d.CoordinatorToken, owner)
}

// docsWriteLock serializes file-tool edits of docs-layer prose (backlog,
// memory, plans, spec/docs, Markdown) with the structured docs writers.
func (d *Deps) docsWriteLock() func(string) (func(), bool) {
	if d.Docs == nil {
		return nil
	}
	return d.Docs.DocsWriteLock
}

// sharedBookkeeping reports backlog/memory paths whose writes are not
// attributed to the writing session.
func (d *Deps) sharedBookkeeping() func(string) bool {
	if d.Docs == nil {
		return nil
	}
	return d.Docs.IsBookkeeping
}

// lineAttributed reports paths whose file-tool writes are attributed by line
// rather than claimed: bookkeeping and docs-layer Markdown.
func (d *Deps) lineAttributed() func(string) bool {
	if d.Docs == nil {
		return nil
	}
	return d.Docs.IsLineAttributed
}

// mutationWait bounds how long an operation-scoped worktree section (a commit)
// waits for another one (a commit, a workstream merge) in the same tree.
const mutationWait = 2 * time.Minute

type reviewerHandle struct {
	name               string // display label (tier reviewer name, or the model name)
	slot               string // session-unique slot id; the review ledger's reviewer identity
	model              string // logical model backing this reviewer
	spec               AgentSpec
	loop               *engine.Loop
	workspace          *tools.Workspace // carries the current trusted review snapshot into tools
	round              int              // current review round, including the initial review
	contextMode        string
	priorContextTokens int
	newContextTokens   int
	rolloverReason     string
	handoff            string
	lastReview         review
	evidence           reviewDiffBuild // most recent scoped snapshot shown to this reviewer
}

// SetImplementer changes future spawns; a running implementer keeps its context.
func (d *Deps) SetImplementer(spec AgentSpec) {
	d.mu.Lock()
	d.Implementer = spec
	d.mu.Unlock()
}

// SetReviewers swaps the reviewer specs used by the next spawn_reviewers call.
func (d *Deps) SetReviewers(specs []AgentSpec) {
	d.mu.Lock()
	d.Reviewers = specs
	d.mu.Unlock()
}

func (d *Deps) implementer() AgentSpec {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Implementer
}

func (d *Deps) changeset(taskID string, extra ...string) (*git.Changeset, error) {
	return d.scopedChangeset(func() ([]string, error) {
		task, err := d.Docs.Get(taskID)
		if err != nil {
			return nil, err
		}
		path, err := filepath.Abs(task.Path)
		if err != nil {
			return nil, err
		}
		// Extra paths (commit's explicit paths) are adopted whole like the task
		// document; relative ones resolve against the repository's workspace.
		return append([]string{path}, extra...), nil
	}, extra, false)
}

// sessionChangeset is this session's attributed changes since its baseline,
// with paths adopted whole; unlike changeset it names no task.
func (d *Deps) sessionChangeset(paths ...string) (*git.Changeset, error) {
	return d.scopedChangeset(func() ([]string, error) { return paths, nil }, paths, false)
}

// bookkeepingChangeset is only this session's own line changes to backlog
// task files and memory.md.
func (d *Deps) bookkeepingChangeset() (*git.Changeset, error) {
	return d.scopedChangeset(func() ([]string, error) { return nil, nil }, nil, true)
}

// scopedChangeset inspects the session's changes with adopt's files included.
// whole lists the explicitly named ones, which stay whole even when they are
// bookkeeping files otherwise committed line by line.
func (d *Deps) scopedChangeset(adopt func() ([]string, error), whole []string, bookkeepingOnly bool) (*git.Changeset, error) {
	if d.Repo == nil {
		return nil, fmt.Errorf("git repository is not available")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.BaselineErr != nil {
		return nil, d.BaselineErr
	}
	if d.Baseline == nil {
		// Repo.Open captured this snapshot before callers could receive mutation
		// tools. Resumed sessions set BaselineErr above instead of using this
		// process-local value, so missing legacy state is never reclassified.
		d.Baseline = d.Repo.OpenBaseline()
	}
	if d.Baseline == nil {
		return nil, fmt.Errorf("session has no persisted git baseline; start a new session before reviewing or committing because change ownership cannot be reconstructed safely")
	}
	paths, err := adopt()
	if err != nil {
		return nil, err
	}
	attr := d.attribution()
	if bookkeepingOnly && (attr == nil || attr.Lines == nil) {
		return nil, fmt.Errorf("bookkeeping line attribution is not available")
	}
	if attr != nil {
		attr.Whole, attr.BookkeepingOnly = whole, bookkeepingOnly
		return d.Repo.ChangesFor(d.Baseline, attr, paths...)
	}
	return d.Repo.ChangesIncluding(d.Baseline, paths...)
}

// attribution narrows this session's changeset in a worktree shared with other
// sessions: paths only other scopes wrote through file tools are excluded, and
// backlog task files, memory.md and other docs-layer Markdown take only this
// session's line changes. It is nil (strict single-owner attribution) without
// a scoped ownership service.
func (d *Deps) attribution() *git.Attribution {
	if d.Ownership == nil || d.CoordinatorToken.Scope() == "" {
		return nil
	}
	d.pruneCleanClaims()
	scope := d.CoordinatorToken.Scope()
	mine, foreign, unattributed := d.Ownership.Attribution(d.Workspace, scope)
	return &git.Attribution{
		Mine: mine, Foreign: foreign, Unattributed: unattributed,
		Bookkeeping: BookkeepingPaths(d.Workspace, d.Docs),
		LineDocs:    LineDocPaths(d.Workspace, d.Docs),
		LineCode:    LineCodePaths(d.Workspace, d.Docs, d.Ownership),
		Lines:       BookkeepingLines(d.Workspace, d.Docs, d.Ownership, scope),
	}
}

// RecordBookkeeping attributes a structured write of a backlog task file,
// memory.md or plan to this session's line changes
// (docs.Store.SetWriteObserver).
func (d *Deps) RecordBookkeeping(path string, before, after []byte) {
	if d.Ownership != nil {
		d.Ownership.RecordLines(path, d.Workspace, d.CoordinatorToken, before, after)
	}
}

// pruneCleanClaims retires every scope's claims and the unattributed marks on
// paths that now match HEAD (committed by anyone, or reverted), so a later
// edit starts fresh attribution rather than reviving a stale claimant or mark.
func (d *Deps) pruneCleanClaims() {
	d.releaseCommittedCodeClaims()
	claims := d.Ownership.Claims(d.Workspace)
	unattributed := d.Ownership.Unattributed(d.Workspace)
	if len(claims)+len(unattributed) == 0 || d.Repo == nil {
		return
	}
	paths := make([]string, 0, len(claims)+len(unattributed))
	for path := range claims {
		paths = append(paths, path)
	}
	for path := range unattributed {
		if _, claimed := claims[path]; !claimed {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	d.releaseCleanClaims(paths)
}

// releaseCommittedCodeClaims retires the claims on shared code files of
// scopes whose recorded lines there were all committed (typically one
// session's line version, leaving another's lines in the worktree), so the
// remaining writer's commit is not refused for a claim with nothing left
// behind it (workspacelease.Service.ReleaseCommittedCodeClaims).
func (d *Deps) releaseCommittedCodeClaims() {
	code := LineCodePaths(d.Workspace, d.Docs, d.Ownership)
	if code == nil {
		return
	}
	d.Ownership.ReleaseCommittedCodeClaims(d.Workspace, code, d.Ownership.Generation())
}

// releaseCleanClaims retires every scope's claims on those of paths that match
// HEAD. Claims recorded after the check began (a write landing concurrently)
// are kept.
func (d *Deps) releaseCleanClaims(paths []string) {
	generation := d.Ownership.Generation()
	clean, err := d.Repo.CleanAgainstHEAD(paths)
	if err != nil || len(clean) == 0 {
		return
	}
	released := make([]string, 0, len(clean))
	for path := range clean {
		released = append(released, path)
	}
	d.Ownership.ReleaseAll(d.Workspace, released, generation)
}

// BookkeepingPaths adapts docs.Store.IsBookkeeping to repository-relative
// paths (Git's namespace, rooted at the worktree's top level) for change
// attribution. It returns nil when store is nil or the worktree is unknown.
func BookkeepingPaths(workspace string, store *docs.Store) func(string) bool {
	abs := workspacePaths(workspace, store)
	if abs == nil {
		return nil
	}
	return func(rel string) bool {
		path, ok := abs(rel)
		return ok && store.IsBookkeeping(path)
	}
}

// LineDocPaths adapts docs.Store.IsLineDoc (docs-layer Markdown other than
// bookkeeping) to repository-relative paths, like BookkeepingPaths.
func LineDocPaths(workspace string, store *docs.Store) func(string) bool {
	abs := workspacePaths(workspace, store)
	if abs == nil {
		return nil
	}
	return func(rel string) bool {
		path, ok := abs(rel)
		return ok && store.IsLineDoc(path)
	}
}

// LineCodePaths reports, by repository-relative path, the code files in
// workspace (not line-attributed docs) that have a line record because more
// than one session wrote them (workspacelease codelines.go), read once when
// the attribution is built. It returns nil when store or ownership is nil or
// the worktree is unknown.
func LineCodePaths(workspace string, store *docs.Store, ownership *workspacelease.Service) func(string) bool {
	abs := workspacePaths(workspace, store)
	if abs == nil || ownership == nil {
		return nil
	}
	records := ownership.LineRecords(workspace)
	return func(rel string) bool {
		if !records[rel] {
			return false
		}
		path, ok := abs(rel)
		return ok && !store.IsLineAttributed(path)
	}
}

// BookkeepingLines is the git.Attribution.Lines view of scope's own line
// changes to bookkeeping files and line docs. It holds the docs store lock, so
// a write and its attribution are never seen apart. A task file whose line
// version would not be a well-formed task is refused with the alternatives. It
// returns nil when store or ownership is nil or the worktree is unknown.
func BookkeepingLines(workspace string, store *docs.Store, ownership *workspacelease.Service, scope string) func(head, path string, record, claimed bool) ([]byte, bool, bool, bool, error) {
	abs := workspacePaths(workspace, store)
	if abs == nil || ownership == nil {
		return nil
	}
	return func(head, rel string, record, claimed bool) ([]byte, bool, bool, bool, error) {
		path, inWorkspace := abs(rel)
		if inWorkspace && !store.IsLineAttributed(path) {
			// A shared code file (LineCodePaths): its view takes the
			// code-line lock and is decided only when it separates cleanly.
			return ownership.LineView(workspace, head, rel, scope,
				workspacelease.LineViewOptions{Record: record, Code: true})
		}
		if inWorkspace {
			if unlock, ok := store.DocsWriteLock(path); ok {
				defer unlock()
			}
		}
		// A line doc is read up to a size cap, and a deleted one keeps its
		// record while a live session's lines are pending there.
		lineDoc := inWorkspace && !store.IsBookkeeping(path)
		content, exists, mine, ok, err := ownership.LineView(workspace, head, rel, scope,
			workspacelease.LineViewOptions{Record: record, Claimed: claimed, LineDoc: lineDoc})
		if err != nil || !ok || !mine || !exists || !inWorkspace || store.IsMemory(path) {
			return content, exists, mine, ok, err
		}
		if lineDoc {
			// A line doc's version must not end inside a code fence that the
			// worktree file closes.
			if current, _, err := workspacelease.ReadRegularFile(path, workspacelease.MaxLineFile); err == nil && openFence(content) && !openFence(current) {
				return nil, false, false, false, fmt.Errorf("%s: this session's lines depend on another live session's uncommitted lines there, and without them a code fence is left open; name it in paths to commit it whole (and name the other work), or wait for that session to commit", rel)
			}
			return content, exists, mine, ok, nil
		}
		if !docs.ValidTaskContent(content) {
			return nil, false, false, false, fmt.Errorf("%s: this session's lines depend on another live session's uncommitted lines there, and without them the task does not parse; name it in paths to commit it whole (and name the other work), or wait for that session to commit", rel)
		}
		return content, exists, mine, ok, nil
	}
}

// openFence reports whether Markdown content ends inside a fenced code block
// (CommonMark): a line indented at most three spaces opening with three or
// more backticks (with no backtick in its info string) or tildes, not yet
// closed by a line of the same character, at least as long a run and nothing
// but whitespace after it, also indented at most three spaces. Block-quote
// markers are stripped first, and a fence closes only at the quote depth it
// opened at (a "> ~~~" line inside a top-level fence is content); fences in
// list items indented further are not tracked.
func openFence(content []byte) bool {
	var char byte
	length, depth := 0, 0 // the open fence's run (0 outside a fence) and quote depth
	for _, line := range strings.Split(string(content), "\n") {
		line, quotes := stripBlockQuotes(strings.TrimSuffix(line, "\r"))
		if length > 0 && quotes != depth {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent > 3 || indent < len(line) && line[indent] == '\t' {
			continue
		}
		rest := line[indent:]
		run := 0
		for run < len(rest) && (rest[run] == '`' || rest[run] == '~') && rest[run] == rest[0] {
			run++
		}
		if run < 3 {
			continue
		}
		switch {
		case length == 0:
			if rest[0] == '`' && strings.Contains(rest[run:], "`") {
				continue
			}
			char, length, depth = rest[0], run, quotes
		case rest[0] == char && run >= length && strings.TrimSpace(rest[run:]) == "":
			length = 0
		}
	}
	return length > 0
}

// stripBlockQuotes removes leading block-quote markers (each up to three
// spaces of indentation, '>' and an optional space) and counts them.
func stripBlockQuotes(line string) (string, int) {
	for depth := 0; ; depth++ {
		rest := strings.TrimLeft(line, " ")
		if len(line)-len(rest) > 3 || !strings.HasPrefix(rest, ">") {
			return line, depth
		}
		line = strings.TrimPrefix(rest[1:], " ")
	}
}

// workspacePaths maps repository-relative paths to absolute paths in
// workspace (false outside it); nil when store is nil or the worktree is
// unknown.
func workspacePaths(workspace string, store *docs.Store) func(string) (string, bool) {
	if store == nil {
		return nil
	}
	top, err := workspacelease.Canonical(workspace)
	if err != nil {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil
	}
	return func(rel string) (string, bool) {
		inWorkspace, err := filepath.Rel(resolved, filepath.Join(top, filepath.FromSlash(rel)))
		if err != nil || inWorkspace == ".." || strings.HasPrefix(inWorkspace, ".."+string(filepath.Separator)) {
			return "", false
		}
		return filepath.Join(workspace, inWorkspace), true
	}
}

func (d *Deps) reviewerSpecs() []AgentSpec {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]AgentSpec(nil), d.Reviewers...)
}

// (The coordinator's system prompt is assembled by BuildMode via sys() in
// modes.go, the single assembly path shared by every agent role.)

// CoordinatorTools builds the work toolset. Direct mode omits the implementer
// tools; delegated mode adds them as an option beside the coordinator's own
// editing tools. Both get generic agents, read-only by default or mutating for
// disjoint coding subtasks attributed to this session.
func CoordinatorTools(d *Deps, ws *tools.Workspace, direct bool) *tools.Registry {
	reg := tools.New()
	reg.Add(tools.Editing(ws)...)
	// propose_plan is a docs.Store task write like update_task: unleased.
	reg.Add(listBacklog(d), getTask(d), proposePlan(d), spawnReviewers(d), reReview(d))
	reg.Add(genericAgentTools(d)...)
	if !direct {
		reg.Add(spawnImplementer(d), sendToImplementer(d))
	}
	// Backlog and memory tools are structured, atomic docs.Store writes
	// serialized by the store's directory lock; they deliberately skip the
	// worktree execution lease so bookkeeping never fails just because a
	// background implementer/agent (or another session) is mid-run.
	reg.Add(askUser(d), commitTool(d), updateTask(d), reviewDecision(d),
		createTask(d), remember(d), forget(d), workFinish(d))
	return reg
}

// retireLoop releases the backend of a subagent loop being discarded.
func retireLoop(l *engine.Loop) {
	if l != nil {
		engine.ReleaseClient(l.Client)
	}
}

func retireReviewers(handles []*reviewerHandle) {
	for _, h := range handles {
		retireLoop(h.loop)
	}
}

func (d *Deps) newLoop(spec AgentSpec, system string, reg *tools.Registry, actor string) *engine.Loop {
	cacheKey := ""
	if d.PromptCacheScope != "" {
		cacheKey = d.PromptCacheScope + "/" + actor
	}
	return &engine.Loop{
		PromptCacheKey:  cacheKey,
		Client:          spec.NewClient(actor),
		Model:           spec.Model,
		ModelName:       spec.Name,
		Backend:         spec.Backend,
		System:          system,
		Tools:           reg,
		Emitter:         d.Emitter.With(actor),
		MaxTok:          d.MaxTok,
		MaxTurns:        d.MaxTurns,
		Retry:           d.Retry,
		Thinking:        spec.Thinking,
		Effort:          spec.Effort,
		ThinkingDisplay: spec.ThinkingDisplay,
		ContextWindow:   spec.ContextWindow,
	}
}

func listBacklog(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name: "list_backlog",
		Description: "List backlog tasks with id, status, priority, title, dependencies, and work-loop eligibility. " +
			"Only todo and in_progress tasks whose dependencies are done and whose not_before has passed are actionable. Blocked, proposed, " +
			"and in_review tasks retain their explicit gates even when dependencies are satisfied. Owner tasks (@owner) are the user's to do and never actionable. " +
			"Completed (done) tasks are hidden unless include_done is true.",
		Params: tools.Obj(map[string]any{"include_done": tools.BoolProp("include completed (done) tasks in the output (default false)")}),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			ts, err := d.Docs.ListMetadata()
			if err != nil {
				return tools.ErrResult("list_backlog: %v", err), nil
			}
			includeDone := tools.GetBool(params, "include_done", false)
			byID := docs.StatusByID(ts) // built from the full list so deps on hidden done tasks still resolve
			held := d.heldTasks()
			var b strings.Builder
			hidden := 0
			proposed := 0
			var actionable []string
			var nodes []tools.ViewNode
			for _, t := range ts { // ListMetadata supplies id order; the work loop separately ranks by priority then id.
				if t.Status == docs.StatusDone && !includeDone {
					hidden++
					continue
				}
				if t.Status == docs.StatusProposed {
					proposed++
				}
				dep := strings.Join(t.DependsOn, ",")
				if dep == "" {
					dep = "-"
				}
				eligibility := docs.EligibilityFor(t, byID)
				mark, requirement := taskEligibilityText(&eligibility, held[t.ID])
				if !t.NotBefore.IsZero() && eligibility.Gate != docs.EligibilityDeferred {
					schedule := "; " + strings.TrimSpace(notBeforeLine(t))
					mark, requirement = mark+schedule, requirement+schedule
				}
				if eligibility.Actionable {
					actionable = append(actionable, fmt.Sprintf("%s (%s)", t.ID, requirement))
				}
				owner := ""
				if t.IsOwnerTask() {
					owner = " @owner"
				}
				fmt.Fprintf(&b, "%s [%s%s] p%d  %s  (deps: %s)  [%s]\n", t.ID, t.Status, owner, t.Priority, t.Title, dep, mark)
				nodes = append(nodes, tools.ViewNode{
					Label:  t.ID + " " + t.Title,
					Detail: fmt.Sprintf("%s%s · p%d", t.Status, owner, t.Priority),
					Kind:   backlogEligibilityKind(eligibility),
					Children: []tools.ViewNode{
						{Label: "Dependencies", Detail: backlogDependencyText(eligibility)},
						{Label: "Eligibility", Detail: requirement},
					},
				})
			}
			if b.Len() == 0 {
				if hidden > 0 {
					return tools.OkResult(fmt.Sprintf("(no open tasks; %d done task(s) hidden — pass include_done=true to show them)", hidden)), nil
				}
				return tools.OkResult("(backlog is empty)"), nil
			}
			if len(actionable) > 0 {
				fmt.Fprintf(&b, "\nWork-loop eligible: %s\n", strings.Join(actionable, ", "))
			} else {
				fmt.Fprintf(&b, "\n(no tasks are work-loop eligible; resolve the requirements shown above)\n")
			}
			if proposed > 0 {
				fmt.Fprintf(&b, "(%d proposed task(s) — ideas awaiting the user's acceptance; promote to 'todo' with update_task only when the user confirms)\n", proposed)
			}
			if hidden > 0 {
				fmt.Fprintf(&b, "(%d done task(s) hidden — pass include_done=true to show them)\n", hidden)
			}
			if d.OtherSessions != nil {
				b.WriteString("\n" + d.OtherSessions())
			}
			status := "ok"
			if len(actionable) == 0 {
				status = "warn"
			}
			view := &tools.ResultView{
				Summary: fmt.Sprintf("%d work-loop eligible task(s)", len(actionable)),
				Status:  status,
				Nodes:   nodes,
			}
			return tools.OkResultView(b.String(), view), nil
		},
	}
}

func (d *Deps) heldTasks() map[string]string {
	if d.HeldTasks == nil {
		return nil
	}
	return d.HeldTasks()
}

// taskEligibilityText is backlogEligibilityText for a task that another live
// session (holder) may be working on; a held ready task is not actionable here.
func taskEligibilityText(e *docs.TaskEligibility, holder string) (mark, requirement string) {
	if e.Actionable && holder != "" {
		e.Actionable = false
		requirement = "another live session (" + holder + ") is working on it; leave it to that session"
		return "NOT ACTIONABLE: " + requirement, requirement
	}
	return backlogEligibilityText(*e)
}

func backlogEligibilityText(e docs.TaskEligibility) (mark, requirement string) {
	var blockers []string
	if len(e.MissingDependencies) > 0 {
		blockers = append(blockers, "missing dependency "+strings.Join(e.MissingDependencies, ",")+"; create or restore it, then complete it")
	}
	if len(e.BlockingDependencies) > 0 {
		blockers = append(blockers, "dependencies not done: "+strings.Join(e.BlockingDependencies, ",")+"; complete them")
	}

	switch e.Gate {
	case docs.EligibilityReadyToStart:
		if e.Actionable {
			return "READY TO START", "ready to start"
		}
	case docs.EligibilityReadyToContinue:
		if e.Actionable {
			return "READY TO CONTINUE", "ready to continue"
		}
	case docs.EligibilityDeferred:
		blockers = append(blockers, "deferred until not_before: "+e.DeferredUntil.UTC().Format(time.RFC3339Nano))
	case docs.EligibilityOwner:
		blockers = append(blockers, "owner task: the user does it and completes it with an outcome note")
	case docs.EligibilityExplicitBlocker:
		blockers = append(blockers, "explicit blocked status remains; resolve the recorded blocker, then explicitly change status to todo or in_progress")
	case docs.EligibilityUserAcceptance:
		blockers = append(blockers, "user acceptance required; promote to todo only after confirmation")
	case docs.EligibilityReview:
		blockers = append(blockers, "review must complete and status must be explicitly transitioned")
	case docs.EligibilityComplete:
		blockers = append(blockers, "task is complete")
	default:
		blockers = append(blockers, "unsupported task status must be corrected")
	}
	if e.DependenciesSatisfied && e.Gate != docs.EligibilityComplete {
		blockers = append([]string{"dependencies satisfied"}, blockers...)
	}
	requirement = strings.Join(blockers, "; ")
	return "NOT ACTIONABLE: " + requirement, requirement
}

func backlogDependencyText(e docs.TaskEligibility) string {
	if e.DependenciesSatisfied {
		return "satisfied"
	}
	var parts []string
	if len(e.MissingDependencies) > 0 {
		parts = append(parts, "missing: "+strings.Join(e.MissingDependencies, ","))
	}
	if len(e.BlockingDependencies) > 0 {
		parts = append(parts, "not done: "+strings.Join(e.BlockingDependencies, ","))
	}
	return strings.Join(parts, "; ")
}

func backlogEligibilityKind(e docs.TaskEligibility) string {
	if e.Actionable {
		return "ok"
	}
	if e.Gate == docs.EligibilityComplete {
		return "muted"
	}
	return "warn"
}

func getTask(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name:        "get_task",
		Description: "Read a task in full plus its current status/dependency eligibility.",
		Params:      tools.Obj(map[string]any{"task_id": tools.StrProp("task id, e.g. 0001")}, "task_id"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			t, err := d.Docs.Get(id)
			if err != nil {
				return tools.ErrResult("get_task: %v", err), nil
			}
			tasks, err := d.Docs.ListMetadata()
			if err != nil {
				return tools.ErrResult("get_task: cannot determine eligibility: %v", err), nil
			}
			eligibility := docs.EligibilityFor(t, docs.StatusByID(tasks))
			mark, _ := taskEligibilityText(&eligibility, d.heldTasks()[t.ID])
			return tools.OkResult(renderTask(t) + ownerDependencyOutcomes(d, t, tasks) + "\n\nWork eligibility: [" + mark + "]"), nil
		},
	}
}

func proposePlan(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name:        "propose_plan",
		Description: "Persist a plan for complex/ambiguous work; skip for routine changes. Optional hints are advisory starting points.",
		Params: tools.Obj(map[string]any{
			"task_id":       tools.StrProp("task id"),
			"plan":          tools.StrProp("the implementation plan"),
			"context_hints": tools.StrArrProp("short advisory paths/symbols/snippets; no file dumps"),
		}, "task_id", "plan"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			plan, _ := tools.GetString(params, "plan")
			hints := boundHints(tools.GetStringSlice(params, "context_hints"))
			d.Emitter.Emit(event.PlanProposed, map[string]any{"task": id, "plan": plan})
			// Keep the plan beside the task and include any bounded starting points.
			planDoc := plan
			if len(hints) > 0 {
				planDoc += "\n\n### Starting points\n"
				for _, h := range hints {
					planDoc += "- " + h + "\n"
				}
			}
			if _, err := d.Docs.SetPlan(id, planDoc); err != nil {
				return tools.ErrResult("propose_plan: %v", err), nil
			}
			return tools.OkResult("plan recorded"), nil
		},
	}
}

// Plans remain plain Markdown; the docs package exposes them to TUI/RPC clients.

func spawnImplementer(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name: "spawn_implementer",
		Description: "Delegate a task/approach to a coding subagent; returns its report and scoped changeset evidence. " +
			"One implementer slot per session; use send_to_implementer for revisions. Optional hints/preloaded files " +
			"save exploration. Background returns a job_id; use only for independent overlap. Keep concurrent writers' files disjoint.",
		Params: tools.Obj(map[string]any{
			"task_id":       tools.StrProp("task id"),
			"plan":          tools.StrProp("the concise approach the implementer should follow"),
			"context_hints": tools.StrArrProp("short advisory paths/symbols/snippets; no file dumps"),
			"preload_files": map[string]any{
				"type": "array",
				"description": "optional files to pre-read into the implementer's seed context; at most 16 tuples and 64 KiB total. " +
					"Each tuple is {path, offset?, limit?}; stale paths become visible Read errors rather than failing the spawn",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":   tools.StrProp("file path accepted by Read"),
						"offset": map[string]any{"type": "integer", "minimum": 1, "description": "optional 1-based start line"},
						"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": maxPreloadLines, "description": "optional line limit; capped at 2000"},
					},
					"required": []string{"path"},
				},
			},
			"background": tools.BoolProp("return a job_id immediately instead of blocking (default false)"),
		}, "task_id", "plan"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			plan, _ := tools.GetString(params, "plan")
			background := tools.GetBool(params, "background", false)
			hints := boundHints(tools.GetStringSlice(params, "context_hints"))
			preloads := parsePreloadFiles(params)
			t, err := d.Docs.Get(id)
			if err != nil {
				return tools.ErrResult("spawn_implementer: %v", err), nil
			}
			if refusal := d.breakerRefusal("spawn_implementer", t.ID); refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			// A session has one implementer slot. Other mutating work (agents, other
			// sessions) may run alongside it: writes are attributed per session, not
			// serialized by a lifetime lock.
			if background && d.Jobs == nil {
				return tools.ErrResult("spawn_implementer: background subagents are not available in this session"), nil
			}
			if live := d.liveImplJob(); live != nil {
				return tools.ErrResult("spawn_implementer: this session's implementer (%s: %s) is still running; wait for it or kill_job it before spawning another implementer, or use send_to_implementer (spawn_agent can run research or a disjoint coding subtask beside it)", live.ID(), live.Label()), nil
			}
			token := d.mutationToken(fmt.Sprintf("implementer for task %s", id))
			releaseOnReturn := true
			var activeLoop *engine.Loop
			defer func() {
				if releaseOnReturn {
					d.finishImplementerExecution(token, activeLoop)
				}
			}()
			// Delegating a task makes it the session's active focus.
			if holder := d.claimFocus(id); holder != "" {
				return heldError("spawn_implementer", id, holder), nil
			}
			reg := tools.New()
			reg.Add(tools.Worker(d.implementerWorkspace(token))...)
			reg.Add(coordinationTools(d)...)
			impl := d.implementer()
			loop := d.newLoop(impl, sys(implementerSystem, false, d.Workspace), reg, "implementer")
			activeLoop = loop
			preloaded := buildPreloadHistory(ctx, reg, preloads)
			if len(preloaded.History) > 0 {
				loop.SetHistory(preloaded.History)
				emitSyntheticPreload(d.Emitter, impl, preloaded)
			}
			loop.Seed(implementerPrompt(t, plan, hints))
			d.mu.Lock()
			prevImpl := d.impl
			d.impl = loop
			d.implTask = t.ID
			d.implSpec = impl
			d.implRound = 1
			d.implReport = ""
			d.implJob = nil // cleared for a foreground spawn; set below for background
			d.implToken = token
			d.implRunning = true
			d.mu.Unlock()
			retireLoop(prevImpl)

			changes, changeErr := d.changeset(id)
			if changeErr != nil {
				return tools.ErrResult("spawn_implementer: establish changeset: %v", changeErr), nil
			}
			before := changes.ID

			if background {
				// Register a mutating agent job and run the child loop under its
				// context (so kill_job / session-end KillAll cancel it). The final
				// report is the SAME text the synchronous path returns, delivered
				// exactly once via wait or checkpoint injection.
				job, ok := d.Jobs.TryStartMutatingTracked("agent", "implementer "+id, d.Emitter.Actor())
				if !ok {
					return tools.ErrResult("spawn_implementer: session is shutting down; background agent was not started"), nil
				}
				trackAgentJob(loop, job)
				d.mu.Lock()
				d.implJob = job
				d.mu.Unlock()
				d.Emitter.Emit(event.JobStarted, map[string]any{"id": job.ID(), "kind": job.Kind(), "label": job.Label(), "mutates": job.Mutates()})
				d.Emitter.Emit(event.SubagentSpawned, map[string]any{"role": "implementer", "model": impl.Model, "job_id": job.ID()})
				releaseOnReturn = false
				go func() {
					out := runImplementer(job.Context(), d, loop, token, id, "implementer report", before, job.ID())
					status := jobs.Done
					if out.IsError {
						status = jobs.Failed
					}
					if job.Finish(status, out.Content) {
						emitAgentJobFinished(d.Emitter, job)
					}
					d.finishImplementerExecution(token, loop)
					job.ExecutionComplete()
				}()
				return tools.OkResult(fmt.Sprintf("started background job %s: implementer on task %s. "+
					"It runs in the background — do NOT poll it. Its report arrives automatically when it "+
					"finishes, or call wait([%q]) when its result gates your next step.", job.ID(), id, job.ID())), nil
			}

			d.Emitter.Emit(event.SubagentSpawned, map[string]any{"role": "implementer", "model": impl.Model})
			return runImplementer(ctx, d, loop, token, id, "implementer report", before, ""), nil
		},
	}
}

// liveImplJob returns the background implementer while its Loop.Run is still
// active. kill_job marks the job terminal before Run necessarily unwinds, so job
// status alone is not an execution-ownership signal.
func (d *Deps) liveImplJob() *jobs.Job {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.implJob != nil && d.implRunning {
		return d.implJob
	}
	return nil
}

// finishImplementerExecution clears the active-run guard only after its lifetime
// lease has been released. A concurrently started replacement has a new token
// and must not be cleared by the old goroutine finishing late.
func (d *Deps) finishImplementerExecution(token *workspacelease.Token, loop *engine.Loop) {
	d.mu.Lock()
	if d.implToken == token && d.impl == loop {
		d.implRunning = false
	}
	d.mu.Unlock()
}

// runImplementer runs an implementer loop to completion, emits subagent_finished
// (tagged with jobID when the run is a background job), and returns the
// coordinator-facing outcome — identical whether the loop runs synchronously or in
// a background goroutine, so both delivery paths carry the same report text.
func runImplementer(ctx context.Context, d *Deps, loop *engine.Loop, token *workspacelease.Token, id, label, before, jobID string) *gollama.ToolResult {
	res, err := loop.Run(ctx)
	lifecycle := resolveSubagentJobs(d, "implementer", res)
	contextTokens := loop.ContextTokensEstimate()
	fin := map[string]any{"role": "implementer", "context_mode": "fresh", "round": 1, "context_tokens_est": contextTokens}
	if jobID != "" {
		fin["job_id"] = jobID
	}
	if err != nil {
		fin["error"] = err.Error()
		d.Emitter.Emit(event.SubagentFinished, fin)
		return tools.ErrResult("implementer failed: %v%s\n\nSUBAGENT CONTEXT: mode=fresh round=1 approx_tokens=%d. If this was a context-length failure, retry with send_to_implementer context_mode='fresh'.", err, lifecycle.note, contextTokens)
	}
	fullReport := res.Report + lifecycle.note
	if res.Refused {
		fin["refused"] = true
	}
	if lifecycle.mutatingHandoff {
		fin["background_handoffs"] = len(lifecycle.handoffs)
		if res.Blocked {
			fin["blocked"] = true
		}
		d.mu.Lock()
		d.implReport = truncate(fullReport, 4096)
		d.mu.Unlock()
		d.Emitter.Emit(event.SubagentFinished, fin)
		return tools.OkResult("IMPLEMENTER REPORT (changeset deferred while handed-off mutation remains active)\n\n" + fullReport +
			"\n\nWait for or stop the handed-off job before reviewing, revising, or starting subsequent mutating work.")
	}
	if res.Blocked {
		fin["blocked"] = true
	}
	d.mu.Lock()
	d.implReport = truncate(fullReport, 4096)
	d.mu.Unlock()
	d.Emitter.Emit(event.SubagentFinished, fin)
	out := implementerOutcome(d, id, label, before, res, lifecycle.note)
	out.Content += subagentContextNote("fresh", 1, contextTokens, 0)
	return out
}

type subagentJobLifecycle struct {
	note            string
	handoffs        []jobs.Handoff
	mutatingHandoff bool
}

// resolveSubagentJobs is the completion boundary for an agent that can launch
// child background work. Default cleanup kills and joins running children before
// the agent's mutation lifetime can be released. A finish control may explicitly
// transfer named watchers to the parent; their completion then follows the
// parent's checkpoint/wait contract.
func resolveSubagentJobs(d *Deps, owner string, res *engine.Result) subagentJobLifecycle {
	if d.Jobs == nil {
		return subagentJobLifecycle{}
	}
	var retain []jobs.RetainRequest
	if res != nil {
		retain = res.HandoffJobs
	}
	reports, handoffs, rejected, unjoined := d.Jobs.ResolveOwner(owner, d.Emitter.Actor(), retain)
	var b strings.Builder
	if len(reports) > 0 {
		b.WriteString("\n\nBACKGROUND JOBS RESOLVED BEFORE SUBAGENT EXIT:")
		for _, report := range reports {
			d.Emitter.EmitAs(owner, event.JobClaimed, tools.WithElapsed(map[string]any{
				"id": report.ID, "kind": report.Kind, "label": report.Label,
				"status": string(report.Status), "result": report.Result, "reason": "subagent_exit",
			}, report))
			b.WriteString("\n\n")
			b.WriteString(tools.FormatJobReport(report))
		}
	}
	for _, handoff := range handoffs {
		d.Emitter.Emit(event.JobHandedOff, map[string]any{
			"id": handoff.ID, "owner": handoff.Owner, "purpose": handoff.Purpose,
			"delivery": handoff.Delivery, "mutates": handoff.Mutates,
		})
		fmt.Fprintf(&b, "\n\nBACKGROUND JOB HANDOFF: id=%s purpose=%q owner=%q delivery=%q mutates=%t",
			handoff.ID, handoff.Purpose, handoff.Owner, handoff.Delivery, handoff.Mutates)
	}
	if len(rejected) > 0 {
		b.WriteString("\n\nREJECTED BACKGROUND JOB HANDOFFS (jobs received default cleanup): " + strings.Join(rejected, "; "))
	}
	if len(unjoined) > 0 {
		b.WriteString("\n\nBACKGROUND JOBS NOT CONFIRMED STOPPED: supervision of " + strings.Join(unjoined, ", ") +
			" was lost, so their processes may still be running")
	}
	lifecycle := subagentJobLifecycle{note: b.String(), handoffs: handoffs}
	for _, handoff := range handoffs {
		lifecycle.mutatingHandoff = lifecycle.mutatingHandoff || handoff.Mutates
	}
	return lifecycle
}

func trackAgentJob(loop *engine.Loop, job *jobs.Job) {
	loop.Activity = func(update engine.ActivityUpdate) {
		var usage *jobs.Usage
		if update.TurnComplete {
			usage = &jobs.Usage{Input: update.Usage.Input, Output: update.Usage.Output,
				CacheRead: update.Usage.CacheRead, CacheWrite: update.Usage.CacheWrite, Total: update.Usage.Total}
		}
		job.UpdateActivity(update.CurrentTool, usage)
	}
}

// emitAgentJobFinished records a job_finished event for an agent job, tagged with
// the coordinator actor and carrying its final status and report tail. Mirrors
// tools.emitJobFinished for the bash-job path.
func emitAgentJobFinished(em *event.Emitter, job *jobs.Job) {
	rep := job.Report()
	em.Emit(event.JobFinished, tools.WithElapsed(map[string]any{
		"id": rep.ID, "kind": rep.Kind, "label": rep.Label,
		"status": string(rep.Status), "tail": rep.Result,
	}, rep))
}

func sendToImplementer(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name: "send_to_implementer",
		Description: "Revise the completed implementer run. Retain useful history or choose fresh for a changed " +
			"approach/obsolete context. Near-limit history refreshes automatically. Fresh keeps the resolved model " +
			"and receives the task, current diff, verification report, and your handoff.",
		Params: tools.Obj(map[string]any{
			"task_id":      tools.StrProp("task id"),
			"instructions": tools.StrProp("clear, consolidated, self-contained instructions: unresolved findings, current intended approach, and required verification; bounded to 32 KiB"),
			"context_mode": map[string]any{"type": "string", "enum": []string{"retain", "fresh"}, "description": "optional revision context strategy: 'retain' (default) or 'fresh'"},
		}, "task_id", "instructions"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			if refusal := d.breakerRefusal("send_to_implementer", id); refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			taskID := canonicalTaskID(d, id)
			instr, _ := tools.GetString(params, "instructions")
			if ledger := d.ledgerImplementerSection(taskID); ledger != "" {
				// The ledger's unresolved findings get their own budget ahead of
				// the free-form instructions.
				instr = ledger + "\n" + boundedRevisionHandoff(instr)
			}
			instr = boundedRevisionHandoff(instr)
			requestedMode, err := revisionContextMode(params)
			if err != nil {
				return tools.ErrResult("send_to_implementer: %v", err), nil
			}
			d.mu.Lock()
			loop := d.impl
			if loop == nil {
				d.mu.Unlock()
				return tools.ErrResult("send_to_implementer: no implementer yet; call spawn_implementer first"), nil
			}
			if d.implTask != "" && d.implTask != taskID {
				implTask := d.implTask
				d.mu.Unlock()
				return tools.ErrResult("send_to_implementer: the implementer works on task %s, not %s; call spawn_implementer for task %s", implTask, taskID, taskID), nil
			}
			if d.implRunning {
				job := d.implJob
				d.mu.Unlock()
				if job != nil {
					return tools.ErrResult("send_to_implementer: implementer job %s is still running or unwinding; wait for its report and actual completion, stop it with kill_job, or use a separate workstream", job.ID()), nil
				}
				return tools.ErrResult("send_to_implementer: the direct implementer is still running; wait for it to finish or use a separate workstream"), nil
			}
			spec := d.implSpec
			token := d.implToken
			priorRound := d.implRound
			priorReport := d.implReport
			// Mark the new top-level turn active while holding d.mu so two concurrent
			// sends cannot both drive the same implementer loop.
			d.implRunning = true
			d.mu.Unlock()
			defer d.finishImplementerExecution(token, loop)

			priorTokens := loop.ContextTokensEstimate()
			rolloverOldTokens := priorTokens
			mode, rolloverReason, newTokens := requestedMode, "", 0
			rollover := requestedMode == "fresh"
			if rollover {
				rolloverReason = "coordinator_fresh"
			} else if exceedsContextBudget(spec, loop.ContextTokensEstimateWith(revisePrompt(instr))) {
				rollover = true
				mode = "fresh"
				rolloverReason = "automatic_pressure"
			}
			if rollover {
				t, getErr := d.Docs.Get(id)
				if getErr != nil {
					return tools.ErrResult("send_to_implementer: %v", getErr), nil
				}
				retireLoop(loop)
				loop = freshImplementerLoop(d, spec, token, t, instr, priorReport)
				newTokens = loop.ContextTokensEstimate()
				d.mu.Lock()
				d.impl = loop
				d.mu.Unlock()
			} else {
				loop.Post(revisePrompt(instr))
			}
			round := priorRound + 1
			d.mu.Lock()
			d.implRound = round
			d.mu.Unlock()
			changes, changeErr := d.changeset(id)
			if changeErr != nil {
				return tools.ErrResult("send_to_implementer: inspect changeset: %v", changeErr), nil
			}
			before := changes.ID
			spawnData := subagentSpawnData("implementer", spec, mode, round, priorTokens, newTokens, rolloverReason)
			spawnData["revise"] = true
			d.Emitter.Emit(event.SubagentSpawned, spawnData)
			loop.ContextLengthHandled = true

			// A context error on the first provider call has executed no tool and is
			// therefore safe to recover once. Never replay a Run after its history grew:
			// an implementer tool may already have mutated the workspace.
			historyLen := len(loop.History())
			res, runErr := loop.Run(ctx)
			if runErr != nil && engine.IsContextLengthError(runErr) && len(loop.History()) == historyLen && ctx.Err() == nil {
				t, getErr := d.Docs.Get(id)
				if getErr == nil {
					oldTokens := loop.ContextTokensEstimate()
					retireLoop(loop)
					loop = freshImplementerLoop(d, spec, token, t, instr, priorReport)
					mode, rolloverReason = "fresh", "context_error_recovery"
					rolloverOldTokens = oldTokens
					newTokens = loop.ContextTokensEstimate()
					d.mu.Lock()
					d.impl = loop
					d.mu.Unlock()
					recoverySpawn := subagentSpawnData("implementer", spec, mode, round, oldTokens, newTokens, rolloverReason)
					recoverySpawn["revise"] = true
					d.Emitter.Emit(event.SubagentSpawned, recoverySpawn)
					res, runErr = loop.Run(ctx)
				}
			}
			lifecycle := resolveSubagentJobs(d, "implementer", res)
			contextTokens := loop.ContextTokensEstimate()
			if runErr != nil {
				finishData := map[string]any{"role": "implementer", "error": runErr.Error(),
					"context_mode": mode, "round": round, "context_tokens_est": contextTokens}
				addRolloverFields(finishData, rolloverReason, rolloverOldTokens, newTokens)
				d.Emitter.Emit(event.SubagentFinished, finishData)
				return tools.ErrResult("implementer failed: %v%s\n\nSUBAGENT CONTEXT: mode=%s round=%d approx_tokens=%d", runErr, lifecycle.note, mode, round, contextTokens), nil
			}
			fullReport := res.Report + lifecycle.note
			if lifecycle.mutatingHandoff {
				finishData := map[string]any{"role": "implementer", "context_mode": mode, "round": round,
					"context_tokens_est": contextTokens, "background_handoffs": len(lifecycle.handoffs)}
				addRolloverFields(finishData, rolloverReason, rolloverOldTokens, newTokens)
				if res.Blocked {
					finishData["blocked"] = true
				}
				d.mu.Lock()
				d.implReport = truncate(fullReport, 4096)
				d.mu.Unlock()
				d.Emitter.Emit(event.SubagentFinished, finishData)
				return tools.OkResult("IMPLEMENTER REPORT (changeset deferred while handed-off mutation remains active)\n\n" + fullReport +
					"\n\nWait for or stop the handed-off job before reviewing, revising, or starting subsequent mutating work."), nil
			}
			finishData := map[string]any{"role": "implementer", "context_mode": mode, "round": round,
				"context_tokens_est": contextTokens}
			addRolloverFields(finishData, rolloverReason, rolloverOldTokens, newTokens)
			if res.Refused {
				finishData["refused"] = true
			}
			if res.Blocked {
				finishData["blocked"] = true
			}
			d.mu.Lock()
			d.implReport = truncate(fullReport, 4096)
			d.mu.Unlock()
			d.Emitter.Emit(event.SubagentFinished, finishData)
			out := implementerOutcome(d, id, "revision", before, res, lifecycle.note)
			out.Content += subagentContextNote(mode, round, contextTokens, priorTokens)
			return out, nil
		},
	}
}

func boundedRevisionHandoff(s string) string {
	const marker = "\n…[revision handoff truncated]"
	s = strings.TrimSpace(s)
	if len(s) <= maxRevisionHandoffBytes {
		return s
	}
	return validUTF8Prefix(s, maxRevisionHandoffBytes-len(marker)) + marker
}

const defaultContextSafeFraction = 0.80

func exceedsContextBudget(spec AgentSpec, projectedTokens int) bool {
	if spec.ContextWindow <= 0 {
		return false
	}
	fraction := spec.ContextSafeFraction
	if fraction <= 0 || fraction > 1 {
		fraction = defaultContextSafeFraction
	}
	return projectedTokens >= int(float64(spec.ContextWindow)*fraction)
}

func freshImplementerLoop(d *Deps, spec AgentSpec, token *workspacelease.Token, t *docs.Task, instructions, priorReport string) *engine.Loop {
	loop := newImplementerLoop(d, spec, token)
	var handoff strings.Builder
	handoff.WriteString("Coordinator revision instructions (authoritative unresolved findings, approach, and required verification):\n")
	handoff.WriteString(instructions)
	if report := strings.TrimSpace(priorReport); report != "" {
		handoff.WriteString("\n\nLatest implementer report / verification state:\n")
		handoff.WriteString(truncate(report, 4096))
	}
	seed := freshRevisePrompt(t, boundedRevisionHandoff(handoff.String()))
	if changes, err := d.changeset(t.ID); err == nil && strings.TrimSpace(changes.Diff) != "" {
		seed += "\n\nCurrent bounded scoped changeset " + changes.ID + " (baseline " + changes.BaselineID + "; inspect the tree for anything omitted):\n" + truncate(changes.Diff, maxDiffChars)
	}
	loop.Seed(seed)
	return loop
}

func subagentSpawnData(role string, spec AgentSpec, mode string, round, oldTokens, newTokens int, reason string) map[string]any {
	data := map[string]any{"role": role, "model": spec.Model, "logical_model": spec.Name,
		"context_mode": mode, "round": round, "prior_context_tokens_est": oldTokens}
	addRolloverFields(data, reason, oldTokens, newTokens)
	return data
}

func addRolloverFields(data map[string]any, reason string, oldTokens, newTokens int) {
	if reason == "" {
		return
	}
	data["rollover_reason"] = reason
	data["old_context_tokens_est"] = oldTokens
	data["new_context_tokens_est"] = newTokens
}

func revisionContextMode(params any) (string, error) {
	mode, _ := tools.GetString(params, "context_mode")
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return "retain", nil
	}
	if mode != "retain" && mode != "fresh" {
		return "", fmt.Errorf("context_mode must be 'retain' or 'fresh', got %q", mode)
	}
	return mode, nil
}

// implementerWorkspace is the tool workspace of this session's implementer.
// Its backlog-file edits claim tasks like the work coordinator's.
func (d *Deps) implementerWorkspace(token *workspacelease.Token) *tools.Workspace {
	em := d.Emitter.With("implementer")
	return &tools.Workspace{
		Root: d.Workspace, Env: append([]string(nil), d.Env...),
		WriteRoots: tools.NormalizeRoots(d.WriteRoots), Jobs: d.Jobs, JobSupervisor: d.JobSupervisor,
		OutputDir: d.OutputDir, Emitter: em, Ownership: d.Ownership,
		MutationToken: token, DocsWriteLock: d.docsWriteLock(), SharedBookkeeping: d.sharedBookkeeping(), LineAttributed: d.lineAttributed(),
		OnWrite: func(path string) string { return d.onBacklogEdit(em, path) },
	}
}

func newImplementerLoop(d *Deps, spec AgentSpec, token *workspacelease.Token) *engine.Loop {
	reg := tools.New()
	reg.Add(tools.Worker(d.implementerWorkspace(token))...)
	reg.Add(coordinationTools(d)...)
	loop := d.newLoop(spec, sys(implementerSystem, false, d.Workspace), reg, "implementer")
	loop.ContextLengthHandled = true
	return loop
}

func subagentContextNote(mode string, round, current, prior int) string {
	return fmt.Sprintf("\n\nSUBAGENT CONTEXT: mode=%s round=%d approx_tokens=%d prior_tokens=%d", mode, round, current, prior)
}

// reviewTierBlurb describes the review tiers available to the coordinator. When
// the session supplies the project's effective tiers (Deps.ReviewTiers) it names
// each one with its guidance and reviewer line-up, so a project that configures
// custom tiers (e.g. a "deep" tier with a readability reviewer and a performance
// reviewer) has them discoverable in the tool schema rather than only in config.
func reviewTierBlurb(d *Deps) string {
	var tiers []ReviewTierInfo
	if d.ReviewTiers != nil {
		tiers = d.ReviewTiers()
	}
	if len(tiers) == 0 {
		return "Match review_tier to the change: 'self-review' (you review it yourself; NO reviewer agent; only " +
			"tiny, low-risk changes), 'standard' (one reviewer; ordinary changes), or 'comprehensive' (all " +
			"configured reviewers in parallel; large, risky, security-sensitive, or hard-to-reverse changes). " +
			"Omit it for the configured default."
	}
	var b strings.Builder
	b.WriteString("Match review_tier to the change. Tiers:")
	for _, t := range tiers {
		b.WriteString("\n- '" + t.Name + "'")
		if t.Default {
			b.WriteString(" (default)")
		}
		if t.Description != "" {
			b.WriteString(": " + t.Description)
		}
		switch {
		case t.SelfReview:
			b.WriteString(" [no reviewer agent; you review the change yourself]")
		case len(t.Reviewers) > 0:
			b.WriteString(" [reviewers: " + strings.Join(t.Reviewers, ", ") + "]")
		}
	}
	b.WriteString("\nOmit review_tier for the default tier.")
	return b.String()
}

func spawnReviewers(d *Deps) *gollama.Tool {
	tierNames := "e.g. self-review, standard, comprehensive"
	if d.ReviewTiers != nil {
		var names []string
		for _, t := range d.ReviewTiers() {
			names = append(names, t.Name)
		}
		if len(names) > 0 {
			tierNames = "one of: " + strings.Join(names, ", ")
		}
	}
	return &gollama.Tool{
		Name: "spawn_reviewers",
		Description: "Get independent, concurrent reviews of the changes. " +
			reviewTierBlurb(d) + " " +
			"Returns each verdict (accept, ready_to_deploy, or revise) and findings; the tier is recorded in session events. " +
			"background:true returns a job_id at once; verdicts arrive automatically or via wait. Reviewers are " +
			"read-only, so they may run alongside other work.",
		Params: tools.Obj(map[string]any{
			"task_id":     tools.StrProp("task id"),
			"review_tier": tools.StrProp("review tier (" + tierNames + "); omit for the configured default"),
			"background":  tools.BoolProp("run the reviewers as a background job instead of blocking (always allowed)"),
			"handoff":     tools.StrProp("optional context every reviewer receives with the diff: your verification evidence (commands run and results, checks a reviewer cannot rerun, such as device or remote builds) and anything the diff does not show; bounded to 32 KiB"),
			"paths":       tools.StrArrProp(reviewPathsDescription),
		}, "task_id"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			t, err := d.Docs.Get(id)
			if err != nil {
				return tools.ErrResult("spawn_reviewers: %v", err), nil
			}
			// Reviewing a task makes it the session's focus even when the session
			// resumed an already in_progress task without update_task.
			if holder := d.claimFocus(t.ID); holder != "" {
				return heldError("spawn_reviewers", t.ID, holder), nil
			}
			if refusal := d.breakerRefusal("spawn_reviewers", t.ID); refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			if refusal := d.liveWriterRefusal("spawn_reviewers"); refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			reviewPaths := normalizePaths(tools.GetStringSlice(params, "paths"))
			preloadedDiff := d.reviewDiff(id, reviewPaths...)
			if preloadedDiff.Err != nil {
				return tools.ErrResult("spawn_reviewers: changeset evidence failed: %v", preloadedDiff.Err), nil
			}
			d.mu.Lock()
			d.reviewPaths = reviewPaths
			d.mu.Unlock()
			tier, _ := tools.GetString(params, "review_tier")
			var plan ReviewPlan
			if d.ReviewTier != nil {
				plan = d.ReviewTier(tier)
			} else {
				plan = ReviewPlan{Tier: "default", Requested: tier, Specs: d.reviewerSpecs()}
			}
			if plan.Err != nil {
				return tools.ErrResult("spawn_reviewers: %v", plan.Err), nil
			}
			// The candidate check gates reviewers before they start. A
			// background review runs it as the job's first stage, so the
			// coordinator gets the job id at once.
			background := tools.GetBool(params, "background", false)
			var checkNote string
			if !background || plan.SelfReview {
				checkRefusal, note := d.candidateCheck(ctx, "spawn_reviewers", preloadedDiff)
				if checkRefusal != "" {
					return tools.ErrResult("%s", checkRefusal), nil
				}
				checkNote = note
			}

			// Surface the tier selection in events. A reviewer's label may differ
			// from its model (a tier can task two focuses at the same model), so
			// both are recorded.
			revNames := make([]string, 0, len(plan.Specs))
			revModels := make([]string, 0, len(plan.Specs))
			for _, s := range plan.Specs {
				revNames = append(revNames, s.label())
				revModels = append(revModels, s.Name)
			}
			d.Emitter.Emit(event.ReviewTierSelected, map[string]any{
				"task": id, "tier": plan.Tier, "requested": plan.Requested,
				"self_review": plan.SelfReview, "fallback": plan.Fallback,
				"reviewers": revNames, "models": revModels,
			})
			if plan.SelfReview {
				d.mu.Lock()
				prevReviewers := d.reviewers
				d.reviewers = nil
				// An earlier background job still in its candidate check no
				// longer owns the review, so it starts no reviewers.
				d.reviewJob = nil
				d.mu.Unlock()
				retireReviewers(prevReviewers)
				return tools.OkResult(fmt.Sprintf("Review tier %q is a coordinator self-review: no reviewer agent was "+
					"spawned — you (the coordinator) must review this change yourself. Check the identified scoped snapshot "+
					"against the task's acceptance criteria, then decide whether to commit or send revisions to the implementer.\n\n%s%s%s%s",
					plan.Tier, compactReviewDiffEvidence(preloadedDiff), otherChangesCommitNote(preloadedDiff), namedReviewPathsNote(reviewPaths, preloadedDiff.EmptyDirs),
					candidateCheckResultNote(checkNote))), nil
			}

			specs := plan.Specs
			if len(specs) == 0 {
				specs = d.reviewerSpecs()
			}
			// Reviewer Bash requires byte-and-mode confinement. Warn once per spawn
			// when shell verification is disabled; non-shell inspection remains available.
			if sandbox.Available() == sandbox.None {
				d.Emitter.Emit(event.Narration, map[string]any{
					"msg": "reviewer bash unavailable on this platform because secure filesystem confinement is unavailable; Read and Search remain available",
				})
			}
			hasDiff := len(preloadedDiff.History) > 0
			suppliedHandoff, _ := tools.GetString(params, "handoff")
			deployNote := d.deployFollowUpNote(t.ID, preloadedDiff)
			ledgerSection := d.ledgerReviewerSection(t.ID)
			round, refusal := d.beginReviewRound("spawn_reviewers", t.ID)
			if refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			// startReviewers builds the reviewer loops, with the candidate
			// check's note in their handoff, and installs them as the session's
			// reviewers. A background job (job non-nil) installs them only while
			// it is still the session's review job: a newer review that started
			// during its candidate check keeps its reviewers, and ok is false.
			startReviewers := func(checkNote string, job *jobs.Job) (_ []*reviewerHandle, ok bool) {
				handoff := boundedRevisionHandoff(withCandidateCheckNote(checkNote, suppliedHandoff))
				implementationEvidence := reviewerImplementationEvidence(d)
				if handoff != "" {
					implementationEvidence = coordinatorReviewEvidence(d, handoff)
				}
				if deployNote != "" {
					implementationEvidence += "\n\n" + deployNote
				}
				if ledgerSection != "" {
					implementationEvidence += "\n\n" + ledgerSection
				}
				receipts := d.coordinatorReceiptsFor(preloadedDiff.Tree)
				if note := coordinatorReceiptsNote(receipts); note != "" {
					implementationEvidence += "\n\n" + note
				}
				// Backends are built outside d.mu: resolving a subscription credential
				// may take a network round trip.
				var handles []*reviewerHandle
				d.mu.Lock()
				firstSlot := d.reviewerSeq + 1
				d.reviewerSeq += len(specs)
				d.mu.Unlock()
				for i, spec := range specs {
					reg := tools.New()
					actor := "reviewer:" + spec.label()
					ws := &tools.Workspace{Root: d.Workspace, Env: append([]string(nil), d.Env...),
						ReviewSnapshot: preloadedDiff.SnapshotID, ReviewTree: preloadedDiff.Tree, OutputDir: d.OutputDir,
						Ownership: d.Ownership, MutationToken: d.mutationToken(actor)}
					ws.SetCoordinatorReceipts(receipts)
					reg.Add(tools.Reviewer(ws)...)
					loop := d.newLoop(spec, inspectSys(reviewerSystemFocused(spec.Focus), d.Workspace), reg, actor)
					loop.ContextLengthHandled = true
					if hasDiff {
						// Each loop owns its history slice even though every reviewer sees
						// the same stable staged snapshot.
						loop.SetHistory(append([]gollama.Message(nil), preloadedDiff.History...))
						emitSyntheticReviewDiff(d.Emitter, spec, actor, preloadedDiff)
					}
					loop.Seed(reviewerPrompt(t, spec.Focus, hasDiff) + "\n\n" + compactReviewDiffEvidence(preloadedDiff) + "\n\n" + implementationEvidence)
					handles = append(handles, &reviewerHandle{name: spec.label(), slot: fmt.Sprintf("slot%d", firstSlot+i), model: spec.Name, spec: spec,
						loop: loop, workspace: ws, round: 1, contextMode: "fresh", evidence: preloadedDiff, handoff: handoff})
				}
				d.mu.Lock()
				if job != nil && d.reviewJob != job {
					d.mu.Unlock()
					retireReviewers(handles)
					return nil, false
				}
				prevReviewers := d.reviewers
				d.reviewers = handles
				d.reviewTask = t.ID
				d.mu.Unlock()
				retireReviewers(prevReviewers)
				return handles, true
			}

			if background {
				if d.Jobs == nil {
					d.abortReviewRound(t.ID)
					return tools.ErrResult("spawn_reviewers: background subagents are not available in this session"), nil
				}
				// Reviewers are read-only, so a reviewer job is non-mutating and runs
				// freely in parallel with anything (no single-writer guard).
				job, ok := d.Jobs.TryStartTracked("agent", "reviewers "+id, d.Emitter.Actor())
				if !ok {
					d.abortReviewRound(t.ID)
					return tools.ErrResult("spawn_reviewers: session is shutting down; background reviewers were not started"), nil
				}
				d.mu.Lock()
				d.reviewJob = job
				d.mu.Unlock()
				d.Emitter.Emit(event.JobStarted, map[string]any{"id": job.ID(), "kind": job.Kind(), "label": job.Label(), "mutates": job.Mutates()})
				go func() {
					defer job.ExecutionComplete()
					checkRefusal, checkNote := d.candidateCheck(job.Context(), "spawn_reviewers", preloadedDiff)
					if checkRefusal != "" {
						d.abortReviewRound(t.ID)
						if job.Finish(jobs.Failed, checkRefusal) {
							emitAgentJobFinished(d.Emitter, job)
						}
						return
					}
					handles, current := startReviewers(checkNote, job)
					if !current {
						d.abortReviewRound(t.ID)
						if job.Finish(jobs.Failed, fmt.Sprintf("spawn_reviewers: reviewers on task %s were not started: a newer review "+
							"replaced this one while its candidate check ran", t.ID)) {
							emitAgentJobFinished(d.Emitter, job)
						}
						return
					}
					for _, h := range handles {
						trackAgentJob(h.loop, job)
					}
					results, ledger := runReviewers(job.Context(), d, handles, t.ID, job.ID(), round)
					d.candidate.remove()
					if job.Finish(jobs.Done, aggregateReviews(results, ledger)+reviewedOtherChangesNote(handles)+namedReviewPathsNote(reviewPaths, reviewedEmptyDirs(handles))+candidateCheckResultNote(checkNote)+reviewedReceiptsNote(handles)) {
						emitAgentJobFinished(d.Emitter, job)
					}
				}()
				return tools.OkResult(fmt.Sprintf("started background job %s: reviewers on task %s. "+
					"Their verdicts arrive automatically when the review finishes, or call wait([%q]).", job.ID(), id, job.ID())), nil
			}

			d.mu.Lock()
			d.reviewJob = nil
			d.mu.Unlock()
			handles, _ := startReviewers(checkNote, nil)
			results, ledger := runReviewers(ctx, d, handles, t.ID, "", round)
			d.candidate.remove()
			return tools.OkResultView(aggregateReviews(results, ledger)+reviewedOtherChangesNote(handles)+namedReviewPathsNote(reviewPaths, reviewedEmptyDirs(handles))+candidateCheckResultNote(checkNote)+reviewedReceiptsNote(handles), aggregateReviewsView(results)), nil
		},
	}
}

// reviewPathsDescription documents spawn_reviewers' and re_review's paths.
const reviewPathsDescription = "optional files (workspace-relative; a directory takes the changed files under it) to include whole in the review snapshot although this " +
	"session's attribution leaves them out, such as this session's shell writes or deletions the change manifest lists " +
	"as UNATTRIBUTED; name the same paths in the commit tool's paths. re_review keeps the previous round's paths unless " +
	"given new ones ([] clears them)"

// currentReviewPaths returns the files named for review (reviewPaths).
func (d *Deps) currentReviewPaths() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.reviewPaths...)
}

func reReview(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name: "re_review",
		Description: "Review the revised scoped snapshot with the same reviewer slots/models/focuses. Retain useful " +
			"history or choose fresh for broad revisions; near-limit contexts refresh automatically. Both modes " +
			"deliver your handoff and the latest implementer report; fresh also gets the current diff preloaded and " +
			"prior substantive findings.",
		Params: tools.Obj(map[string]any{
			"task_id":      tools.StrProp("task id"),
			"context_mode": map[string]any{"type": "string", "enum": []string{"retain", "fresh"}, "description": "optional review context strategy: 'retain' (default) or 'fresh'"},
			"handoff":      tools.StrProp("optional context every reviewer receives in either mode: what changed, verification you ran since the last round (commands and results), prior blockers to verify, and any changed approach; self-contained for fresh mode; bounded to 32 KiB"),
			"paths":        tools.StrArrProp(reviewPathsDescription),
		}, "task_id"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			mode, err := revisionContextMode(params)
			if err != nil {
				return tools.ErrResult("re_review: %v", err), nil
			}
			handoff, _ := tools.GetString(params, "handoff")
			handoff = boundedRevisionHandoff(handoff)
			d.mu.Lock()
			handles := append([]*reviewerHandle(nil), d.reviewers...)
			job := d.reviewJob
			reviewTask := d.reviewTask
			d.mu.Unlock()
			if len(handles) == 0 {
				return tools.ErrResult("re_review: no reviewers yet; call spawn_reviewers first"), nil
			}
			if job != nil && job.Status() == jobs.Running {
				return tools.ErrResult("re_review: reviewers job %s is still running; wait for its verdicts first", job.ID()), nil
			}
			t, getErr := d.Docs.Get(id)
			if getErr != nil {
				return tools.ErrResult("re_review: %v", getErr), nil
			}
			if holder := d.claimFocus(t.ID); holder != "" {
				return heldError("re_review", t.ID, holder), nil
			}
			if reviewTask != "" && reviewTask != t.ID {
				return tools.ErrResult("re_review: the reviewers review task %s, not %s; call spawn_reviewers for task %s", reviewTask, t.ID, t.ID), nil
			}
			if refusal := d.breakerRefusal("re_review", t.ID); refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			if refusal := d.liveWriterRefusal("re_review"); refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			reviewPaths := d.currentReviewPaths()
			if m, ok := params.(map[string]any); ok && m["paths"] != nil {
				reviewPaths = normalizePaths(tools.GetStringSlice(params, "paths"))
			}
			currentDiff := d.reviewDiff(id, reviewPaths...)
			if currentDiff.Err != nil {
				return tools.ErrResult("re_review: changeset evidence failed: %v", currentDiff.Err), nil
			}
			// The attempted paths are kept even when the check refuses, as
			// spawn_reviewers keeps them, so candidate Bash reproduces that tree.
			d.mu.Lock()
			d.reviewPaths = reviewPaths
			d.mu.Unlock()
			checkRefusal, checkNote := d.candidateCheck(ctx, "re_review", currentDiff)
			if checkRefusal != "" {
				return tools.ErrResult("%s", checkRefusal), nil
			}
			handoff = boundedRevisionHandoff(withCandidateCheckNote(checkNote, handoff))
			round, refusal := d.beginReviewRound("re_review", t.ID)
			if refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			currentEvidence := compactReviewDiffEvidence(currentDiff)
			ledger := d.ledgerReviewerSection(t.ID)
			retainedPrompt := reReviewPrompt
			if ledger != "" {
				retainedPrompt += "\n\n" + ledger
			}
			if evidence := coordinatorReviewEvidence(d, handoff); evidence != "" {
				retainedPrompt += "\n\n" + evidence
			}
			for _, h := range handles {
				h.priorContextTokens = h.loop.ContextTokensEstimate()
				h.newContextTokens = 0
				h.rolloverReason = ""
				h.handoff = reviewerContinuationHandoff(h.lastReview, handoff, ledger,
					changedSinceReviewEvidence(d.Repo, h.evidence, currentDiff, freshDeltaManifestBytes))
				rollover := mode == "fresh"
				if rollover {
					h.rolloverReason = "coordinator_fresh"
				} else if exceedsContextBudget(h.spec, h.loop.ContextTokensEstimateWith(retainedPrompt)) {
					rollover = true
					h.rolloverReason = "automatic_pressure"
				}
				if rollover {
					loop, ws := freshReviewerLoop(d, h.spec, t, h.handoff, currentDiff)
					d.mu.Lock()
					prev := h.loop
					h.loop, h.workspace = loop, ws
					d.mu.Unlock()
					retireLoop(prev)
					h.newContextTokens = h.loop.ContextTokensEstimate()
					h.contextMode = "fresh"
				} else {
					receipts := d.coordinatorReceiptsFor(currentDiff.Tree)
					if h.workspace != nil {
						h.workspace.SetReviewIdentity(currentDiff.SnapshotID, currentDiff.Tree)
						h.workspace.SetCoordinatorReceipts(receipts)
					}
					deltaEvidence := changedSinceReviewEvidence(d.Repo, h.evidence, currentDiff, retainedDeltaManifestBytes)
					if note := d.deployFollowUpNote(t.ID, currentDiff); note != "" {
						deltaEvidence += "\n\n" + note
					}
					if note := coordinatorReceiptsNote(receipts); note != "" {
						deltaEvidence += "\n\n" + note
					}
					h.loop.Post(retainedPrompt + "\n\n" + deltaEvidence + "\n\n" + currentEvidence)
					h.contextMode = "retain"
				}
				h.evidence = currentDiff
				h.round++
			}
			results, ledgerNote := runReviewers(ctx, d, handles, t.ID, "", round)
			d.candidate.remove()
			return tools.OkResultView(aggregateReviews(results, ledgerNote)+reviewedOtherChangesNote(handles)+namedReviewPathsNote(reviewPaths, reviewedEmptyDirs(handles))+candidateCheckResultNote(checkNote)+reviewedReceiptsNote(handles), aggregateReviewsView(results)), nil
		},
	}
}

// reviewerContinuationHandoff is a fresh reviewer's handoff: the task's
// finding ledger (unresolved accepted blocker/major findings and the settled
// ones not to restate), the delta since the snapshot it last reviewed, the
// coordinator's handoff, and the reviewer's prior summary.
func reviewerContinuationHandoff(previous review, supplied, ledger, delta string) string {
	var parts []string
	// The bounded ledger (8 KiB) and delta (freshDeltaManifestBytes plus its
	// header and command) go first so a long coordinator narrative cannot push
	// them beyond the handoff bound; the narrative is trimmed instead.
	for _, part := range []string{ledger, delta} {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	if supplied = strings.TrimSpace(supplied); supplied != "" {
		parts = append(parts, "Coordinator handoff / current verification state:\n"+supplied)
	}
	if summary := strings.TrimSpace(previous.Summary); summary != "" {
		parts = append(parts, "Prior review summary / verification state:\n"+summary)
	}
	return boundedRevisionHandoff(strings.Join(parts, "\n\n"))
}

const implementerReportHeading = "Latest implementation/verification evidence (implementer report):\n"

// latestImplementerReport returns the bounded latest implementer report, or ""
// when no implementer has reported.
func latestImplementerReport(d *Deps) string {
	d.mu.Lock()
	report := strings.TrimSpace(d.implReport)
	d.mu.Unlock()
	const maxReportBytes = 4096
	const marker = "\n…[implementation report truncated]"
	if len(report) > maxReportBytes {
		report = validUTF8Prefix(report, maxReportBytes-len(marker)) + marker
	}
	return report
}

func reviewerImplementationEvidence(d *Deps) string {
	report := latestImplementerReport(d)
	if report == "" {
		report = "(no implementer report is available; verify against the current tree and diff)"
	}
	return implementerReportHeading + report
}

// coordinatorReviewEvidence is the coordinator's handoff followed by the latest
// implementer report, for an initial reviewer (spawn_reviewers) or a retained
// one (re_review). It is "" when neither exists. handoff is already bounded.
func coordinatorReviewEvidence(d *Deps, handoff string) string {
	var parts []string
	if handoff = strings.TrimSpace(handoff); handoff != "" {
		parts = append(parts, "Coordinator handoff / current verification state:\n"+handoff)
	}
	if report := latestImplementerReport(d); report != "" {
		parts = append(parts, implementerReportHeading+report)
	}
	return strings.Join(parts, "\n\n")
}

func freshReviewerHandoff(d *Deps, handoff string) string {
	evidence := reviewerImplementationEvidence(d)
	handoff = strings.TrimSpace(handoff)
	if handoff == "" {
		return evidence
	}
	const marker = "\n…[revision handoff truncated]"
	limit := maxRevisionHandoffBytes - len(evidence) - 2
	if len(handoff) > limit {
		handoff = validUTF8Prefix(handoff, limit-len(marker)) + marker
	}
	return handoff + "\n\n" + evidence
}

func freshReviewerLoop(d *Deps, spec AgentSpec, t *docs.Task, handoff string, preloadedDiff reviewDiffBuild) (*engine.Loop, *tools.Workspace) {
	hasDiff := len(preloadedDiff.History) > 0
	reg := tools.New()
	actor := "reviewer:" + spec.label()
	ws := &tools.Workspace{Root: d.Workspace, Env: append([]string(nil), d.Env...),
		ReviewSnapshot: preloadedDiff.SnapshotID, ReviewTree: preloadedDiff.Tree, OutputDir: d.OutputDir,
		Ownership: d.Ownership, MutationToken: d.mutationToken(actor)}
	receipts := d.coordinatorReceiptsFor(preloadedDiff.Tree)
	ws.SetCoordinatorReceipts(receipts)
	reg.Add(tools.Reviewer(ws)...)
	loop := d.newLoop(spec, inspectSys(reviewerSystemFocused(spec.Focus), d.Workspace), reg, actor)
	loop.ContextLengthHandled = true
	if hasDiff {
		loop.SetHistory(append([]gollama.Message(nil), preloadedDiff.History...))
		emitSyntheticReviewDiff(d.Emitter, spec, actor, preloadedDiff)
	}
	seed := freshReReviewPrompt(t, spec.Focus, freshReviewerHandoff(d, handoff), hasDiff) + "\n\n" + compactReviewDiffEvidence(preloadedDiff)
	if note := d.deployFollowUpNote(t.ID, preloadedDiff); note != "" {
		seed += "\n\n" + note
	}
	if note := coordinatorReceiptsNote(receipts); note != "" {
		seed += "\n\n" + note
	}
	loop.Seed(seed)
	return loop, ws
}

func askUser(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name: "ask_user",
		Description: "Ask when human input is useful; unattended runs return guidance instead. Make each question " +
			"self-contained with brief context, not a reference to unseen transcript. Question text is Markdown " +
			"shown where the user answers: state the question first, then put any picture it is about on its " +
			"own line as ![alt](workspace path) and name other files as backticked paths, rather than pointing " +
			"at an earlier message. Options are plain text and render as choices " +
			"beside free text. Never request credential values: ask for the KEY_ENV name and direct the user to " +
			"ycc token set <KEY_ENV>.",
		Params: tools.Obj(map[string]any{
			"question": tools.StrProp("the question (single form)"),
			"options":  tools.StrArrProp("suggested answers (single form)"),
			"questions": map[string]any{
				"type":        "array",
				"description": "batch form: several questions, each with its own options",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"question": tools.StrProp("the question"),
						"options":  tools.StrArrProp("suggested answers"),
					},
					"required": []string{"question"},
				},
			},
		}),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			rawQs := tools.GetMapSlice(params, "questions")
			if len(rawQs) > 0 {
				var qs []Question
				for _, qm := range rawQs {
					prompt, _ := tools.GetString(qm, "question")
					if strings.TrimSpace(prompt) == "" {
						continue
					}
					qs = append(qs, Question{Prompt: prompt, Options: tools.GetStringSlice(qm, "options")})
				}
				if len(qs) == 0 {
					return tools.ErrResult("ask_user: 'questions' must contain at least one question with non-empty text"), nil
				}
				ans, err := d.Asker.AskMany(ctx, qs)
				if err != nil {
					if errors.Is(err, jobs.ErrRestartSuspend) {
						// Suspended by a graceful daemon restart: no result, so reopen
						// restores the question.
						return nil, err
					}
					return tools.ErrResult("ask_user: %v", err), nil
				}
				return tools.OkResult(FormatAskManyAnswers(qs, ans)), nil
			}

			q, _ := tools.GetString(params, "question")
			if strings.TrimSpace(q) == "" {
				return tools.ErrResult("ask_user: provide a 'question' or a non-empty 'questions' list"), nil
			}
			opts := tools.GetStringSlice(params, "options")
			ans, err := d.Asker.Ask(ctx, q, opts)
			if err != nil {
				if errors.Is(err, jobs.ErrRestartSuspend) {
					// Suspended by a graceful daemon restart: no result, so reopen
					// restores the question.
					return nil, err
				}
				return tools.ErrResult("ask_user: %v", err), nil
			}
			return tools.OkResult(ans), nil
		},
	}
}

// FormatAskManyAnswers renders the ask_user tool result for a batch
// (`questions` list) call: positional "Qn: prompt / An: answer" pairs. Shared
// with session reopen, which answers a restored batch question after a daemon
// restart and must hand the model the same result shape.
func FormatAskManyAnswers(qs []Question, ans []string) string {
	var b strings.Builder
	for i, q := range qs {
		if i > 0 {
			b.WriteString("\n\n")
		}
		a := ""
		if i < len(ans) {
			a = ans[i]
		}
		fmt.Fprintf(&b, "Q%d: %s\nA%d: %s", i+1, q.Prompt, i+1, a)
	}
	return b.String()
}

func commitTool(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name:        "commit",
		Description: "Finalize an accepted active task: compact it, mark it done, and commit the scoped changes to git. Do not mark the task done first. Files the session changed are committed whole, including other uncommitted work already in them (the result lists those); a file another live session also changed is refused unless named in paths; backlog task files and memory.md take only this session's own lines. Detailed execution remains in session events and git history.",
		Params: tools.Obj(map[string]any{
			"task_id": tools.StrProp("task id being committed"),
			"message": tools.StrProp("concise commit message"),
			"outcome": tools.StrProp("concise accepted outcome retained with the completed task"),
			"paths":   tools.StrArrProp("optional extra files to commit whole (workspace-relative; a directory takes the changed files under it), e.g. another task's work that must land together, or a file another live session also changed"),
		}, "task_id", "message", "outcome"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			msg, _ := tools.GetString(params, "message")
			outcome, _ := tools.GetString(params, "outcome")
			if refusal := d.commitBreakerRefusal(id); refusal != "" {
				return tools.ErrResult("commit: %s", refusal), nil
			}
			if refusal := d.liveWriterRefusal("commit"); refusal != "" {
				return tools.ErrResult("%s", refusal), nil
			}
			sha, notes, err := finalizeTask(ctx, d, id, msg, outcome, tools.GetStringSlice(params, "paths"))
			if err != nil {
				return tools.ErrResult("commit: %v", err), nil
			}
			out := "committed " + sha
			for _, note := range notes {
				out += "\n- " + note
			}
			return tools.OkResult(out), nil
		},
	}
}

func updateTask(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name: "update_task",
		Description: "Update a task's status, scheduled check-in (not_before), assignee, or dependencies. Promote a 'proposed' task to 'todo' or 'in_progress' only after explicit user acceptance. " +
			"For a needed user action or decision, depend on an owner task (add_depends_on) instead of status=blocked.",
		Params: tools.Obj(map[string]any{
			"task_id":        tools.StrProp("task id"),
			"status":         map[string]any{"type": "string", "enum": []string{"proposed", "todo", "in_progress", "in_review", "done", "blocked"}, "description": "new status"},
			"not_before":     tools.StrProp("RFC 3339 timestamp to defer work; empty string clears the deferral"),
			"assignee":       map[string]any{"type": "string", "enum": []string{"owner", ""}, "description": "owner marks a task only the user can do; empty string makes it an agent task"},
			"add_depends_on": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "task ids to add to depends_on, e.g. an owner task this task waits on"},
			"outcome":        tools.StrProp("required with status done on an owner task: the user's outcome note (what they did; credentials by KEY_ENV, never values)"),
		}, "task_id"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			id, _ := tools.GetString(params, "task_id")
			status, _ := tools.GetString(params, "status")
			notBefore, setTime, err := notBeforeParam(params, true)
			if err != nil {
				return tools.ErrResult("update_task: %v", err), nil
			}
			m, _ := params.(map[string]any)
			rawAssignee, setAssignee := m["assignee"].(string)
			assignee, err := docs.ParseAssignee(rawAssignee)
			if err != nil {
				return tools.ErrResult("update_task: %v", err), nil
			}
			outcome, _ := tools.GetString(params, "outcome")
			outcome = strings.TrimSpace(outcome)
			addDeps := getStrings(params, "add_depends_on")
			for _, dep := range addDeps {
				if docs.NormalizeID(dep) == docs.NormalizeID(id) {
					return tools.ErrResult("update_task: task must not depend on itself"), nil
				}
				if _, err := d.Docs.Get(dep); err != nil {
					return tools.ErrResult("update_task: add_depends_on: %v", err), nil
				}
			}
			if status == "" && !setTime && !setAssignee && len(addDeps) == 0 {
				return tools.ErrResult("update_task: supply status, not_before, assignee or add_depends_on"), nil
			}
			// Starting a task claims it as the session's focus; the claim comes
			// first so a task another live session holds is left unchanged.
			if status == "in_progress" {
				if _, err := d.Docs.Get(id); err != nil {
					return tools.ErrResult("update_task: %v", err), nil
				}
				if holder := d.claimFocus(id); holder != "" {
					return heldError("update_task", id, holder), nil
				}
			}
			var changed bool // compare under the store lock, so a sibling's change is not ours
			t, err := d.Docs.UpdateChecked(id, func(t *docs.Task) error {
				if setAssignee && t.Assignee != assignee {
					t.Assignee, changed = assignee, true
				}
				if status == string(docs.StatusDone) && t.Status != docs.StatusDone && t.IsOwnerTask() {
					// The user completes an owner task, with a note its dependents read.
					if outcome == "" {
						return fmt.Errorf("%w; pass the user's note as outcome", docs.ErrOwnerCompletionNeedsNote)
					}
					t.RecordOwnerOutcome(outcome)
					changed = true
				}
				if status != "" && t.Status != docs.Status(status) {
					t.Status, changed = docs.Status(status), true
				}
				if setTime && !t.NotBefore.Equal(notBefore) {
					t.NotBefore, changed = notBefore, true
				}
				for _, dep := range addDeps {
					if !slices.ContainsFunc(t.DependsOn, func(have string) bool { return docs.NormalizeID(have) == docs.NormalizeID(dep) }) {
						t.DependsOn, changed = append(t.DependsOn, docs.NormalizeID(dep)), true
					}
				}
				return nil
			})
			if err != nil {
				return tools.ErrResult("update_task: %v", err), nil
			}
			data := map[string]any{"task": id, "status": string(t.Status)}
			if !changed {
				// Re-setting the current status (e.g. claiming a task already
				// in progress) changes nothing; loop progress ignores it.
				data["unchanged"] = true
			}
			d.Emitter.Emit(event.DocUpdated, data)
			out := fmt.Sprintf("task %s -> %s%s", id, t.Status, notBeforeLine(t))
			if t.IsOwnerTask() {
				out += " (owner task)"
			}
			if len(t.DependsOn) > 0 {
				out += "; depends_on: " + strings.Join(t.DependsOn, ",")
			}
			return tools.OkResult(out), nil
		},
	}
}

// runReviewers runs each reviewer's loop concurrently and waits for all (barrier),
// emitting each verdict into the session log. A non-empty jobID (the background
// fan-out's shared job) tags their lifecycle events. Each review's findings
// enter the task's finding ledger before its event is emitted; the returned
// round summarizes the ledger and the circuit breaker after the round.
// taskID is canonical, and roundNo was reserved with beginReviewRound.
func runReviewers(ctx context.Context, d *Deps, handles []*reviewerHandle, taskID, jobID string, roundNo int) ([]reviewResult, ledgerRound) {
	ledgerTask := taskID
	tagJob := func(data map[string]any) map[string]any {
		if jobID != "" {
			data["job_id"] = jobID
		}
		return data
	}
	results := make([]reviewResult, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Add(1)
		go func(i int, h *reviewerHandle) {
			defer wg.Done()
			mode := h.contextMode
			if mode == "" {
				mode = "fresh"
			}
			spawnData := map[string]any{"role": "reviewer", "model": h.name, "logical_model": h.model,
				"context_mode": mode, "round": h.round, "prior_context_tokens_est": h.priorContextTokens}
			addRolloverFields(spawnData, h.rolloverReason, h.priorContextTokens, h.newContextTokens)
			d.Emitter.Emit(event.SubagentSpawned, tagJob(spawnData))
			res, err := h.loop.Run(ctx)

			// Reviewers are read-only and ReviewSubmitted is emitted only below, after
			// Run returns. A context failure is therefore a safe boundary for one fresh
			// same-slot retry, even if the failed loop performed inspection tool calls.
			if err != nil && engine.IsContextLengthError(err) && ctx.Err() == nil {
				if t, getErr := d.Docs.Get(taskID); getErr == nil {
					currentDiff := d.reviewDiff(taskID, h.evidence.Named...)
					if currentDiff.Err != nil {
						err = fmt.Errorf("refresh scoped review evidence: %w", currentDiff.Err)
					} else {
						oldTokens := h.loop.ContextTokensEstimate()
						loop, ws := freshReviewerLoop(d, h.spec, t, h.handoff, currentDiff)
						d.mu.Lock()
						prev := h.loop
						h.loop, h.workspace = loop, ws
						d.mu.Unlock()
						retireLoop(prev)
						h.evidence = currentDiff
						h.priorContextTokens = oldTokens
						h.newContextTokens = h.loop.ContextTokensEstimate()
						h.rolloverReason = "context_error_recovery"
						mode = "fresh"
						recoverySpawn := map[string]any{"role": "reviewer", "model": h.name, "logical_model": h.model,
							"context_mode": mode, "round": h.round, "prior_context_tokens_est": oldTokens}
						addRolloverFields(recoverySpawn, h.rolloverReason, oldTokens, h.newContextTokens)
						d.Emitter.Emit(event.SubagentSpawned, tagJob(recoverySpawn))
						res, err = h.loop.Run(ctx)
					}
				}
			}

			rv := review{Verdict: "unknown"}
			if err != nil {
				// A failed run (provider outage, cancellation) is no review: the
				// slot is reported unavailable rather than as a finding.
				rv = review{Verdict: verdictUnavailable, Summary: "reviewer error: " + err.Error()}
			} else {
				submitted := ""
				if h.workspace != nil {
					submitted = h.workspace.TakeSubmittedReview()
				}
				fromTool := submitted != "" && submitted == res.Report
				rv = checkSubmission(parseReview(res.Report), h.evidence.SnapshotID, fromTool)
			}
			d.ledgerRecordReview(ledgerTask, roundNo, h.name, h.slot, &rv)
			if err == nil && rv.Verdict != "unknown" {
				h.lastReview = rv
			}
			h.contextMode = mode
			contextTokens := h.loop.ContextTokensEstimate()
			verification := make([]string, 0, len(rv.Verification))
			for _, item := range rv.Verification {
				label := item.Classification
				if item.ReceiptID != "" {
					label += " [receipt " + item.ReceiptID + "]"
				}
				verification = append(verification, label+": "+item.Evidence)
			}
			severity := make(map[string]int)
			items := make([]finding, 0, min(len(rv.Findings), 10))
			for _, f := range rv.Findings {
				level := strings.ToLower(strings.TrimSpace(f.Severity))
				if level == "" {
					level = "unknown"
				}
				severity[level]++
				if len(items) < 10 {
					msg := []rune(f.Message)
					if len(msg) > 300 {
						msg = msg[:300]
					}
					items = append(items, finding{Severity: level, Message: string(msg), ID: f.ID, Disposition: f.Disposition, Restated: f.Restated})
				}
			}
			reviewData := map[string]any{
				"task": taskID, "model": h.name, "logical_model": h.model, "reviewer": h.name,
				"verdict": rv.Verdict, "summary": rv.Summary, "findings": len(rv.Findings),
				"findings_by_severity": severity, "finding_items": items,
				"snapshot_id": rv.SnapshotID, "reviewed_snapshot_id": h.evidence.SnapshotID,
				"reviewed_baseline_id": h.evidence.BaselineID, "verification": verification,
				"context_mode": mode, "round": h.round, "context_tokens_est": contextTokens,
			}
			if rv.Verdict == verdictReadyToDeploy {
				reviewData["pending_criteria"] = rv.PendingCriteria
			}
			addRolloverFields(reviewData, h.rolloverReason, h.priorContextTokens, h.newContextTokens)
			d.Emitter.Emit(event.ReviewSubmitted, reviewData)
			finishData := map[string]any{"role": "reviewer", "model": h.name, "logical_model": h.model,
				"context_mode": mode, "round": h.round, "context_tokens_est": contextTokens}
			addRolloverFields(finishData, h.rolloverReason, h.priorContextTokens, h.newContextTokens)
			if err != nil {
				finishData["error"] = err.Error()
			}
			d.Emitter.Emit(event.SubagentFinished, tagJob(finishData))
			results[i] = reviewResult{name: h.name, slot: h.slot, model: h.model, rv: rv, contextMode: mode,
				round: h.round, contextTokens: contextTokens, priorContextTokens: h.priorContextTokens}
		}(i, h)
	}
	wg.Wait()
	ledger := d.ledgerFinishRound(ledgerTask, roundNo, results)
	// Deploy readiness follows the reconciled round: a prior unresolved
	// finding keeps the snapshot from being ready.
	if len(ledger.unresolved) == 0 {
		d.recordReviewOutcome(taskID, handles, results)
	}
	return results, ledger
}

// implementerOutcome turns a finished implementer Run into the result the
// coordinator sees. It guards the puzzling no-op case — no new changes since
// `before` (the diff captured just before the run) combined with either an empty
// report or a degenerate no-content yield (res.NoContent: the model produced
// neither a tool call nor any real content, so res.Report holds only a
// synthesized stop-reason note). It returns an actionable error instead of a
// blank/placeholder report, so the coordinator retries with a tighter plan
// rather than wondering why nothing happened. The most common cause is a turn
// cut off at the token cap before any tool call (res.Truncated); the engine
// already turns that into a Run error, and this is the backstop for any other
// way the implementer yields without doing work.
func implementerOutcome(d *Deps, id, label, before string, res *engine.Result, lifecycleNote string) *gollama.ToolResult {
	fullReport := res.Report + lifecycleNote
	// A structured blocked escalation is handled FIRST — before the no-progress
	// guard, which must not fire for a legitimate blocked report even when there
	// are no workspace changes. The reason lands in the work log; the coordinator
	// is told to resolve it, escalate, or mark the task blocked rather than push
	// the implementer to guess.
	if res.Blocked {
		reason := strings.TrimSpace(res.Report)
		if reason == "" {
			reason = "(no reason given)"
		}
		// Recorded whole (on one line, so blockedReasonFromBody finds it):
		// the reason is the decision request the next session resumes from.
		d.Docs.AppendWorkLog(id, label+": BLOCKED — "+singleLine(reason))
		changes, err := d.changeset(id)
		if err != nil {
			return tools.ErrResult("implementer blocked, but its changeset is unsafe to inspect: %v", err)
		}
		out := "IMPLEMENTER BLOCKED (not finished): it cannot proceed without a decision.\n\nREASON: " + reason +
			"\n\n" + changesetHandoff(changes)
		out += lifecycleNote
		out += "\n\nDo not push it to guess. If this is an ordinary judgement call, decide it yourself and " +
			"send_to_implementer with the answer (it keeps its context). If the user is genuinely needed, ask_user as " +
			"and relay the answer via send_to_implementer. If no answer is available, " +
			"update_task 'blocked' with the reason (already recorded in the work log)."
		return tools.OkResult(out)
	}
	changes, err := d.changeset(id)
	if err != nil {
		return tools.ErrResult("implementer changes cannot be safely attributed: %v", err)
	}
	noReport := strings.TrimSpace(res.Report) == "" || res.NoContent
	if noReport && changes.ID == before {
		d.Docs.AppendWorkLog(id, label+": no progress (empty report, no new changes)")
		msg := "implementer returned no report and made no changes to the workspace."
		if res.Refused {
			msg += refusalRecovery(implementerRefusalRetry)
		} else {
			if res.Truncated {
				msg += " Its turn was cut off at the output token limit before it could act."
			}
			msg += " Re-spawn it with a tighter, concrete plan (name the exact files and edits) or split the task into smaller steps."
		}
		msg += lifecycleNote
		return tools.ErrResult("%s", msg)
	}
	if res.Refused {
		fullReport += refusalRecovery(implementerRefusalRetry)
	}
	// The report is not copied into the work log: the session log keeps it
	// whole, and the coordinator records the outcome and evidence itself.
	return tools.OkResult(reportWithDiff(changes, fullReport))
}

const implementerRefusalRetry = "Recover with send_to_implementer context_mode='fresh' and a handoff that omits or summarizes the triggering material, or with a different implementer model."

// refusalRecovery tells the coordinator that a subagent run ended on a
// provider-side safety refusal (engine Result.Refused). Refusals are sticky:
// the engine keeps the refused turn out of history, but whatever triggered it
// stays in the retained context, so a retained retry is refused again however
// the request is reworded. retry names the recovery for the subagent kind.
func refusalRecovery(retry string) string {
	return "\n\nPROVIDER SAFETY REFUSAL (stop_reason \"refusal\"): the provider's safety classifier stopped this turn, " +
		"usually because of material now in the subagent's context (for example extracted credentials or security probes). " +
		"It is sticky: a retained-context retry is refused again, even with clearer authorization. " + retry
}

func reportWithDiff(changes *git.Changeset, report string) string {
	const maxImplementerReportBytes = 8 * 1024
	const reportMarker = "\n…[implementer report truncated]"
	if len(report) > maxImplementerReportBytes {
		report = validUTF8Prefix(report, maxImplementerReportBytes-len(reportMarker)) + reportMarker
	}
	return "IMPLEMENTER REPORT:\n" + report + "\n\n" + changesetHandoff(changes)
}

func changesetHandoff(changes *git.Changeset) string {
	additions, deletions := unifiedDiffStats(changes.Diff)
	// Changeset.Tree is already task-scoped relative to BaseCommit; omitting a
	// path list keeps the exact retrieval command compact even for many files.
	command := "git diff --binary --no-color --no-ext-diff " + changes.BaseCommit + " " + changes.Tree + " --"
	return fmt.Sprintf("=== CHANGE MANIFEST %s (baseline %s) ===\nPaths (%d): %s\nStat: %d files, +%d/-%d; diff %d bytes; sha256 %s\nExact retrieval: %s\n%s\nBOUNDED DIFF EXCERPT (4096 bytes max):\n%s",
		changes.ID, changes.BaselineID, len(changes.Paths), boundedPathList(changes.Paths, 4096), len(changes.Paths), additions, deletions,
		len(changes.Diff), sha256Text(changes.Diff), command, attributionNote(changes), boundedDiffExcerpt(changes.Diff, 4096))
}

// untouchedLabel describes git.Changeset.Untouched in change manifests and
// commit results.
const untouchedLabel = "Excluded — backlog/memory changes this session did not make (an ended session's lines, or a shell, client or hand edit); they stay in the worktree for the next commit of a session that edits the file, or name one in the commit tool's paths to take it whole"

// emptyDirsLabel describes git.Changeset.EmptyDirs in change manifests and
// commit results.
const emptyDirsLabel = "Named directories with no changed file under them (ignored, ycc state and oversized untracked files do not count); they added nothing"

// attributionNote explains how a shared worktree shaped this changeset: which
// paths other sessions/agents wrote (excluded, or included because this session
// wrote them too) and which earlier dirty state rides along or was left out.
// It is empty when the session is the tree's only writer.
func attributionNote(changes *git.Changeset) string {
	var b strings.Builder
	line := func(label string, paths []string) {
		if len(paths) > 0 {
			fmt.Fprintf(&b, "%s (%d): %s\n", label, len(paths), boundedPathList(paths, 1024))
		}
	}
	line("SHARED WORKTREE — also written by another session (included; their edits to these files ride along; commit refuses them while that session is live unless named in paths)", changes.Shared)
	line("Excluded — written only by another session", changes.Foreign)
	line("UNATTRIBUTED — excluded: changed by a shell while another session's shell also ran in this worktree, so either may have written it; if it is this session's work, name it in the commit tool's paths (and in spawn_reviewers or re_review paths to review it)", changes.Unattributed)
	line("Included line by line — only this session's lines; other sessions' uncommitted lines stay in the worktree", changes.Partial)
	line("Included — already dirty before this session; earlier changes ride along", changes.Preexisting)
	line("Excluded — dirty before this session and since written by another session", changes.Deferred)
	line(untouchedLabel, changes.Untouched)
	line(emptyDirsLabel, changes.EmptyDirs)
	if changes.MovedFrom != "" {
		fmt.Fprintf(&b, "HEAD moved outside the baseline's history (from %s); the baseline was re-anchored on HEAD, so verify every path belongs\n", shortCommit(changes.MovedFrom))
	}
	if b.Len() > 0 {
		// Only worth flagging when the tree is visibly shared: unclaimed paths
		// (shell/generator output, other writers' shell edits) are attributed to
		// whoever commits first.
		line("Unclaimed — not written by this session's file tools (shell/generated output or another writer); verify they belong", changes.Unclaimed)
	}
	return b.String()
}

func unifiedDiffStats(diff string) (additions, deletions int) {
	inHunk := false
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "@@ -") {
			inHunk = true
			continue
		}
		if !inHunk {
			continue
		}
		if line == "" {
			inHunk = false
			continue
		}
		switch line[0] {
		case '+':
			additions++
		case '-':
			deletions++
		case ' ', '\\':
			// Context and the no-newline marker remain inside the hunk.
		default:
			inHunk = false
		}
	}
	return additions, deletions
}

// --- review parsing & aggregation ---

type finding struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	// ID is the task's finding-ledger id: on submission, a prior finding the
	// reviewer restates; after recording, the ledger's id for this finding.
	ID string `json:"id,omitempty"`
	// Disposition and Restated are the ledger's view after recording.
	Disposition string `json:"disposition,omitempty"`
	Restated    bool   `json:"restated,omitempty"`
}

type reviewVerification struct {
	Classification string `json:"classification"`
	Evidence       string `json:"evidence"`
	ReceiptID      string `json:"receipt_id,omitempty"`
}

type review struct {
	Verdict         string    `json:"verdict"`
	Summary         string    `json:"summary"`
	Findings        []finding `json:"findings"`
	PendingCriteria []string  `json:"pending_criteria"`
	// Resolved lists prior ledger findings the reviewer verified fixed.
	Resolved     []string             `json:"resolved"`
	SnapshotID   string               `json:"snapshot_id"`
	Verification []reviewVerification `json:"verification"`
	// bound is set when submit_review produced this review for the reviewer's
	// assigned snapshot (see checkSubmission); never decoded from a report.
	bound bool
}

type reviewResult struct {
	name               string // display label (tier reviewer name, or the model name)
	slot               string // reviewer slot id (reviewerHandle.slot)
	model              string // logical model that produced the review
	rv                 review
	contextMode        string
	round              int
	contextTokens      int
	priorContextTokens int
}

// label names the reviewer for humans, disambiguating a focus label from the
// model behind it ("performance/gpt") when a tier gave the reviewer its own name.
func (r reviewResult) label() string {
	if r.model != "" && r.model != r.name {
		return r.name + "/" + r.model
	}
	return r.name
}

// parseReview decodes a submit_review payload, tolerating a reviewer that yielded
// plain text instead of calling the tool.
func parseReview(report string) review {
	var rv review
	if err := json.Unmarshal([]byte(report), &rv); err == nil && rv.Verdict != "" {
		return rv
	}
	return review{Verdict: "unknown", Summary: strings.TrimSpace(report)}
}

func aggregateReviews(results []reviewResult, round ledgerRound) string {
	outcome := summarizeReviewRound(results)
	accepts := outcome.accepts
	var b strings.Builder
	fmt.Fprintf(&b, "REVIEW SUMMARY: %d/%d reviewers accept", accepts, len(results))
	if outcome.ready > 0 {
		fmt.Fprintf(&b, ", %d ready to deploy", outcome.ready)
	}
	if outcome.unavailable > 0 {
		fmt.Fprintf(&b, ", %d unavailable", outcome.unavailable)
	}
	b.WriteString("\n\n")
	for _, r := range results {
		fmt.Fprintf(&b, "--- %s: %s ---\n%s\n", r.label(), r.rv.Verdict, r.rv.Summary)
		snapshot := r.rv.SnapshotID
		if snapshot == "" {
			snapshot = "unavailable"
		}
		fmt.Fprintf(&b, "  assigned review snapshot: %s\n", snapshot)
		if r.rv.Verdict == verdictReadyToDeploy {
			for _, c := range r.rv.PendingCriteria {
				fmt.Fprintf(&b, "  needs operational evidence: %s\n", c)
			}
		}
		if len(r.rv.Verification) == 0 {
			fmt.Fprintln(&b, "  verification: unavailable — no provenance reported")
		}
		for _, v := range r.rv.Verification {
			receipt := ""
			if v.ReceiptID != "" {
				receipt = " [receipt " + v.ReceiptID + "]"
			}
			fmt.Fprintf(&b, "  verification: %s%s — %s\n", v.Classification, receipt, v.Evidence)
		}
		for _, f := range r.rv.Findings {
			fmt.Fprintf(&b, "  - %s[%s] %s\n", findingTag(f), f.Severity, f.Message)
		}
		fmt.Fprintf(&b, "  context: mode=%s round=%d approx_tokens=%d prior_tokens=%d\n", r.contextMode, r.round, r.contextTokens, r.priorContextTokens)
	}
	acceptable := outcome.available > 0 && accepts+outcome.ready == outcome.available
	switch {
	case outcome.available == 0:
		b.WriteString("\nNo reviewer was available: this round produced no review (not a finding) and does not count toward " +
			"the review-round limit. Retry with re_review later, or spawn_reviewers with another tier.")
	case acceptable && len(round.unresolved) > 0:
		// Prior dissent survives an outage or a reviewer swap: the round
		// is not an acceptance while the ledger holds an unresolved finding.
		next := "re_review to have them verified, or dispute or defer them with review_decision."
		if round.tripped {
			next = "see the review circuit breaker below."
		}
		fmt.Fprintf(&b, "\nThe reviewers of this round accept, but earlier unresolved accepted findings remain (%s) and none of "+
			"them reported them resolved. Not ready to commit: %s", strings.Join(round.unresolved, ", "), next)
	case accepts == len(results):
		b.WriteString("\nAll reviewers accept — you may commit.")
	case accepts == outcome.available:
		fmt.Fprintf(&b, "\nAll available reviewers accept; %d reviewer slot(s) were unavailable (no review, not a finding). "+
			"You may commit if the available review is proportionate to the risk, or re_review later to retry.", outcome.unavailable)
	default:
		// After a tripped breaker its note below gives the next step.
		if guidance := readyToDeployGuidance(outcome); guidance != "" {
			b.WriteString(guidance)
		} else if !round.tripped && round.note != "" && len(round.unresolved) == 0 {
			b.WriteString("\nNot all reviewers accept, but no unresolved accepted blocker/major finding remains: the revise " +
				"verdicts rest on settled findings or name none. Commit if the criteria are met (dispute or defer anything " +
				"you reject with review_decision first), or revise and re_review if you change something.")
		} else if !round.tripped {
			b.WriteString("\nNot all reviewers accept — revise for the unresolved accepted findings (dispute or defer the rest " +
				"with review_decision), then re_review.")
		}
	}
	b.WriteString(round.note)
	return b.String()
}

// findingTag prefixes a finding with its ledger id and disposition.
func findingTag(f finding) string {
	if f.ID == "" {
		return ""
	}
	tag := f.ID + " " + f.Disposition
	if f.Restated {
		tag += ", restated"
	}
	return tag + " "
}

// aggregateReviewsView builds the structured tree the TUI renders for a review
// round: a "N/M reviewers accept" headline, one node per reviewer (verdict as
// detail), and findings nested beneath, severity-colored. It mirrors the textual
// aggregateReviews summary the model reads.
func aggregateReviewsView(results []reviewResult) *tools.ResultView {
	outcome := summarizeReviewRound(results)
	accepts := outcome.accepts
	status := "ok"
	if accepts < len(results) {
		status = "warn"
	}
	summary := fmt.Sprintf("%d/%d reviewers accept", accepts, len(results))
	if outcome.ready > 0 {
		summary += fmt.Sprintf(", %d ready to deploy", outcome.ready)
	}
	if outcome.unavailable > 0 {
		summary += fmt.Sprintf(", %d unavailable", outcome.unavailable)
	}
	v := &tools.ResultView{
		Summary: summary,
		Status:  status,
	}
	for _, r := range results {
		kind := "ok"
		switch r.rv.Verdict {
		case "accept":
			kind = "ok"
		case "reject":
			kind = "error"
		default:
			kind = "warn"
		}
		node := tools.ViewNode{Label: r.label(), Detail: r.rv.Verdict, Kind: kind}
		if s := strings.TrimSpace(r.rv.Summary); s != "" {
			node.Children = append(node.Children, tools.ViewNode{Label: oneLine(s), Kind: "muted"})
		}
		snapshot := r.rv.SnapshotID
		if snapshot == "" {
			snapshot = "unavailable"
		}
		node.Children = append(node.Children, tools.ViewNode{Label: "assigned review snapshot", Detail: snapshot, Kind: "muted"})
		for _, verification := range r.rv.Verification {
			detail := verification.Classification
			if verification.ReceiptID != "" {
				detail += " · " + verification.ReceiptID
			}
			node.Children = append(node.Children, tools.ViewNode{Label: oneLine(verification.Evidence), Detail: detail, Kind: "muted"})
		}
		for _, f := range r.rv.Findings {
			fk := "muted"
			switch f.Severity {
			case "blocker", "major", "critical":
				fk = "error"
			case "minor", "nit", "suggestion":
				fk = "warn"
			}
			node.Children = append(node.Children, tools.ViewNode{Label: f.Message, Detail: strings.TrimSpace(findingTag(f) + "[" + f.Severity + "]"), Kind: fk})
		}
		v.Nodes = append(v.Nodes, node)
	}
	return v
}

func notBeforeLine(t *docs.Task) string {
	if t.NotBefore.IsZero() {
		return ""
	}
	return "\nnot_before: " + t.NotBefore.UTC().Format(time.RFC3339Nano)
}

func renderTask(t *docs.Task) string {
	assignee := ""
	if t.Assignee != "" {
		assignee = "\nassignee: " + t.Assignee
	}
	return fmt.Sprintf("id: %s\ntitle: %s\nstatus: %s\npriority: %d%s%s\ndepends_on: %s\nspec_refs: %s\n\n%s",
		t.ID, t.Title, t.Status, t.Priority, assignee, notBeforeLine(t), strings.Join(t.DependsOn, ","), strings.Join(t.SpecRefs, ","), t.Body)
}

// ownerDependencyOutcomes renders the user's outcome notes of t's completed
// owner-task dependencies, so the agent working t sees what the user did.
func ownerDependencyOutcomes(d *Deps, t *docs.Task, tasks []*docs.Task) string {
	byID := make(map[string]*docs.Task, len(tasks))
	for _, task := range tasks {
		byID[task.ID] = task
	}
	var b strings.Builder
	for _, dep := range t.DependsOn {
		meta := byID[docs.NormalizeID(dep)]
		if meta == nil || !meta.IsOwnerTask() || meta.Status != docs.StatusDone {
			continue
		}
		full, err := d.Docs.Get(meta.ID)
		if err != nil {
			continue
		}
		note := strings.TrimSpace(docs.SectionContent(full.Body, "outcome"))
		if note == "" {
			note = "(no outcome note)"
		}
		fmt.Fprintf(&b, "\n- %s %s: %s", full.ID, full.Title, note)
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n\nCompleted owner tasks this depends on (the user's outcome notes):" + b.String()
}

// singleLine collapses whitespace runs (including newlines) to single spaces.
func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// oneLine renders s as a short single-line label, cut on a rune boundary.
func oneLine(s string) string {
	s = singleLine(s)
	if len(s) <= 200 {
		return s
	}
	return validUTF8Prefix(s, 200) + "…"
}

// truncate bounds s to n bytes, cutting on a rune boundary so the result
// stays valid UTF-8.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return validUTF8Prefix(s, n) + "\n…[truncated]"
}
