package git

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/whyrusleeping/ycc/internal/credenv"
)

// Baseline is an immutable snapshot of HEAD, the index, and the visible
// worktree (including untracked files) captured before a task can mutate the
// repository. Dirty baseline paths are excluded unless explicitly adopted.
type Baseline struct {
	ID string

	// origin is the ID of the session baseline this one was rebased from when
	// HEAD advanced (empty for an original capture).
	origin string

	// rebased caches the rebase of this baseline onto rebasedHead.
	rebaseMu    sync.Mutex
	rebasedHead string
	rebased     *Baseline

	head         string
	indexTree    string
	worktreeTree string
	dirtyPaths   map[string]struct{}

	// oversized lists untracked files a fresh capture left out (see
	// maxUntrackedSnapshotBytes); it is not persisted.
	oversized []string
}

// Oversized returns the untracked files over the snapshot size limit that
// CaptureBaseline left out, relative to the repository's Dir.
func (b *Baseline) Oversized() []string {
	if b == nil {
		return nil
	}
	return append([]string(nil), b.oversized...)
}

type baselineRecord struct {
	Version      int    `json:"version"`
	ID           string `json:"id"`
	Head         string `json:"head"`
	IndexTree    string `json:"index_tree"`
	WorktreeTree string `json:"worktree_tree"`
	Workspace    string `json:"workspace,omitempty"`
}

const (
	baselineRecordLegacyVersion = 1
	baselineRecordVersion       = 2
)

// Origin returns the identity of the originally captured session baseline,
// stable across automatic rebases onto an advanced HEAD.
func (b *Baseline) Origin() string {
	if b == nil {
		return ""
	}
	if b.origin != "" {
		return b.origin
	}
	return b.ID
}

// Changeset is the current task-owned work relative to a Baseline. Paths is an
// explicit, sorted scope and Diff is the exact patch represented by ID.
type Changeset struct {
	ID                 string
	BaselineID         string
	BaselineOrigin     string
	BaseCommit         string
	Tree               string
	Paths              []string
	Diff               string
	ExcludedDirtyPaths int
	// With an Attribution: Foreign lists changed paths excluded because only
	// other scopes wrote them; Shared lists included paths another scope also
	// wrote; Preexisting lists included paths that were already dirty at the
	// baseline (their earlier changes ride along because this scope edited
	// them); Deferred lists baseline-dirty paths another scope has written
	// since, left out of the changeset.
	Foreign     []string
	Shared      []string
	Preexisting []string
	Deferred    []string
	// Partial lists included line-attributed paths committed line by line: HEAD
	// plus only this scope's (and unattributed) line changes, leaving other
	// scopes' uncommitted lines in the worktree (see Attribution.Lines).
	Partial []string
	// Lined lists included paths taken as this scope's line version (Partial
	// among them) rather than whole.
	Lined []string
	// Separated lists every path whose content in Tree differs from the
	// worktree's: Partial paths and all changes the changeset leaves out
	// (other scopes' work, unattributed or untouched changes, and
	// baseline-dirty paths left as they were). Oversized untracked files and
	// ycc state are not compared.
	Separated []string
	// Unclaimed lists included paths no file tool of this scope wrote (shell
	// or generator output, structured docs writes, or another writer that left
	// no claim); their attribution is approximate.
	Unclaimed []string
	// Unattributed lists changed paths left out because a shell changed them
	// while another scope's shell also ran, so no scope is their known writer
	// (naming one adopts it).
	Unattributed []string
	// Untouched lists changed bookkeeping paths (with Attribution.Lines) left
	// out because no live scope's line change is recorded there and this
	// scope recorded none: an ended session's lines, or a shell, client or
	// hand edit. The next commit of a scope that edits the file takes them
	// along; naming one adopts it whole.
	Untouched []string
	// MovedFrom is the baseline commit when HEAD has since moved outside its
	// history (reset, rebase, checkout). The baseline was re-anchored on the
	// current HEAD, so files the move left differing from HEAD count as changes.
	MovedFrom string
	// Oversized lists untracked files over the snapshot size limit, relative to
	// the repository's Dir; they are never part of the changeset.
	Oversized []string
	// EmptyDirs lists named directories with no changed file under them; they
	// add nothing to the changeset.
	EmptyDirs []string

	baseline *Baseline
	adopted  []string // canonical repo-relative named paths, retained for commit revalidation
	attr     *Attribution
}

// CommitRecovery is the durable identity of a reviewed scoped tree. It contains
// enough information to recognize and finish a commit whose HEAD update already
// succeeded, without reconstructing or broadening the changeset after restart.
type CommitRecovery struct {
	ChangesetID string   `json:"changeset_id"`
	BaseCommit  string   `json:"base_commit"`
	Tree        string   `json:"tree"`
	Paths       []string `json:"paths"`
	// KeepStaged lists partially committed paths (Changeset.Partial) whose
	// index entry publication leaves alone when it holds staged content.
	KeepStaged []string `json:"keep_staged,omitempty"`
}

// Recovery returns the non-secret, immutable identity needed to resume Commit.
func (c *Changeset) Recovery() *CommitRecovery {
	if c == nil {
		return nil
	}
	return &CommitRecovery{
		ChangesetID: c.ID,
		BaseCommit:  c.BaseCommit,
		Tree:        c.Tree,
		Paths:       append([]string(nil), c.Paths...),
		KeepStaged:  append([]string(nil), c.Partial...),
	}
}

type commitIdentity struct {
	Version  int            `json:"version"`
	Recovery CommitRecovery `json:"recovery"`
	Message  string         `json:"message"`
	Commit   string         `json:"commit"`
}

const commitIdentityVersion = 1

// CommitState describes how far an exact reviewed commit progressed. Created
// means its identity is durable but HEAD is still at the reviewed parent;
// installed means HEAD is that commit or a descendant of it (index publication
// may still be pending). Diverged means HEAD has moved past the reviewed parent
// without containing the commit, so the compare-and-swap did not install it.
type CommitState int

const (
	CommitUncreated CommitState = iota
	CommitCreated
	CommitInstalled
	CommitDiverged
)

// head resolves HEAD for snapshots. On an unborn branch (a repository with no
// commit yet) it returns the empty tree instead: baselines and changesets then
// compare against nothing, and the first commit made from one is a root commit
// (see unbornBase).
func (r *Repo) head() (string, error) {
	// An attached HEAD resolves through an exact lookup of its branch, so no
	// worktree file or other ref (a tag named HEAD or like the branch) can
	// stand in for an unborn branch.
	ref, _, err := r.runAllow("", "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		if !exitCode(err, 1) {
			return "", fmt.Errorf("resolve HEAD: %w", err)
		}
		// Detached: .git/HEAD itself names the commit.
		out, err := r.run("rev-parse", "--verify", "HEAD^{commit}")
		return strings.TrimSpace(out), err
	}
	ref = strings.TrimSpace(ref)
	out, err := r.run("for-each-ref", "--format=%(refname) %(objectname)", ref)
	if err != nil {
		return "", fmt.Errorf("resolve HEAD (%s): %w", ref, err)
	}
	for _, line := range strings.Split(out, "\n") {
		if name, commit, _ := strings.Cut(line, " "); name == ref {
			return commit, nil
		}
	}
	// Unborn: HEAD names a branch that does not exist yet.
	return r.emptyTree()
}

