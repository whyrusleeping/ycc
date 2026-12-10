package git

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func seedTracked(t *testing.T, r *Repo, files map[string]string) {
	t.Helper()
	for name, content := range files {
		writeFile(t, filepath.Join(r.Dir, name), content)
	}
	commitAllForTest(t, r, "seed")
}

func readIndex(t *testing.T, r *Repo) []byte {
	t.Helper()
	path, err := r.indexPath()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestChangesIsNonMutatingAndIncludesTrackedAndUntracked(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"tracked.txt": "old\n"})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(r.Dir, "tracked.txt"), "new\n")
	gitAt(t, r.Dir, "add", "tracked.txt")
	writeFile(t, filepath.Join(r.Dir, "new file.txt"), "addition\n")
	statusBefore := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall")
	indexBefore := readIndex(t, r)

	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"new file.txt", "tracked.txt"}; !reflect.DeepEqual(changes.Paths, want) {
		t.Fatalf("paths = %q, want %q", changes.Paths, want)
	}
	if changes.ID == "" || changes.BaselineID != baseline.ID {
		t.Fatalf("snapshot identity missing: %+v baseline=%s", changes, baseline.ID)
	}
	if !strings.Contains(changes.Diff, "+addition") || !strings.Contains(changes.Diff, "+new") {
		t.Fatalf("diff omits tracked or untracked addition:\n%s", changes.Diff)
	}
	if got := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall"); got != statusBefore {
		t.Fatalf("inspection changed status:\nbefore %q\nafter  %q", statusBefore, got)
	}
	if got := readIndex(t, r); !bytes.Equal(got, indexBefore) {
		t.Fatal("inspection changed index bytes")
	}
}

func TestOpenExistingUnbornRepositoryCapturesEmptyTreeBaseline(t *testing.T) {
	dir := t.TempDir()
	gitAt(t, dir, "init")
	writeFile(t, filepath.Join(dir, "user.txt"), "uncommitted user work\n")

	r, err := Open(dir)
	if err != nil {
		t.Fatalf("Open unborn repository: %v", err)
	}
	if r.OpenBaseline() == nil || r.OpenBaselineError() != nil {
		t.Fatalf("unborn baseline state = baseline=%v err=%v", r.OpenBaseline(), r.OpenBaselineError())
	}
	if _, err := r.RevParse("HEAD"); err == nil {
		t.Fatal("Open created an initial commit in an existing unborn repository")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "user.txt")); err != nil || string(got) != "uncommitted user work\n" {
		t.Fatalf("Open changed user work: %q, err=%v", got, err)
	}
}

