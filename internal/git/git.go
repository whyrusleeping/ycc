// Package git is a thin wrapper over the git CLI for the operations the
// coordinator needs: ensure a repo exists, capture the implementer's changes as
// a diff for review, and commit accepted work.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/whyrusleeping/ycc/internal/credenv"
)

// shaRe matches a bare hex commit sha (short or full). Show validates against it
// so a caller can never smuggle a flag (e.g. "--all") or a ref/pathspec into the
// `git show` invocation.
var shaRe = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)

// Repo is a git working tree at Dir.
type Repo struct {
	Dir string

	openBaseline    *Baseline
	openBaselineErr error
}

// Open returns a Repo for dir, initializing one (with an initial empty commit) if
// dir is not already inside a git work tree. The initial commit gives diffs and
// HEAD a stable base. Open also attempts to capture the baseline used by session
// callers before they can expose mutation tools. Existing repositories remain
// open for conversation if capture is unavailable; OpenBaselineError records why
// ownership-sensitive operations must refuse.
func Open(dir string) (*Repo, error) {
	r := &Repo{Dir: dir}
	if out, err := r.run("rev-parse", "--is-inside-work-tree"); err == nil && strings.TrimSpace(out) == "true" {
		// Snapshot inspection may be unavailable (an unborn branch is not a
		// reason: its baseline is anchored at the empty tree). Keep the
		// repository usable for conversation, but retain the failure so session
		// callers can disable review and commit rather than recapturing after
		// mutation or auto-committing the user's dirty files.
		r.openBaseline, r.openBaselineErr = r.CaptureBaseline()
		return r, nil
	}
	if _, err := r.run("init"); err != nil {
		return nil, fmt.Errorf("git init: %w", err)
	}
	// Ensure identity so commits work in fresh/CI environments.
	r.run("config", "user.email", "ycc@localhost")
	r.run("config", "user.name", "ycc")
	// Keep session state out of git unless the workspace already says otherwise.
	gitignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(gitignore); os.IsNotExist(err) {
		os.WriteFile(gitignore, []byte(".ycc/\n"), 0o644)
	}
	// Oversized untracked files stay out of the initial commit too; the
	// baseline below reports them.
	addArgs := []string{"add", "-A", "--", "."}
	if oversized, err := r.oversizedUntracked(nil); err == nil {
		for _, path := range oversized {
			addArgs = append(addArgs, ":(literal,exclude)"+path)
		}
	}
	r.run(addArgs...)
	if _, err := r.run("commit", "--allow-empty", "-m", "ycc: initialize workspace"); err != nil {
		return nil, fmt.Errorf("git initial commit: %w", err)
	}
	baseline, err := r.CaptureBaseline()
	if err != nil {
		return nil, err
	}
	r.openBaseline = baseline
	return r, nil
}

// OpenExisting returns a Repo for an existing working tree without capturing a
// new baseline. Session reopen uses it so task edits present after a restart are
// never even provisionally represented as the session's pre-task state.
func OpenExisting(dir string) (*Repo, error) {
	r := &Repo{Dir: dir}
	if out, err := r.run("rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		if err == nil {
			err = fmt.Errorf("not inside a git work tree")
		}
		return nil, fmt.Errorf("open existing git workspace: %w", err)
	}
	return r, nil
}

// OpenBaseline returns the immutable repository snapshot captured by Open.
// It is useful to wire callers that construct their dependency graph after
// opening the repository but before any task mutation.
func (r *Repo) OpenBaseline() *Baseline { return r.openBaseline }

// OpenBaselineError reports why Open could not capture a baseline for an
// existing repository. Open itself still succeeds so read-only/conversational
// use remains available; ownership-sensitive review and commit must refuse.
func (r *Repo) OpenBaselineError() error { return r.openBaselineErr }

// FinalizationPath returns the repository-private path for one task's durable
// finalization journal. The journal lives outside the committed worktree.
func (r *Repo) FinalizationPath(taskID string) (string, error) {
	if taskID == "" || strings.ContainsAny(taskID, "/\\") || taskID == "." || taskID == ".." {
		return "", fmt.Errorf("invalid task id %q for finalization journal", taskID)
	}
	out, err := r.run("rev-parse", "--git-path", "ycc/task-finalizations/"+taskID+".json")
	if err != nil {
		return "", fmt.Errorf("locate finalization journal: %w", err)
	}
	path := strings.TrimSpace(out)
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Dir, path)
	}
	return filepath.Clean(path), nil
}

