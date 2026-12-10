package workspacelease

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const codeFile = "package p\n\nfunc a() int {\n\treturn 1\n}\n\nfunc b() int {\n\treturn 2\n}\n"

// codeEdit writes rel as a file tool does for tok: under the code-line lock,
// recording the write for line attribution, then claiming it.
func codeEdit(t *testing.T, s *Service, root, rel string, tok *Token, change func(string) string) {
	t.Helper()
	path := filepath.Join(root, rel)
	unlock := s.LockCodeLines(path, root)
	defer unlock()
	before, _, beforeErr := ReadRegularFile(path, MaxLineFile)
	after := change(string(before))
	writeFile(t, path, after)
	s.RecordCodeWrite(path, root, tok, before, beforeErr, []byte(after))
	s.RecordWrite(path, root, tok)
}

// codeShell runs write as tok's shell: alone unless another scope's shell is
// said to have run meanwhile.
func codeShell(t *testing.T, s *Service, root, rel string, tok *Token, alone bool, write func()) {
	t.Helper()
	start := s.CodeShellStart(root)
	write()
	if start.Tracks(rel) {
		s.CodeShellChanged(root, rel, tok, start, alone)
	}
	if alone {
		s.RecordWrites(root, []string{rel}, tok)
	}
}

func codeView(t *testing.T, s *Service, root, rel, scope string) (string, bool, bool) {
	t.Helper()
	content, _, mine, ok, err := s.LineView(root, headOf(t, root), rel, scope, LineViewOptions{Record: true, Code: true})
	if err != nil {
		t.Fatal(err)
	}
	return string(content), mine, ok
}

