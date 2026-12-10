// Package tools provides the tool registry and the worker tools an agent uses to
// act on a workspace. Tools are plain gollama.Tool values; "control"
// tools additionally signal the agent loop (e.g. to stop) via a *Control stashed
// in ToolResult.Structured.
package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/jobshim"
	"github.com/whyrusleeping/ycc/internal/project"
	"github.com/whyrusleeping/ycc/internal/secrets"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

// Control is an out-of-band signal a control tool returns to the agent loop via
// gollama.ToolResult.Structured. Stop ends the loop; Report is the final message;
// Mode, if set, requests the session transition to that mode after the loop ends;
// Prompt, if set, is the verbatim seed prompt for the new mode's loop (used by the
// pm → work hand-off to carry the target task + planning context instead of letting
// the work coordinator re-pick a task).
//
// Blocked marks a run that ended because the agent declared it cannot responsibly
// proceed without a decision that isn't its to make (see report_blocked). It is
// distinct from a normal finish: Report holds the reason, and the caller (e.g. the
// work coordinator) is expected to resolve the decision, escalate to the user, or
// mark the task blocked rather than treat it as completed work.
type Control struct {
	Stop        bool
	Report      string
	Mode        string
	Prompt      string
	Blocked     bool
	HandoffJobs []jobs.RetainRequest
}

// ControlOf returns the *Control carried by a tool result, or nil.
func ControlOf(res *gollama.ToolResult) *Control {
	if res == nil {
		return nil
	}
	if c, ok := res.Structured.(*Control); ok {
		return c
	}
	return nil
}

// restartSuspended marks the result of a call a graceful daemon restart
// suspended (the tool returned jobs.ErrRestartSuspend).
type restartSuspended struct{}

// RestartSuspendedResult reports whether a tool result is a restart
// suspension rather than an outcome: the agent loop records no tool_result for
// it, leaving the call unresolved for recovery.
func RestartSuspendedResult(res *gollama.ToolResult) bool {
	if res == nil {
		return false
	}
	_, ok := res.Structured.(restartSuspended)
	return ok
}

type toolCallIDKey struct{}

func withToolCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, toolCallIDKey{}, id)
}

// ToolCallID is the raw id of the tool call being dispatched, as recorded on
// its tool_call event, or "" outside Registry.Dispatch.
func ToolCallID(ctx context.Context) string {
	id, _ := ctx.Value(toolCallIDKey{}).(string)
	return id
}

// Registry holds the tools available to an agent and dispatches calls.
type Registry struct {
	tools  []*gollama.Tool
	byName map[string]*gollama.Tool
}

// New returns an empty Registry.
func New() *Registry {
	return &Registry{byName: map[string]*gollama.Tool{}}
}

// Add registers one or more tools. A later tool with the same name replaces an
// earlier one in both the lookup map and the ordered slice (so APIDefs and
// Dispatch stay consistent).
func (r *Registry) Add(ts ...*gollama.Tool) {
	for _, t := range ts {
		if _, exists := r.byName[t.Name]; exists {
			for i, ex := range r.tools {
				if ex.Name == t.Name {
					r.tools[i] = t
					break
				}
			}
		} else {
			r.tools = append(r.tools, t)
		}
		r.byName[t.Name] = t
	}
}

// APIDefs returns the tool definitions to pass to a model request.
func (r *Registry) APIDefs() []gollama.ToolParam {
	defs := make([]gollama.ToolParam, 0, len(r.tools))
	for _, t := range r.tools {
		defs = append(defs, t.ApiDef())
	}
	return defs
}

