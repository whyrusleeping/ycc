package git

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Two scopes share one worktree: each changeset holds only its own writes plus
// unclaimed output, the other scope's commit does not invalidate the
// survivor's baseline, and both commits land on one linear history.
func TestChangesForSharedWorktree(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"x.go": "x0\n", "shared.go": "s0\n"})
	baseA, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	// A has in-progress work before B's session starts.
	writeFile(t, filepath.Join(r.Dir, "x.go"), "x-a1\n")
	baseB, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(r.Dir, "x.go"), "x-a2\n")      // A keeps editing its pre-dirty file
	writeFile(t, filepath.Join(r.Dir, "a.go"), "a\n")         // A only
	writeFile(t, filepath.Join(r.Dir, "b.go"), "b\n")         // B only
	writeFile(t, filepath.Join(r.Dir, "shared.go"), "s-ab\n") // both
	writeFile(t, filepath.Join(r.Dir, "gen.txt"), "shell\n")  // unclaimed

	attrB := &Attribution{
		Mine:    map[string]bool{"b.go": true, "shared.go": true},
		Foreign: map[string]bool{"x.go": true, "a.go": true, "shared.go": true},
	}
	cb, err := r.ChangesFor(baseB, attrB)
	if err != nil {
		t.Fatalf("B changeset refused despite foreign edits: %v", err)
	}
	if want := []string{"b.go", "gen.txt", "shared.go"}; !reflect.DeepEqual(cb.Paths, want) {
		t.Fatalf("B paths = %v, want %v", cb.Paths, want)
	}
	if !reflect.DeepEqual(cb.Foreign, []string{"a.go"}) || !reflect.DeepEqual(cb.Shared, []string{"shared.go"}) ||
		!reflect.DeepEqual(cb.Deferred, []string{"x.go"}) || len(cb.Preexisting) != 0 {
		t.Fatalf("B attribution foreign=%v shared=%v deferred=%v preexisting=%v", cb.Foreign, cb.Shared, cb.Deferred, cb.Preexisting)
	}
	// Unattributed inspection includes the changed pre-dirty file whole.
	if strict, err := r.Changes(baseB); err != nil || !reflect.DeepEqual(strict.Preexisting, []string{"x.go"}) {
		t.Fatalf("strict changeset did not include changed pre-dirty file: %+v, %v", strict, err)
	}

	// A commits first.
	attrA := &Attribution{
		Mine:    map[string]bool{"x.go": true, "a.go": true, "shared.go": true},
		Foreign: map[string]bool{"b.go": true, "shared.go": true},
	}
	ca, err := r.ChangesFor(baseA, attrA)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.go", "gen.txt", "shared.go", "x.go"}; !reflect.DeepEqual(ca.Paths, want) {
		t.Fatalf("A paths = %v, want %v", ca.Paths, want)
	}
	if _, err := r.Commit(ca, "A work"); err != nil {
		t.Fatal(err)
	}

	// B's baseline predates A's commit; it is rebased instead of going stale.
	writeFile(t, filepath.Join(r.Dir, "b.go"), "b2\n")
	cb2, err := r.ChangesFor(baseB, attrB)
	if err != nil {
		t.Fatalf("B changeset after A's commit: %v", err)
	}
	if !reflect.DeepEqual(cb2.Paths, []string{"b.go"}) || cb2.BaselineOrigin != baseB.ID || len(cb2.Deferred) != 0 {
		t.Fatalf("B after rebase paths=%v origin=%s deferred=%v", cb2.Paths, cb2.BaselineOrigin, cb2.Deferred)
	}
	if strings.Contains(cb2.Diff, "x-a2") || strings.Contains(cb2.Diff, "s-ab") {
		t.Fatalf("B diff re-attributes A's committed work:\n%s", cb2.Diff)
	}
	if _, err := r.Commit(cb2, "B work"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "status", "--porcelain"); got != "" {
		t.Fatalf("worktree not clean after both commits:\n%s", got)
	}
	if got := gitAt(t, r.Dir, "log", "--format=%s", "-3"); got != "B work\nA work\nseed" {
		t.Fatalf("history = %q", got)
	}
}

