package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/whyrusleeping/ycc/internal/credenv"
	gitrepo "github.com/whyrusleeping/ycc/internal/git"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

// Shell write attribution. File tools claim the paths they write; shells
// cannot be intercepted, so a shell command is bracketed by two cheap
// snapshots of the worktree's dirty set (git status plus size/mtime/mode of
// each dirty path). Paths that became dirty or changed while the command ran
// are claimed for the shell's scope — unless another scope already claims
// them, since a concurrent session's writes can land in the same window.
// Running shells are registered with the ownership service, so a command
// knows which other scopes' shells ran in its worktree meanwhile: other
// foreground commands, and background jobs that have changed the worktree
// (a job that only reads, such as a remote ssh or a monitor, does not count
// for a foreground command; a job counts every other shell when it exits). A
// changed path nobody definitely claims is then left unattributed rather than
// claimed by whichever finishes first: it is in no session's changeset unless
// a session names it in a commit or review. Attribution stays
// approximate (a concurrent hand edit can still be picked up), but codegen,
// formatters, and `go mod tidy` output belong to the session that ran them
// instead of whoever commits next.

// shellSnapshotLimit bounds the dirty-set size worth stamping; beyond it the
// command's writes stay unclaimed rather than slowing every command down.
const shellSnapshotLimit = 20000

// shellSnapshotTimeout bounds each git status run.
const shellSnapshotTimeout = 3 * time.Second

type fileStamp = workspacelease.PathStamp

type shellSnapshot struct {
	top     string
	key     string // canonical worktree of top
	run     *workspacelease.ShellRun
	entries map[string]fileStamp
	dirty   bool   // entries hold the dirty set (false when git status failed or it is oversized)
	gen     uint64 // claim generation when the snapshot was taken
	// lineMark is the worktree's line-record hunk mark when the command
	// started (workspacelease.Service.LineMark).
	lineMark int
	// codeStart is the code-line state when the command started
	// (workspacelease.Service.CodeShellStart).
	codeStart *workspacelease.CodeShellState
	heads     []treeHead
}

// snapshotShell captures, before command runs, the worktree's dirty set and
// the HEAD state of the worktrees command may rewrite (sharedhead.go), or nil
// without scoped ownership. background marks a background job. Outside a git
// worktree, after a git failure, or for an oversized dirty set, the dirty set
// is left out (dirty false), but HEAD state is still captured. Call it before
// the command starts.
func (w *Workspace) snapshotShell(command string, background bool) *shellSnapshot {
	if w.Ownership == nil || w.MutationToken.Scope() == "" {
		return nil
	}
	// The command is registered before its first snapshot, so another scope's
	// shell that finishes after it sees it running.
	snap, gitDir := w.snapshotDirty(func(snap *shellSnapshot) {
		if key, err := workspacelease.Canonical(snap.top); err == nil {
			snap.key = key
			if w.LineAttributed != nil {
				snap.lineMark = w.Ownership.LineMark(key)
			}
			snap.run = w.Ownership.BeginShell(key, w.MutationToken, background)
			snap.codeStart = w.Ownership.CodeShellStart(key)
		}
	})
	if snap == nil {
		// Outside a git worktree only the worktrees command targets are watched.
		snap = &shellSnapshot{}
	} else if snap.run != nil {
		w.Ownership.ShellStarted(snap.run, w.startEntries(snap), snap.gen)
	}
	snap.heads = w.watchHeads(snap.top, gitDir, command)
	return snap
}

// startEntries is snap's dirty set without shared bookkeeping paths (never
// claimed, so they say nothing about a shell's writes) and line docs whose
// line record accounts for their content (linesAccountFor), or nil when the
// dirty set is unknown.
func (w *Workspace) startEntries(snap *shellSnapshot) map[string]fileStamp {
	if !snap.dirty {
		return nil
	}
	if w.SharedBookkeeping == nil && w.LineAttributed == nil {
		return snap.entries
	}
	entries := make(map[string]fileStamp, len(snap.entries))
	for rel, stamp := range snap.entries {
		// Any unattributed change in the record counts against it here.
		if !w.recordedByLine(snap.top, rel, 0) {
			entries[rel] = stamp
		}
	}
	return entries
}

