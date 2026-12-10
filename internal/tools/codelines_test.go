package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

// A foreground command does not take a shared code file's change as its own
// lines while another session's background job runs, even a job that started
// after it and that the claim rules leave out of its overlap: the job may have
// written it.
func TestCodeLinesNeedAShellThatRanStrictlyAlone(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(root, "p.go"), []byte("package p\n\nvar a = 1\n\nvar b = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "p.go")
	git("commit", "-qm", "base")
	s := workspacelease.NewService()
	session := func(scope string) (*Workspace, *Registry) {
		w := &Workspace{Root: root, Ownership: s, MutationToken: s.NewScopedToken(scope, scope)}
		r := New()
		r.Add(Worker(w)...)
		return w, r
	}
	a, ra := session("s_a")
	b, rb := session("s_b")
	if res := dispatch(t, ra, "Edit", `{"file_path":"p.go","old_string":"a = 1","new_string":"a = 10"}`); res.IsError {
		t.Fatalf("A's Edit: %s", res.Content)
	}
	if res := dispatch(t, rb, "Edit", `{"file_path":"p.go","old_string":"b = 2","new_string":"b = 20"}`); res.IsError {
		t.Fatalf("B's Edit: %s", res.Content)
	}
	beforeA := a.snapshotShell("cat p.go", false)
	beforeB := b.snapshotShell("append", true)
	if !beforeA.codeStart.Tracks("p.go") {
		t.Fatal("A's shell did not track the shared file")
	}
	data, _ := os.ReadFile(filepath.Join(root, "p.go"))
	if err := os.WriteFile(filepath.Join(root, "p.go"), append(data, "var fromB = undefinedB\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	a.claimShellChanges(beforeA)
	b.claimShellChanges(beforeB)
	view, _, mine, ok, err := s.LineView(root, git("rev-parse", "HEAD"), "p.go", "s_a", workspacelease.LineViewOptions{Code: true})
	if err != nil {
		t.Fatal(err)
	}
	if ok && mine && strings.Contains(string(view), "undefinedB") {
		t.Fatalf("A's own-line version took B's background job's write:\n%s", view)
	}
}