// TopLevel returns the worktree's top-level directory, the root that
// repository-relative changeset paths are relative to.
func (r *Repo) TopLevel() (string, error) {
	out, err := r.run("rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// RevParse resolves a ref (branch, tag, or commit-ish) to its full commit sha.
func (r *Repo) RevParse(ref string) (string, error) {
	out, err := r.run("rev-parse", ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// WorktreeFileMatchesHEAD reports whether path is tracked at HEAD and its
// current representation (including mode) is unchanged. It is used only to
// validate an already-completed no-op; an untracked path never counts as
// committed merely because git diff omits it.
func (r *Repo) WorktreeFileMatchesHEAD(path string) (bool, error) {
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(r.Dir, path)
		if err != nil {
			return false, err
		}
	}
	path = filepath.ToSlash(filepath.Clean(path))
	if path == "." || path == ".." || strings.HasPrefix(path, "../") {
		return false, fmt.Errorf("path %q is outside repository", path)
	}
	tracked, stderr, err := r.runAllow("", "ls-tree", "--name-only", "HEAD", "--", path)
	if err != nil {
		return false, fmt.Errorf("inspect HEAD path %s: %v: %s", path, err, strings.TrimSpace(stderr))
	}
	if strings.TrimSpace(tracked) != path {
		return false, nil
	}
	_, stderr, err = r.runAllow("", "diff", "--quiet", "--no-ext-diff", "HEAD", "--", path)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("compare HEAD path %s: %v: %s", path, err, strings.TrimSpace(stderr))
}

// Show returns the full `git show` output (stat + patch) for a commit, for the
// transcript commit-diff drill-in. sha must be a bare hex commit id
// (short or full) — anything else is rejected so a flag/ref/pathspec can never be
// smuggled into the git invocation. --end-of-options additionally guards the
// positional argument.
func (r *Repo) Show(sha string) (string, error) {
	if !shaRe.MatchString(sha) {
		return "", fmt.Errorf("invalid commit sha %q", sha)
	}
	return r.run("show", "--no-color", "--stat", "--patch", "--end-of-options", sha)
}

// SyncStatus is a cheap, local snapshot of how the working tree relates to its
// upstream tracking branch. It reads only refs already present locally (it does
// NOT contact the remote — call Fetch first to refresh them), so it is safe to
// call frequently and never blocks on the network or triggers auth prompts.
type SyncStatus struct {
	Branch      string // current branch name; "" when detached HEAD
	HasUpstream bool   // whether the branch has a configured upstream
	Ahead       int    // commits on HEAD not on upstream
	Behind      int    // commits on upstream not on HEAD
	Dirty       bool   // uncommitted changes (staged, unstaged, or untracked)
}

// Status returns a cheap, local SyncStatus (see the type doc). Ahead/Behind are
// zero when there is no upstream tracking branch (HasUpstream false).
//
// It is a single `git status --porcelain=v2 --branch` process: the branch
// headers carry the branch name, upstream and ahead/behind counts, and any
// entry line means staged, unstaged, or untracked changes. The command runs
// with --no-optional-locks so this frequently polled, read-only snapshot
// never contends for index.lock with a concurrent agent commit. A missing or
// gone upstream (no `branch.ab` header) is a normal state and reports
// HasUpstream=false; git failures are swallowed into the zero value.
func (r *Repo) Status() (SyncStatus, error) {
	out, err := r.run("--no-optional-locks", "status", "--porcelain=v2", "--branch")
	if err != nil {
		return SyncStatus{}, nil
	}
	return parseStatusV2(out), nil
}

// parseStatusV2 interprets `git status --porcelain=v2 --branch` output.
func parseStatusV2(out string) SyncStatus {
	var s SyncStatus
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "# ") {
			s.Dirty = true
			continue
		}
		key, value, _ := strings.Cut(strings.TrimPrefix(line, "# "), " ")
		switch key {
		case "branch.head":
			if value != "(detached)" {
				s.Branch = value
			}
		case "branch.ab":
			// "+<ahead> -<behind>"
			var ahead, behind int
			if n, _ := fmt.Sscanf(value, "+%d -%d", &ahead, &behind); n == 2 {
				s.HasUpstream = true
				s.Ahead, s.Behind = ahead, behind
			}
		}
	}
	return s
}

// Fetch updates remote-tracking refs from the branch's upstream remote (or
// origin) WITHOUT modifying the working tree. It performs network I/O and may
// be slow or fail (offline, auth) — callers should treat failure as non-fatal
// and fall back to the last cached Status. Returns an error on failure.
// Credential prompts are disabled: Fetch runs from background pollers where an
// interactive prompt would hang the daemon or scribble over the TUI, so a
// remote needing interactive auth fails fast instead.
func (r *Repo) Fetch() error {
	cmd := exec.Command("git", "fetch", "--quiet")
	cmd.Dir = r.Dir
	cmd.Env = append(credenv.Scrub(os.Environ()), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git fetch: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (r *Repo) run(args ...string) (string, error) {
	return r.runWithEnv(nil, args...)
}

// PushUpstream pushes the current branch, and only it, to its configured
// upstream (branch.<name>.remote and .merge). The explicit refspec keeps
// push.default and remote push refspecs from widening the push. Credential
// prompts are disabled and daemon credentials scrubbed, as for Fetch. It
// returns git's summary.
func (r *Repo) PushUpstream(ctx context.Context) (string, error) {
	ref, err := r.run("symbolic-ref", "--quiet", "HEAD")
	ref = strings.TrimSpace(ref)
	if err != nil || !strings.HasPrefix(ref, "refs/heads/") {
		return "", fmt.Errorf("HEAD is not on a branch")
	}
	branch := strings.TrimPrefix(ref, "refs/heads/")
	remote, _ := r.run("config", "--get", "branch."+branch+".remote")
	merge, _ := r.run("config", "--get", "branch."+branch+".merge")
	remote, merge = strings.TrimSpace(remote), strings.TrimSpace(merge)
	switch {
	case remote == "" || merge == "":
		return "", fmt.Errorf("branch %s has no upstream", branch)
	case remote == ".":
		return "", fmt.Errorf("branch %s tracks a local branch, not a remote", branch)
	}
	cmd := exec.CommandContext(ctx, "git", "push", "--", remote, ref+":"+merge)
	cmd.Dir = r.Dir
	cmd.Env = append(credenv.Scrub(os.Environ()), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=")
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("git push: %w", ctxErr)
		}
		return "", fmt.Errorf("git push %s %s: %v: %s", remote, branch, err, text)
	}
	return text, nil
}

func (r *Repo) runWithEnv(env []string, args ...string) (string, error) {
	return r.runInput(env, nil, args...)
}

// runInput runs git with stdin (when non-nil) as its standard input.
func (r *Repo) runInput(env []string, stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(credenv.Scrub(os.Environ()), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", gitError(args, err, stderr.String())
	}
	return stdout.String(), nil
}

// Bounds on the command line and stderr a git error repeats: errors reach
// model-facing tool results, and a command over thousands of paths would
// otherwise echo every one of them.
const (
	maxErrorArgsBytes   = 1024
	maxErrorStderrBytes = 4096
)

// gitError describes a failed git command, keeping the start of its command
// line and of its stderr.
func gitError(args []string, err error, stderr string) error {
	line := strings.Join(args, " ")
	if len(line) > maxErrorArgsBytes {
		line = fmt.Sprintf("%s … (%d arguments, %d bytes)", clipUTF8(line, maxErrorArgsBytes), len(args), len(line))
	}
	stderr = strings.TrimSpace(stderr)
	if len(stderr) > maxErrorStderrBytes {
		stderr = fmt.Sprintf("%s … (%d bytes)", clipUTF8(stderr, maxErrorStderrBytes), len(stderr))
	}
	return fmt.Errorf("git %s: %v: %s", line, err, stderr)
}

// clipUTF8 returns at most limit bytes of s, cut at a rune boundary.
func clipUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// pathspecInput is paths as NUL-separated top-level literal pathspecs, for
// --pathspec-from-file=- --pathspec-file-nul: any number of paths fit, where
// the same list as arguments can exceed the system's argument size limit.
func pathspecInput(paths []string) []byte {
	return []byte(strings.Join(topLiteralPathspecs(paths), "\x00"))
}