// recordedByLine reports a dirty path a shell snapshot leaves out: shared
// bookkeeping, or a line doc whose line record accounts for its content with
// no unattributed change recorded after mark since.
func (w *Workspace) recordedByLine(top, rel string, since int) bool {
	path := filepath.Join(top, filepath.FromSlash(rel))
	if w.SharedBookkeeping != nil && w.SharedBookkeeping(path) {
		return true
	}
	return w.linesAccountFor(path, top, rel, since)
}

// linesAccountFor reports a line-attributed path (a line doc, since shells
// skip bookkeeping) whose current content its line record accounts for, with
// no unattributed change recorded after mark since: every change to it since
// then was a file-tool or docs-store write, which claims nothing, so a shell
// that saw it change did not write it. A shell write folded into the record
// as unattributed lines (by an inspection, or a recorded write following it)
// is not accounted for, so the shell claims the file. Only a regular,
// non-executable file up to workspacelease.MaxLineFile is read (a symlink could name a
// FIFO, and a mode change is not a recorded write); the check holds the docs
// store lock, so a write is never seen apart from its record.
func (w *Workspace) linesAccountFor(path, top, rel string, since int) bool {
	if w.Ownership == nil || w.LineAttributed == nil || !w.LineAttributed(path) {
		return false
	}
	if w.DocsWriteLock != nil {
		if unlock, ok := w.DocsWriteLock(path); ok {
			defer unlock()
		}
	}
	content, mode, err := workspacelease.ReadRegularFile(path, workspacelease.MaxLineFile)
	if err != nil || mode&0o111 != 0 {
		return false
	}
	return w.Ownership.LinesAccountFor(top, rel, content, since)
}

// snapshotDirty captures the worktree's dirty set and returns its git
// directory, or nil when attribution is unavailable. located, when set, runs
// once the worktree is known and before git status.
func (w *Workspace) snapshotDirty(located func(*shellSnapshot)) (*shellSnapshot, string) {
	if w.Ownership == nil || w.MutationToken.Scope() == "" {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), shellSnapshotTimeout)
	defer cancel()
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", w.Root}, args...)...)
		cmd.Env = credenv.Scrub(os.Environ())
		out, err := cmd.Output()
		return string(out), err
	}
	// --show-prefix prints an empty line at the top level.
	out, err := git("rev-parse", "--show-toplevel", "--absolute-git-dir", "--show-prefix")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if err != nil || len(lines) < 2 || len(lines) > 3 {
		return nil, ""
	}
	snap := &shellSnapshot{top: lines[0], gen: w.Ownership.Generation()}
	gitDir := lines[1]
	prefix := ""
	if len(lines) == 3 {
		prefix = lines[2]
	}
	if located != nil {
		located(snap)
	}
	out, err = git("status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return snap, gitDir
	}
	// Untracked ycc runtime state (session logs, job output, .ycc/tmp) is
	// never attributed, so it neither counts toward the limit nor gets stamped.
	records := strings.Split(out, "\x00")
	kept := records[:0]
	for _, record := range records {
		if len(record) <= 3 {
			continue
		}
		if rel := record[3:]; strings.HasPrefix(record, "?? ") && strings.HasPrefix(rel, prefix) && gitrepo.IsStatePath(rel[len(prefix):]) {
			continue
		}
		kept = append(kept, record)
	}
	if len(kept) > shellSnapshotLimit {
		return snap, gitDir
	}
	snap.dirty = true
	snap.entries = make(map[string]fileStamp, len(kept))
	for _, record := range kept {
		rel := record[3:]
		var stamp fileStamp
		if info, err := os.Lstat(filepath.Join(snap.top, filepath.FromSlash(rel))); err == nil {
			stamp = fileStamp{Exists: true, Size: info.Size(), Mtime: info.ModTime().UnixNano(), Mode: info.Mode()}
		}
		snap.entries[rel] = stamp
	}
	return snap, gitDir
}

