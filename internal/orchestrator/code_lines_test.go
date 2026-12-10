package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

const codeLinesFile = "package p\n\nfunc a() int {\n\treturn 1\n}\n\nfunc b() int {\n\treturn 2\n}\n"

// Two live sessions edit different functions of one code file, B partly
// through a shell that ran alone. Each review snapshot and commit holds only
// that session's lines (A's unfinished, unbuildable line never reaches B's
// snapshot tree), neither commit is refused, and the other's lines stay
// uncommitted in the worktree until it commits them.
func TestCommitsTakeOnlyTheSessionsOwnCodeLines(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	regA, regB := workerRegistry(dA), workerRegistry(dB)
	path := filepath.Join(ws, "p.go")

	editLineDoc(t, regA, path, "return 1", "return 10")
	editLineDoc(t, regB, path, "return 2", "return 20")
	editLineDoc(t, regA, path, "func a() int {", "func a() int { broken(")
	if res := callTool(t, regB, "Bash", map[string]any{"command": "printf '// B shell\\n' >> p.go"}); res.IsError {
		t.Fatalf("B's Bash: %s", res.Content)
	}

	onlyA := strings.Replace(strings.Replace(codeLinesFile, "return 1", "return 10", 1), "func a() int {", "func a() int { broken(", 1)
	onlyB := strings.Replace(codeLinesFile, "return 2", "return 20", 1) + "// B shell\n"
	review, err := dB.scopedChangeset(func() ([]string, error) { return nil, nil }, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(review.Diff, "+\treturn 20") || strings.Contains(review.Diff, "return 10") || strings.Contains(review.Diff, "broken") ||
		len(review.Partial) != 1 || review.Partial[0] != "p.go" {
		t.Fatalf("B's review snapshot (partial %v):\n%s", review.Partial, review.Diff)
	}
	if got := gitRun(t, ws, "show", review.Tree+":p.go"); got != onlyB {
		t.Fatalf("B's snapshot tree p.go:\n%s", got)
	}
	if err := dB.refuseLiveShared(review, nil); err != nil {
		t.Fatalf("B's line version refused: %v", err)
	}

	if _, _, err := commitSessionChanges(context.Background(), dA, "A's function", nil); err != nil {
		t.Fatalf("A commit: %v", err)
	}
	if got := headFile(t, ws, "p.go"); got != onlyA {
		t.Fatalf("A's commit:\n%s", got)
	}
	both := strings.Replace(onlyA, "return 2", "return 20", 1) + "// B shell\n"
	if data, _ := os.ReadFile(path); string(data) != both {
		t.Fatalf("worktree after A's commit:\n%s", data)
	}
	if _, _, err := commitSessionChanges(context.Background(), dB, "B's function", nil); err != nil {
		t.Fatalf("B commit: %v", err)
	}
	if got := headFile(t, ws, "p.go"); got != both {
		t.Fatalf("B's commit:\n%s", got)
	}
	if status := gitRun(t, ws, "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("worktree after both commits:\n%s", status)
	}
}

// A session whose change replaces another live session's line cannot be
// separated from it: its changeset takes the file whole and its commit is
// refused as before, while the other session can still commit its own lines.
func TestOverlappingCodeLinesFallBackToTheWholeFile(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	path := filepath.Join(ws, "p.go")
	editLineDoc(t, workerRegistry(dA), path, "return 1", "return 10")
	editLineDoc(t, workerRegistry(dB), path, "return 10", "return 100")

	whole, err := dB.scopedChangeset(func() ([]string, error) { return nil, nil }, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(whole.Partial) != 0 || len(whole.Shared) != 1 || whole.Shared[0] != "p.go" {
		t.Fatalf("B's changeset: partial %v shared %v\n%s", whole.Partial, whole.Shared, whole.Diff)
	}
	if err := dB.refuseLiveShared(whole, nil); err == nil || !strings.Contains(err.Error(), "another live session also has uncommitted changes") {
		t.Fatalf("B's whole-file commit beside A: %v", err)
	}
	if _, _, err := commitSessionChanges(context.Background(), dA, "A's line", nil); err != nil {
		t.Fatalf("A commit: %v", err)
	}
	if got := headFile(t, ws, "p.go"); got != strings.Replace(codeLinesFile, "return 1", "return 10", 1) {
		t.Fatalf("A's commit:\n%s", got)
	}
	// With A's line committed, B's replacement is all that is left, and B's
	// commit is no longer held by A's retired claim.
	if _, _, err := commitSessionChanges(context.Background(), dB, "B's line", nil); err != nil {
		t.Fatalf("B commit: %v", err)
	}
	if got := headFile(t, ws, "p.go"); got != strings.Replace(codeLinesFile, "return 1", "return 100", 1) {
		t.Fatalf("B's commit:\n%s", got)
	}
}

// Naming a directory in commit paths names the files under it: a shared file
// there is taken whole, deliberately, instead of refused.
func TestNamedDirectoryTakesSharedFilesUnderItWhole(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"gen/p.go": codeLinesFile})
	ownership := workspacelease.NewService()
	dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
	dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
	path := filepath.Join(ws, "gen", "p.go")
	editLineDoc(t, workerRegistry(dA), path, "return 1", "return 10")
	editLineDoc(t, workerRegistry(dB), path, "return 10", "return 100")

	if _, _, err := commitSessionChanges(context.Background(), dB, "B's line", nil); err == nil {
		t.Fatal("B's commit of a file live A shares was not refused")
	}
	if _, _, err := commitSessionChanges(context.Background(), dB, "B's line with A's", []string{"gen/"}); err != nil {
		t.Fatalf("B's commit naming gen/: %v", err)
	}
	if got := headFile(t, ws, "gen/p.go"); got != strings.Replace(codeLinesFile, "return 1", "return 100", 1) {
		t.Fatalf("B's commit:\n%s", got)
	}
}