// A scope that edits a path already dirty at its baseline adopts it (the
// earlier changes ride along and are reported) instead of being refused.
func TestChangesForAdoptsOwnEditsToPreexistingPaths(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"p.go": "p0\n"})
	writeFile(t, filepath.Join(r.Dir, "p.go"), "p-before\n")
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "p.go"), "p-before\np-mine\n")
	c, err := r.ChangesFor(base, &Attribution{Mine: map[string]bool{"p.go": true}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Paths, []string{"p.go"}) || !reflect.DeepEqual(c.Preexisting, []string{"p.go"}) {
		t.Fatalf("paths=%v preexisting=%v", c.Paths, c.Preexisting)
	}
	if _, err := r.Commit(c, "adopt"); err != nil {
		t.Fatal(err)
	}
}

// A user committing only part of a baseline-dirty file (its staged hunks) must
// not turn the leftover unstaged changes into this session's work.
func TestRebaseKeepsLeftoverOfPartiallyCommittedDirtyPath(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"p.go": "one\ntwo\n"})
	writeFile(t, filepath.Join(r.Dir, "p.go"), "ONE\nTWO\n")
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "q.go"), "session work\n")
	// The user stages and commits only the first hunk from a terminal.
	writeFile(t, filepath.Join(r.Dir, "p.go"), "ONE\ntwo\n")
	gitAt(t, r.Dir, "add", "p.go")
	gitAt(t, r.Dir, "commit", "-m", "user partial")
	writeFile(t, filepath.Join(r.Dir, "p.go"), "ONE\nTWO\n")

	c, err := r.ChangesFor(base, &Attribution{Mine: map[string]bool{"q.go": true}, Foreign: map[string]bool{}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Paths, []string{"q.go"}) {
		t.Fatalf("paths = %v; the user's leftover p.go change was re-attributed", c.Paths)
	}
}

// Index entries staged by someone else while a commit's hooks run survive the
// commit's index publication.
func TestCommitPreservesIndexChangesMadeDuringHooks(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"task.txt": "old\n"})
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "task.txt"), "new\n")
	writeFile(t, filepath.Join(r.Dir, "other.txt"), "someone else's staged work\n")
	hook := filepath.Join(r.Dir, ".git", "hooks", "pre-commit")
	writeFile(t, hook, "#!/bin/sh\nunset GIT_INDEX_FILE\ngit add other.txt\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := r.ChangesFor(base, &Attribution{Mine: map[string]bool{"task.txt": true}, Foreign: map[string]bool{"other.txt": true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(c, "task"); err != nil {
		t.Fatal(err)
	}
	if staged := gitAt(t, r.Dir, "diff", "--cached", "--name-only"); staged != "other.txt" {
		t.Fatalf("staged after commit = %q; concurrent git add was lost", staged)
	}
	if got := gitAt(t, r.Dir, "show", "--name-only", "--format=", "HEAD"); got != "task.txt" {
		t.Fatalf("commit files = %q", got)
	}
}

// A baseline-dirty path changed by an unclaimed writer (e.g. this session's own
// `go mod tidy` rewriting an already-dirty go.sum) is included whole and
// reported, rather than refused or silently dropped from the commit.
func TestChangesForIncludesUnclaimedChangeToPreexistingPath(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"go.sum": "a\n"})
	writeFile(t, filepath.Join(r.Dir, "go.sum"), "a\nuser\n")
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "go.sum"), "a\nuser\ntidy\n")
	c, err := r.ChangesFor(base, &Attribution{Mine: map[string]bool{}, Foreign: map[string]bool{}})
	if err != nil || !reflect.DeepEqual(c.Paths, []string{"go.sum"}) || !reflect.DeepEqual(c.Preexisting, []string{"go.sum"}) ||
		!reflect.DeepEqual(c.Unclaimed, []string{"go.sum"}) || !strings.Contains(c.Diff, "+user") || !strings.Contains(c.Diff, "+tidy") {
		t.Fatalf("unclaimed change to a baseline-dirty path = %+v, %v", c, err)
	}
}