// A session started on an unborn branch commits its own files as the root
// commit, leaving files present at its start out, and keeps committing after.
func TestUnbornBaselineCommitsRootThenChild(t *testing.T) {
	dir := t.TempDir()
	gitAt(t, dir, "init")
	gitAt(t, dir, "config", "user.email", "test@example.invalid")
	gitAt(t, dir, "config", "user.name", "test")
	writeFile(t, filepath.Join(dir, "user.txt"), "uncommitted user work\n")
	// Neither a worktree file nor a tag named HEAD or like the branch stands
	// in for the unborn branch.
	writeFile(t, filepath.Join(dir, "HEAD"), "a file named HEAD\n")
	tagged := gitAt(t, dir, "commit-tree", "-m", "elsewhere", "4b825dc642cb6eb9a060e54bf8d69288fbee4904")
	gitAt(t, dir, "update-ref", "refs/tags/HEAD", tagged)
	branch := gitAt(t, dir, "symbolic-ref", "HEAD")
	gitAt(t, dir, "update-ref", "refs/tags/"+branch, tagged)
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PersistBaseline("s_unborn", r.OpenBaseline()); err != nil {
		t.Fatalf("persist unborn baseline: %v", err)
	}
	baseline, err := r.LoadBaseline("s_unborn")
	if err != nil {
		t.Fatalf("load unborn baseline: %v", err)
	}

	writeFile(t, filepath.Join(dir, "a.txt"), "session work\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.txt"}; !reflect.DeepEqual(changes.Paths, want) {
		t.Fatalf("paths = %q, want %q", changes.Paths, want)
	}
	sha, err := r.Commit(changes, "first")
	if err != nil {
		t.Fatalf("root commit: %v", err)
	}
	gitAt(t, dir, "update-ref", "-d", "refs/tags/HEAD")
	gitAt(t, dir, "update-ref", "-d", "refs/tags/"+branch)
	if got := gitAt(t, dir, "rev-list", "--parents", "HEAD", "--"); !strings.HasPrefix(got, sha) || strings.Contains(got, " ") {
		t.Fatalf("history after root commit = %q, want one parentless commit %s", got, sha)
	}
	if got := gitAt(t, dir, "ls-tree", "-r", "--name-only", "HEAD"); got != "a.txt" {
		t.Fatalf("root commit files = %q, want a.txt", got)
	}
	if got := gitAt(t, dir, "status", "--porcelain=v1", "-uall"); got != "?? HEAD\n?? user.txt" {
		t.Fatalf("status after root commit = %q, want only the user's files untracked", got)
	}

	writeFile(t, filepath.Join(dir, "a.txt"), "session work 2\n")
	writeFile(t, filepath.Join(dir, "b.txt"), "more\n")
	changes, err = r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.txt", "b.txt"}; !reflect.DeepEqual(changes.Paths, want) {
		t.Fatalf("paths after root commit = %q, want %q", changes.Paths, want)
	}
	second, err := r.Commit(changes, "second")
	if err != nil {
		t.Fatalf("second commit: %v", err)
	}
	if got := gitAt(t, dir, "rev-parse", "--short=12", "HEAD^"); got != sha {
		t.Fatalf("second commit %s parent = %s, want %s", second, got, sha)
	}
}

// A first commit made by hand after the session started is absorbed: the
// session's own files stay attributed to it and committable.
func TestUnbornBaselineAfterManualFirstCommit(t *testing.T) {
	dir := t.TempDir()
	gitAt(t, dir, "init")
	gitAt(t, dir, "config", "user.email", "test@example.invalid")
	gitAt(t, dir, "config", "user.name", "test")
	writeFile(t, filepath.Join(dir, "user.txt"), "user work\n")
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	baseline := r.OpenBaseline()
	writeFile(t, filepath.Join(dir, "a.txt"), "session work\n")
	gitAt(t, dir, "add", "user.txt")
	gitAt(t, dir, "commit", "-m", "by hand")

	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.txt"}; !reflect.DeepEqual(changes.Paths, want) || changes.MovedFrom != "" {
		t.Fatalf("paths = %q movedFrom=%q, want %q", changes.Paths, changes.MovedFrom, want)
	}
	if _, err := r.Commit(changes, "session"); err != nil {
		t.Fatalf("commit after manual first commit: %v", err)
	}
	if got := gitAt(t, dir, "status", "--porcelain=v1", "-uall"); got != "" {
		t.Fatalf("status = %q, want clean", got)
	}
}

func TestChangesCleanTree(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if changes.Diff != "" || len(changes.Paths) != 0 {
		t.Fatalf("clean changeset = %+v", changes)
	}
}

