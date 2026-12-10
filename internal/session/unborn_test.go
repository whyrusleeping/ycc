package session

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/orchestrator"
)

// A session started in a repository with no commit captures its baseline at
// the empty tree, so its commit tool makes the root commit of its own files
// and leaves files present at its start alone.
func TestChatStartsInUnbornRepositoryAndCommitsRoot(t *testing.T) {
	ws := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init")
	git("config", "user.email", "test@example.invalid")
	git("config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(ws, "user.txt"), []byte("uncommitted user work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A tag named HEAD holding memory.md must not stand in for the unborn
	// branch when the session's lines in memory.md are recorded.
	const memory = "# Memory\n\n- a note\n"
	if err := os.WriteFile(filepath.Join(ws, "memory.md"), []byte(memory), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "memory.md")
	git("tag", "HEAD", git("commit-tree", git("write-tree"), "-m", "unrelated"))
	git("read-tree", "--empty")
	if err := os.Remove(filepath.Join(ws, "memory.md")); err != nil {
		t.Fatal(err)
	}

	m := NewManager(testRegistry(), t.TempDir())
	defer m.ReclaimAll()
	s, err := m.Start(Config{Workspace: ws, Mode: "chat", Prompt: "hello"})
	if err != nil {
		t.Fatalf("chat Start in unborn repository: %v", err)
	}
	defer s.Stop()
	if s.deps.Baseline == nil || s.deps.BaselineErr != nil {
		t.Fatalf("baseline state = baseline=%v err=%v", s.deps.Baseline, s.deps.BaselineErr)
	}

	reg, _ := orchestrator.BuildMode("chat", s.deps, false)
	dispatch := func(name, args string) *gollama.ToolResult {
		t.Helper()
		return reg.Dispatch(context.Background(), gollama.ToolCall{
			ID: "test", Type: "function",
			Function: gollama.ToolCallFunction{Name: name, Arguments: args},
		})
	}
	if res := dispatch("Write", `{"file_path":"a.txt","content":"session work\n"}`); res.IsError {
		t.Fatalf("Write: %s", res.Content)
	}
	if res := dispatch("Write", `{"file_path":"memory.md","content":"# Memory\n\n- a note\n"}`); res.IsError {
		t.Fatalf("Write memory.md: %s", res.Content)
	}
	// A backlog task file is line-attributed, viewed at the unborn HEAD.
	if res := dispatch("create_task", `{"title":"first task","status":"proposed"}`); res.IsError {
		t.Fatalf("create_task: %s", res.Content)
	}
	if res := dispatch("commit", `{"message":"first"}`); res.IsError {
		t.Fatalf("commit in unborn repository: %s", res.Content)
	}
	git("tag", "-d", "HEAD")
	if got := git("rev-list", "--parents", "HEAD"); strings.Contains(got, " ") || strings.Contains(got, "\n") {
		t.Fatalf("history = %q, want one root commit", got)
	}
	if got := git("ls-tree", "-r", "--name-only", "HEAD"); !strings.HasPrefix(got, "a.txt\nbacklog/0001-") || !strings.HasSuffix(got, ".md\nmemory.md") || strings.Count(got, "\n") != 2 {
		t.Fatalf("committed files = %q, want a.txt, the new task and memory.md", got)
	}
	if got := git("status", "--porcelain=v1", "-uall", "--", ".", ":!.ycc"); got != "?? user.txt" {
		t.Fatalf("status = %q, want only the user's file left untracked", got)
	}
}
