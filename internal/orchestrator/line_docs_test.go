package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/git"
	"github.com/whyrusleeping/ycc/internal/tools"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

const lineDocSpec = "# Spec\n\n## A\n\nold a\n\n## B\n\nold b\n"

// lineDocTree is a committed worktree holding spec.md (lineDocSpec unless
// files gives it) and files.
func lineDocTree(t *testing.T, files ...map[string]string) string {
	t.Helper()
	ws := t.TempDir()
	if _, err := git.Open(ws); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{"spec.md": lineDocSpec}
	for _, set := range files {
		for rel, content := range set {
			all[rel] = content
		}
	}
	for rel, content := range all {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(ws, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, ws, "add", "-A")
	gitRun(t, ws, "commit", "-m", "seed")
	return ws
}

// workerRegistry is the tool registry of d's implementer (Edit, Bash, ...).
func workerRegistry(d *Deps) *tools.Registry {
	reg := tools.New()
	reg.Add(tools.Worker(d.implementerWorkspace(d.CoordinatorToken))...)
	return reg
}

func callTool(t *testing.T, reg *tools.Registry, name string, args map[string]any) *gollama.ToolResult {
	t.Helper()
	data, _ := json.Marshal(args)
	return reg.Dispatch(context.Background(), gollama.ToolCall{Function: gollama.ToolCallFunction{Name: name, Arguments: string(data)}})
}

func editSpec(t *testing.T, reg *tools.Registry, ws, old, new string) {
	t.Helper()
	editLineDoc(t, reg, filepath.Join(ws, "spec.md"), old, new)
}

func editLineDoc(t *testing.T, reg *tools.Registry, path, old, new string) {
	t.Helper()
	if res := callTool(t, reg, "Edit", map[string]any{"file_path": path, "old_string": old, "new_string": new}); res.IsError {
		t.Fatalf("Edit: %s", res.Content)
	}
}

// Two live sessions edit different sections of spec.md through Edit, A while
// B's shell runs. Neither claims the file, so neither commit is refused: each
// session's review snapshot and commit hold only its own lines, and the
// other's stay uncommitted in the worktree until it commits them.
func TestCommitsTakeOnlyTheSessionsOwnSpecLines(t *testing.T) {
	ws := lineDocTree(t)
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	regA, regB := workerRegistry(dA), workerRegistry(dB)

	sync := t.TempDir()
	started, stop := filepath.Join(sync, "started"), filepath.Join(sync, "stop")
	shell := make(chan *gollama.ToolResult, 1)
	go func() {
		shell <- regB.Dispatch(context.Background(), gollama.ToolCall{Function: gollama.ToolCallFunction{Name: "Bash",
			Arguments: `{"command":"touch '` + started + `'; while test ! -f '` + stop + `'; do sleep 0.02; done"}`}})
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("B's shell did not start")
		}
	}
	editSpec(t, regA, ws, "old a", "new a")
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := <-shell; res.IsError {
		t.Fatalf("B's Bash: %s", res.Content)
	}
	editSpec(t, regB, ws, "old b", "new b")
	if claims := ownership.Claims(ws)["spec.md"]; len(claims) != 0 {
		t.Fatalf("spec.md claimed by %v", claims)
	}

	onlyA := strings.Replace(lineDocSpec, "old a", "new a", 1)
	both := strings.Replace(onlyA, "old b", "new b", 1)
	review, err := dB.scopedChangeset(func() ([]string, error) { return nil, nil }, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(review.Diff, "+new b") || strings.Contains(review.Diff, "new a") || len(review.Partial) != 1 || review.Partial[0] != "spec.md" {
		t.Fatalf("B's review snapshot (partial %v):\n%s", review.Partial, review.Diff)
	}

	if _, _, err := commitSessionChanges(context.Background(), dA, "A spec section", nil); err != nil {
		t.Fatalf("A commit: %v", err)
	}
	if got := headFile(t, ws, "spec.md"); got != onlyA {
		t.Fatalf("A's commit:\n%s", got)
	}
	if data, _ := os.ReadFile(filepath.Join(ws, "spec.md")); string(data) != both {
		t.Fatalf("worktree after A's commit:\n%s", data)
	}
	if _, _, err := commitSessionChanges(context.Background(), dB, "B spec section", nil); err != nil {
		t.Fatalf("B commit: %v", err)
	}
	if got := headFile(t, ws, "spec.md"); got != both {
		t.Fatalf("B's commit:\n%s", got)
	}
	if status := gitRun(t, ws, "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("worktree after both commits:\n%s", status)
	}
}

// A live session's shell write of a doc is still claimed whole, so another
// session's commit of its own lines there is refused, as for any shared file.
func TestShellClaimOnSpecStillRefusesOtherCommits(t *testing.T) {
	ws := lineDocTree(t)
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dC, _ := bookkeepingSession(t, ws, ownership, "s_c")
	if res := callTool(t, workerRegistry(dC), "Bash", map[string]any{"command": "echo C line >> spec.md"}); res.IsError {
		t.Fatalf("C's Bash: %s", res.Content)
	}
	editSpec(t, workerRegistry(dA), ws, "old a", "new a")
	_, _, err := commitSessionChanges(context.Background(), dA, "A spec section", nil)
	if err == nil || !strings.Contains(err.Error(), "another live session also has uncommitted changes") {
		t.Fatalf("A's commit beside C's shell claim: %v", err)
	}
}

// A line doc taken whole rather than as this session's line version (a
// carried finalization scope) would carry another live session's recorded
// lines, so the commit is held unless the session names the file.
func TestWholeLineDocWithAnotherSessionsLinesIsHeld(t *testing.T) {
	ws := lineDocTree(t)
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	editSpec(t, workerRegistry(dA), ws, "old a", "new a")
	editSpec(t, workerRegistry(dB), ws, "old b", "new b")
	spec := filepath.Join(ws, "spec.md")
	whole, err := dB.scopedChangeset(func() ([]string, error) { return []string{spec}, nil }, []string{spec}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(whole.Lined) != 0 || !strings.Contains(whole.Diff, "new a") {
		t.Fatalf("whole changeset: lined %v\n%s", whole.Lined, whole.Diff)
	}
	if err := dB.refuseLiveShared(whole, nil); err == nil || !strings.Contains(err.Error(), "spec.md") {
		t.Fatalf("carried whole spec.md: %v", err)
	}
	if err := dB.refuseLiveShared(whole, []string{spec}); err != nil {
		t.Fatalf("named whole spec.md: %v", err)
	}
	lined, err := dB.scopedChangeset(func() ([]string, error) { return nil, nil }, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := dB.refuseLiveShared(lined, nil); err != nil || len(lined.Lined) != 1 {
		t.Fatalf("line version: lined %v, %v", lined.Lined, err)
	}
}

// A shell rename of a doc does not carry another session's lines to the new
// path unnoticed: the old file's record survives its deletion, so the
// renaming session's commit is refused unless it names the old file.
func TestShellRenameOfADocWithAnotherSessionsLinesIsRefused(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"docs/old.md": "# Old\n\ntext\n"})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	oldPath, newPath := filepath.Join(ws, "docs", "old.md"), filepath.Join(ws, "docs", "new.md")
	editLineDoc(t, workerRegistry(dA), oldPath, "text\n", "text\nA line\n")
	if res := callTool(t, workerRegistry(dB), "Bash", map[string]any{"command": "mv docs/old.md docs/new.md"}); res.IsError {
		t.Fatalf("B's Bash: %s", res.Content)
	}
	_, _, err := commitSessionChanges(context.Background(), dB, "rename", nil)
	if err == nil || !strings.Contains(err.Error(), "docs/old.md") {
		t.Fatalf("B's rename commit: %v", err)
	}
	if !ownership.ForeignLines(ws, "docs/old.md", "s_b") {
		t.Fatal("A's lines in the renamed doc were dropped")
	}
	if _, _, err := commitSessionChanges(context.Background(), dB, "rename", []string{oldPath, newPath}); err != nil {
		t.Fatalf("B's rename commit naming both files: %v", err)
	}
}

// A partial view of a doc that leaves a code fence open, where the worktree
// file balances it with another session's lines, is refused.
func TestPartialDocVersionMustNotLeaveAFenceOpen(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"spec.md": "# Spec\n\ncode\n\nend\n"})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	editSpec(t, workerRegistry(dA), ws, "\ncode\n", "\n```\ncode\n")
	editSpec(t, workerRegistry(dB), ws, "code\n", "code\n```\n")
	_, _, err := commitSessionChanges(context.Background(), dA, "A fence", nil)
	if err == nil || !strings.Contains(err.Error(), "code fence") || !strings.Contains(err.Error(), "name it in paths") {
		t.Fatalf("A's commit of half a fence: %v", err)
	}
}