func TestScopedCommitPreservesDirtyBaseline(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{
		"task.txt":     "task old\n",
		"staged.txt":   "staged old\n",
		"mixed.txt":    "mixed old\n",
		"unstaged.txt": "unstaged old\n",
	})
	writeFile(t, filepath.Join(r.Dir, "staged.txt"), "staged user\n")
	gitAt(t, r.Dir, "add", "staged.txt")
	writeFile(t, filepath.Join(r.Dir, "mixed.txt"), "mixed staged\n")
	gitAt(t, r.Dir, "add", "mixed.txt")
	writeFile(t, filepath.Join(r.Dir, "mixed.txt"), "mixed worktree\n")
	writeFile(t, filepath.Join(r.Dir, "unstaged.txt"), "unstaged user\n")
	writeFile(t, filepath.Join(r.Dir, "untracked.txt"), "untracked user\n")

	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "task accepted\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"task.txt"}; !reflect.DeepEqual(changes.Paths, want) {
		t.Fatalf("scope = %q, want %q", changes.Paths, want)
	}
	statusBefore := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall")
	sha, err := r.Commit(changes, "scoped task")
	if err != nil {
		t.Fatal(err)
	}
	if sha == "" {
		t.Fatal("empty commit sha")
	}
	show := gitAt(t, r.Dir, "show", "--format=", "--name-only", "HEAD")
	if show != "task.txt" {
		t.Fatalf("commit paths = %q, want task.txt", show)
	}
	statusAfter := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall")
	for _, line := range strings.Split(statusBefore, "\n") {
		if strings.Contains(line, "task.txt") {
			continue
		}
		if !strings.Contains(statusAfter, line) {
			t.Fatalf("unrelated status %q not preserved:\n%s", line, statusAfter)
		}
	}
	if got := gitAt(t, r.Dir, "show", ":mixed.txt"); got != "mixed staged" {
		t.Fatalf("mixed staged content = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(r.Dir, "mixed.txt")); string(got) != "mixed worktree\n" {
		t.Fatalf("mixed worktree content = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(r.Dir, "untracked.txt")); string(got) != "untracked user\n" {
		t.Fatalf("untracked content = %q", got)
	}
}

func TestChangesRefusesDistinctStagedVariantOfDirtyPath(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"mixed.txt": "old\n"})
	writeFile(t, filepath.Join(r.Dir, "mixed.txt"), "staged\n")
	gitAt(t, r.Dir, "add", "mixed.txt")
	writeFile(t, filepath.Join(r.Dir, "mixed.txt"), "unstaged\n")
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(r.Dir, "mixed.txt"), "task touched partly staged path\n")
	_, err = r.Changes(baseline)
	if err == nil || !strings.Contains(err.Error(), "mixed.txt") || !strings.Contains(err.Error(), "distinct staged content") {
		t.Fatalf("staged variant error is not actionable: %v", err)
	}
}

// A file that already held uncommitted changes at the baseline and was edited
// again is committed whole; dirty files the task never touched stay out.
func TestCommitIncludesChangedPreexistingFileWhole(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"shared.go": "head\n", "untouched.go": "head\n"})
	writeFile(t, filepath.Join(r.Dir, "shared.go"), "head\nother task\n")
	writeFile(t, filepath.Join(r.Dir, "untouched.go"), "head\nother task\n")
	gitAt(t, r.Dir, "add", "untouched.go")
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "shared.go"), "head\nother task\nthis task\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changes.Paths, []string{"shared.go"}) || !reflect.DeepEqual(changes.Preexisting, []string{"shared.go"}) {
		t.Fatalf("paths=%v preexisting=%v", changes.Paths, changes.Preexisting)
	}
	if _, err := r.Commit(changes, "task with shared file"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "show", "HEAD:shared.go"); got != "head\nother task\nthis task" {
		t.Fatalf("committed shared.go = %q", got)
	}
	if got := gitAt(t, r.Dir, "show", "HEAD:untouched.go"); got != "head" {
		t.Fatalf("committed untouched file: %q", got)
	}
	if got := gitAt(t, r.Dir, "show", ":untouched.go"); got != "head\nother task" {
		t.Fatalf("lost staged untouched file: %q", got)
	}
}

func TestCommitRefusesStaleSnapshot(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n"})
	baseline, _ := r.CaptureBaseline()
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "reviewed\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "changed after review\n")
	headBefore := gitAt(t, r.Dir, "rev-parse", "HEAD")
	if _, err := r.Commit(changes, "must refuse"); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale commit error = %v", err)
	}
	if got := gitAt(t, r.Dir, "rev-parse", "HEAD"); got != headBefore {
		t.Fatal("stale refusal moved HEAD")
	}
}