// exitCode reports whether err is a command's exit with status code.
func exitCode(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

// emptyTree returns the empty tree's id in this repository's object format,
// writing the object so refs and validation can name it.
func (r *Repo) emptyTree() (string, error) {
	out, err := r.runInput(nil, []byte{}, "hash-object", "-t", "tree", "-w", "--stdin")
	if err != nil {
		return "", fmt.Errorf("write empty tree: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// Empty tree ids in the SHA-1 and SHA-256 object formats.
const (
	emptyTreeSHA1   = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	emptyTreeSHA256 = "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321"
)

// unbornBase reports whether base, a baseline HEAD or a changeset's
// BaseCommit, is the empty tree head returns on an unborn branch.
func unbornBase(base string) bool {
	return base == emptyTreeSHA1 || base == emptyTreeSHA256
}

// expectedHead is the old value for an update-ref of HEAD from base: base
// itself, or for an unborn branch the null id, which requires that the branch
// still not exist.
func expectedHead(base string) string {
	if unbornBase(base) {
		return strings.Repeat("0", len(base))
	}
	return base
}

// requireHead validates a recorded baseline HEAD: a commit, or the empty tree
// of an unborn branch.
func (r *Repo) requireHead(object string) error {
	if unbornBase(object) {
		return r.requireObject(object, "tree")
	}
	return r.requireObject(object, "commit")
}

// CaptureBaseline records HEAD, staged state, unstaged state, and untracked
// files without changing the real index or worktree. On an unborn branch the
// baseline is anchored at the empty tree, so every file present then counts as
// pre-existing dirty state.
func (r *Repo) CaptureBaseline() (*Baseline, error) {
	head, err := r.head()
	if err != nil {
		return nil, fmt.Errorf("capture baseline HEAD: %w", err)
	}
	indexTree, err := r.writeIndexTree()
	if err != nil {
		return nil, fmt.Errorf("capture baseline index: %w", err)
	}
	worktreeTree, oversized, err := r.writeWorktreeTree(head)
	if err != nil {
		return nil, fmt.Errorf("capture baseline worktree: %w", err)
	}
	b, err := r.baseline(head, indexTree, worktreeTree)
	if err != nil {
		return nil, err
	}
	b.oversized = oversized
	return b, nil
}

func (r *Repo) baseline(head, indexTree, worktreeTree string) (*Baseline, error) {
	dirty, err := r.pathUnion(head, indexTree, worktreeTree)
	if err != nil {
		return nil, fmt.Errorf("capture baseline paths: %w", err)
	}
	return &Baseline{
		ID:           snapshotID(head, indexTree, worktreeTree),
		head:         head,
		indexTree:    indexTree,
		worktreeTree: worktreeTree,
		dirtyPaths:   dirty,
	}, nil
}

// PersistBaseline records a session's original baseline outside the worktree and
// pins every referenced object under refs/ycc so git gc cannot prune a stopped
// session's snapshots before it is reopened.
func (r *Repo) PersistBaseline(sessionID string, b *Baseline) error {
	if b == nil {
		return fmt.Errorf("persist baseline: baseline is required")
	}
	path, err := r.sessionBaselinePath(sessionID)
	if err != nil {
		return err
	}
	workspace, err := r.workspaceRelativePath()
	if err != nil {
		return fmt.Errorf("locate baseline workspace: %w", err)
	}
	return r.withSnapshotLock(func(_ string) error {
		if err := r.retainBaseline(b); err != nil {
			return fmt.Errorf("retain baseline %s: %w", b.ID, err)
		}
		record := baselineRecord{
			Version: baselineRecordVersion, ID: b.ID, Head: b.head,
			IndexTree: b.indexTree, WorktreeTree: b.worktreeTree, Workspace: workspace,
		}
		data, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("encode baseline: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("create baseline directory: %w", err)
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".baseline-*")
		if err != nil {
			return fmt.Errorf("create baseline record: %w", err)
		}
		tmpPath := tmp.Name()
		defer os.Remove(tmpPath)
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			return fmt.Errorf("secure baseline record: %w", err)
		}
		if _, err := tmp.Write(append(data, '\n')); err != nil {
			tmp.Close()
			return fmt.Errorf("write baseline record: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("write baseline record: %w", err)
		}
		if err := os.Rename(tmpPath, path); err != nil {
			return fmt.Errorf("install baseline record: %w", err)
		}
		return nil
	})
}

// LoadBaseline restores the immutable baseline captured for sessionID. It never
// substitutes current repository state when the durable record is absent or
// invalid: callers must refuse scoped review and commit in that case.
func (r *Repo) LoadBaseline(sessionID string) (*Baseline, error) {
	return r.loadBaseline(sessionID, true)
}

// LoadBaselineReadOnly validates the persisted baseline without refreshing refs.
func (r *Repo) LoadBaselineReadOnly(sessionID string) (*Baseline, error) {
	return r.loadBaseline(sessionID, false)
}

func (r *Repo) loadBaseline(sessionID string, retain bool) (*Baseline, error) {
	path, err := r.sessionBaselinePath(sessionID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read persisted baseline: %w", err)
	}
	var record baselineRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("decode persisted baseline: %w", err)
	}
	if record.Version != baselineRecordLegacyVersion && record.Version != baselineRecordVersion {
		return nil, fmt.Errorf("unsupported persisted baseline version %d", record.Version)
	}
	if record.Version == baselineRecordVersion {
		workspace, err := r.workspaceRelativePath()
		if err != nil {
			return nil, fmt.Errorf("locate baseline workspace: %w", err)
		}
		if record.Workspace != workspace {
			return nil, fmt.Errorf("persisted baseline belongs to workspace %q, not %q", record.Workspace, workspace)
		}
	}
	if err := r.requireHead(record.Head); err != nil {
		return nil, fmt.Errorf("validate baseline HEAD: %w", err)
	}
	if err := r.requireObject(record.IndexTree, "tree"); err != nil {
		return nil, fmt.Errorf("validate baseline index: %w", err)
	}
	if err := r.requireObject(record.WorktreeTree, "tree"); err != nil {
		return nil, fmt.Errorf("validate baseline worktree: %w", err)
	}
	b, err := r.baseline(record.Head, record.IndexTree, record.WorktreeTree)
	if err != nil {
		return nil, err
	}
	if record.ID != b.ID {
		return nil, fmt.Errorf("persisted baseline identity mismatch: record %q, computed %q", record.ID, b.ID)
	}
	if retain {
		if err := r.withSnapshotLock(func(_ string) error { return r.retainBaseline(b) }); err != nil {
			return nil, fmt.Errorf("retain restored baseline %s: %w", b.ID, err)
		}
	}
	return b, nil
}

func (r *Repo) sessionBaselinePath(sessionID string) (string, error) {
	if sessionID == "" || strings.ContainsAny(sessionID, "/\\") || sessionID == "." || sessionID == ".." {
		return "", fmt.Errorf("invalid session id %q for persisted baseline", sessionID)
	}
	out, err := r.run("rev-parse", "--git-path", "ycc/session-baselines/"+sessionID+".json")
	if err != nil {
		return "", fmt.Errorf("locate baseline record: %w", err)
	}
	path := strings.TrimSpace(out)
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Dir, path)
	}
	return filepath.Clean(path), nil
}

func (r *Repo) retainBaseline(b *Baseline) error {
	prefix := "refs/ycc/baselines/" + b.ID + "/"
	for name, object := range map[string]string{
		"head": b.head, "index": b.indexTree, "worktree": b.worktreeTree,
	} {
		if _, err := r.run("update-ref", prefix+name, object); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) requireObject(object, wantType string) error {
	if len(object) != 40 && len(object) != 64 {
		return fmt.Errorf("invalid object id %q", object)
	}
	if _, err := hex.DecodeString(object); err != nil {
		return fmt.Errorf("invalid object id %q", object)
	}
	got, err := r.run("cat-file", "-t", object)
	if err != nil {
		return err
	}
	if got = strings.TrimSpace(got); got != wantType {
		return fmt.Errorf("object %s is %s, want %s", object, got, wantType)
	}
	return nil
}

// Changes returns the task-owned snapshot relative to baseline. A path that was
// dirty at baseline is excluded while unchanged; once its index or worktree
// state changes it is included whole, earlier changes and all, and reported in
// Preexisting. A path that never changed since the baseline is never included.
func (r *Repo) Changes(b *Baseline) (*Changeset, error) {
	return r.inspectIncluding(b, nil, nil, true)
}

// ChangesIncluding explicitly adopts individual files, including their preexisting
// worktree content. Paths are absolute or relative to Repo.Dir, not pathspecs;
// a directory adopts the changed files under it (see expandNamed). All other
// dirty baseline paths follow the Changes rules.
func (r *Repo) ChangesIncluding(b *Baseline, paths ...string) (*Changeset, error) {
	adopted, err := r.canonicalAdoptedPaths(paths)
	if err != nil {
		return nil, err
	}
	return r.inspectIncluding(b, adopted, nil, true)
}

// ChangesFor is ChangesIncluding narrowed by attr to one scope's work in a
// worktree shared with other sessions or agents (see Attribution).
func (r *Repo) ChangesFor(b *Baseline, attr *Attribution, paths ...string) (*Changeset, error) {
	adopted, err := r.canonicalAdoptedPaths(paths)
	if err != nil {
		return nil, err
	}
	return r.inspectIncluding(b, adopted, attr, true)
}

// InspectChanges computes the same scoped snapshot without retaining records or refs.
// The excluded count includes baseline-dirty files not adopted into this scope.
func (r *Repo) InspectChanges(b *Baseline, paths ...string) (*Changeset, int, error) {
	adopted, err := r.canonicalAdoptedPaths(paths)
	if err != nil {
		return nil, 0, err
	}
	c, err := r.inspectIncluding(b, adopted, nil, false)
	if err != nil {
		return nil, 0, err
	}
	return c, c.ExcludedDirtyPaths, nil
}

// InspectChangesFor is InspectChanges narrowed by attr.
func (r *Repo) InspectChangesFor(b *Baseline, attr *Attribution, paths ...string) (*Changeset, error) {
	adopted, err := r.canonicalAdoptedPaths(paths)
	if err != nil {
		return nil, err
	}
	return r.inspectIncluding(b, adopted, attr, false)
}

// RepoPaths maps files, absolute or relative to Repo.Dir, to the sorted,
// deduplicated repository-relative slash paths a Changeset lists.
func (r *Repo) RepoPaths(paths []string) ([]string, error) {
	return r.canonicalAdoptedPaths(paths)
}

func (r *Repo) canonicalAdoptedPaths(paths []string) ([]string, error) {
	root, err := r.run("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	var adopted []string
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.Dir, path)
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		path, err = filepath.Rel(strings.TrimSpace(root), path)
		if err != nil {
			return nil, err
		}
		path = filepath.ToSlash(path)
		if path == "." || path == ".." || strings.HasPrefix(path, "../") {
			return nil, fmt.Errorf("adopted file %q is outside repository or is not a file", path)
		}
		adopted = append(adopted, path)
	}
	sort.Strings(adopted)
	unique := adopted[:0]
	for i, path := range adopted {
		if i == 0 || path != adopted[i-1] {
			unique = append(unique, path)
		}
	}
	return unique, nil
}

func (r *Repo) inspectIncluding(b *Baseline, adopted []string, attr *Attribution, persist bool) (*Changeset, error) {
	if b == nil {
		return nil, fmt.Errorf("changeset baseline is required; capture it before task mutation")
	}
	head, err := r.head()
	if err != nil {
		return nil, fmt.Errorf("inspect changeset HEAD: %w", err)
	}
	movedFrom := ""
	if head != b.head {
		// Another session (or this one) committed. A fast-forward is absorbed by
		// treating the newly committed paths as clean baseline state. A move
		// outside the baseline's history (reset, rebase, checkout) re-anchors the
		// baseline the same way: the work is still in the worktree, so it stays
		// committable, and MovedFrom tells the caller ownership is approximate.
		// A baseline captured on an unborn branch has no history, so the first
		// commit is always forward; a HEAD unborn again (an orphan checkout)
		// never is.
		forward := unbornBase(b.head)
		if !forward && !unbornBase(head) {
			if forward, err = r.IsAncestor(b.head, head); err != nil {
				return nil, fmt.Errorf("inspect changeset HEAD history: %w", err)
			}
		}
		if !forward {
			movedFrom = b.head
		}
		if b, err = r.rebaseBaseline(b, head); err != nil {
			return nil, fmt.Errorf("rebase changeset baseline onto %s: %w", shortSHA(head), err)
		}
	}
	indexTree, err := r.writeIndexTree()
	if err != nil {
		return nil, fmt.Errorf("inspect changeset index: %w", err)
	}
	top, err := r.TopLevel()
	if err != nil {
		return nil, err
	}
	// Naming a ycc state file takes it (writeWorktreeTree's keep); a named
	// directory does not, so its expansion leaves state out.
	named := adopted
	var keep []string
	for _, path := range named {
		if info, err := os.Lstat(filepath.Join(top, filepath.FromSlash(path))); err != nil || !info.IsDir() {
			keep = append(keep, path)
		}
	}
	worktreeTree, oversized, err := r.writeWorktreeTree(head, keep...)
	if err != nil {
		return nil, fmt.Errorf("inspect changeset worktree: %w", err)
	}

	indexChanged, err := r.changedPaths(b.indexTree, indexTree)
	if err != nil {
		return nil, err
	}
	worktreeChanged, err := r.changedPaths(b.worktreeTree, worktreeTree)
	if err != nil {
		return nil, err
	}
	currentPaths, err := r.changedPaths(head, worktreeTree)
	if err != nil {
		return nil, err
	}
	stagedPaths, err := r.changedPaths(head, indexTree)
	if err != nil {
		return nil, err
	}
	adopted, emptyDirs, err := r.expandNamed(top, head, named, currentPaths)
	if err != nil {
		return nil, err
	}
	// A baseline-dirty path that changed since the baseline is included whole
	// (Preexisting) while it still differs from HEAD: once it matches HEAD
	// (another session committed it, or its earlier changes were discarded)
	// nothing of it can enter this changeset.
	changedSince := func(path string) bool {
		_, inIndex := indexChanged[path]
		_, inWorktree := worktreeChanged[path]
		if !inIndex && !inWorktree {
			return false
		}
		_, differs := currentPaths[path]
		_, staged := stagedPaths[path]
		return differs || staged
	}
	lines, err := r.lineVersions(attr, head, worktreeTree, persist, currentPaths, stagedPaths, b.dirtyPaths)
	if err != nil {
		return nil, err
	}
	bookkeepingOnly := attr != nil && attr.BookkeepingOnly
	explicit := adopted
	var preexisting, deferred, reported, unattributed, untouched []string
	isAdopted := make(map[string]bool, len(adopted))
	for _, path := range adopted {
		isAdopted[path] = true
	}
	for path := range b.dirtyPaths {
		if lines.decided[path] {
			if lines.excluded[path] && changedSince(path) {
				deferred = append(deferred, path)
			}
			continue
		}
		if bookkeepingOnly {
			continue
		}
		if isAdopted[path] {
			// Explicitly adopted whole; still disclose its earlier changes.
			if _, differs := currentPaths[path]; differs {
				reported = append(reported, path)
			}
			continue
		}
		if !changedSince(path) {
			continue
		}
		// With an Attribution, a path only another scope is writing is
		// deferred to it, and an unattributed one is left out and reported.
		// Everything else that changed — this scope's edits, shared
		// bookkeeping, unclaimed shell output or hand edits — rides along
		// whole, with the same staged-variant safety checks below.
		switch {
		case attr.untouchedBookkeeping(path):
			// Line attribution left it undecided: this scope recorded no
			// line of it, so its changes are someone else's.
			untouched = append(untouched, path)
		case !attr.leftOut(path) || attr.Bookkeeping != nil && attr.Bookkeeping(path):
			preexisting = append(preexisting, path)
		case attr.Foreign[path]:
			deferred = append(deferred, path)
		default:
			unattributed = append(unattributed, path)
		}
	}
	reported = append(reported, preexisting...)
	sort.Strings(reported)
	sort.Strings(deferred)
	adopted = nil
	for _, path := range append(append([]string(nil), explicit...), preexisting...) {
		if !lines.decided[path] && !bookkeepingOnly {
			adopted = append(adopted, path)
		}
	}
	sort.Strings(adopted)
	owned := make(map[string]bool, len(adopted)+len(lines.include))
	for _, path := range adopted {
		// Compare staged variants in each snapshot before assigning ownership;
		// committing the worktree must not silently discard a staged version.
		entries := make([]string, 5)
		for i, tree := range []string{head, b.indexTree, b.worktreeTree, indexTree, worktreeTree} {
			entry, err := r.run("--literal-pathspecs", "ls-tree", "--full-tree", "-z", tree, "--", path)
			if err != nil {
				return nil, err
			}
			if strings.HasPrefix(entry, "040000 tree ") {
				// expandNamed adopts the files under a named directory, so a
				// tree here is a file and a directory replacing each other,
				// whose staged entries and untracked contents this scope
				// cannot safely separate.
				return nil, fmt.Errorf("cannot include %s: a file and a directory replace each other there; commit that change by hand", path)
			}
			entries[i] = entry
		}
		if entries[1] != entries[0] && entries[1] != entries[2] {
			return nil, fmt.Errorf("cannot include %s: baseline index holds distinct staged content; preserve or resolve it before proceeding", path)
		}
		// An unchanged index may still name the adopted baseline document after
		// task bookkeeping edits it. That is not a separate staged variant.
		if entries[3] != entries[0] && entries[3] != entries[1] && entries[3] != entries[4] {
			return nil, fmt.Errorf("cannot include %s: current index holds distinct staged content; preserve or resolve it before proceeding", path)
		}
		owned[path] = true
	}
	var partial []string
	for path, v := range lines.include {
		// Publishing the commit resets the path's index entry; refuse to
		// discard staged state (content, mode, or a staged removal) that is
		// neither HEAD's, the worktree's, nor this version, now or at the
		// baseline.
		entry := func(tree string) (string, error) {
			out, err := r.run("--literal-pathspecs", "ls-tree", "--full-tree", tree, "--", path)
			if fields := strings.Fields(out); err == nil && len(fields) >= 3 {
				return fields[0] + " " + fields[2], nil
			}
			return "", err
		}
		var entries [6]string
		for i, tree := range []string{head, indexTree, worktreeTree, b.indexTree, b.worktreeTree} {
			if entries[i], err = entry(tree); err != nil {
				return nil, err
			}
		}
		if v.blob != "" {
			entries[5] = v.mode + " " + v.blob
		}
		if entries[3] != entries[0] && entries[3] != entries[4] {
			return nil, fmt.Errorf("cannot include %s: baseline index holds distinct staged content; preserve or resolve it before proceeding", path)
		}
		if entries[1] != entries[0] && entries[1] != entries[2] && entries[1] != entries[5] && entries[1] != entries[3] {
			return nil, fmt.Errorf("cannot include %s: current index holds distinct staged content; preserve or resolve it before proceeding", path)
		}
		owned[path] = true
		if v.partial {
			partial = append(partial, path)
		}
	}
	sort.Strings(partial)

	paths := make([]string, 0, len(currentPaths))
	excluded := 0
	for path := range b.dirtyPaths {
		if !owned[path] {
			excluded++
		}
	}
	var foreign, shared, unclaimed []string
	explicitSet := make(map[string]bool, len(explicit))
	for _, path := range explicit {
		explicitSet[path] = true
	}
	for path := range currentPaths {
		_, dirtyAtBaseline := b.dirtyPaths[path]
		if lines.decided[path] {
			if lines.excluded[path] && !dirtyAtBaseline {
				foreign = append(foreign, path)
			}
			continue
		}
		if bookkeepingOnly || dirtyAtBaseline && !owned[path] {
			continue
		}
		if !owned[path] && attr.untouchedBookkeeping(path) {
			untouched = append(untouched, path)
			continue
		}
		if !owned[path] && attr.leftOut(path) {
			if attr.Foreign[path] {
				foreign = append(foreign, path)
			} else {
				unattributed = append(unattributed, path)
			}
			continue
		}
		if attr != nil && attr.Foreign[path] {
			shared = append(shared, path)
		}
		if attr != nil && !attr.Mine[path] && !explicitSet[path] {
			unclaimed = append(unclaimed, path)
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	sort.Strings(foreign)
	sort.Strings(shared)
	sort.Strings(unclaimed)
	sort.Strings(unattributed)
	sort.Strings(untouched)
	tree, err := r.scopedTree(head, worktreeTree, paths)
	if err != nil {
		return nil, fmt.Errorf("build scoped changeset: %w", err)
	}
	if tree, err = r.overlayLineVersions(tree, lines.include); err != nil {
		return nil, fmt.Errorf("build scoped changeset: %w", err)
	}
	var lined []string
	for path := range lines.include {
		paths = append(paths, path)
		lined = append(lined, path)
	}
	sort.Strings(paths)
	sort.Strings(lined)
	diff, err := r.diffTrees(head, tree)
	if err != nil {
		return nil, fmt.Errorf("render scoped changeset: %w", err)
	}
	separatedSet, err := r.changedPaths(tree, worktreeTree)
	if err != nil {
		return nil, err
	}
	separated := make([]string, 0, len(separatedSet))
	for path := range separatedSet {
		separated = append(separated, path)
	}
	sort.Strings(separated)
	id := snapshotID(b.ID, tree, strings.Join(paths, "\x00"))
	if len(explicit) > 0 {
		id = snapshotID(id, strings.Join(explicit, "\x00"))
	}
	if persist {
		if err := r.saveChangesetRecord(changesetRecord{
			Version: changesetRecordVersion, ID: id, BaselineID: b.ID, Tree: tree,
		}); err != nil {
			return nil, fmt.Errorf("retain changeset snapshot %s: %w", id, err)
		}
	}
	return &Changeset{
		ID: id, BaselineID: b.ID, BaselineOrigin: b.Origin(), BaseCommit: head, Tree: tree, Paths: paths, Diff: diff,
		ExcludedDirtyPaths: excluded, Foreign: foreign, Shared: shared, Preexisting: reported, Deferred: deferred,
		Partial: partial, Lined: lined, Separated: separated, Unclaimed: unclaimed, Unattributed: unattributed, Untouched: untouched, MovedFrom: movedFrom, Oversized: oversized,
		EmptyDirs: emptyDirs, baseline: b, adopted: append([]string(nil), named...), attr: attr,
	}, nil
}

// expandNamed resolves the named paths against the paths changed from HEAD
// (the worktree snapshot, so ignored, oversized and ycc state files are not
// among them). A named path stands for itself and every changed path under
// it: a directory adopts its changed tracked and untracked files. A directory
// with no changed file under it adopts nothing and is returned in empty; any
// other unchanged name stays adopted, as before directories were accepted.
func (r *Repo) expandNamed(top, head string, named []string, changed map[string]struct{}) (files, empty []string, err error) {
	for _, path := range named {
		_, exact := changed[path]
		var under []string
		for c := range changed {
			if strings.HasPrefix(c, path+"/") {
				under = append(under, c)
			}
		}
		if exact || len(under) == 0 {
			if !exact {
				dir, err := r.isDir(top, head, path)
				if err != nil {
					return nil, nil, err
				}
				if dir {
					empty = append(empty, path)
					continue
				}
			}
			files = append(files, path)
		}
		files = append(files, under...)
	}
	sort.Strings(files)
	return slices.Compact(files), empty, nil
}

// isDir reports whether path is a directory in head or, absent from head, in
// the worktree under top (a symlink is a file to git).
func (r *Repo) isDir(top, head, path string) (bool, error) {
	mode, _, err := r.treeEntry(head, path)
	if err != nil {
		return false, err
	}
	if mode != "" {
		return mode == "040000", nil
	}
	info, err := os.Lstat(filepath.Join(top, filepath.FromSlash(path)))
	return err == nil && info.IsDir(), nil
}

// scopedTree is head with each of paths, leaf paths that differ between head
// and the worktree snapshot, set to its exact snapshot entry, or removed where
// the snapshot has none. Taking entries rather than re-adding the worktree
// keeps the scope to what was inspected: a pathspec naming a file that a
// directory replaced would add the whole directory, oversized untracked and
// ycc state files included.
func (r *Repo) scopedTree(head, snapshot string, paths []string) (string, error) {
	out, err := r.run("diff-tree", "-r", "-z", "--raw", "--no-commit-id", "--no-renames", head, snapshot)
	if err != nil {
		return "", fmt.Errorf("list snapshot entries: %w", err)
	}
	type entry struct{ mode, oid string }
	entries := make(map[string]entry)
	fields := strings.Split(out, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) < 5 {
			continue
		}
		entries[fields[i+1]] = entry{meta[1], meta[3]}
	}
	// Removals go first, so a file and a directory of the same name (one
	// replacing the other) never meet in the index.
	var removals, additions bytes.Buffer
	for _, path := range paths {
		e, ok := entries[path]
		if !ok {
			return "", fmt.Errorf("scoped path %s does not differ from HEAD in the snapshot", path)
		}
		if strings.Trim(e.mode, "0") == "" {
			fmt.Fprintf(&removals, "0 %s\t%s\x00", e.oid, path)
		} else {
			fmt.Fprintf(&additions, "%s %s\t%s\x00", e.mode, e.oid, path)
		}
	}
	return r.overlayTree(head, append(removals.Bytes(), additions.Bytes()...))
}

// Commit commits exactly the immutable scoped snapshot. It refuses if the
// snapshot is stale, runs the normal commit validation hooks against an isolated
// index, and refuses any hook that changes the reviewed tree. The created commit
// identity is persisted before HEAD moves, making retries idempotent. After
// success, only selected paths are advanced in the real index; unrelated state
// is preserved.
func (r *Repo) Commit(c *Changeset, message string) (string, error) {
	if c == nil || c.baseline == nil {
		return "", fmt.Errorf("explicit changeset is required; whole-tree commits are unsafe")
	}
	recovery := c.Recovery()
	head, err := r.head()
	if err != nil {
		return "", err
	}
	if head != recovery.BaseCommit {
		if _, found, err := r.loadCommitIdentity(recovery, message); err == nil && !found {
			return "", fmt.Errorf("HEAD moved from %s to %s since changeset %s was inspected; re-inspect the scoped changes and retry", shortSHA(recovery.BaseCommit), shortSHA(head), c.ID)
		}
		return r.RecoverCommit(recovery, message)
	}
	current, err := r.inspectIncluding(c.baseline, c.adopted, c.attr, true)
	if err != nil {
		return "", err
	}
	if current.ID != c.ID {
		return "", fmt.Errorf("changeset %s is stale (current snapshot is %s); inspect/review the current scoped diff before committing", c.ID, current.ID)
	}
	// Use the freshly validated representation below; exported evidence fields on
	// the caller's value are descriptive and must not influence git mutation.
	c = current
	recovery = c.Recovery()
	if strings.TrimSpace(c.Diff) == "" {
		return "", fmt.Errorf("nothing to commit in changeset %s", c.ID)
	}

	if err := validateRecovery(recovery); err != nil {
		return "", err
	}
	indexPath, err := r.indexPath()
	if err != nil {
		return "", err
	}
	identity, found, err := r.loadCommitIdentity(recovery, message)
	if err != nil {
		return "", err
	}
	if !found {
		messagePath, err := r.validateCommit(c, message, filepath.Dir(indexPath))
		if err != nil {
			return "", err
		}
		defer os.Remove(messagePath)
		commitArgs := []string{"commit-tree", c.Tree}
		if !unbornBase(c.BaseCommit) {
			commitArgs = append(commitArgs, "-p", c.BaseCommit)
		}
		sign, err := r.commitSigningEnabled()
		if err != nil {
			return "", fmt.Errorf("read commit signing policy: %w", err)
		}
		if sign {
			commitArgs = append(commitArgs, "-S")
		}
		commitArgs = append(commitArgs, "-F", messagePath)
		commit, err := r.run(commitArgs...)
		if err != nil {
			return "", fmt.Errorf("create exact changeset commit: %w", err)
		}
		identity = &commitIdentity{
			Version: commitIdentityVersion, Recovery: *recovery,
			Message: message, Commit: strings.TrimSpace(commit),
		}
		if err := r.saveCommitIdentity(identity); err != nil {
			return "", fmt.Errorf("persist created commit identity: %w", err)
		}
	}
	// Updating HEAD with the reviewed parent as the expected old value is the
	// compare-and-swap boundary. A concurrent unrelated HEAD move leaves both HEAD
	// and the user's index unchanged; an interrupted retry recognizes identity.Commit.
	if _, err := r.run("update-ref", "HEAD", identity.Commit, expectedHead(c.BaseCommit)); err != nil {
		if now, parseErr := r.head(); parseErr != nil || now != identity.Commit {
			return "", fmt.Errorf("advance HEAD for changeset %s: %w", c.ID, err)
		}
	}
	if err := r.publishPostCommitIndex(recovery); err != nil {
		return "", fmt.Errorf("commit %s succeeded but could not advance selected paths in index: %w", shortSHA(identity.Commit), err)
	}
	return shortSHA(identity.Commit), nil
}

// CommitStatus reports whether an exact commit is absent, durably created,
// installed (HEAD is it or a descendant, e.g. another session committed on top
// of it), or definitively uninstalled after HEAD diverged.
func (r *Repo) CommitStatus(recovery *CommitRecovery, message string) (CommitState, string, error) {
	identity, found, err := r.loadCommitIdentity(recovery, message)
	if err != nil {
		return CommitUncreated, "", err
	}
	head, err := r.head()
	if err != nil {
		return CommitUncreated, "", err
	}
	if !found {
		if head != recovery.BaseCommit {
			// HEAD can only be advanced to this operation's exact commit after its
			// identity is retained. With no identity, a moved HEAD therefore proves
			// this finalization was not installed and must not keep the task done.
			return CommitDiverged, "", nil
		}
		return CommitUncreated, "", nil
	}
	sha := shortSHA(identity.Commit)
	switch head {
	case recovery.BaseCommit:
		return CommitCreated, sha, nil
	case identity.Commit:
		return CommitInstalled, sha, nil
	default:
		if unbornBase(head) {
			return CommitDiverged, sha, nil
		}
		installedInHistory, ancestorErr := r.IsAncestor(identity.Commit, head)
		if ancestorErr != nil {
			return CommitCreated, sha, fmt.Errorf("inspect whether retained commit %s is installed in HEAD history: %w", sha, ancestorErr)
		}
		if installedInHistory {
			return CommitInstalled, sha, nil
		}
		return CommitDiverged, sha, nil
	}
}

// RecoverCommit recognizes the exact persisted commit created for recovery and
// finishes advancing the selected index paths. It never creates a commit and
// refuses an unrelated HEAD move. When HEAD already descends from the commit
// (newer work landed on top), only selected paths whose index entries still
// match the reviewed parent are advanced, to HEAD's versions, so neither newer
// commits nor anyone's later staging is overwritten.
func (r *Repo) RecoverCommit(recovery *CommitRecovery, message string) (string, error) {
	identity, found, err := r.loadCommitIdentity(recovery, message)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("no created commit identity for changeset %s", recoveryID(recovery))
	}
	head, err := r.head()
	if err != nil {
		return "", err
	}
	if err := validateRecovery(recovery); err != nil {
		return "", err
	}
	if len(recovery.KeepStaged) == 0 && len(identity.Recovery.KeepStaged) > 0 {
		keep := *recovery
		keep.KeepStaged = identity.Recovery.KeepStaged
		if err := validateRecovery(&keep); err != nil {
			return "", err
		}
		recovery = &keep
	}
	if head != recovery.BaseCommit && head != identity.Commit {
		installedInHistory := false
		if !unbornBase(head) {
			if installedInHistory, err = r.IsAncestor(identity.Commit, head); err != nil {
				return "", fmt.Errorf("inspect whether commit %s is in HEAD history: %w", shortSHA(identity.Commit), err)
			}
		}
		if !installedInHistory {
			return "", fmt.Errorf("changeset %s was not installed at current HEAD %s; expected reviewed parent %s or recovered commit %s", recovery.ChangesetID, shortSHA(head), shortSHA(recovery.BaseCommit), shortSHA(identity.Commit))
		}
		if err := r.publishIndex(recovery, head, recovery.BaseCommit); err != nil {
			return "", fmt.Errorf("commit %s is in HEAD history but could not advance selected paths in index: %w", shortSHA(identity.Commit), err)
		}
		return shortSHA(identity.Commit), nil
	}
	if head == recovery.BaseCommit {
		if _, err := r.run("update-ref", "HEAD", identity.Commit, expectedHead(recovery.BaseCommit)); err != nil {
			now, inspectErr := r.head()
			if inspectErr != nil || now != identity.Commit {
				return "", fmt.Errorf("advance HEAD for recovered changeset %s: %w", recovery.ChangesetID, err)
			}
		}
	}
	if err := r.publishPostCommitIndex(recovery); err != nil {
		return "", fmt.Errorf("commit %s exists but could not advance selected paths in index: %w", shortSHA(identity.Commit), err)
	}
	return shortSHA(identity.Commit), nil
}

// publishPostCommitIndex advances only the committed paths in the real index
// to the committed tree, leaving every other staged entry as it is now. It
// follows git's own locking protocol — build the new index in index.lock, then
// rename it into place — so a concurrent `git add` from another session's shell
// either waits for us or makes us wait, and is never silently overwritten by a
// stale copy.
//
// A partially committed file (KeepStaged) keeps whatever was staged in it: its
// index entry may hold another session's uncommitted lines.
func (r *Repo) publishPostCommitIndex(recovery *CommitRecovery) error {
	return r.publishIndex(recovery, recovery.Tree, "", recovery.KeepStaged...)
}

// publishIndex resets the recovery's selected index paths to source. When
// onlyUnchangedSince is set, paths whose index entry no longer matches that
// tree-ish are left alone (someone staged or published them since). Paths in
// keepStaged are left alone when their index entry differs from the
// recovery's base commit.
func (r *Repo) publishIndex(recovery *CommitRecovery, source, onlyUnchangedSince string, keepStaged ...string) error {
	if err := validateRecovery(recovery); err != nil {
		return err
	}
	indexPath, err := r.indexPath()
	if err != nil {
		return err
	}
	lockPath := indexPath + ".lock"
	var lock *os.File
	deadline := time.Now().Add(10 * time.Second)
	for {
		lock, err = os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			break
		}
		if !os.IsExist(err) || time.Now().After(deadline) {
			return fmt.Errorf("lock index: %w", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	published := false
	defer func() {
		if !published {
			os.Remove(lockPath)
		}
	}()
	if err := lock.Close(); err != nil {
		return fmt.Errorf("lock index: %w", err)
	}
	if err := copyFile(indexPath, lockPath); errors.Is(err, fs.ErrNotExist) {
		// A repository with no commit may have no index yet: start from an
		// empty one.
		if _, err := r.runEnv([]string{"GIT_INDEX_FILE=" + lockPath}, "read-tree", "--empty"); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("preserve index: %w", err)
	}
	// Build the new index in a private file seeded from the locked snapshot; git
	// would otherwise try to take <file>.lock on the lock file itself.
	dir, err := os.MkdirTemp(filepath.Dir(indexPath), "ycc-post-index-*")
	if err != nil {
		return fmt.Errorf("prepare scoped index: %w", err)
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "index")
	if err := copyFile(lockPath, work); err != nil {
		return fmt.Errorf("prepare scoped index: %w", err)
	}
	paths := recovery.Paths
	if onlyUnchangedSince != "" {
		// Compare the whole index, not just the selected paths: a staged
		// file/directory replacement can sit at an ancestor or beneath a
		// selected path, outside a scoped query.
		out, err := r.runEnv([]string{"GIT_INDEX_FILE=" + work}, "diff-index", "--cached", "--name-only", "-z", "--no-renames", onlyUnchangedSince)
		if err != nil {
			return fmt.Errorf("inspect staged paths: %w", err)
		}
		changed := map[string]bool{}
		for _, path := range strings.Split(out, "\x00") {
			if path != "" {
				changed[path] = true
			}
		}
		// A selected path is unsafe to reset when it, an entry beneath it
		// (literal pathspecs still recurse), or a parent entry changed.
		paths = nil
		for _, path := range recovery.Paths {
			unchanged := !changed[path]
			for dir := pathpkg.Dir(path); unchanged && dir != "."; dir = pathpkg.Dir(dir) {
				unchanged = !changed[dir]
			}
			for other := range changed {
				if !unchanged {
					break
				}
				unchanged = !strings.HasPrefix(other, path+"/")
			}
			if unchanged {
				paths = append(paths, path)
			}
		}
	}
	if len(keepStaged) > 0 && len(paths) > 0 {
		staged := map[string]bool{}
		// diff-index takes no pathspec file, so long lists go in chunks.
		for start := 0; start < len(keepStaged); start += 256 {
			chunk := keepStaged[start:min(start+256, len(keepStaged))]
			out, err := r.runEnv([]string{"GIT_INDEX_FILE=" + work}, append([]string{"diff-index", "--cached", "--name-only", "-z", "--no-renames", recovery.BaseCommit, "--"}, topLiteralPathspecs(chunk)...)...)
			if err != nil {
				return fmt.Errorf("inspect staged paths: %w", err)
			}
			for _, path := range strings.Split(out, "\x00") {
				if path != "" {
					staged[path] = true
				}
			}
		}
		kept := paths[:0:0]
		for _, path := range paths {
			if !staged[path] {
				kept = append(kept, path)
			}
		}
		paths = kept
	}
	if len(paths) > 0 {
		if _, err := r.runInput([]string{"GIT_INDEX_FILE=" + work}, pathspecInput(paths), "reset", "-q", "--pathspec-from-file=-", "--pathspec-file-nul", source); err != nil {
			return fmt.Errorf("prepare post-commit index: %w", err)
		}
	}
	if err := copyFile(work, lockPath); err != nil {
		return fmt.Errorf("write post-commit index: %w", err)
	}
	if err := os.Rename(lockPath, indexPath); err != nil {
		return err
	}
	published = true
	return nil
}

func validateRecovery(recovery *CommitRecovery) error {
	if recovery == nil || len(recovery.ChangesetID) != 64 {
		return fmt.Errorf("valid changeset recovery identity is required")
	}
	if _, err := hex.DecodeString(recovery.ChangesetID); err != nil {
		return fmt.Errorf("invalid changeset recovery identity: %w", err)
	}
	for name, object := range map[string]string{"base commit": recovery.BaseCommit, "tree": recovery.Tree} {
		if len(object) != 40 && len(object) != 64 {
			return fmt.Errorf("invalid recovery %s %q", name, object)
		}
		if _, err := hex.DecodeString(object); err != nil {
			return fmt.Errorf("invalid recovery %s %q", name, object)
		}
	}
	if !sort.StringsAreSorted(recovery.Paths) {
		return fmt.Errorf("recovery paths are not sorted")
	}
	for _, path := range recovery.Paths {
		clean := filepath.ToSlash(filepath.Clean(path))
		if path == "" || clean != path || filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
			return fmt.Errorf("invalid recovery path %q", path)
		}
	}
	for _, path := range recovery.KeepStaged {
		if _, found := slices.BinarySearch(recovery.Paths, path); !found {
			return fmt.Errorf("recovery keeps staged content of %q outside its paths", path)
		}
	}
	return nil
}

func recoveryID(recovery *CommitRecovery) string {
	if recovery == nil {
		return "<missing>"
	}
	return recovery.ChangesetID
}

func sameRecovery(a, b *CommitRecovery) bool {
	if a == nil || b == nil || a.ChangesetID != b.ChangesetID || a.BaseCommit != b.BaseCommit || a.Tree != b.Tree || len(a.Paths) != len(b.Paths) {
		return false
	}
	for i := range a.Paths {
		if a.Paths[i] != b.Paths[i] {
			return false
		}
	}
	return true
}

func (r *Repo) commitIdentityPath(changesetID string) (string, error) {
	if len(changesetID) != 64 {
		return "", fmt.Errorf("invalid changeset identity %q", changesetID)
	}
	if _, err := hex.DecodeString(changesetID); err != nil {
		return "", fmt.Errorf("invalid changeset identity %q", changesetID)
	}
	out, err := r.run("rev-parse", "--git-path", "ycc/commit-recovery/"+changesetID+".json")
	if err != nil {
		return "", fmt.Errorf("locate commit recovery record: %w", err)
	}
	path := strings.TrimSpace(out)
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Dir, path)
	}
	return filepath.Clean(path), nil
}

