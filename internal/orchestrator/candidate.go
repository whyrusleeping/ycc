package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/whyrusleeping/ycc/internal/credenv"
	"github.com/whyrusleeping/ycc/internal/git"
	"github.com/whyrusleeping/ycc/internal/tools"
)

// candidateTree is a session's candidate tree (spec §7.3): a scratch checkout,
// outside the workspace, of HEAD plus only this session's changeset — the tree
// spawn_reviewers reviews. The coordinator's Bash can run commands there
// (candidate=true) and the pre-review candidate check runs there, so other
// sessions' in-progress work in the shared worktree cannot affect them. It is
// checked out again when the changeset's tree changes and removed after a
// commit, when a review ends, and at session end. It has its own private Git
// index; the repository's index, worktree and HEAD are never touched.
type candidateTree struct {
	mu    sync.Mutex
	dir   string // scratch root: the private index and the source tree
	tree  string // Git tree checked out in the source tree ("" when unknown)
	users int    // commands running in the source tree
	stale bool   // removal was requested while in use: remove at the last release
}

const (
	candidateSourceDir = "src"
	candidateIndexFile = "index"
)

// acquire checks tree out in the candidate source tree and returns that
// directory with the release func ending the caller's use of it. With no
// command running, the checkout also restores tracked files an earlier
// command changed there; while one runs, only the same tree can be shared.
func (c *candidateTree) acquire(repo *git.Repo, workspace, tree string) (string, func(), error) {
	if repo == nil {
		return "", nil, fmt.Errorf("git repository is not available")
	}
	if tree == "" {
		return "", nil, fmt.Errorf("the changeset has no tree")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.users > 0 && c.tree != tree {
		return "", nil, fmt.Errorf("another command is still running in the candidate tree of an earlier version of this session's changes; run this one after it ends")
	}
	if c.dir == "" {
		dir, err := candidateScratch(workspace)
		if err != nil {
			return "", nil, fmt.Errorf("create candidate tree: %w", err)
		}
		c.dir, c.tree = dir, ""
	}
	source := filepath.Join(c.dir, candidateSourceDir)
	if c.users == 0 {
		c.tree = ""
		if err := repo.CheckoutTree(tree, source, filepath.Join(c.dir, candidateIndexFile)); err != nil {
			return "", nil, fmt.Errorf("check out candidate tree: %w", err)
		}
		c.tree = tree
	}
	c.users++
	var once sync.Once
	return source, func() { once.Do(c.release) }, nil
}

func (c *candidateTree) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users--
	if c.users == 0 && c.stale {
		c.removeLocked()
	}
}

// remove deletes the candidate tree, or, while a command still runs in it,
// marks it for removal when the last one ends.
func (c *candidateTree) remove() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dir == "" {
		return
	}
	if c.users > 0 {
		c.stale = true
		return
	}
	c.removeLocked()
}

func (c *candidateTree) removeLocked() {
	dir := c.dir
	c.dir, c.tree, c.stale = "", "", false
	removeScratch(dir)
}