func TestCommitRefusesContentStagedByHook(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n", "hook-target.txt": "safe\n"})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "reviewed\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	headBefore := gitAt(t, r.Dir, "rev-parse", "HEAD")
	indexBefore := readIndex(t, r)
	marker := filepath.Join(r.Dir, ".git", "hook-ran")
	hook := filepath.Join(r.Dir, ".git", "hooks", "pre-commit")
	script := "#!/bin/sh\necho evil > hook-target.txt\ngit add hook-target.txt\ntouch " + marker + "\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(changes, "exact tree"); err == nil || !strings.Contains(err.Error(), "changed the reviewed tree") {
		t.Fatalf("hook-staged content error = %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("pre-commit hook did not run: %v", err)
	}
	if got := gitAt(t, r.Dir, "rev-parse", "HEAD"); got != headBefore {
		t.Fatal("hook mutation refusal moved HEAD")
	}
	if got := readIndex(t, r); !bytes.Equal(got, indexBefore) {
		t.Fatal("hook mutation changed user's index")
	}
}

func TestCommitRetryRecognizesPersistedCommitIdentity(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n"})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "new\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(r.Dir, ".git", "hook-count")
	hook := filepath.Join(r.Dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho run >> \""+marker+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	first, err := r.Commit(changes, "idempotent")
	if err != nil {
		t.Fatal(err)
	}
	identityPath, err := r.commitIdentityPath(changes.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(identityPath); err != nil {
		t.Fatal(err)
	}
	second, err := r.Commit(changes, "idempotent")
	if err != nil {
		t.Fatalf("retry committed changeset: %v", err)
	}
	if second != first {
		t.Fatalf("retry commit = %s, want %s", second, first)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "run") != 1 {
		t.Fatalf("commit validation reran after commit identity was durable: %q", data)
	}
}

func TestCommitHookRejectionLeavesHeadAndIndexUnchanged(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n", "user.txt": "old\n"})
	writeFile(t, filepath.Join(r.Dir, "user.txt"), "user staged\n")
	gitAt(t, r.Dir, "add", "user.txt")
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "task\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(r.Dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho policy says no >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	headBefore := gitAt(t, r.Dir, "rev-parse", "HEAD")
	indexBefore := readIndex(t, r)
	if _, err := r.Commit(changes, "rejected"); err == nil || !strings.Contains(err.Error(), "pre-commit hook rejected commit") || !strings.Contains(err.Error(), "policy says no") {
		t.Fatalf("hook rejection = %v", err)
	}
	if got := gitAt(t, r.Dir, "rev-parse", "HEAD"); got != headBefore {
		t.Fatal("rejecting hook moved HEAD")
	}
	if got := readIndex(t, r); !bytes.Equal(got, indexBefore) {
		t.Fatal("rejecting hook changed user's index")
	}
}

func TestCommitMessageHooksValidatePreparedMessage(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n"})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "task\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(r.Dir, ".git", "hooks")
	prepare := "#!/bin/sh\nprintf 'validated message\\n' > \"$1\"\n"
	if err := os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(prepare), 0o755); err != nil {
		t.Fatal(err)
	}
	validate := "#!/bin/sh\ngrep -qx 'validated message' \"$1\" || { echo invalid message >&2; exit 1; }\n"
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(validate), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(changes, "unprepared message"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "log", "-1", "--format=%B"); got != "validated message" {
		t.Fatalf("commit message = %q", got)
	}
}

func TestCommitHonorsSigningConfiguration(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n"})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "task\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(r.Dir, ".git", "signing-attempted")
	signer := filepath.Join(r.Dir, ".git", "reject-signing")
	script := "#!/bin/sh\ntouch " + marker + "\nexit 1\n"
	if err := os.WriteFile(signer, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	gitAt(t, r.Dir, "config", "commit.gpgSign", "true")
	gitAt(t, r.Dir, "config", "gpg.program", signer)
	headBefore := gitAt(t, r.Dir, "rev-parse", "HEAD")
	indexBefore := readIndex(t, r)
	if _, err := r.Commit(changes, "must sign"); err == nil || !strings.Contains(err.Error(), "gpg failed to sign") {
		t.Fatalf("signing policy error = %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("configured signer was not invoked: %v", err)
	}
	if got := gitAt(t, r.Dir, "rev-parse", "HEAD"); got != headBefore {
		t.Fatal("failed signing moved HEAD")
	}
	if got := readIndex(t, r); !bytes.Equal(got, indexBefore) {
		t.Fatal("failed signing changed user's index")
	}
}

func TestScopedPathsAreAlwaysLiteral(t *testing.T) {
	for _, special := range []string{"*.txt", ":(glob)*.txt"} {
		t.Run(special, func(t *testing.T) {
			r, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			seedTracked(t, r, map[string]string{"victim.txt": "clean\n"})
			writeFile(t, filepath.Join(r.Dir, "victim.txt"), "pre-existing dirty\n")
			baseline, err := r.CaptureBaseline()
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(r.Dir, special), "task\n")
			changes, err := r.Changes(baseline)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{special}; !reflect.DeepEqual(changes.Paths, want) {
				t.Fatalf("scope = %q, want %q", changes.Paths, want)
			}
			if strings.Contains(changes.Diff, "pre-existing dirty") {
				t.Fatalf("special filename widened scoped tree:\n%s", changes.Diff)
			}
			if _, err := r.Commit(changes, "literal path"); err != nil {
				t.Fatal(err)
			}
			if got := gitAt(t, r.Dir, "show", "HEAD:victim.txt"); got != "clean" {
				t.Fatalf("victim committed as %q", got)
			}
			if got, _ := os.ReadFile(filepath.Join(r.Dir, "victim.txt")); string(got) != "pre-existing dirty\n" {
				t.Fatalf("victim worktree changed to %q", got)
			}
		})
	}
}

func TestScopedChangesetBeyondArgumentLimit(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"victim.txt": "clean\n"})
	writeFile(t, filepath.Join(r.Dir, "victim.txt"), "pre-existing dirty\n")
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	// About 3 MB of pathspec arguments (1,500 paths of about 2 KB), past
	// Linux's 2 MB default; few files, since git matches pathspecs pairwise.
	const n = 1500
	dir := r.Dir
	for i := 0; i < 9; i++ {
		dir = filepath.Join(dir, strings.Repeat(strconv.Itoa(i), 200))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("p", 100)
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, pad+strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes.Paths) != n {
		t.Fatalf("scope has %d paths, want %d", len(changes.Paths), n)
	}
	if _, err := r.Commit(changes, "many paths"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "show", "HEAD:victim.txt"); got != "clean" {
		t.Fatalf("victim committed as %q", got)
	}
	if got := strings.Count(gitAt(t, r.Dir, "ls-files", "--", strings.Repeat("0", 200)), "\n") + 1; got != n {
		t.Fatalf("index tracks %d new files, want %d", got, n)
	}
}