func (r *Repo) loadCommitIdentity(recovery *CommitRecovery, message string) (*commitIdentity, bool, error) {
	if err := validateRecovery(recovery); err != nil {
		return nil, false, err
	}
	path, err := r.commitIdentityPath(recovery.ChangesetID)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// The ref is written first so the commit stays reachable even if the
		// sidecar write or process is interrupted in between.
		commit, refErr := r.run("rev-parse", "--verify", "--quiet", commitRecoveryRef(recovery, message))
		if refErr != nil {
			return nil, false, nil
		}
		identity := &commitIdentity{
			Version: commitIdentityVersion, Recovery: *recovery,
			Message: message, Commit: strings.TrimSpace(commit),
		}
		if err := r.validateCommitIdentity(identity, recovery, message); err != nil {
			return nil, false, err
		}
		return identity, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read commit recovery record: %w", err)
	}
	var identity commitIdentity
	if err := json.Unmarshal(data, &identity); err != nil {
		return nil, false, fmt.Errorf("decode commit recovery record: %w", err)
	}
	if err := r.validateCommitIdentity(&identity, recovery, message); err != nil {
		return nil, false, err
	}
	return &identity, true, nil
}

func (r *Repo) validateCommitIdentity(identity *commitIdentity, recovery *CommitRecovery, message string) error {
	if identity.Version != commitIdentityVersion || identity.Message != message || !sameRecovery(&identity.Recovery, recovery) {
		return fmt.Errorf("commit recovery record for changeset %s does not match this commit request", recovery.ChangesetID)
	}
	if err := r.requireObject(identity.Commit, "commit"); err != nil {
		return fmt.Errorf("validate recovered commit: %w", err)
	}
	tree, err := r.RevParse(identity.Commit + "^{tree}")
	if err != nil || tree != recovery.Tree {
		return fmt.Errorf("recovered commit %s tree does not match reviewed tree %s", shortSHA(identity.Commit), shortSHA(recovery.Tree))
	}
	// A first commit on an unborn branch (unbornBase) is a root commit.
	want := recovery.BaseCommit
	if unbornBase(want) {
		want = ""
	}
	parents, err := r.run("rev-parse", identity.Commit+"^@")
	if err != nil || strings.TrimSpace(parents) != want {
		return fmt.Errorf("recovered commit %s parent does not match reviewed base %s", shortSHA(identity.Commit), shortSHA(recovery.BaseCommit))
	}
	return nil
}

