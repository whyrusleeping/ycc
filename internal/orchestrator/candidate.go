package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	// uses counts acquisitions, so a command can tell whether another one
	// started in the tree while it ran (candidateUse.alone).
	uses uint64
}

// candidateUse is one command's use of the candidate tree.
type candidateUse struct {
	dir     string
	release func()
	// clean reports that the command starts alone in a checkout holding
	// exactly the tree plus ignored output: tracked files restored and other
	// untracked files removed. cleanErr says why not, when it is false.
	clean    bool
	cleanErr string
	owner    *candidateTree
	use      uint64
}

// alone reports whether the command started clean and no other command
// started in the tree since.
func (u *candidateUse) alone() bool {
	u.owner.mu.Lock()
	defer u.owner.mu.Unlock()
	return u.clean && u.owner.uses == u.use
}

const (
	candidateSourceDir = "src"
	candidateIndexFile = "index"
)

// acquire checks tree out in the candidate source tree and returns that
// directory with the release func ending the caller's use of it. With no
// command running, the checkout also restores tracked files an earlier
// command changed there and removes untracked files that are not ignored
// (ignored build output stays); while one runs, only the same tree can be
// shared. prefix is the repository-relative directory commands start in.
func (c *candidateTree) acquire(repo *git.Repo, workspace, prefix, tree string) (*candidateUse, error) {
	if repo == nil {
		return nil, fmt.Errorf("git repository is not available")
	}
	if tree == "" {
		return nil, fmt.Errorf("the changeset has no tree")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.users > 0 && c.tree != tree {
		return nil, fmt.Errorf("another command is still running in the candidate tree of an earlier version of this session's changes; run this one after it ends")
	}
	if c.users == 0 && c.dir != "" && !realDirectory(c.dir) {
		// A command replaced the scratch root: drop it (a symlink is removed
		// itself, never followed) and start a new one.
		_ = os.Remove(c.dir)
		c.dir, c.tree = "", ""
	}
	if c.dir == "" {
		dir, err := candidateScratch(workspace)
		if err != nil {
			return nil, fmt.Errorf("create candidate tree: %w", err)
		}
		c.dir, c.tree = dir, ""
	}
	source := filepath.Join(c.dir, candidateSourceDir)
	index := filepath.Join(c.dir, candidateIndexFile)
	use := &candidateUse{dir: source, owner: c, cleanErr: "another command was running in the candidate tree"}
	if c.users == 0 {
		c.tree = ""
		if err := resetCandidateSource(source, prefix); err != nil {
			return nil, fmt.Errorf("prepare candidate tree: %w", err)
		}
		if err := repo.CheckoutTree(tree, source, index); err != nil {
			return nil, fmt.Errorf("check out candidate tree: %w", err)
		}
		c.tree = tree
		if err := repo.CleanUntracked(source, index); err != nil {
			use.cleanErr = "untracked files could not be removed: " + err.Error()
		} else if differ, err := repo.CheckoutDifferences(source, index); err != nil {
			use.cleanErr = "the checkout could not be compared with the tree: " + err.Error()
		} else if len(differ) > 0 {
			use.cleanErr = "the checkout still differs from the tree at " + boundedPathList(differ, 512)
		} else {
			use.clean, use.cleanErr = true, ""
		}
	}
	c.users++
	c.uses++
	use.use = c.uses
	var once sync.Once
	use.release = func() { once.Do(c.release) }
	return use, nil
}

// realDirectory reports whether path is a directory itself, not a symlink.
func realDirectory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// resetCandidateSource makes the candidate source path safe for Git to check
// out into and clean, whatever an earlier command left there: anything but a
// real directory there (a symlink to elsewhere, a file) is removed without
// being followed, and so is Git metadata at its root and in each directory
// down to the commands' starting directory prefix (Git never treats a root
// .git as untracked content, so clean keeps it, and Git commands there would
// read that repository instead of the candidate).
func resetCandidateSource(source, prefix string) error {
	if info, err := os.Lstat(source); err == nil && !info.IsDir() {
		if err := os.Remove(source); err != nil {
			return err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	// Commands start in the workspace's directory under the root (prefix),
	// so Git discovery from there checks each directory on that path.
	dir := source
	for _, part := range append([]string{""}, strings.Split(strings.Trim(prefix, "/"), "/")...) {
		if part != "" {
			dir = filepath.Join(dir, filepath.FromSlash(part))
		}
		if !realDirectory(dir) {
			break // the checkout creates it
		}
		meta := filepath.Join(dir, ".git")
		if _, err := os.Lstat(meta); err == nil {
			removeScratch(meta)
			if _, err := os.Lstat(meta); err == nil {
				return fmt.Errorf("could not remove Git metadata left in the candidate tree at %s", meta)
			}
		}
	}
	return nil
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
	use, err := d.candidate.acquire(d.Repo, d.Workspace, prefix, changes.Tree)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(use.dir, filepath.FromSlash(prefix))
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
	tree := changes.Tree
	record := func(command, result string) string {
		if !use.alone() {
			reason := use.cleanErr
			if reason == "" {
				reason = "another command started in the candidate tree while it ran"
			}
			return "no verification receipt: " + reason
		}
		if len(command) > maxReceiptCommandBytes {
			return fmt.Sprintf("no verification receipt: the command is longer than %d bytes, too long for reviewers to see whole", maxReceiptCommandBytes)
		}
		receipt, err := d.recordCoordinatorReceipt(tree, prefix, command, result)
		if err != nil {
			return "no verification receipt: " + err.Error()
		}
		return fmt.Sprintf("coordinator verification receipt %s: %q %s of Git tree %s: %s; reviewers of exactly this tree receive it, "+
			"and any change to the tree voids it", receipt.ID, receipt.Command, receipt.Where(), shortTree(receipt.Tree), receipt.Result)
	}
	return &tools.CandidateRun{Dir: dir, Note: note, Release: use.release, Record: record}, nil
}

// maxCoordinatorReceipts bounds the coordinator receipts a session keeps
// (newest kept); a command longer than maxReceiptCommandBytes gets none, so
// every receipt shows its whole command.
const (
	maxCoordinatorReceipts = 64
	maxReceiptCommandBytes = 2048
)

// recordCoordinatorReceipt keeps a daemon-trusted receipt of a candidate
// command that ran alone from a clean checkout of tree, starting in the
// repository-relative directory dir (spec §7.3).
func (d *Deps) recordCoordinatorReceipt(tree, dir, command, result string) (tools.CoordinatorReceipt, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return tools.CoordinatorReceipt{}, fmt.Errorf("create receipt id: %w", err)
	}
	receipt := tools.CoordinatorReceipt{ID: "cv_" + hex.EncodeToString(token[:]), Tree: tree, Dir: dir, Command: command, Result: result}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.coordinatorReceipts = append(d.coordinatorReceipts, receipt)
	if over := len(d.coordinatorReceipts) - maxCoordinatorReceipts; over > 0 {
		d.coordinatorReceipts = append([]tools.CoordinatorReceipt(nil), d.coordinatorReceipts[over:]...)
	}
	return receipt, nil
}

// maxAttachedReceipts bounds the receipts attached to one review (newest).
const maxAttachedReceipts = 12

// coordinatorReceiptsFor returns the session's coordinator receipts bound to
// tree, the assigned review snapshot's tree: a receipt for any other tree,
// such as one from before a later edit, is never attached.
func (d *Deps) coordinatorReceiptsFor(tree string) []tools.CoordinatorReceipt {
	if tree == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []tools.CoordinatorReceipt
	for _, receipt := range d.coordinatorReceipts {
		if receipt.Tree == tree {
			out = append(out, receipt)
		}
	}
	if len(out) > maxAttachedReceipts {
		out = out[len(out)-maxAttachedReceipts:]
	}
	return out
}

// coordinatorReceiptsNote presents the receipts for the assigned tree to the
// reviewers ("" when there are none).
func coordinatorReceiptsNote(receipts []tools.CoordinatorReceipt) string {
	if len(receipts) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "DAEMON-VERIFIED COORDINATOR RECEIPTS for the assigned Git tree %s: the daemon itself ran each command, "+
		"starting alone from a clean checkout of exactly that tree (ignored build output of earlier candidate commands "+
		"may persist there) in the directory shown, and recorded its exit status:\n", receipts[0].Tree)
	for _, receipt := range receipts {
		fmt.Fprintf(&b, "- %s: %q %s → %s\n", receipt.ID, receipt.Command, receipt.Where(), receipt.Result)
	}
	b.WriteString("You may rely on a passing receipt instead of re-running the same check: cite it in submit_review as " +
		"coordinator_receipt with its receipt_id. Run source_bound=true checks for what the receipts do not cover, or " +
		"where your focus or the change's risk calls for independent execution. Verification the coordinator's handoff " +
		"claims without a receipt listed here is unverified.")
	return b.String()
}

// reviewedReceiptsNote tells the coordinator which coordinator receipts the
// reviewers were given for the trees they reviewed ("" when none).
func reviewedReceiptsNote(handles []*reviewerHandle) string {
	var ids []string
	seen := make(map[string]bool)
	for _, h := range handles {
		if h.workspace == nil {
			continue
		}
		for _, receipt := range h.workspace.CoordinatorReceipts() {
			if !seen[receipt.ID] {
				seen[receipt.ID] = true
				ids = append(ids, receipt.ID)
			}
		}
	}
	if len(ids) == 0 {
		return ""
	}
	return "\n\nDaemon-verified coordinator receipts given to the reviewers for the reviewed tree: " + strings.Join(ids, ", ")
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