// Bookkeeping files that line attribution leaves undecided (no live scope's
// line change recorded: an ended session's lines, or a shell, client or hand
// edit) are not this scope's, whether dirty at the baseline and changed since
// or dirtied after it: the changeset leaves them out and lists them as
// Untouched, while this scope's own lines still commit. Naming one adopts it
// whole.
func TestChangesForLeavesUntouchedBookkeepingOut(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{
		"backlog/0001.md": "id: 1\n", "backlog/0002.md": "id: 2\n", "memory.md": "# Memory\n", "x.go": "x0\n",
	})
	writeFile(t, filepath.Join(r.Dir, "backlog/0001.md"), "id: 1\nearlier edit\n")
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	// Another (since ended) session edits the baseline-dirty task file again,
	// and memory.md; this scope edits its own task file and code.
	writeFile(t, filepath.Join(r.Dir, "backlog/0001.md"), "id: 1\nearlier edit\nended session's edit\n")
	writeFile(t, filepath.Join(r.Dir, "memory.md"), "# Memory\n- someone else's note\n")
	writeFile(t, filepath.Join(r.Dir, "backlog/0002.md"), "id: 2\nmine\n")
	writeFile(t, filepath.Join(r.Dir, "x.go"), "x1\n")
	attr := func(whole ...string) *Attribution {
		return &Attribution{
			Mine: map[string]bool{"x.go": true}, Foreign: map[string]bool{},
			Bookkeeping: func(path string) bool { return path == "memory.md" || strings.HasPrefix(path, "backlog/") },
			Lines: func(head, path string, record, claimed bool) ([]byte, bool, bool, bool, error) {
				if path == "backlog/0002.md" {
					return []byte("id: 2\nmine\n"), true, true, true, nil
				}
				return nil, false, false, false, nil
			},
			Whole: whole,
		}
	}
	c, err := r.ChangesFor(base, attr())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"backlog/0002.md", "x.go"}; !reflect.DeepEqual(c.Paths, want) {
		t.Fatalf("paths = %v, want %v", c.Paths, want)
	}
	if want := []string{"backlog/0001.md", "memory.md"}; !reflect.DeepEqual(c.Untouched, want) || len(c.Preexisting) != 0 || len(c.Unclaimed) != 0 {
		t.Fatalf("untouched=%v preexisting=%v unclaimed=%v", c.Untouched, c.Preexisting, c.Unclaimed)
	}
	// Naming one takes it whole, earlier changes and all.
	named, err := r.ChangesFor(base, attr("memory.md"), "memory.md")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"backlog/0002.md", "memory.md", "x.go"}; !reflect.DeepEqual(named.Paths, want) || !reflect.DeepEqual(named.Untouched, []string{"backlog/0001.md"}) {
		t.Fatalf("named: paths=%v untouched=%v", named.Paths, named.Untouched)
	}
	if _, err := r.Commit(c, "own work"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "status", "--porcelain"); got != "M backlog/0001.md\n M memory.md" {
		t.Fatalf("status after commit = %q", got)
	}
	if got := gitAt(t, r.Dir, "show", "--name-only", "--format=", "HEAD"); got != "backlog/0002.md\nx.go" {
		t.Fatalf("committed = %q", got)
	}
}

