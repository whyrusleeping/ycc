package git

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/whyrusleeping/ycc/internal/credenv"
)

// Attribution narrows a changeset to one scope's work in a worktree shared
// with other sessions or agents. Paths are repository-relative (slash
// separated). A nil *Attribution keeps the single-owner rules: every change
// since the baseline belongs to the caller, and a baseline-dirty path that
// changed again is included whole (Preexisting).
//
// With an Attribution:
//   - a path that only other scopes wrote (Foreign and not Mine) is excluded;
//   - a path both wrote is included and reported as Shared;
//   - a baseline-dirty path that changed since the baseline is included whole
//     (Preexisting) unless only another scope is writing it, in which case it
//     is left out (Deferred);
//   - unclaimed changes (shell output, structured docs writes) remain
//     attributed to whichever scope inspects them, and are reported;
//   - an unattributed path is left out unless Mine, and reported.
type Attribution struct {
	Mine    map[string]bool
	Foreign map[string]bool
	// Unattributed lists paths a shell changed while another scope's shell
	// also ran, so no scope is their known writer: they are left out unless
	// Mine or named, even when no scope claims them.
	Unattributed map[string]bool
	// Bookkeeping, when set, reports shared bookkeeping paths (backlog task
	// files, memory) that every session writes. Without Lines, a
	// baseline-dirty bookkeeping path that changed since the baseline is
	// adopted like the session's own edit. With Lines, one it leaves
	// undecided is left out (Changeset.Untouched) unless adopted.
	Bookkeeping func(path string) bool
	// LineDocs, when set, reports other line-attributed paths (docs-layer
	// Markdown such as the spec, docs and plans). Lines decides them like
	// bookkeeping, but one it leaves undecided keeps the claim rules above
	// (a shell write of one is claimed whole).
	LineDocs func(path string) bool
	// LineCode, when set, reports code files (neither bookkeeping nor
	// LineDocs) with a line record, which another live scope shares. Lines
	// decides them only when the record separates this scope's lines
	// cleanly; one it leaves undecided keeps the claim rules.
	LineCode func(path string) bool
	// Lines, when set, gives this scope's line-attributed version of a
	// bookkeeping or LineDocs path at commit head: HEAD plus only this scope's
	// and unattributed line changes (see workspacelease.Service.LineView).
	// With ok, the path is decided by it instead of the rules above: left out
	// unless mine, and otherwise included with that content, which leaves other
	// scopes' lines in the worktree (Partial). exists=false means that version
	// has no file. An error (HEAD moved during inspection) fails it. record
	// is set for inspections that may be committed (not read-only ones).
	// claimed (Mine holds the path) makes unattributed line changes count as
	// this scope's.
	Lines func(head, path string, record, claimed bool) (content []byte, exists, mine, ok bool, err error)
	// Whole lists files, absolute or relative to Repo.Dir, that are adopted
	// whole even when Lines covers them (a commit's explicitly named paths).
	Whole []string
	// BookkeepingOnly limits the changeset to bookkeeping paths Lines reports
	// as this scope's (LineDocs paths are left out).
	BookkeepingOnly bool
}

// untouchedBookkeeping reports a bookkeeping path that line attribution
// covers but left undecided (Lines' ok false): no live scope's line change is
// recorded there and this scope recorded none, so its changes are an ended
// session's lines or a shell, client or hand edit, never this scope's. It is
// left out unless adopted, rather than swept whole into whichever session
// commits next. Without Lines, bookkeeping keeps the whole-file rules.
func (a *Attribution) untouchedBookkeeping(path string) bool {
	return a != nil && a.Lines != nil && a.Bookkeeping != nil && a.Bookkeeping(path)
}

// leftOut reports whether path is not this scope's: written only by other
// scopes, or unattributed.
func (a *Attribution) leftOut(path string) bool {
	return a != nil && !a.Mine[path] && (a.Foreign[path] || a.Unattributed[path])
}

// Baseline returns the (possibly rebased) baseline this changeset was computed
// against.
func (c *Changeset) Baseline() *Baseline {
	if c == nil {
		return nil
	}
	return c.baseline
}