// The fence check follows CommonMark fence state, not a count of fence-like
// lines: a four-backtick block holding a literal ``` line is balanced, so a
// view that leaves only A's new fence open is still caught.
func TestPartialDocVersionFenceStateIsCommonMark(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"spec.md": "# Spec\n\n````\n```\n````\n\ncode\n\nend\n"})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	editSpec(t, workerRegistry(dA), ws, "\ncode\n", "\n```go\ncode\n")
	editSpec(t, workerRegistry(dB), ws, "code\n", "code\n```\n")
	_, _, err := commitSessionChanges(context.Background(), dA, "A fence", nil)
	if err == nil || !strings.Contains(err.Error(), "code fence") {
		t.Fatalf("A's commit of an open fence: %v", err)
	}
}

func TestOpenFence(t *testing.T) {
	for content, want := range map[string]bool{
		"text\n":                 false,
		"```\ncode\n":            true,
		"```\ncode\n```\n":       false,
		"````\n```\n":            true, // a shorter run does not close
		"````\n```\n````\n":      false,
		"~~~\n```\n":             true,  // nor does the other character
		"```\ncode\n``` x\n":     true,  // nor a run with text after it
		"    ```\ncode\n":        false, // indented code, not a fence
		"   ```\ncode\n   ```\n": false,
		"``` a`b\n":              false, // backtick in the info string
		"~~~ a`b\n":              true,
		"```\n\t```\n":           true, // a tab indent is four columns
		"> ```\n> code\n":        true, // block quotes are stripped
		"> ```\n> code\n> ```\n": false,
		">> ~~~\ncode\n":         true,
		"~~~\n> ~~~\n":           true, // a quoted line does not close a top-level fence
		"~~~\n> ~~~\n~~~\n":      false,
	} {
		if got := openFence([]byte(content)); got != want {
			t.Errorf("openFence(%q) = %v, want %v", content, got, want)
		}
	}
}