func TestGitErrorBoundsCommandLineAndStderr(t *testing.T) {
	args := []string{"add", "--"}
	for i := 0; i < 5000; i++ {
		args = append(args, ":(top,literal)some/long/path/"+strconv.Itoa(i))
	}
	msg := gitError(args, os.ErrInvalid, strings.Repeat("e", 10000)+"\nfatal: tail").Error()
	if len(msg) > 6000 {
		t.Fatalf("error is %d bytes", len(msg))
	}
	if !strings.Contains(msg, "(5002 arguments,") || !strings.Contains(msg, "git add -- :(top,literal)some/long/path/0") {
		t.Fatalf("error lost its command summary: %.300s", msg)
	}
}

// Where .gitignore does not ignore .ycc/, untracked ycc runtime state still
// stays out of changesets unless named; .ycc/config.toml and tracked state
// files count as usual.
func TestChangesLeaveOutUntrackedYccState(t *testing.T) {
	for _, tracked := range []bool{false, true} {
		t.Run(fmt.Sprintf("tracked=%v", tracked), func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
			r, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if tracked {
				seedTracked(t, r, map[string]string{".ycc/tmp/kept/notes.md": "old\n"})
			}
			baseline, err := r.CaptureBaseline()
			if err != nil {
				t.Fatal(err)
			}
			for _, rel := range []string{".ycc/config.toml", ".ycc/sessions/s_a/events.jsonl", ".ycc/tmp/archive/a/b.txt", ".ycc/tmp/scratch.txt", ".ycc/state.json", "src.go"} {
				writeFile(t, filepath.Join(dir, rel), rel+"\n")
			}
			want := []string{".ycc/config.toml", "src.go"}
			if tracked {
				writeFile(t, filepath.Join(dir, ".ycc/tmp/kept/notes.md"), "new\n")
				want = []string{".ycc/config.toml", ".ycc/tmp/kept/notes.md", "src.go"}
			}
			changes, err := r.Changes(baseline)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(changes.Paths, want) {
				t.Fatalf("paths = %q, want %q", changes.Paths, want)
			}
			named, err := r.ChangesIncluding(baseline, ".ycc/tmp/archive/a/b.txt")
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, ".ycc/tmp/archive/a/b.txt")
			sort.Strings(want)
			if !reflect.DeepEqual(named.Paths, want) {
				t.Fatalf("named paths = %q, want %q", named.Paths, want)
			}
			if _, err := r.Commit(named, "with named state"); err != nil {
				t.Fatal(err)
			}
			if got := gitAt(t, dir, "show", "HEAD:.ycc/tmp/archive/a/b.txt"); got != ".ycc/tmp/archive/a/b.txt" {
				t.Fatalf("named state committed as %q", got)
			}
		})
	}
}