// rebaseBaseline moves b onto head, usually a descendant of b.head (a head
// outside its history is handled the same way, approximately). A path changed by
// the intervening commits takes its committed content in both the baseline
// index and worktree snapshots — so it counts as clean pre-task state and work
// another scope already committed is never re-attributed — when it was clean at
// the baseline, or when the commit took exactly its baseline-dirty content. A
// baseline-dirty path committed only in part (e.g. a user committing staged
// hunks) keeps its original baseline entries, so its leftover changes remain
// pre-existing rather than becoming this session's work. Results are cached per
// HEAD on the original baseline.
func (r *Repo) rebaseBaseline(b *Baseline, head string) (*Baseline, error) {
	b.rebaseMu.Lock()
	defer b.rebaseMu.Unlock()
	if b.rebased != nil && b.rebasedHead == head {
		return b.rebased, nil
	}
	out, err := r.run("diff-tree", "-r", "-z", "--raw", "--no-commit-id", "--no-renames", b.head, head)
	if err != nil {
		return nil, fmt.Errorf("list committed paths: %w", err)
	}
	type entry struct{ mode, oid string }
	type change struct{ before, after entry }
	committed := make(map[string]change)
	fields := strings.Split(out, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) < 5 {
			continue
		}
		committed[fields[i+1]] = change{before: entry{meta[0], meta[2]}, after: entry{meta[1], meta[3]}}
	}
	absent := func(e entry) bool { return strings.Trim(e.mode, "0") == "" }

	// Baseline-dirty committed paths need their baseline snapshot entries: the
	// worktree snapshot is overlaid only when HEAD now holds exactly that
	// content, and the index snapshot only when it was unstaged (equal to the
	// old HEAD) or staged exactly what was committed.
	var dirtyCommitted []string
	for path := range committed {
		if _, dirty := b.dirtyPaths[path]; dirty {
			dirtyCommitted = append(dirtyCommitted, path)
		}
	}
	snapshotEntries := func(tree string) (map[string]entry, error) {
		entries := make(map[string]entry, len(dirtyCommitted))
		for start := 0; start < len(dirtyCommitted); start += 256 {
			chunk := dirtyCommitted[start:min(start+256, len(dirtyCommitted))]
			args := append([]string{"ls-tree", "-z", "--full-tree", tree, "--"}, topLiteralPathspecs(chunk)...)
			listing, err := r.run(args...)
			if err != nil {
				return nil, err
			}
			for _, record := range strings.Split(listing, "\x00") {
				tab := strings.IndexByte(record, '\t')
				if tab < 0 {
					continue
				}
				if meta := strings.Fields(record[:tab]); len(meta) == 3 {
					entries[record[tab+1:]] = entry{mode: meta[0], oid: meta[2]}
				}
			}
		}
		return entries, nil
	}
	baseWorktree, err := snapshotEntries(b.worktreeTree)
	if err != nil {
		return nil, err
	}
	baseIndex, err := snapshotEntries(b.indexTree)
	if err != nil {
		return nil, err
	}
	same := func(snapshot map[string]entry, path string, want entry) bool {
		got, present := snapshot[path]
		if !present {
			return absent(want)
		}
		return got == want
	}

	var indexInfo, worktreeInfo bytes.Buffer
	for path, c := range committed {
		// Format "<mode> <oid>\t<path>"; mode 0 with a null oid removes the path.
		record := fmt.Sprintf("%s %s\t%s\x00", c.after.mode, c.after.oid, path)
		if _, dirty := b.dirtyPaths[path]; !dirty {
			indexInfo.WriteString(record)
			worktreeInfo.WriteString(record)
			continue
		}
		if same(baseIndex, path, c.before) || same(baseIndex, path, c.after) {
			indexInfo.WriteString(record)
		}
		if same(baseWorktree, path, c.after) {
			worktreeInfo.WriteString(record)
		}
	}
	indexTree, worktreeTree := b.indexTree, b.worktreeTree
	if indexInfo.Len() > 0 {
		if indexTree, err = r.overlayTree(b.indexTree, indexInfo.Bytes()); err != nil {
			return nil, err
		}
	}
	if worktreeInfo.Len() > 0 {
		if worktreeTree, err = r.overlayTree(b.worktreeTree, worktreeInfo.Bytes()); err != nil {
			return nil, err
		}
	}
	rebased, err := r.baseline(head, indexTree, worktreeTree)
	if err != nil {
		return nil, err
	}
	rebased.origin = b.Origin()
	b.rebasedHead, b.rebased = head, rebased
	return rebased, nil
}

// overlayTree applies NUL-terminated `update-index --index-info` records to
// base in a temporary index and returns the resulting tree.
func (r *Repo) overlayTree(base string, info []byte) (string, error) {
	dir, err := os.MkdirTemp("", "ycc-overlay-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := r.runEnv(env, "read-tree", base); err != nil {
		return "", err
	}
	if err := r.runStdin(env, info, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	out, err := r.runEnv(env, "write-tree")
	return strings.TrimSpace(out), err
}

func (r *Repo) runStdin(env []string, stdin []byte, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(credenv.Scrub(os.Environ()), env...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return gitError(args, err, stderr.String())
	}
	return nil
}

// CleanAgainstHEAD returns the subset of repository-relative paths whose index
// and worktree both match HEAD (no staged, unstaged, or untracked change).
func (r *Repo) CleanAgainstHEAD(paths []string) (map[string]bool, error) {
	clean := make(map[string]bool, len(paths))
	for _, path := range paths {
		clean[path] = true
	}
	for start := 0; start < len(paths); start += 256 {
		chunk := paths[start:min(start+256, len(paths))]
		args := append([]string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--"}, topLiteralPathspecs(chunk)...)
		out, err := r.run(args...)
		if err != nil {
			return nil, err
		}
		for _, record := range strings.Split(out, "\x00") {
			if len(record) > 3 {
				delete(clean, record[3:])
			}
		}
	}
	return clean, nil
}

// DirtyPaths returns every repository-relative path with a staged, unstaged,
// or untracked change, sorted.
func (r *Repo) DirtyPaths() ([]string, error) {
	out, err := r.run("--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, record := range strings.Split(out, "\x00") {
		if len(record) > 3 {
			paths = append(paths, record[3:])
		}
	}
	sort.Strings(paths)
	return paths, nil
}