// claimShellChanges attributes the paths that became dirty or changed since
// before was taken (claimDirtyChanges) and ends the command's registration. The
// returned text is the notice for the command's result: overlaps, unattributed
// paths, and a rewrite or stash of a HEAD other live sessions share
// (sharedHeadNotices).
func (w *Workspace) claimShellChanges(before *shellSnapshot) string {
	if before == nil {
		return ""
	}
	scope := w.MutationToken.Scope()
	var notices []string
	var after *shellSnapshot
	if before.dirty {
		after, _ = w.snapshotDirty(nil)
	}
	var overlaps []workspacelease.Overlap
	var unattributed []string
	var overlap workspacelease.ShellOverlap
	// Ending the registration and recording the claims form one step, so a
	// shell ending meanwhile sees either this one running or its claims.
	w.Ownership.AttributeShell(func() {
		overlap = w.Ownership.EndShell(before.run)
		if after != nil && after.top == before.top && after.dirty && before.key != "" {
			overlaps, unattributed = w.claimDirtyChanges(before, after, before.key, scope, overlap)
		}
	})
	if notice := w.dirtyNotices(overlaps, unattributed, overlap); notice != "" {
		notices = append(notices, notice)
	}
	if notice := w.sharedHeadNotices(before, scope); notice != "" {
		notices = append(notices, notice)
	}
	return strings.Join(notices, "\n")
}

// claimDirtyChanges is claimShellChanges' attribution of the dirty set. It
// returns the overlaps to notify and the paths left unattributed. overlap names
// the other scopes whose shells ran in the worktree while the command did (for
// a foreground command, background jobs only once they changed the worktree;
// see workspacelease.Service.EndShell). Only ordinary (definite) claims decide a path:
//   - with none from another scope, the path is claimed for this scope when no
//     other scope's shell ran or this scope already claims it definitely, and
//     otherwise left unattributed;
//   - a path another scope claims is left to it with no overlap when any other
//     scope's shell ran meanwhile, since the change may be that shell's write
//     (the claimant's own, or a third scope's) and this command may only have
//     read;
//   - otherwise a path another scope had claimed before the command started
//     is left to that scope, reported as an overlap and recorded as an overlap
//     claim (workspacelease.Service.RecordOverlaps).
func (w *Workspace) claimDirtyChanges(before, after *shellSnapshot, key, scope string, overlap workspacelease.ShellOverlap) ([]workspacelease.Overlap, []string) {
	claims := w.Ownership.ClaimDetails(after.top)
	var changed, overlapped, unattributed []string
	var overlaps []workspacelease.Overlap
	for rel, stamp := range after.entries {
		prior, known := before.entries[rel]
		if known && prior == stamp {
			continue
		}
		path := filepath.Join(after.top, filepath.FromSlash(rel))
		if w.SharedBookkeeping != nil && w.SharedBookkeeping(path) {
			continue
		}
		// A mode change during the command is not explained by line records.
		if (!known || prior.Mode == stamp.Mode) && w.linesAccountFor(path, after.top, rel, before.lineMark) {
			continue
		}
		if before.codeStart.Tracks(rel) && !w.lineAttributed(path) {
			// A code file a write chain follows or a line record accounted
			// for: a shell that ran strictly alone (no other session's shell
			// registered at all meanwhile) continues the chain or records its
			// change as this scope's lines (codelines.go).
			w.Ownership.CodeShellChanged(after.top, rel, w.MutationToken, before.codeStart, overlap.Alone)
		}
		foreign, renewed, mine := false, false, false
		var earlier []string
		for _, claim := range claims[rel] {
			if !claim.Definite() {
				continue
			}
			if claim.Scope == scope {
				mine = true
				continue
			}
			foreign = true
			switch {
			case claim.Gen <= before.gen:
				earlier = append(earlier, claim.Scope)
			default:
				// A claim renewed while the command ran may be that scope's
				// own concurrent write, so only older claims count as an
				// overlap.
				renewed = true
			}
		}
		switch {
		case !foreign && (len(overlap.Ran) == 0 || mine):
			changed = append(changed, rel)
		case !foreign:
			unattributed = append(unattributed, rel)
		case len(overlap.Ran) > 0:
			// Another scope's shell ran meanwhile (perhaps the claimant's
			// own): the change is not reliably this command's, and an
			// overlap claim would block the claimant's commit on a guess.
		case len(earlier) > 0:
			if !renewed {
				// With no other write recorded during the command, the change
				// is most likely this command's.
				overlapped = append(overlapped, rel)
			}
			overlaps = append(overlaps, workspacelease.Overlap{Worktree: key, Path: rel, Writer: scope, Others: earlier})
		}
	}
	w.Ownership.RecordWrites(after.top, changed, w.MutationToken)
	// The change may still be another writer's, so it is only an overlap
	// claim: the path stays out of this session's changeset, but the earlier
	// claimant's commit sees that a live session also changed it.
	w.Ownership.RecordOverlaps(after.top, overlapped, w.MutationToken)
	w.Ownership.RecordUnattributed(after.top, unattributed)
	sort.Slice(overlaps, func(i, j int) bool { return overlaps[i].Path < overlaps[j].Path })
	return overlaps, unattributed
}