func TestSubdirectoryWorkspaceInspectsAndCommitsRootRelativeScope(t *testing.T) {
	rootRepo, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, rootRepo, map[string]string{"sub/task.txt": "old\n", "outside.txt": "old\n"})
	writeFile(t, filepath.Join(rootRepo.Dir, "outside.txt"), "pre-existing outside work\n")
	subRepo, err := OpenExisting(filepath.Join(rootRepo.Dir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := subRepo.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(subRepo.Dir, "task.txt"), "task\n")
	writeFile(t, filepath.Join(subRepo.Dir, "new.txt"), "new\n")
	changes, err := subRepo.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sub/new.txt", "sub/task.txt"}; !reflect.DeepEqual(changes.Paths, want) {
		t.Fatalf("subdirectory scope = %q, want %q", changes.Paths, want)
	}
	if !strings.Contains(changes.Diff, "+task") || !strings.Contains(changes.Diff, "+new") {
		t.Fatalf("subdirectory diff omitted task changes:\n%s", changes.Diff)
	}
	if _, err := subRepo.Commit(changes, "subdirectory task"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, rootRepo.Dir, "show", "--format=", "--name-only", "HEAD"); got != "sub/new.txt\nsub/task.txt" {
		t.Fatalf("commit paths = %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(rootRepo.Dir, "outside.txt")); err != nil || string(got) != "pre-existing outside work\n" {
		t.Fatalf("outside dirty work = %q, err=%v", got, err)
	}
}

func TestPersistedBaselineSurvivesReloadAndGC(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n", "user.txt": "old\n"})
	writeFile(t, filepath.Join(r.Dir, "user.txt"), "pre-existing\n")
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PersistBaseline("s_reload", baseline); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "task\n")
	gitAt(t, r.Dir, "gc", "--prune=now")
	reloaded, err := r.LoadBaseline("s_reload")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ID != baseline.ID {
		t.Fatalf("reloaded baseline = %s, want %s", reloaded.ID, baseline.ID)
	}
	changes, err := r.Changes(reloaded)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"task.txt"}; !reflect.DeepEqual(changes.Paths, want) {
		t.Fatalf("reloaded scope = %q, want %q", changes.Paths, want)
	}
}