// Changes no session's recorded writes account for keep the whole-file rules:
// a shell that overlapped another session's shell, an unrecorded edit a later
// lone shell would otherwise take for its own, and a mode change.
func TestUnprovenCodeChangesKeepTheWholeFileRules(t *testing.T) {
	t.Run("overlapping shell", func(t *testing.T) {
		ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
		ownership := workspacelease.NewService()
		dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
		dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
		dC, _ := bookkeepingSession(t, ws, ownership, "s_c")
		path := filepath.Join(ws, "p.go")
		editLineDoc(t, workerRegistry(dA), path, "return 1", "return 10")
		key, err := workspacelease.Canonical(ws)
		if err != nil {
			t.Fatal(err)
		}
		other := ownership.BeginShell(key, dC.CoordinatorToken, false)
		if res := callTool(t, workerRegistry(dB), "Bash", map[string]any{"command": "printf 'func third() int { return undefinedB }\\n' >> p.go"}); res.IsError {
			t.Fatalf("B's Bash: %s", res.Content)
		}
		ownership.EndShell(other)
		editLineDoc(t, workerRegistry(dB), path, "return 2", "return 20")
		changes, err := dA.sessionChangeset()
		if err != nil {
			t.Fatal(err)
		}
		if len(changes.Partial) != 0 || !strings.Contains(changes.Diff, "undefinedB") {
			t.Fatalf("A's changeset took B's overlapping shell line as A's: partial %v\n%s", changes.Partial, changes.Diff)
		}
		if _, _, err := commitSessionChanges(context.Background(), dA, "A's line", nil); err == nil {
			t.Fatal("A's whole-file commit beside live B was not refused")
		}
	})
	t.Run("lone shell over an unrecorded edit", func(t *testing.T) {
		ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
		ownership := workspacelease.NewService()
		dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
		dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
		path := filepath.Join(ws, "p.go")
		editLineDoc(t, workerRegistry(dA), path, "return 1", "return 10")
		editLineDoc(t, workerRegistry(dB), path, "return 2", "return 20")
		data, _ := os.ReadFile(path)
		if err := os.WriteFile(path, append(data, "// unrecorded edit\n"...), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := callTool(t, workerRegistry(dB), "Bash", map[string]any{"command": "printf '// B shell\\n' >> p.go"}); res.IsError {
			t.Fatalf("B's Bash: %s", res.Content)
		}
		changes, err := dB.sessionChangeset()
		if err != nil {
			t.Fatal(err)
		}
		if len(changes.Partial) != 0 || len(changes.Shared) != 1 {
			t.Fatalf("B's changeset: partial %v shared %v\n%s", changes.Partial, changes.Shared, changes.Diff)
		}
		if _, _, err := commitSessionChanges(context.Background(), dB, "B's lines", nil); err == nil {
			t.Fatal("B's whole-file commit beside live A was not refused")
		}
	})
	t.Run("mode change", func(t *testing.T) {
		ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
		gitRun(t, ws, "config", "core.filemode", "true")
		ownership := workspacelease.NewService()
		dA, _ := bookkeepingSession(t, ws, ownership, "s_a")
		dB, _ := bookkeepingSession(t, ws, ownership, "s_b")
		if res := callTool(t, workerRegistry(dA), "Bash", map[string]any{"command": "chmod +x p.go"}); res.IsError {
			t.Fatalf("A's Bash: %s", res.Content)
		}
		editLineDoc(t, workerRegistry(dB), filepath.Join(ws, "p.go"), "return 2", "return 20")
		if _, _, err := commitSessionChanges(context.Background(), dB, "B's line", nil); err == nil {
			t.Fatal("B committed A's mode change beside live A")
		}
	})
}