// Dispatch executes a tool call by name. A missing tool returns an error result
// (not a Go error) so the model can see and recover from it.
func (r *Registry) Dispatch(ctx context.Context, call gollama.ToolCall) *gollama.ToolResult {
	t, ok := r.byName[call.Function.Name]
	if !ok {
		return errResult("no such tool %q", call.Function.Name)
	}
	if err := rejectLeakedArgs(call.Function.Arguments, t.Params); err != nil {
		return errResult("tool %q has invalid arguments: %v", call.Function.Name, err)
	}
	if err := validateToolArguments(call.Function.Arguments, t.Params); err != nil {
		if hint := boundsHint(t, err); hint != "" {
			return errResult("tool %q has invalid arguments: %v. %s", call.Function.Name, err, hint)
		}
		return errResult("tool %q has invalid arguments: %v", call.Function.Name, err)
	}
	res, err := gollama.HandleToolCall(withToolCallID(ctx, call.ID), []*gollama.Tool{t}, call)
	if errors.Is(err, jobs.ErrRestartSuspend) {
		return &gollama.ToolResult{Content: err.Error(), IsError: true, Structured: restartSuspended{}}
	}
	if err != nil {
		return errResult("tool %q failed: %v", call.Function.Name, err)
	}
	return res
}

// --- exported helpers for other packages building tools (e.g. orchestrator) ---

// Obj builds a JSON-schema object params spec.
func Obj(props map[string]any, required ...string) gollama.ToolFunctionParams {
	return obj(props, required...)
}

// StrProp builds a {"type":"string","description":...} schema entry.
func StrProp(desc string) map[string]any { return strProp(desc) }

// BoolProp builds a {"type":"boolean","description":...} schema entry.
func BoolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

// StrArrProp builds a {"type":"array","items":{"type":"string"},...} schema
// entry for an optional list-of-strings argument.
func StrArrProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "string"},
	}
}

// GetString pulls a required string argument; ok is false if missing/empty.
func GetString(params any, key string) (string, bool) { return getString(params, key) }

// GetStringSlice pulls a list-of-strings argument, ignoring non-string entries.
// Returns nil when the argument is absent.
func GetStringSlice(params any, key string) []string { return getStringSlice(params, key) }

// GetMapSlice pulls an array-of-objects argument, coercing each element that is
// a map[string]any. Returns nil when the argument is absent or not an array.
func GetMapSlice(params any, key string) []map[string]any { return getMapSlice(params, key) }

// GetInt pulls an integer argument (JSON numbers arrive as float64), returning
// def when absent or not numeric.
func GetInt(params any, key string, def int) int { return getInt(params, key, def) }

// GetBool pulls a boolean argument, returning def when absent or not a boolean.
func GetBool(params any, key string, def bool) bool { return getBool(params, key, def) }

// ErrResult builds an error tool result (visible to the model).
func ErrResult(format string, args ...any) *gollama.ToolResult { return errResult(format, args...) }

// OkResult builds a successful tool result.
func OkResult(content string) *gollama.ToolResult { return okResult(content) }

// --- helpers shared by tool implementations ---

// obj builds a JSON-schema "object" params spec for a tool.
func obj(props map[string]any, required ...string) gollama.ToolFunctionParams {
	if required == nil {
		required = []string{}
	}
	return gollama.ToolFunctionParams{Type: "object", Properties: props, Required: required}
}

// strProp is a shorthand for a {"type":"string","description":...} schema entry.
func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