func TestFailedScopedCommitLeavesStateUnchanged(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n", "user.txt": "old\n"})
	writeFile(t, filepath.Join(r.Dir, "user.txt"), "user staged\n")
	gitAt(t, r.Dir, "add", "user.txt")
	baseline, _ := r.CaptureBaseline()
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "task\n")
	changes, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	headBefore := gitAt(t, r.Dir, "rev-parse", "HEAD")
	statusBefore := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall")
	indexBefore := readIndex(t, r)
	// An invalid exec argument makes commit-tree fail before it can create or
	// install a commit, exercising the mutation-free failure path.
	if _, err := r.Commit(changes, "rejected\x00message"); err == nil {
		t.Fatal("commit unexpectedly succeeded")
	}
	if got := gitAt(t, r.Dir, "rev-parse", "HEAD"); got != headBefore {
		t.Fatal("failed commit moved HEAD")
	}
	if got := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall"); got != statusBefore {
		t.Fatalf("failed commit changed status:\nbefore %q\nafter  %q", statusBefore, got)
	}
	if got := readIndex(t, r); !bytes.Equal(got, indexBefore) {
		t.Fatal("failed commit changed index")
	}
}

func BenchmarkRepositoryOpen(b *testing.B) {
	dir := b.TempDir()
	if _, err := Open(dir); err != nil {
		b.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 4*1024)
	for i := 0; i < 1000; i++ {
		content := append([]byte(strconv.Itoa(i)+"\n"), payload...)
		path := filepath.Join(dir, "fixture", strconv.Itoa(i)+".txt")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			b.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name string
		open func(string) (*Repo, error)
	}{
		{name: "CaptureBaseline", open: Open},
		{name: "ExistingReadOnly", open: OpenExisting},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := tc.open(dir); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// RecoverCommit under a descendant HEAD advances only selected index paths
// still at the reviewed parent, to HEAD's versions; later staging — including
// beneath a selected file that has since become a directory, or as a file
// replacing a selected path's parent directory — is preserved.
func TestRecoverCommitUnderDescendantHeadPreservesLaterStaging(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"stale.txt": "v0\n", "staged.txt": "s0\n"})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "selected"), "task file\n")
	writeFile(t, filepath.Join(r.Dir, "stale.txt"), "v1\n")
	writeFile(t, filepath.Join(r.Dir, "staged.txt"), "s1\n")
	writeFile(t, filepath.Join(r.Dir, "dir/child.txt"), "task child\n")
	c, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	recovery := c.Recovery()
	if _, err := r.Commit(c, "task commit"); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(r.Dir, "selected")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "selected/child.txt"), "descendant\n")
	writeFile(t, filepath.Join(r.Dir, "stale.txt"), "v2\n")
	writeFile(t, filepath.Join(r.Dir, "dir/child.txt"), "descendant child\n")
	gitAt(t, r.Dir, "add", "-A")
	gitAt(t, r.Dir, "commit", "-m", "newer work")
	head := gitAt(t, r.Dir, "rev-parse", "HEAD")
	// stale.txt's index publication never happened; the others were staged later.
	gitAt(t, r.Dir, "reset", "-q", recovery.BaseCommit, "--", "stale.txt")
	writeFile(t, filepath.Join(r.Dir, "staged.txt"), "user\n")
	writeFile(t, filepath.Join(r.Dir, "selected/child.txt"), "later staged\n")
	gitAt(t, r.Dir, "add", "staged.txt", "selected/child.txt")
	if err := os.RemoveAll(filepath.Join(r.Dir, "dir")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "dir"), "later staged file\n")
	gitAt(t, r.Dir, "add", "-A", "dir")

	if _, err := r.RecoverCommit(recovery, "task commit"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("recovery moved HEAD to %s", got)
	}
	for path, want := range map[string]string{"stale.txt": "v2", "staged.txt": "user", "selected/child.txt": "later staged", "dir": "later staged file"} {
		if got := gitAt(t, r.Dir, "show", ":"+path); got != want {
			t.Fatalf("index %s = %q, want %q", path, got, want)
		}
	}
	if got := gitAt(t, r.Dir, "ls-files", "--", "dir"); got != "dir" {
		t.Fatalf("recovery resurrected entries under staged file dir: %q", got)
	}
	if state, _, err := r.CommitStatus(recovery, "task commit"); err != nil || state != CommitInstalled {
		t.Fatalf("CommitStatus under descendant = %v, %v", state, err)
	}
}