func headOf(t *testing.T, root string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func appendTo(t *testing.T, path, line string) func() {
	return func() {
		data, _ := os.ReadFile(path)
		writeFile(t, path, string(data)+line+"\n")
	}
}

// A code file one session changes is not line-recorded; once a second live
// session writes it, each session's view holds only its own lines (the first
// writer's earlier changes, followed by its write chain through a lone shell,
// are its own), and after one commits its version the other's lines stay
// attributed on top of the new HEAD and the committed session's claim is
// retired.
func TestCodeLinesSeparateTwoSessionsEdits(t *testing.T) {
	root := linesRepo(t, map[string]string{"p.go": codeFile})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	rel, path := "p.go", filepath.Join(root, "p.go")

	codeEdit(t, s, root, rel, a, replace("return 1", "return 10"))
	codeShell(t, s, root, rel, a, true, appendTo(t, path, "// A shell"))
	if s.HasLines(root, rel) {
		t.Fatal("a file only one session wrote got a line record")
	}
	codeEdit(t, s, root, rel, b, replace("return 2", "return 20"))
	codeEdit(t, s, root, rel, a, appendLine("\nfunc c() int { return 3 }"))

	wantA := strings.Replace(codeFile, "return 1", "return 10", 1) + "// A shell\n\nfunc c() int { return 3 }\n"
	if got, mine, ok := codeView(t, s, root, rel, "s_a"); !ok || !mine || got != wantA {
		t.Fatalf("A view ok=%v mine=%v:\n%s", ok, mine, got)
	}
	wantB := strings.Replace(codeFile, "return 2", "return 20", 1)
	if got, mine, ok := codeView(t, s, root, rel, "s_b"); !ok || !mine || got != wantB {
		t.Fatalf("B view ok=%v mine=%v:\n%s", ok, mine, got)
	}

	commitFile(t, root, rel, wantA)
	s.ReleaseCommittedCodeClaims(root, func(string) bool { return true }, s.Generation())
	if claims := s.Claims(root)[rel]; len(claims) != 1 || claims[0] != "s_b" {
		t.Fatalf("claims after A's commit = %v; want only s_b", claims)
	}
	// With A's lines committed, B's file is no longer split: the claim rules
	// take it whole, which is exactly B's change on top of the new HEAD.
	if _, _, ok := codeView(t, s, root, rel, "s_b"); ok {
		t.Fatal("B view decided by line with no other session's lines left")
	}
	data, _ := os.ReadFile(path)
	if want := strings.Replace(wantA, "return 2", "return 20", 1); string(data) != want {
		t.Fatalf("worktree changed:\n%s", data)
	}
}

// Changes the record cannot attribute leave the file to the claim rules.
func TestCodeLinesFallBackWhenNotSeparable(t *testing.T) {
	setup := func(t *testing.T) (*Service, string, string, *Token, *Token) {
		root := linesRepo(t, map[string]string{"p.go": codeFile})
		s := NewService()
		return s, root, filepath.Join(root, "p.go"), s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	}
	undecided := func(t *testing.T, s *Service, root string, scopes ...string) {
		t.Helper()
		for _, scope := range scopes {
			if _, _, ok := codeView(t, s, root, "p.go", scope); ok {
				t.Fatalf("%s view decided by line", scope)
			}
		}
	}
	t.Run("unrecorded change after the record started", func(t *testing.T) {
		s, root, path, a, b := setup(t)
		codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
		codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
		appendTo(t, path, "// hand")()
		undecided(t, s, root, "s_a", "s_b")
	})
	t.Run("unrecorded change before the record started", func(t *testing.T) {
		s, root, path, a, b := setup(t)
		codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
		appendTo(t, path, "// hand")()
		codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
		undecided(t, s, root, "s_a", "s_b")
	})
	t.Run("overlapping shell before the record started", func(t *testing.T) {
		s, root, path, a, b := setup(t)
		codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
		codeShell(t, s, root, "p.go", b, false, appendTo(t, path, "// B shell"))
		codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
		undecided(t, s, root, "s_a", "s_b")
	})
	t.Run("lone shell over an unrecorded change", func(t *testing.T) {
		s, root, path, a, b := setup(t)
		codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
		codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
		appendTo(t, path, "// hand")()
		codeShell(t, s, root, "p.go", b, true, appendTo(t, path, "// B shell"))
		undecided(t, s, root, "s_a", "s_b")
	})
	t.Run("ended session", func(t *testing.T) {
		s, root, _, a, b := setup(t)
		codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
		codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
		s.SetLiveScopes(func(scope string) bool { return scope == "s_b" })
		undecided(t, s, root, "s_b")
	})
	t.Run("replaced line", func(t *testing.T) {
		s, root, _, a, b := setup(t)
		codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
		codeEdit(t, s, root, "p.go", b, replace("return 10", "return 100"))
		undecided(t, s, root, "s_b")
		// A's own version still separates: B's replacement stays B's.
		if got, _, ok := codeView(t, s, root, "p.go", "s_a"); !ok || got != strings.Replace(codeFile, "return 1", "return 10", 1) {
			t.Fatalf("A view ok=%v:\n%s", ok, got)
		}
	})
	t.Run("two earlier claimants", func(t *testing.T) {
		s, root, path, a, b := setup(t)
		c := s.NewScopedToken("s_c", "c")
		writeFile(t, path, strings.Replace(codeFile, "return 1", "return 10", 1))
		s.RecordWrite(path, root, a)
		s.RecordWrite(path, root, b)
		codeEdit(t, s, root, "p.go", c, replace("return 2", "return 20"))
		undecided(t, s, root, "s_c")
	})
}

// A lone shell's change of a line-recorded file is its scope's lines, even
// when an inspection folded part of it in as unattributed while it ran.
func TestCodeLinesRecordALoneShell(t *testing.T) {
	root := linesRepo(t, map[string]string{"p.go": codeFile})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	path := filepath.Join(root, "p.go")
	codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
	codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
	codeShell(t, s, root, "p.go", b, true, func() {
		appendTo(t, path, "// B shell 1")()
		codeView(t, s, root, "p.go", "s_a") // folds the partial write in as unattributed
		appendTo(t, path, "// B shell 2")()
	})
	if got, _, ok := codeView(t, s, root, "p.go", "s_b"); !ok || got != strings.Replace(codeFile, "return 2", "return 20", 1)+"// B shell 1\n// B shell 2\n" {
		t.Fatalf("B view after its shell ok=%v:\n%s", ok, got)
	}
	if got, _, ok := codeView(t, s, root, "p.go", "s_a"); !ok || got != strings.Replace(codeFile, "return 1", "return 10", 1) {
		t.Fatalf("A view after B's shell ok=%v:\n%s", ok, got)
	}
}

// A mode change keeps the claim of the session that made it.
func TestCommittedCodeClaimsKeepAModeChange(t *testing.T) {
	root := linesRepo(t, map[string]string{"p.go": codeFile})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	path := filepath.Join(root, "p.go")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	s.RecordWrite(path, root, a)
	codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
	s.ReleaseCommittedCodeClaims(root, func(string) bool { return true }, s.Generation())
	if claims := s.Claims(root)["p.go"]; len(claims) != 2 {
		t.Fatalf("claims = %v; want A's mode-change claim kept", claims)
	}
}

// Binary content is never line-recorded.
func TestCodeLinesSkipBinaryContent(t *testing.T) {
	root := linesRepo(t, map[string]string{"p.go": codeFile})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
	codeEdit(t, s, root, "p.go", b, replace("return 2", "return\x00 20"))
	if s.HasLines(root, "p.go") {
		t.Fatal("binary content got a line record")
	}
}

// A shell's change is not recorded when the record it started from was
// re-anchored on a new HEAD while it ran: the re-anchor numbers older changes
// anew, and they are not the shell's.
func TestCodeShellSkipsARecordReanchoredWhileItRan(t *testing.T) {
	root := linesRepo(t, map[string]string{"p.go": codeFile})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	path := filepath.Join(root, "p.go")
	codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
	codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
	codeShell(t, s, root, "p.go", a, true, func() {
		// An independent commit of the path, not one of the saved views.
		commitFile(t, root, "p.go", codeFile+"// independent commit\n")
		appendTo(t, path, "// independent commit")()
		codeEdit(t, s, root, "p.go", b, appendLine("// B again"))
		appendTo(t, path, "// A shell")()
	})
	if got, mine, ok := codeView(t, s, root, "p.go", "s_a"); ok && mine && strings.Contains(got, "return 20") {
		t.Fatalf("A's version took B's earlier Edit after HEAD moved:\n%s", got)
	}
}

// Nor when HEAD changed and came back to the same blob while it ran: the
// record was re-anchored twice in between.
func TestCodeShellSkipsARecordReanchoredBackToItsHead(t *testing.T) {
	root := linesRepo(t, map[string]string{"p.go": codeFile})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	path := filepath.Join(root, "p.go")
	codeEdit(t, s, root, "p.go", a, replace("return 1", "return 10"))
	codeEdit(t, s, root, "p.go", b, replace("return 2", "return 20"))
	codeShell(t, s, root, "p.go", a, true, func() {
		commitFile(t, root, "p.go", codeFile+"// independent commit\n")
		appendTo(t, path, "// independent commit")()
		codeView(t, s, root, "p.go", "s_b")
		commitFile(t, root, "p.go", codeFile)
		data, _ := os.ReadFile(path)
		writeFile(t, path, strings.TrimSuffix(string(data), "// independent commit\n"))
		codeEdit(t, s, root, "p.go", b, appendLine("// B again"))
		appendTo(t, path, "// A shell")()
	})
	if got, mine, ok := codeView(t, s, root, "p.go", "s_a"); ok && mine && strings.Contains(got, "return 20") {
		t.Fatalf("A's version took B's earlier Edit after a commit and its revert:\n%s", got)
	}
}