// Line docs (docs-layer Markdown other than bookkeeping) decided by Lines are
// committed with only this scope's lines, the rest staying in the worktree.
// One Lines leaves undecided keeps the claim rules, unlike bookkeeping's
// Untouched: this scope's shell-written doc is included whole, a doc only
// another scope wrote is left to it (Foreign, or Deferred when it was dirty
// at the baseline). Lines hears whether this scope claims a line doc.
func TestChangesForLineDocs(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const spec = "# Spec\n\n## A\n\nold a\n\n## B\n\nold b\n"
	seedTracked(t, r, map[string]string{
		"spec.md": spec, "docs/ops.md": "ops\n", "docs/notes.md": "notes\n", "docs/old.md": "old\n", "memory.md": "# Memory\n",
	})
	writeFile(t, filepath.Join(r.Dir, "docs/old.md"), "old\nearlier\n")
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	mineSpec := strings.Replace(spec, "old a", "new a", 1)
	writeFile(t, filepath.Join(r.Dir, "spec.md"), strings.Replace(mineSpec, "old b", "new b", 1))
	writeFile(t, filepath.Join(r.Dir, "docs/ops.md"), "ops\nmy shell\n")
	writeFile(t, filepath.Join(r.Dir, "docs/notes.md"), "notes\nforeign shell\n")
	writeFile(t, filepath.Join(r.Dir, "docs/old.md"), "old\nearlier\nforeign again\n")
	writeFile(t, filepath.Join(r.Dir, "memory.md"), "# Memory\n- shell note\n")
	bookkeeping := func(path string) bool { return path == "memory.md" || strings.HasPrefix(path, "backlog/") }
	claimed := map[string]bool{}
	attr := &Attribution{
		Mine:        map[string]bool{"docs/ops.md": true, "memory.md": true},
		Foreign:     map[string]bool{"docs/notes.md": true, "docs/old.md": true},
		Bookkeeping: bookkeeping,
		LineDocs:    func(path string) bool { return strings.HasSuffix(path, ".md") && !bookkeeping(path) },
		Lines: func(head, path string, record, claim bool) ([]byte, bool, bool, bool, error) {
			claimed[path] = claim
			if path == "spec.md" {
				return []byte(mineSpec), true, true, true, nil
			}
			return nil, false, false, false, nil
		},
	}
	c, err := r.ChangesFor(base, attr)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"docs/ops.md", "spec.md"}; !reflect.DeepEqual(c.Paths, want) {
		t.Fatalf("paths = %v, want %v", c.Paths, want)
	}
	if !reflect.DeepEqual(c.Partial, []string{"spec.md"}) || !reflect.DeepEqual(c.Foreign, []string{"docs/notes.md"}) ||
		!reflect.DeepEqual(c.Deferred, []string{"docs/old.md"}) || !reflect.DeepEqual(c.Untouched, []string{"memory.md"}) {
		t.Fatalf("partial=%v foreign=%v deferred=%v untouched=%v", c.Partial, c.Foreign, c.Deferred, c.Untouched)
	}
	// A claim counts for line docs only; memory.md's legacy claim does not.
	if !claimed["docs/ops.md"] || claimed["spec.md"] || claimed["memory.md"] {
		t.Fatalf("claimed passed to Lines = %v", claimed)
	}
	if _, err := r.Commit(c, "own work"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "show", "HEAD:spec.md") + "\n"; got != mineSpec {
		t.Fatalf("committed spec.md:\n%s", got)
	}
	if got := gitAt(t, r.Dir, "show", "HEAD:docs/ops.md"); got != "ops\nmy shell" {
		t.Fatalf("committed docs/ops.md = %q", got)
	}
	if got := gitAt(t, r.Dir, "status", "--porcelain"); got != "M docs/notes.md\n M docs/old.md\n M memory.md\n M spec.md" {
		t.Fatalf("status after commit = %q", got)
	}
	data, _ := os.ReadFile(filepath.Join(r.Dir, "spec.md"))
	if !strings.Contains(string(data), "new b") || !strings.Contains(string(data), "new a") {
		t.Fatalf("worktree spec.md lost a line:\n%s", data)
	}
}

// A line doc whose mode changed (chmod) is not taken as a line view, which
// would commit HEAD's mode: Lines is not asked, and the claim rules take it
// whole.
func TestLineDocWithChangedModeIsTakenWhole(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"spec.md": "# Spec\n"})
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.Dir, "spec.md")
	writeFile(t, path, "# Spec\nmine\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	asked := false
	c, err := r.ChangesFor(base, &Attribution{
		Mine: map[string]bool{"spec.md": true}, Foreign: map[string]bool{},
		LineDocs: func(path string) bool { return strings.HasSuffix(path, ".md") },
		Lines: func(head, path string, record, claimed bool) ([]byte, bool, bool, bool, error) {
			asked = true
			return []byte("# Spec\nmine\n"), true, true, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if asked || len(c.Lined) != 0 || !reflect.DeepEqual(c.Paths, []string{"spec.md"}) || !strings.Contains(c.Diff, "new mode 100755") {
		t.Fatalf("asked=%v lined=%v paths=%v\n%s", asked, c.Lined, c.Paths, c.Diff)
	}
}

// A write landing after the worktree snapshot but before the line view (here
// another session's line, written while Lines runs) still marks the version
// partial, so publishing it leaves that session's state alone.
func TestLineVersionComparesWithTheCurrentFile(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"spec.md": "# Spec\n"})
	base, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.Dir, "spec.md")
	writeFile(t, path, "# Spec\nmine\n")
	c, err := r.ChangesFor(base, &Attribution{
		Mine: map[string]bool{}, Foreign: map[string]bool{},
		LineDocs: func(path string) bool { return strings.HasSuffix(path, ".md") },
		Lines: func(head, rel string, record, claimed bool) ([]byte, bool, bool, bool, error) {
			writeFile(t, path, "# Spec\nmine\nother session\n")
			return []byte("# Spec\nmine\n"), true, true, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Partial, []string{"spec.md"}) {
		t.Fatalf("partial = %v, want spec.md", c.Partial)
	}
}