func commitRecoveryRef(recovery *CommitRecovery, message string) string {
	return "refs/ycc/commits/" + recovery.ChangesetID + "/" + snapshotID(message)
}

func (r *Repo) saveCommitIdentity(identity *commitIdentity) error {
	return r.withSnapshotLock(func(_ string) error {
		if _, err := r.run("update-ref", commitRecoveryRef(&identity.Recovery, identity.Message), identity.Commit); err != nil {
			return fmt.Errorf("retain created commit: %w", err)
		}
		path, err := r.commitIdentityPath(identity.Recovery.ChangesetID)
		if err != nil {
			return err
		}
		data, err := json.Marshal(identity)
		if err != nil {
			return err
		}
		return writeAtomicPrivate(path, append(data, '\n'))
	})
}

func writeAtomicPrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".recovery-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// validateCommit runs the hooks that can reject or prepare a normal commit. The
// private index exposes only the reviewed tree, so hooks cannot observe or stage
// unrelated user changes. A hook may edit the commit message, but changing the
// index is refused because that content was not part of the reviewed snapshot.
func (r *Repo) validateCommit(c *Changeset, message, tempDir string) (string, error) {
	index, err := os.CreateTemp(tempDir, "ycc-hook-index-*")
	if err != nil {
		return "", fmt.Errorf("prepare commit hooks: %w", err)
	}
	indexPath := index.Name()
	if err := index.Close(); err != nil {
		os.Remove(indexPath)
		return "", fmt.Errorf("prepare commit hooks: %w", err)
	}
	// read-tree expects either a valid index or no file.
	if err := os.Remove(indexPath); err != nil {
		return "", fmt.Errorf("prepare commit hooks: %w", err)
	}
	defer os.Remove(indexPath)
	env := []string{"GIT_INDEX_FILE=" + indexPath, "GIT_EDITOR=:"}
	if _, err := r.runEnv(env, "read-tree", c.Tree); err != nil {
		return "", fmt.Errorf("prepare commit hooks: %w", err)
	}

	messageFile, err := os.CreateTemp(tempDir, "ycc-commit-message-*")
	if err != nil {
		return "", fmt.Errorf("prepare commit message: %w", err)
	}
	messagePath := messageFile.Name()
	if _, err := messageFile.WriteString(message); err != nil {
		messageFile.Close()
		os.Remove(messagePath)
		return "", fmt.Errorf("prepare commit message: %w", err)
	}
	if err := messageFile.Close(); err != nil {
		os.Remove(messagePath)
		return "", fmt.Errorf("prepare commit message: %w", err)
	}

	for _, hook := range []struct {
		name string
		args []string
	}{
		{name: "pre-commit"},
		{name: "prepare-commit-msg", args: []string{messagePath, "message"}},
		{name: "commit-msg", args: []string{messagePath}},
	} {
		if err := r.runHook(env, hook.name, hook.args...); err != nil {
			os.Remove(messagePath)
			return "", err
		}
	}
	got, err := r.runEnv(env, "write-tree")
	if err != nil {
		os.Remove(messagePath)
		return "", fmt.Errorf("verify commit hook index: %w", err)
	}
	if got = strings.TrimSpace(got); got != c.Tree {
		os.Remove(messagePath)
		return "", fmt.Errorf("commit hook changed the reviewed tree from %s to %s; refusing to commit unreviewed hook changes (adjust the hook or review a new changeset)", shortSHA(c.Tree), shortSHA(got))
	}
	return messagePath, nil
}