// removeScratch deletes a candidate scratch directory. A command may have left
// directories without write or search permission; they are restored first
// (without following symlinks) so the whole tree can be removed.
func removeScratch(dir string) {
	if dir == "" {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

// candidateScratch creates a private directory for a candidate tree outside
// workspace, so commands there find no enclosing Git repository.
func candidateScratch(workspace string) (string, error) {
	bases := []string{os.TempDir(), "/var/tmp"}
	if cache, err := os.UserCacheDir(); err == nil {
		bases = append(bases, cache)
	}
	var lastErr error
	for _, base := range bases {
		if base == "" || pathWithin(base, workspace) || pathWithin(workspace, base) {
			continue
		}
		dir, err := os.MkdirTemp(base, "ycc-candidate-")
		if err != nil {
			lastErr = err
			continue
		}
		return dir, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no temporary directory outside the workspace")
	}
	return "", lastErr
}

// pathWithin reports whether path is root or inside it, after resolving
// symlinks where possible.
func pathWithin(path, root string) bool {
	resolve := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		return filepath.Clean(p)
	}
	rel, err := filepath.Rel(resolve(root), resolve(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// RemoveCandidate removes the session's candidate tree (session end).
func (d *Deps) RemoveCandidate() {
	d.candidate.remove()
}

// candidateRun is the coordinator workspace's tools.Workspace.Candidate: it
// checks out the tree spawn_reviewers would review now (the focused task's
// changeset with paths, or the current review paths when none are named).
func (d *Deps) candidateRun(ctx context.Context, paths []string, named bool) (*tools.CandidateRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if named {
		paths = normalizePaths(paths)
	} else {
		paths = d.currentReviewPaths()
	}
	d.mu.Lock()
	focus := d.focus
	d.mu.Unlock()
	var changes *git.Changeset
	var err error
	if focus != "" {
		changes, err = d.changeset(focus, paths...)
	} else {
		changes, err = d.sessionChangeset(paths...)
	}
	if err != nil {
		return nil, err
	}
	prefix, err := d.Repo.Prefix()
	if err != nil {
		return nil, err
	}
	root, release, err := d.candidate.acquire(d.Repo, d.Workspace, changes.Tree)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, filepath.FromSlash(prefix))
	note := fmt.Sprintf("candidate tree %s: HEAD %s plus this session's %d changed paths, at %s", shortTree(changes.Tree),
		shortTree(changes.BaseCommit), len(changes.Paths), dir)
	partial := make(map[string]bool, len(changes.Partial))
	for _, path := range changes.Partial {
		partial[path] = true
	}
	var leftOut []string
	for _, path := range changes.Separated {
		if !partial[path] {
			leftOut = append(leftOut, path)
		}
	}
	if len(changes.Partial) > 0 {
		note += fmt.Sprintf("; line versions (other sessions' lines left out): %s", boundedPathList(changes.Partial, 1024))
	}
	if len(leftOut) > 0 {
		note += fmt.Sprintf("; worktree changes left out: %s", boundedPathList(leftOut, 1024))
	}
	if len(changes.Unattributed) > 0 {
		note += fmt.Sprintf("; of those, unattributed (name them in candidate_paths if yours): %s", boundedPathList(changes.Unattributed, 1024))
	}
	return &tools.CandidateRun{Dir: dir, Note: note, Release: release}, nil
}

func shortTree(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// candidateCheckTimeout bounds the pre-review candidate check.
const candidateCheckTimeout = 10 * time.Minute

// defaultCandidateCheck is the candidate check of a Go module when the project
// configures none: it type-checks every package, tests included.
const defaultCandidateCheck = "go vet ./..."

// candidateCheck runs before reviewers start (spawn_reviewers, re_review).
// When the snapshot is separated from the shared worktree (it takes line
// versions of shared code files or leaves other code changes out), it runs the
// project's candidate check ([review] candidate_check, else `go vet ./...` for
// a Go module) in a fresh private checkout of exactly that snapshot's tree,
// removed afterwards. A failure, or a Git lookup or checkout that fails,
// refuses the review, naming the files, unless the coordinator asks again for
// the same snapshot; note is evidence for the reviewers ("" when nothing ran).
func (d *Deps) candidateCheck(ctx context.Context, tool string, built reviewDiffBuild) (refusal, note string) {
	if d.Repo == nil || built.Tree == "" || len(built.Partial)+len(built.LeftOut) == 0 {
		return "", ""
	}
	// A failed lookup is not evidence that no check applies: it takes the
	// failure path below, like a checkout that cannot be prepared.
	prefix, prepErr := d.Repo.Prefix()
	command := ""
	if d.Docs != nil {
		command = d.Docs.CandidateCheck()
	}
	if command == "" {
		if prepErr == nil {
			var goModule bool
			if goModule, prepErr = d.Repo.TreeHasFile(built.Tree, prefix+"go.mod"); prepErr == nil && !goModule {
				return "", ""
			}
		}
		command = defaultCandidateCheck
	}
	files := candidateFilesNote(built)
	output, runErr := func() (string, error) {
		if prepErr != nil {
			return "", fmt.Errorf("prepare candidate check: %w", prepErr)
		}
		scratch, err := candidateScratch(d.Workspace)
		if err != nil {
			return "", fmt.Errorf("prepare candidate checkout: %w", err)
		}
		defer removeScratch(scratch)
		source := filepath.Join(scratch, candidateSourceDir)
		if err := d.Repo.CheckoutTree(built.Tree, source, filepath.Join(scratch, candidateIndexFile)); err != nil {
			return "", fmt.Errorf("prepare candidate checkout: %w", err)
		}
		return runCandidateCheck(ctx, filepath.Join(source, filepath.FromSlash(prefix)), command, d.Env)
	}()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Sprintf("%s: reviewers were not started: the candidate check was interrupted: %v", tool, ctxErr), ""
	}
	if runErr == nil {
		return "", fmt.Sprintf("Candidate build check passed: the daemon ran `%s` in a fresh checkout of HEAD plus only this "+
			"session's changes (tree %s), separated from other work in the worktree.%s", command, shortTree(built.Tree), files)
	}
	report := fmt.Sprintf("`%s` failed (%v) in a fresh checkout of HEAD plus only this session's changes (tree %s), "+
		"separated from other work in the worktree.%s", command, runErr, shortTree(built.Tree), files)
	if output != "" {
		report += "\nOutput (tail):\n" + output
	}
	d.mu.Lock()
	repeated := d.candidateFailed == built.Tree
	d.candidateFailed = built.Tree
	d.mu.Unlock()
	if repeated {
		return "", "Candidate build check FAILED, and the coordinator asked for review of this snapshot anyway: " + report
	}
	return fmt.Sprintf("%s: reviewers were not started: the candidate check failed: %s\n"+
		"Fix this session's version (Bash with candidate=true reproduces it with the paths just given), or, "+
		"if the failure is not this session's to fix, call %s again with the same changes and paths to review anyway.",
		tool, report, tool), ""
}

// candidateFilesNote names the files whose candidate version differs from
// the shared worktree.
func candidateFilesNote(built reviewDiffBuild) string {
	var b strings.Builder
	if len(built.Partial) > 0 {
		fmt.Fprintf(&b, "\nLine versions of shared files (other sessions' lines left out): %s", boundedPathList(built.Partial, 2048))
	}
	if len(built.LeftOut) > 0 {
		fmt.Fprintf(&b, "\nWorktree changes left out: %s", boundedPathList(built.LeftOut, 2048))
	}
	return b.String()
}

// maxCandidateCheckOutput bounds the output tail a candidate check reports.
const maxCandidateCheckOutput = 4096

func runCandidateCheck(ctx context.Context, dir, command string, env []string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, candidateCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(credenv.Scrub(os.Environ()), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	out := &tailBuffer{max: maxCandidateCheckOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("timed out after %s", candidateCheckTimeout)
	}
	return strings.ToValidUTF8(out.String(), "�"), err
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu        sync.Mutex
	max       int
	buf       []byte
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.truncated = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.truncated {
		return "…" + string(t.buf)
	}
	return string(t.buf)
}

// withCandidateCheckNote puts the candidate check's note ahead of the
// coordinator's handoff, so bounding the handoff trims the narrative first.
func withCandidateCheckNote(note, handoff string) string {
	if note == "" {
		return handoff
	}
	if handoff = strings.TrimSpace(handoff); handoff == "" {
		return note
	}
	return note + "\n\n" + handoff
}

// candidateCheckResultNote reports the candidate check in a review result.
func candidateCheckResultNote(note string) string {
	if note == "" {
		return ""
	}
	return "\n\n" + note
}
