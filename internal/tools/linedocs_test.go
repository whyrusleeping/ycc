package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

const lineDocSpec = "# Spec\n\n## A\n\nold a\n\n## B\n\nold b\n"

// newLineDocTree is a committed worktree whose sessions wire the docs store's
// predicates and lock into their tool workspaces, as orchestrator does.
func newLineDocTree(t *testing.T) (root, syncDir string, ownership *workspacelease.Service, open func(scope string) claimTestSession) {
	t.Helper()
	root = t.TempDir()
	for rel, content := range map[string]string{
		"spec.md": lineDocSpec, "main.go": "package main\n", "memory.md": "# Memory\n", "backlog/0001-x.md": "---\nid: \"0001\"\n---\n",
		"run.md": "# Run\n\nstep\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o644)
		if rel == "run.md" {
			mode = 0o755 // a tracked executable doc
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-qm", "seed"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	syncDir = t.TempDir()
	ownership = workspacelease.NewService()
	store := docs.NewStore(root)
	open = func(scope string) claimTestSession {
		jr := jobs.NewRegistry()
		t.Cleanup(func() { _ = jr.KillAll() })
		reg := New()
		reg.Add(Worker(&Workspace{Root: root, Ownership: ownership, Jobs: jr,
			Emitter: event.NewEmitter(&captureRec{}, "coordinator"), MutationToken: ownership.NewScopedToken(scope, scope),
			DocsWriteLock: store.DocsWriteLock, SharedBookkeeping: store.IsBookkeeping, LineAttributed: store.IsLineAttributed})...)
		return claimTestSession{reg, jr}
	}
	return root, syncDir, ownership, open
}

func editDoc(t *testing.T, reg *Registry, path, old, new string) {
	t.Helper()
	if res := dispatch(t, reg, "Edit", fmt.Sprintf(`{"file_path":%q,"old_string":%q,"new_string":%q}`, path, old, new)); res.IsError {
		t.Fatalf("Edit %s: %s", path, res.Content)
	}
}

func lineView(t *testing.T, ownership *workspacelease.Service, root, rel, scope string) (string, bool, bool) {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	content, _, mine, ok, err := ownership.LineView(root, strings.TrimSpace(string(out)), rel, scope, workspacelease.LineViewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return string(content), mine, ok
}

// An Edit of docs-layer Markdown records the session's lines and claims
// nothing; an Edit of code still claims the path; bookkeeping is attributed
// by line as before.
func TestFileToolWritesOfDocsRecordLinesInsteadOfClaiming(t *testing.T) {
	root, _, ownership, open := newLineDocTree(t)
	a, b := open("s_a"), open("s_b")
	spec := filepath.Join(root, "spec.md")
	editDoc(t, a.reg, spec, "old a", "new a")
	editDoc(t, b.reg, spec, "old b", "new b")
	editDoc(t, a.reg, filepath.Join(root, "main.go"), "package main\n", "package main\n\nfunc main() {}\n")
	editDoc(t, a.reg, filepath.Join(root, "memory.md"), "# Memory\n", "# Memory\n- A note\n")
	for rel, want := range map[string]string{"spec.md": "", "memory.md": "", "main.go": "s_a:definite"} {
		if got := claimSummary(ownership, root, rel); got != want {
			t.Fatalf("%s claims = %q, want %q", rel, got, want)
		}
	}
	if got, mine, ok := lineView(t, ownership, root, "spec.md", "s_a"); !ok || !mine || got != strings.Replace(lineDocSpec, "old a", "new a", 1) {
		t.Fatalf("A's spec view mine=%v ok=%v:\n%s", mine, ok, got)
	}
	if got, mine, ok := lineView(t, ownership, root, "spec.md", "s_b"); !ok || !mine || got != strings.Replace(lineDocSpec, "old b", "new b", 1) {
		t.Fatalf("B's spec view mine=%v ok=%v:\n%s", mine, ok, got)
	}
	if got, mine, ok := lineView(t, ownership, root, "memory.md", "s_a"); !ok || !mine || got != "# Memory\n- A note\n" {
		t.Fatalf("A's memory view mine=%v ok=%v:\n%s", mine, ok, got)
	}
}

// Another session's recorded Edit of a doc while a shell runs is not the
// shell's write: its line record accounts for the change, so the shell
// leaves the doc unclaimed. A code file edited meanwhile stays its editor's.
func TestRecordedDocEditDuringAnotherShellIsNotClaimed(t *testing.T) {
	root, syncDir, ownership, open := newLineDocTree(t)
	a, b := open("s_a"), open("s_b")
	b.startJob(t, syncDir, "job", fmt.Sprintf("touch %[1]s/job.started; while test ! -f %[1]s/job.stop; do sleep 0.02; done", syncDir))
	editDoc(t, a.reg, filepath.Join(root, "spec.md"), "old a", "new a")
	editDoc(t, a.reg, filepath.Join(root, "main.go"), "package main\n", "package main\n\nfunc main() {}\n")
	touch(t, filepath.Join(syncDir, "job.stop"))
	b.waitJobs(t)
	for rel, want := range map[string]string{"spec.md": "", "main.go": "s_a:definite"} {
		if got := claimSummary(ownership, root, rel); got != want {
			t.Fatalf("%s claims after B's job = %q, want %q", rel, got, want)
		}
	}
	if _, mine, ok := lineView(t, ownership, root, "spec.md", "s_b"); !ok || mine {
		t.Fatalf("B's spec view mine=%v ok=%v; want A's lines left out", mine, ok)
	}
}

// A shell that really changes a doc (its content no longer what the line
// record accounts for) still claims it whole, even when another session has
// recorded lines there.
func TestShellWriteOfDocIsClaimedWhole(t *testing.T) {
	root, _, ownership, open := newLineDocTree(t)
	a, b := open("s_a"), open("s_b")
	editDoc(t, a.reg, filepath.Join(root, "spec.md"), "old a", "new a")
	if res := dispatch(t, b.reg, "Bash", `{"command":"echo shell line >> spec.md; echo shell > docs.md"}`); res.IsError {
		t.Fatalf("Bash: %s", res.Content)
	}
	for _, rel := range []string{"spec.md", "docs.md"} {
		if got := claimSummary(ownership, root, rel); got != "s_b:definite" {
			t.Fatalf("%s claims = %q, want s_b:definite", rel, got)
		}
	}
}

// A shell's write of a doc is claimed even when the record took it in as
// unattributed lines before the shell ended: through another session's
// inspection, or through another session's recorded Edit after it.
func TestShellWriteFoldedIntoTheRecordIsStillClaimed(t *testing.T) {
	for _, fold := range []string{"inspection", "edit"} {
		t.Run(fold, func(t *testing.T) {
			root, syncDir, ownership, open := newLineDocTree(t)
			a, b := open("s_a"), open("s_b")
			editDoc(t, a.reg, filepath.Join(root, "spec.md"), "old a", "new a")
			b.startJob(t, syncDir, "job", fmt.Sprintf("sed -i 's/old b/new b/' spec.md; touch %[1]s/job.started; while test ! -f %[1]s/job.stop; do sleep 0.02; done", syncDir))
			if fold == "inspection" {
				lineView(t, ownership, root, "spec.md", "s_a")
			} else {
				editDoc(t, a.reg, filepath.Join(root, "spec.md"), "## A\n", "## A (edited)\n")
			}
			touch(t, filepath.Join(syncDir, "job.stop"))
			b.waitJobs(t)
			if got := claimSummary(ownership, root, "spec.md"); got != "s_b:definite" {
				t.Fatalf("spec.md claims = %q, want s_b:definite", got)
			}
		})
	}
}

// Shell attribution never reads a doc that is not a regular file (a symlink to
// a FIFO would block it, holding the attribution and docs locks), and a mode
// change is not explained by recorded lines: both are claimed normally.
func TestShellClaimsDocsItCannotAccountFor(t *testing.T) {
	root, _, ownership, open := newLineDocTree(t)
	a, b := open("s_a"), open("s_b")
	editDoc(t, a.reg, filepath.Join(root, "spec.md"), "old a", "new a")
	done := make(chan *gollama.ToolResult, 1)
	go func() {
		done <- b.reg.Dispatch(context.Background(), gollama.ToolCall{Function: gollama.ToolCallFunction{Name: "Bash",
			Arguments: `{"command":"mkfifo pipe && ln -s pipe pipe.md && chmod +x spec.md"}`}})
	}()
	select {
	case res := <-done:
		if res.IsError {
			t.Fatalf("Bash: %s", res.Content)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shell attribution blocked on a FIFO")
	}
	for _, rel := range []string{"pipe.md", "spec.md"} {
		if got := claimSummary(ownership, root, rel); got != "s_b:definite" {
			t.Fatalf("%s claims = %q, want s_b:definite", rel, got)
		}
	}
}

// A Write that creates an empty doc has no lines to record, so it claims the
// path instead of leaving it unattributed.
func TestWriteOfANewEmptyDocIsClaimed(t *testing.T) {
	root, _, ownership, open := newLineDocTree(t)
	a := open("s_a")
	if res := dispatch(t, a.reg, "Write", fmt.Sprintf(`{"file_path":%q,"content":""}`, filepath.Join(root, "docs", "new.md"))); res.IsError {
		t.Fatalf("Write: %s", res.Content)
	}
	if got := claimSummary(ownership, root, "docs/new.md"); got != "s_a:definite" {
		t.Fatalf("docs/new.md claims = %q, want s_a:definite", got)
	}
}

// A write through a path line attribution will not read (here a symlink,
// which could as well name a FIFO) is claimed like any other write, on the
// file it changed, instead of being recorded by line.
func TestWriteThroughASymlinkedDocIsClaimed(t *testing.T) {
	root, _, ownership, open := newLineDocTree(t)
	a := open("s_a")
	if err := os.Symlink("spec.md", filepath.Join(root, "link.md")); err != nil {
		t.Fatal(err)
	}
	editDoc(t, a.reg, filepath.Join(root, "link.md"), "old a", "new a")
	if got := claimSummary(ownership, root, "spec.md"); got != "s_a:definite" {
		t.Fatalf("spec.md claims = %q, want s_a:definite", got)
	}
	if _, _, ok := lineView(t, ownership, root, "spec.md", "s_a"); ok {
		t.Fatal("the write was recorded by line")
	}
}

// A shell that changes a doc's mode claims it, even though its line record
// still accounts for the content.
func TestShellModeChangeOfARecordedDocIsClaimed(t *testing.T) {
	root, _, ownership, open := newLineDocTree(t)
	a, b := open("s_a"), open("s_b")
	editDoc(t, a.reg, filepath.Join(root, "run.md"), "step\n", "step\nA step\n")
	if res := dispatch(t, b.reg, "Bash", `{"command":"chmod -x run.md"}`); res.IsError {
		t.Fatalf("Bash: %s", res.Content)
	}
	if got := claimSummary(ownership, root, "run.md"); got != "s_b:definite" {
		t.Fatalf("run.md claims = %q, want s_b:definite", got)
	}
}

// Bookkeeping keeps its write-path behaviour: no size cap, and never a path
// claim. A line doc over the cap is claimed instead of recorded.
func TestBookkeepingWritesIgnoreTheLineDocSizeCap(t *testing.T) {
	saved := workspacelease.MaxLineFile
	workspacelease.MaxLineFile = 64
	t.Cleanup(func() { workspacelease.MaxLineFile = saved })
	root, _, ownership, open := newLineDocTree(t)
	a := open("s_a")
	long := strings.Repeat("a long memory note line\n", 8)
	editDoc(t, a.reg, filepath.Join(root, "memory.md"), "# Memory\n", "# Memory\n"+long)
	editDoc(t, a.reg, filepath.Join(root, "spec.md"), "old a", "new a\n"+long)
	if got := claimSummary(ownership, root, "memory.md"); got != "" {
		t.Fatalf("memory.md claims = %q, want none", got)
	}
	if got, mine, ok := lineView(t, ownership, root, "memory.md", "s_a"); !ok || !mine || got != "# Memory\n"+long {
		t.Fatalf("memory.md view mine=%v ok=%v:\n%s", mine, ok, got)
	}
	if got := claimSummary(ownership, root, "spec.md"); got != "s_a:definite" {
		t.Fatalf("spec.md claims = %q, want s_a:definite", got)
	}
}

// A bookkeeping write through a link inside the backlog is recorded by line at
// the link's target, unclaimed; a link to something that is not a regular
// file is refused before the write.
func TestBookkeepingWriteThroughALinkRecordsTheTarget(t *testing.T) {
	root, _, ownership, open := newLineDocTree(t)
	a := open("s_a")
	if err := os.Symlink("0001-x.md", filepath.Join(root, "backlog", "current")); err != nil {
		t.Fatal(err)
	}
	editDoc(t, a.reg, filepath.Join(root, "backlog", "current"), "id: \"0001\"\n", "id: \"0001\"\ntitle: x\n")
	for _, rel := range []string{"backlog/current", "backlog/0001-x.md"} {
		if got := claimSummary(ownership, root, rel); got != "" {
			t.Fatalf("%s claims = %q, want none", rel, got)
		}
	}
	if got, mine, ok := lineView(t, ownership, root, "backlog/0001-x.md", "s_a"); !ok || !mine || !strings.Contains(got, "title: x") {
		t.Fatalf("task view mine=%v ok=%v:\n%s", mine, ok, got)
	}
	fifo := filepath.Join(root, "backlog", "pipe")
	if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v: %s", err, out)
	}
	if err := os.Symlink("pipe", filepath.Join(root, "backlog", "piped.md")); err != nil {
		t.Fatal(err)
	}
	done := make(chan *gollama.ToolResult, 1)
	go func() {
		args := fmt.Sprintf(`{"file_path":%q,"old_string":"a","new_string":"b"}`, filepath.Join(root, "backlog", "piped.md"))
		done <- a.reg.Dispatch(context.Background(), gollama.ToolCall{Function: gollama.ToolCallFunction{Name: "Edit", Arguments: args}})
	}()
	select {
	case res := <-done:
		if !res.IsError || !strings.Contains(res.Content, "not a regular file") {
			t.Fatalf("Edit through a link to a FIFO: %s", res.Content)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Edit blocked on a FIFO")
	}
}