// dirtyNotices notifies overlaps (outside the attribution lock) and returns
// the result notice for them and for the paths left unattributed while the
// other sessions in overlap ran shells.
func (w *Workspace) dirtyNotices(overlaps []workspacelease.Overlap, unattributed []string, overlap workspacelease.ShellOverlap) string {
	notices := w.Ownership.NotifyOverlaps(overlaps)
	if len(unattributed) > 0 {
		sort.Strings(unattributed)
		jobs := make(map[string]bool, len(overlap.Jobs))
		for _, scope := range overlap.Jobs {
			jobs[scope] = true
		}
		others := make([]string, 0, len(overlap.Ran))
		for _, scope := range overlap.Ran {
			if jobs[scope] {
				scope += " (background job)"
			}
			others = append(others, scope)
		}
		note := fmt.Sprintf("[shell attribution] Shells of other sessions ran in this worktree while this command did (%s), so these "+
			"changed paths may be either session's work and are left unattributed (%d): %s. They are in no session's changeset and "+
			"block no commit; if one is this session's work, name it in the commit tool's paths (and in spawn_reviewers or re_review "+
			"paths to review it). A later file-tool write, or a shell write while no other session's shell runs, attributes "+
			"a path to its writer.",
			strings.Join(others, ", "), len(unattributed), boundedPaths(unattributed, 20))
		notices = strings.TrimPrefix(notices+"\n"+note, "\n")
	}
	return notices
}

// endShell ends before's registration for a command that never ran.
func (w *Workspace) endShell(before *shellSnapshot) {
	if before != nil {
		w.Ownership.AttributeShell(func() { w.Ownership.EndShell(before.run) })
	}
}

// recoveredShell registers a background shell that kept running across a
// daemon restart as a running background job in its worktree, so other
// scopes' shells see it overlap (the usual EndShell rules apply). It takes no dirty snapshot: such a
// shell's writes are never attributed automatically, and endShell only ends
// its registration.
func (w *Workspace) recoveredShell() *shellSnapshot {
	if w.Ownership == nil || w.MutationToken.Scope() == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), shellSnapshotTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", w.Root, "rev-parse", "--show-toplevel")
	cmd.Env = credenv.Scrub(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	key, err := workspacelease.Canonical(strings.TrimSpace(string(out)))
	if err != nil {
		return nil
	}
	run := w.Ownership.BeginShell(key, w.MutationToken, true)
	// Its starting state is unknown, so it counts as a writer.
	w.Ownership.ShellStarted(run, nil, 0)
	return &shellSnapshot{top: strings.TrimSpace(string(out)), key: key, run: run}
}

// boundedPaths joins at most limit paths, noting how many more there are.
func boundedPaths(paths []string, limit int) string {
	if len(paths) <= limit {
		return strings.Join(paths, ", ")
	}
	return strings.Join(paths[:limit], ", ") + fmt.Sprintf(", … %d more", len(paths)-limit)
}