// A memory.md record does not survive the file's deletion (only line docs
// keep theirs): once it is recreated, the old lines are gone.
func TestDeletedMemoryDropsItsRecord(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"memory.md": "# Memory\n"})
	ownership := workspacelease.NewService()
	_, store := bookkeepingSession(t, ws, ownership, "s_a")
	if _, err := store.AppendMemory("A lesson", "lesson"); err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD"))
	lines := BookkeepingLines(ws, docs.NewStore(ws), ownership, "s_a")
	if _, _, mine, ok, err := lines(head, "memory.md", false, false); err != nil || !ok || !mine {
		t.Fatalf("A's memory view: mine=%v ok=%v err=%v", mine, ok, err)
	}
	path := filepath.Join(ws, "memory.md")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := lines(head, "memory.md", false, false); err != nil || ok {
		t.Fatalf("view of the deleted memory: ok=%v err=%v", ok, err)
	}
	if err := os.WriteFile(path, []byte("# Memory\n- hand note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, mine, ok, err := lines(head, "memory.md", false, false); err != nil || ok || mine {
		t.Fatalf("recreated memory still has A's record: mine=%v ok=%v err=%v", mine, ok, err)
	}
}

// A doc line attribution cannot read (here grown past the size cap by a
// shell) keeps its record: the shell's session claims it whole, and its
// commit is refused while another live session's lines are there, unless it
// names the file.
func TestUnreadableDocKeepsOtherSessionsLines(t *testing.T) {
	saved := workspacelease.MaxLineFile
	workspacelease.MaxLineFile = 200
	t.Cleanup(func() { workspacelease.MaxLineFile = saved })
	ws := lineDocTree(t)
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	editSpec(t, workerRegistry(dA), ws, "old a", "new a")
	if res := callTool(t, workerRegistry(dB), "Bash", map[string]any{"command": "for i in 1 2 3 4 5 6 7 8 9 10; do echo 'B appends a long line of text here' >> spec.md; done"}); res.IsError {
		t.Fatalf("B's Bash: %s", res.Content)
	}
	if claims := ownership.Claims(ws)["spec.md"]; len(claims) != 1 || claims[0] != "s_b" {
		t.Fatalf("spec.md claims = %v, want s_b", claims)
	}
	_, _, err := commitSessionChanges(context.Background(), dB, "B appends", nil)
	if err == nil || !strings.Contains(err.Error(), "spec.md") {
		t.Fatalf("B's commit over A's lines: %v", err)
	}
	if _, _, err := commitSessionChanges(context.Background(), dB, "B appends", []string{filepath.Join(ws, "spec.md")}); err != nil {
		t.Fatalf("B's commit naming spec.md: %v", err)
	}
}

// A fence inside a block quote is tracked too.
func TestPartialDocVersionFenceInABlockQuote(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"spec.md": "# Spec\n\n> quoted\n\nend\n"})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	editSpec(t, workerRegistry(dA), ws, "\n> quoted\n", "\n> ```\n> quoted\n")
	editSpec(t, workerRegistry(dB), ws, "> quoted\n", "> quoted\n> ```\n")
	_, _, err := commitSessionChanges(context.Background(), dA, "A fence", nil)
	if err == nil || !strings.Contains(err.Error(), "code fence") {
		t.Fatalf("A's commit of an open quoted fence: %v", err)
	}
}

// A quoted fence line inside a top-level fence is content, not its closer: a
// view holding A's top-level opener but not B's real closer is refused.
func TestPartialDocVersionFenceClosesAtItsQuoteDepth(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"spec.md": "# Spec\n\n> ~~~\n> quoted code\n> ~~~\n\nend\n"})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	editSpec(t, workerRegistry(dA), ws, "\n> ~~~\n> quoted", "\n~~~\n> ~~~\n> quoted")
	editSpec(t, workerRegistry(dB), ws, "end\n", "end\n~~~\n")
	_, _, err := commitSessionChanges(context.Background(), dA, "A fence", nil)
	if err == nil || !strings.Contains(err.Error(), "code fence") {
		t.Fatalf("A's commit of an open top-level fence: %v", err)
	}
}