func (r *Repo) runHook(env []string, name string, args ...string) error {
	out, err := r.run("rev-parse", "--git-path", "hooks/"+name)
	if err != nil {
		return fmt.Errorf("locate %s hook: %w", name, err)
	}
	path := strings.TrimSpace(out)
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Dir, path)
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if os.IsNotExist(err) || (err == nil && info.Mode().Perm()&0o111 == 0) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s hook: %w", name, err)
	}
	root, err := r.run("rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("locate worktree for %s hook: %w", name, err)
	}
	cmd := exec.Command(path, args...)
	cmd.Dir = strings.TrimSpace(root)
	cmd.Env = append(credenv.Scrub(os.Environ()), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return fmt.Errorf("%s hook rejected commit: %v: %s", name, err, detail)
		}
		return fmt.Errorf("%s hook rejected commit: %v", name, err)
	}
	return nil
}

func (r *Repo) commitSigningEnabled() (bool, error) {
	out, err := r.run("config", "--bool", "--default=false", "--get", "commit.gpgSign")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "true", nil
}

func (r *Repo) writeIndexTree() (string, error) {
	indexPath, err := r.indexPath()
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "ycc-index-copy-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	copyPath := filepath.Join(dir, "index")
	// A missing index (no commit and nothing staged yet) writes the empty tree.
	if err := copyFile(indexPath, copyPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	out, err := r.runEnv([]string{"GIT_INDEX_FILE=" + copyPath}, "write-tree")
	return strings.TrimSpace(out), err
}

// maxUntrackedSnapshotBytes bounds the untracked files a whole-worktree
// snapshot hashes into the object store. Larger ones (datasets, build output
// the user forgot to ignore) are left out: hashing them blocks session start for
// minutes per GB and a persisted baseline would pin the blob forever.
var maxUntrackedSnapshotBytes int64 = 100 << 20

// MaxUntrackedSnapshotMiB reports the untracked-file snapshot limit for notices.
func MaxUntrackedSnapshotMiB() int64 { return maxUntrackedSnapshotBytes >> 20 }

// writeWorktreeTree materializes the whole visible worktree over base in a
// temporary index, minus untracked files over maxUntrackedSnapshotBytes, which
// it returns (workspace-relative) as oversized, and minus untracked ycc
// runtime state (untrackedState) other than the repository-relative paths in
// keep.
func (r *Repo) writeWorktreeTree(base string, keep ...string) (tree string, oversized []string, err error) {
	dir, err := os.MkdirTemp("", "ycc-index-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(dir)
	index := filepath.Join(dir, "index")
	env := []string{"GIT_INDEX_FILE=" + index}
	if _, err := r.runEnv(env, "read-tree", base); err != nil {
		return "", nil, err
	}
	if oversized, err = r.oversizedUntracked(env); err != nil {
		return "", nil, fmt.Errorf("list untracked files: %w", err)
	}
	state, err := r.untrackedState(env)
	if err != nil {
		return "", nil, fmt.Errorf("list untracked ycc state: %w", err)
	}
	specs := []string{"."}
	for _, path := range oversized {
		specs = append(specs, ":(literal,exclude)"+path)
	}
	for _, path := range state {
		specs = append(specs, ":(top,literal,exclude)"+path)
	}
	if _, err := r.runInput(env, []byte(strings.Join(specs, "\x00")), "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return "", nil, err
	}
	// Naming a state path (keep) is how a session takes it; ignored files
	// stay out, as everywhere else.
	var named []string
	for _, path := range keep {
		for _, excluded := range state {
			if path == excluded || strings.HasPrefix(path, excluded+"/") {
				named = append(named, path)
				break
			}
		}
	}
	if len(named) > 0 {
		out, err := r.runEnv(env, append([]string{"ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--"}, topLiteralPathspecs(named)...)...)
		if err != nil {
			return "", nil, fmt.Errorf("list named ycc state: %w", err)
		}
		if out = strings.TrimSuffix(out, "\x00"); out != "" {
			if _, err := r.runInput(env, pathspecInput(strings.Split(out, "\x00")), "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
				return "", nil, err
			}
		}
	}
	out, err := r.runEnv(env, "write-tree")
	return strings.TrimSpace(out), oversized, err
}

// IsStatePath reports whether rel, relative to the workspace root, is ycc's
// runtime state: anything under .ycc/ except the committed .ycc/config.toml.
// Untracked state stays out of changesets and shell attribution even where
// the project's .gitignore does not ignore .ycc/.
func IsStatePath(rel string) bool {
	return strings.HasPrefix(rel, ".ycc/") && rel != ".ycc/config.toml"
}

// untrackedState lists the untracked, non-ignored ycc runtime state under
// r.Dir (IsStatePath) as repository-relative paths, a wholly untracked
// directory as the directory without its trailing slash. env selects the
// snapshot's base-seeded index, as for oversizedUntracked.
func (r *Repo) untrackedState(env []string) ([]string, error) {
	prefix, err := r.runEnv(env, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	prefix = strings.TrimSpace(prefix)
	out, err := r.runEnv(env, "ls-files", "-z", "--others", "--exclude-standard", "--directory", "--no-empty-directory", "--full-name", "--", ":(literal).ycc")
	if err != nil {
		return nil, err
	}
	var state []string
	for _, entry := range strings.Split(out, "\x00") {
		rel := strings.TrimPrefix(entry, prefix)
		switch {
		case entry == "" || !strings.HasPrefix(entry, prefix):
		case rel == ".ycc/":
			// All of .ycc is untracked: list its entries so that
			// .ycc/config.toml stays in.
			entries, err := os.ReadDir(filepath.Join(r.Dir, ".ycc"))
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if IsStatePath(".ycc/" + e.Name()) {
					state = append(state, prefix+".ycc/"+e.Name())
				}
			}
		case IsStatePath(rel):
			state = append(state, strings.TrimSuffix(entry, "/"))
		}
	}
	return state, nil
}

// oversizedUntracked lists untracked, non-ignored regular files under r.Dir
// larger than maxUntrackedSnapshotBytes, relative to r.Dir. env selects the
// snapshot's base-seeded index, so "untracked" means absent from the base tree;
// files the user staged in the real index stay in the snapshot because their
// content is already in the object store.
func (r *Repo) oversizedUntracked(env []string) ([]string, error) {
	out, err := r.runEnv(env, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	var big []string
	for _, path := range strings.Split(out, "\x00") {
		// Nested repositories are listed as "dir/"; git add records them as gitlinks.
		if path == "" || strings.HasSuffix(path, "/") {
			continue
		}
		info, err := os.Lstat(filepath.Join(r.Dir, filepath.FromSlash(path)))
		if err != nil || !info.Mode().IsRegular() || info.Size() <= maxUntrackedSnapshotBytes {
			continue
		}
		big = append(big, path)
	}
	if len(big) == 0 {
		return nil, nil
	}
	staged, err := r.run(append([]string{"--literal-pathspecs", "ls-files", "-z", "--cached", "--"}, big...)...)
	if err != nil {
		return nil, err
	}
	inIndex := make(map[string]bool)
	for _, path := range strings.Split(staged, "\x00") {
		inIndex[path] = true
	}
	kept := big[:0]
	for _, path := range big {
		if !inIndex[path] {
			kept = append(kept, path)
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	sort.Strings(kept)
	return kept, nil
}

func (r *Repo) pathUnion(trees ...string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	for i := 1; i < len(trees); i++ {
		paths, err := r.changedPaths(trees[0], trees[i])
		if err != nil {
			return nil, err
		}
		for path := range paths {
			out[path] = struct{}{}
		}
	}
	return out, nil
}

func (r *Repo) changedPaths(a, b string) (map[string]struct{}, error) {
	out, err := r.run("diff-tree", "--no-commit-id", "--name-only", "-r", "-z", a, b)
	if err != nil {
		return nil, fmt.Errorf("compare snapshots: %w", err)
	}
	paths := make(map[string]struct{})
	for _, path := range strings.Split(out, "\x00") {
		if path != "" {
			paths[path] = struct{}{}
		}
	}
	return paths, nil
}

func (r *Repo) diffTrees(a, b string) (string, error) {
	return r.run("diff-tree", "--no-commit-id", "--binary", "--no-color", "-p", a, b)
}

func topLiteralPathspecs(paths []string) []string {
	out := make([]string, len(paths))
	for i, path := range paths {
		out[i] = ":(top,literal)" + path
	}
	return out
}

func (r *Repo) indexPath() (string, error) {
	out, err := r.run("rev-parse", "--git-path", "index")
	if err != nil {
		return "", fmt.Errorf("locate index: %w", err)
	}
	path := strings.TrimSpace(out)
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Dir, path)
	}
	return filepath.Clean(path), nil
}

func (r *Repo) runEnv(env []string, args ...string) (string, error) {
	return r.runWithEnv(env, args...)
}

func snapshotID(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		io.WriteString(h, part)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