// getString pulls a required string argument; ok is false if missing/empty.
func getString(params any, key string) (string, bool) {
	m, ok := params.(map[string]any)
	if !ok {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok && s != ""
}

// getStringSlice pulls a list-of-strings argument, dropping non-string and empty
// entries. Returns nil when absent or not an array.
func getStringSlice(params any, key string) []string {
	m, ok := params.(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, v := range raw {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// getMapSlice pulls an array-of-objects argument, coercing each element that is
// a map[string]any. Non-object elements are skipped. Returns nil when absent or
// not an array.
func getMapSlice(params any, key string) []map[string]any {
	m, ok := params.(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	var out []map[string]any
	for _, v := range raw {
		if mm, ok := v.(map[string]any); ok {
			out = append(out, mm)
		}
	}
	return out
}

// hasParam reports whether an argument was explicitly supplied, regardless of its value.
func hasParam(params any, key string) bool {
	m, ok := params.(map[string]any)
	if !ok {
		return false
	}
	_, ok = m[key]
	return ok
}

// getInt pulls an integer argument (JSON numbers arrive as float64), or def.
func getInt(params any, key string, def int) int {
	if m, ok := params.(map[string]any); ok {
		switch v := m[key].(type) {
		case float64:
			return int(v)
		case int:
			return v
		}
	}
	return def
}

// getBool pulls a boolean argument, or def.
func getBool(params any, key string, def bool) bool {
	if m, ok := params.(map[string]any); ok {
		if b, ok := m[key].(bool); ok {
			return b
		}
	}
	return def
}

func errResult(format string, args ...any) *gollama.ToolResult {
	return &gollama.ToolResult{Content: fmt.Sprintf(format, args...), IsError: true}
}

func okResult(content string) *gollama.ToolResult {
	return &gollama.ToolResult{Content: content}
}

// Workspace anchors tool file operations to a root directory. Reads accept
// outside paths except protected credential locations (see resolveRead); writes
// are confined to Root plus any configured WriteRoots (see resolve).
type Workspace struct {
	Root string
	// Env contains trusted KEY=VALUE overrides appended after credential scrubbing
	// for shell and Search commands.
	Env []string
	// ReviewSnapshot and ReviewTree identify the immutable changeset assigned to a
	// read-only reviewer. Reviewer Bash exposes them to commands and review reports
	// so independently executed checks cannot be confused with prior evidence.
	ReviewSnapshot string
	ReviewTree     string
	// WriteRoots are absolute, trusted roots OUTSIDE the workspace that Write
	// and Edit may also target (e.g. a sibling project the user wants the agent
	// to modify). Configured via write_roots in ycc.toml. Containment against
	// these roots is symlink-aware (see withinRoot) so a symlink inside an
	// allowed root cannot be used to escape it.
	WriteRoots []string
	// OnWrite, if set, is invoked with the resolved absolute path after a
	// successful Write or Edit. Callers use it to surface document updates
	// (e.g. an edit to spec.md) as events; it must not block. A non-empty
	// return is appended to the tool result as a notice.
	OnWrite func(path string) string
	// WriteGate, if set, may refuse a Write or Edit of the resolved absolute
	// path before anything is touched; its error is the tool's message.
	WriteGate func(path string) error
	// Jobs, when set, enables background jobs: Bash accepts run_in_background,
	// and discovery/progress/result/wait/cancellation tools are added to Editing.
	// Nil ⇒ background jobs are unavailable and
	// run_in_background is rejected with a clear error.
	Jobs *jobs.Registry
	// JobSupervisor, when set, runs background Bash through out-of-process
	// supervisors (internal/jobshim) whose evidence lives under the session
	// directory. Nil runs background commands as direct child processes.
	JobSupervisor *jobshim.Session
	// Emitter is the owning agent's emitter, used to emit job_started/job_finished
	// events tagged with that actor (which also owns the job for checkpoint drain).
	// Required alongside Jobs for background bash.
	Emitter *event.Emitter
	// InputWake, when set, returns a channel that is closed once user input is
	// queued for this agent's next checkpoint (already closed if some is pending).
	// A blocking wait returns early on it so the message is not held behind the
	// jobs. Only the session coordinator, which receives user input, sets it.
	InputWake func() <-chan struct{}
	// ShellWaitCap, when positive, bounds a wait whose jobs are all background
	// shell jobs, and its "still running" result tells the agent to end its
	// turn instead. Work-loop coordinators set it: a session blocked in wait
	// holds a working slot, while one that ends its turn counts as waiting.
	ShellWaitCap time.Duration
	// Ownership and MutationToken scope file writes: each write holds the
	// worktree's operation section only while it runs and is claimed for the
	// token's attribution scope (see workspacelease).
	// A delegated worker receives its own token and reuses it for its commands.
	Ownership     *workspacelease.Service
	MutationToken *workspacelease.Token
	// DocsWriteLock, when set, additionally serializes writes to docs-layer
	// paths (backlog, memory, plans, spec/docs set, Markdown prose) with the
	// structured docs writers: ok=true means the returned unlock must also be
	// held across the write (see docs.Store.DocsWriteLock).
	DocsWriteLock func(path string) (unlock func(), ok bool)
	// SharedBookkeeping, when set, reports paths (backlog task files, memory)
	// whose writes are attributed by line rather than claimed for this scope
	// (see docs.Store.IsBookkeeping and workspacelease.Service.RecordLines).
	SharedBookkeeping func(path string) bool
	// LineAttributed, when set, reports paths whose file-tool writes are
	// attributed by line rather than claimed: SharedBookkeeping's paths plus
	// other docs-layer Markdown (see docs.Store.IsLineAttributed). Shell
	// writes of the latter are still claimed whole, unless their line record
	// already accounts for the change (see linesAccountFor).
	LineAttributed func(path string) bool
	// WriteWait bounds how long a Write/Edit waits for an operation-scoped
	// worktree section held by another scope (zero means fileWriteWait).
	WriteWait time.Duration
	// OutputDir, when set, is the session directory for Bash output files
	// (.ycc/sessions/<id>/output): an over-budget foreground capture, or a
	// direct background job's capture, is written there and named in the
	// result. Empty keeps such results preview-only.
	OutputDir string
	// Candidate, when set (work and chat coordinators in a Git repository),
	// lets foreground Bash run a command with candidate=true in the session's
	// candidate tree: a scratch tree of HEAD plus only this session's
	// changeset, with paths adopted whole (named reports whether the caller
	// supplied them, even empty). The returned run must be released when the
	// command ends.
	Candidate func(ctx context.Context, paths []string, named bool) (*CandidateRun, error)

	outputMu    sync.Mutex
	outputFiles []string // output files named in results, for eviction notices

	reviewMu        sync.Mutex
	reviewReceipts  map[string]reviewExecutionReceipt
	submittedReview string // latest submit_review report not yet taken
	// coordinatorReceipts are the daemon-verified coordinator receipts a
	// reviewer was given for its assigned tree (SetCoordinatorReceipts).
	coordinatorReceipts []CoordinatorReceipt
}

// CandidateRun is a candidate tree checked out for one command: Dir is its
// root, Note describes the tree for the command's result, and Release ends the
// command's use of it. Record, when set, is called once after a command that
// started there exited, with the command and its outcome; it returns a note
// for the result naming the receipt it recorded, or why none was recorded.
type CandidateRun struct {
	Dir     string
	Note    string
	Release func()
	Record  func(command, result string) string
}

// CoordinatorReceipt is a daemon-trusted record of a coordinator verification
// command (Bash with candidate=true): the daemon itself ran Command, starting
// from a clean checkout of exactly the Git tree Tree in its directory Dir
// (repository-relative with a trailing slash, "" at the root), and observed
// Result.
type CoordinatorReceipt struct {
	ID      string
	Tree    string
	Dir     string
	Command string
	Result  string
}

// Where names the directory the receipt's command started in.
func (r CoordinatorReceipt) Where() string {
	if r.Dir == "" {
		return "at the repository root"
	}
	return "in " + r.Dir
}

// SetCoordinatorReceipts replaces the daemon-verified coordinator receipts
// given to a reviewer with those for its newly assigned tree.
func (w *Workspace) SetCoordinatorReceipts(receipts []CoordinatorReceipt) {
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	w.coordinatorReceipts = append([]CoordinatorReceipt(nil), receipts...)
}

// CoordinatorReceipts returns the coordinator receipts given to a reviewer.
func (w *Workspace) CoordinatorReceipts() []CoordinatorReceipt {
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	return append([]CoordinatorReceipt(nil), w.coordinatorReceipts...)
}

// coordinatorReceipt returns the coordinator receipt id given to this
// reviewer, only when it is bound to tree.
func (w *Workspace) coordinatorReceipt(id, tree string) (CoordinatorReceipt, bool) {
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	for _, receipt := range w.coordinatorReceipts {
		if id != "" && receipt.ID == id && tree != "" && receipt.Tree == tree {
			return receipt, true
		}
	}
	return CoordinatorReceipt{}, false
}

type reviewExecutionReceipt struct {
	ID       string
	Snapshot string
	Tree     string
	Command  string
	Result   string
}

// SetReviewIdentity atomically advances the trusted snapshot assigned to a reviewer.
func (w *Workspace) SetReviewIdentity(snapshot, tree string) {
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	w.ReviewSnapshot = snapshot
	w.ReviewTree = tree
}

func (w *Workspace) reviewIdentity() (string, string) {
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	return w.ReviewSnapshot, w.ReviewTree
}

func (w *Workspace) recordReviewExecution(receipt reviewExecutionReceipt) {
	if receipt.ID == "" || receipt.Snapshot == "" || receipt.Tree == "" {
		return
	}
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	if w.reviewReceipts == nil {
		w.reviewReceipts = make(map[string]reviewExecutionReceipt)
	}
	w.reviewReceipts[receipt.ID] = receipt
}

func (w *Workspace) reviewExecution(id, snapshot, tree string) (reviewExecutionReceipt, bool) {
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	receipt, ok := w.reviewReceipts[id]
	if !ok || receipt.Snapshot != snapshot || receipt.Tree != tree {
		return reviewExecutionReceipt{}, false
	}
	return receipt, true
}

// fileWriteWait is the default bound on how long one Write/Edit waits for an
// operation-scoped worktree section (another write, a commit, a workstream
// merge) to finish.
const fileWriteWait = 2 * time.Minute

// acquireFileWrite guards one Write/Edit of path for the duration of that
// write only. Docs-layer prose is serialized by the docs store lock alone, so a
// long commit hook or merge never holds up backlog grooming; other paths take
// the operation-scoped worktree lease, waiting briefly for a concurrent write,
// commit, or merge. After the write has landed, and before release, the caller
// invokes claim so the session's changeset attributes the path correctly when
// other sessions share the tree; a failed write must not claim (it would make
// another session's file look like this one's work). Line-attributed paths
// (backlog, memory, other docs-layer Markdown) are never claimed; claim
// records their line changes instead. claim returns any overlap notice for
// the tool result. release is idempotent.
func (w *Workspace) acquireFileWrite(ctx context.Context, path string) (release func(), claim func() string, err error) {
	noop := func() {}
	fallback := w.ownershipFallback(path)
	claim = func() string { return "" }
	lineAttributed := w.lineAttributed(path)
	if w.Ownership != nil && !lineAttributed {
		claim = func() string { return w.Ownership.RecordWrite(path, fallback, w.MutationToken) }
	}
	if w.DocsWriteLock != nil {
		if unlock, ok := w.DocsWriteLock(path); ok {
			if w.Ownership != nil && lineAttributed {
				// Line-attributed paths are attributed line by line instead
				// of claimed; the docs lock orders this write with the others.
				// Reads neither follow a link nor block on a FIFO. A line doc
				// line attribution will not read (not a regular file, or
				// over the size cap) is claimed like any other write;
				// bookkeeping has no size cap and is never claimed.
				// Bookkeeping written through a link (backlog/current to a
				// task file) is read and recorded at the link's target, and
				// a target that is not a regular file is refused before the
				// write.
				bookkeeping := w.SharedBookkeeping != nil && w.SharedBookkeeping(path)
				limit, target := workspacelease.MaxLineFile, path
				if bookkeeping {
					limit = 0
					resolved, err := filepath.EvalSymlinks(path)
					switch {
					case err == nil:
						target = resolved
					case !errors.Is(err, fs.ErrNotExist):
						unlock()
						return nil, nil, err
					}
				}
				before, _, beforeErr := workspacelease.ReadRegularFile(target, limit)
				if bookkeeping && beforeErr != nil && !errors.Is(beforeErr, fs.ErrNotExist) {
					unlock()
					return nil, nil, fmt.Errorf("%s is not a regular file", path)
				}
				claim = func() string {
					after, _, err := workspacelease.ReadRegularFile(target, limit)
					if errors.Is(err, fs.ErrNotExist) {
						return ""
					}
					if err != nil || beforeErr != nil && !errors.Is(beforeErr, fs.ErrNotExist) {
						if bookkeeping {
							return ""
						}
						return w.Ownership.RecordWrite(path, fallback, w.MutationToken)
					}
					w.Ownership.RecordLines(target, fallback, w.MutationToken, before, after)
					// A new empty doc has no lines to record, so it is
					// claimed instead.
					if len(after) == 0 && errors.Is(beforeErr, fs.ErrNotExist) && !bookkeeping {
						return w.Ownership.RecordWrite(path, fallback, w.MutationToken)
					}
					return ""
				}
			}
			var once sync.Once
			return func() { once.Do(unlock) }, claim, nil
		}
	}
	if w.Ownership == nil {
		return noop, claim, nil
	}
	wait := w.WriteWait
	if wait <= 0 {
		wait = fileWriteWait
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	lease, err := w.Ownership.AcquirePathWait(waitCtx, path, fallback, w.MutationToken)
	if err != nil {
		return nil, nil, err
	}
	release, claim = w.recordCodeLines(path, fallback, lease.Release, claim)
	return release, claim, nil
}

// recordCodeLines extends a code file write's claim, under the worktree
// lease, to record it for line attribution before the claim
// (workspacelease.Service.RecordCodeWrite, codelines.go): it extends or
// breaks this scope's write chain of the file and, when another live session
// shares the file, records the write as this session's lines, so each
// session's changeset can take only its own lines. The code-line lock is held
// from before the write's before-image is read until release, so no line
// view or shell recording sees the write apart from its record.
func (w *Workspace) recordCodeLines(path, fallback string, releaseLease func(), claim func() string) (func(), func() string) {
	if w.MutationToken.Scope() == "" || w.lineAttributed(path) {
		return releaseLease, claim
	}
	unlock := w.Ownership.LockCodeLines(path, fallback)
	var once sync.Once
	release := func() {
		once.Do(func() {
			unlock()
			releaseLease()
		})
	}
	before, _, beforeErr := workspacelease.ReadRegularFile(path, workspacelease.MaxLineFile)
	return release, func() string {
		after, _, err := workspacelease.ReadRegularFile(path, workspacelease.MaxLineFile)
		if err != nil {
			// Not a regular file within the size cap: the chain breaks.
			beforeErr = err
		}
		w.Ownership.RecordCodeWrite(path, fallback, w.MutationToken, before, beforeErr, after)
		return claim()
	}
}

// lineAttributed reports whether file-tool writes of path are attributed by
// line (LineAttributed, or SharedBookkeeping when that is unset).
func (w *Workspace) lineAttributed(path string) bool {
	if w.LineAttributed != nil {
		return w.LineAttributed(path)
	}
	return w.SharedBookkeeping != nil && w.SharedBookkeeping(path)
}

func (w *Workspace) ownershipFallback(path string) string {
	fallback := w.Root
	if !withinRoot(path, fallback) {
		for _, root := range w.WriteRoots {
			if root != "" && withinRoot(path, root) {
				fallback = root
				break
			}
		}
	}
	return fallback
}

// resolve cleans a user-supplied path and confines it to the writable roots, for
// WRITE access (Write/Edit). Absolute paths (the Claude-Code convention) are
// accepted when they fall within the workspace root or one of the configured
// extra WriteRoots; relative paths are joined to the workspace root.
//
// Confinement is enforced in two stages: a fast TEXTUAL check that rejects "../"
// escapes, then a symlink-aware containment check (withinRoot/evalExisting) that
// resolves symlinks so a symlink already inside an allowed root pointing outside
// it cannot be used to write out of it. This is a guardrail against accidental
// out-of-tree edits (hallucinated absolute paths, worktree implementers straying
// into the main tree), not a security boundary: agents may have unrestricted
// Bash; reviewer Bash is sandboxed separately — see internal/sandbox.
func (w *Workspace) resolve(p string) (string, error) {
	if p == "" {
		p = "."
	}
	var clean string
	if filepath.IsAbs(p) {
		clean = filepath.Clean(p)
	} else {
		clean = filepath.Clean(filepath.Join(w.Root, p))
	}
	if err := denyCredentialPath(clean); err != nil {
		return "", err
	}
	relToRoot, err := filepath.Rel(w.Root, clean)
	if err != nil {
		return "", fmt.Errorf("invalid path %q", p)
	}
	inRoot := relToRoot != ".." && !strings.HasPrefix(relToRoot, ".."+string(filepath.Separator))
	if inRoot {
		// Symlink-aware check: reject a path that, once symlinks are resolved,
		// lands outside every allowed root (e.g. an in-workspace symlink dir
		// pointing elsewhere).
		if withinRoot(clean, w.Root) {
			return clean, nil
		}
		if w.withinWriteRoots(clean) {
			return clean, nil
		}
		return "", fmt.Errorf("path %q resolves outside the workspace via a symlink", p)
	}
	// Outside the workspace: allowed only within a configured extra write root.
	if w.withinWriteRoots(clean) {
		return clean, nil
	}
	return "", fmt.Errorf("path %q is outside the workspace (and not within a configured write_roots entry)", p)
}

// withinWriteRoots reports whether clean falls within one of the configured
// extra writable roots, symlink-aware.
func (w *Workspace) withinWriteRoots(clean string) bool {
	for _, root := range w.WriteRoots {
		if root != "" && withinRoot(clean, root) {
			return true
		}
	}
	return false
}

// resolveRead accepts paths outside the workspace (including sibling projects
// and dependency source), except protected ycc credential locations. This deny
// is defense-in-depth, not a boundary against Bash. Write/Edit use resolve.
func (w *Workspace) resolveRead(p string) (string, error) {
	if p == "" {
		p = "."
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(w.Root, p)
	}
	clean := filepath.Clean(p)
	if err := denyCredentialPath(clean); err != nil {
		return "", err
	}
	return clean, nil
}

func denyCredentialPath(clean string) error {
	resolved := evalExisting(clean)
	if dir, err := os.UserConfigDir(); err == nil {
		configDir := filepath.Join(dir, "ycc")
		resolvedDir := evalExisting(configDir)
		// Check both spellings before following symlinks: files inside the
		// protected directory may themselves point outside it.
		if withinRootLexical(clean, configDir) || withinRootLexical(clean, resolvedDir) || withinRootLexical(resolved, resolvedDir) {
			return fmt.Errorf("path %q is a protected ycc credential location", clean)
		}
	}
	secretPath := secrets.Path()
	token := filepath.Join(filepath.Dir(project.StateFile()), "daemon-token")
	if (secretPath != "" && resolved == evalExisting(secretPath)) || clean == filepath.Clean(token) || resolved == evalExisting(token) {
		return fmt.Errorf("path %q is a protected ycc credential location", clean)
	}
	return nil
}

// withinRoot reports whether clean is contained within root, resolving symlinks
// on both sides so the check cannot be fooled by a symlink inside root that
// points elsewhere. Non-existent paths are handled by evalExisting, which
// resolves the longest existing prefix.
func withinRoot(clean, root string) bool {
	return withinRootLexical(evalExisting(clean), evalExisting(root))
}

func withinRootLexical(clean, root string) bool {
	rel, err := filepath.Rel(root, clean)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// evalExisting resolves symlinks in the longest existing prefix of p, then
// re-appends the (non-existent) trailing suffix. This makes containment checks
// robust when p does not yet exist: we resolve as far as the filesystem lets us
// and treat the remainder textually. If no prefix resolves, p is returned as-is.
func evalExisting(p string) string {
	p = filepath.Clean(p)
	cur := p
	var suffix string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if suffix == "" {
				return resolved
			}
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached the root without anything resolving.
			return p
		}
		suffix = filepath.Join(filepath.Base(cur), suffix)
		cur = parent
	}
}

// NormalizeRoots cleans a caller-supplied list of extra roots (e.g. the
// write_roots config): each entry is made absolute where possible, cleaned,
// empties dropped, and duplicates removed.
func NormalizeRoots(roots []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range roots {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			if abs, err := filepath.Abs(p); err == nil {
				p = abs
			}
		}
		p = filepath.Clean(p)
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
