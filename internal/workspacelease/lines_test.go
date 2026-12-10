package workspacelease

import (
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func linesRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	for name, content := range files {
		writeFile(t, filepath.Join(root, name), content)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "seed")
	return root
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitFile(t *testing.T, root, rel, content string) {
	t.Helper()
	dir := t.TempDir()
	env := append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
	run := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	run("", "read-tree", "HEAD")
	blob := run(content, "hash-object", "-w", "--stdin")
	run("", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+rel)
	tree := run("", "write-tree")
	commit := run("partial", "commit-tree", tree, "-p", "HEAD")
	run("", "update-ref", "HEAD", commit)
}

// edit records a write of rel by tok, as the docs store or a file tool does.
func edit(t *testing.T, s *Service, root, rel string, tok *Token, change func(string) string) {
	t.Helper()
	path := filepath.Join(root, rel)
	before, _ := os.ReadFile(path)
	after := change(string(before))
	writeFile(t, path, after)
	s.RecordLines(path, root, tok, before, []byte(after))
}

func view(t *testing.T, s *Service, root, rel, scope string) (string, bool, bool) {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	content, _, mine, ok, err := s.LineView(root, strings.TrimSpace(string(out)), rel, scope, LineViewOptions{Record: true})
	if err != nil {
		t.Fatal(err)
	}
	return string(content), mine, ok
}

func replace(old, new string) func(string) string {
	return func(s string) string { return strings.Replace(s, old, new, 1) }
}

func appendLine(line string) func(string) string {
	return func(s string) string { return s + line + "\n" }
}

const taskDoc = "---\nid: \"0001\"\nstatus: todo\n---\n\n## Work log\n"

// Two sessions edit one task file at once. Each version holds only its own
// lines; after one commits its version, the other's pending change stays
// attributed to it on top of the new HEAD.
func TestLineViewsSeparateConcurrentEditsOfOneTaskFile(t *testing.T) {
	root := linesRepo(t, map[string]string{"backlog/0001.md": taskDoc})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	rel := "backlog/0001.md"

	edit(t, s, root, rel, a, replace("status: todo", "status: in_progress"))
	edit(t, s, root, rel, b, appendLine("- B progress"))
	edit(t, s, root, rel, a, appendLine("- A progress"))
	// An unrecorded hand edit rides along with either version.
	edit(t, s, root, rel, s.NewScopedToken("", "hand"), replace("## Work log", "## Work log\n<!-- hand -->"))

	wantA := "---\nid: \"0001\"\nstatus: in_progress\n---\n\n## Work log\n<!-- hand -->\n- A progress\n"
	if got, mine, ok := view(t, s, root, rel, "s_a"); !ok || !mine || got != wantA {
		t.Fatalf("A view ok=%v mine=%v:\n%s", ok, mine, got)
	}
	wantB := "---\nid: \"0001\"\nstatus: todo\n---\n\n## Work log\n<!-- hand -->\n- B progress\n"
	if got, mine, ok := view(t, s, root, rel, "s_b"); !ok || !mine || got != wantB {
		t.Fatalf("B view ok=%v mine=%v:\n%s", ok, mine, got)
	}
	if _, mine, ok := view(t, s, root, rel, "s_c"); !ok || mine {
		t.Fatalf("an uninvolved session's view: ok=%v mine=%v; want excluded", ok, mine)
	}

	commitFile(t, root, rel, wantA)
	if _, mine, ok := view(t, s, root, rel, "s_a"); !ok || mine {
		t.Fatalf("A after its commit: ok=%v mine=%v; want nothing of A's left", ok, mine)
	}
	wantB = "---\nid: \"0001\"\nstatus: in_progress\n---\n\n## Work log\n<!-- hand -->\n- B progress\n- A progress\n"
	if got, mine, ok := view(t, s, root, rel, "s_b"); !ok || !mine || got != wantB {
		t.Fatalf("B view after A's commit ok=%v mine=%v:\n%s", ok, mine, got)
	}
	data, _ := os.ReadFile(filepath.Join(root, rel))
	if string(data) != wantB {
		t.Fatalf("worktree changed:\n%s", data)
	}
}

// Changing a line another session wrote takes that session's change along, so
// a replaced line never appears twice; so does editing a file it created.
func TestLineViewAdoptsTheChangesItBuildsOn(t *testing.T) {
	root := linesRepo(t, map[string]string{"backlog/0001.md": taskDoc})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	rel := "backlog/0001.md"
	edit(t, s, root, rel, b, replace("status: todo", "status: blocked"))
	edit(t, s, root, rel, b, appendLine("- B note"))
	edit(t, s, root, rel, a, replace("status: blocked", "status: in_progress"))
	if got, _, _ := view(t, s, root, rel, "s_a"); got != strings.Replace(taskDoc, "todo", "in_progress", 1) {
		t.Fatalf("A view:\n%s", got)
	}
	if got, _, _ := view(t, s, root, rel, "s_b"); got != strings.Replace(taskDoc, "todo", "blocked", 1)+"- B note\n" {
		t.Fatalf("B view:\n%s", got)
	}

	created := "backlog/0002.md"
	edit(t, s, root, created, b, func(string) string { return taskDoc })
	edit(t, s, root, created, a, appendLine("- A note"))
	if got, _, _ := view(t, s, root, created, "s_a"); got != taskDoc+"- A note\n" {
		t.Fatalf("A view of B's new task:\n%s", got)
	}
	if got, _, _ := view(t, s, root, created, "s_b"); got != taskDoc {
		t.Fatalf("B view of its new task:\n%s", got)
	}
}

// A finished session's leftover lines no longer hold anything back, and line
// records survive a daemon restart.
func TestLineViewsTreatEndedSessionsAsUnattributedAndPersist(t *testing.T) {
	root := linesRepo(t, map[string]string{"memory.md": "# Memory\n"})
	s := NewService()
	s.PersistClaims()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	edit(t, s, root, "memory.md", b, appendLine("- B note"))
	edit(t, s, root, "memory.md", a, appendLine("- A note"))

	restarted := NewService()
	restarted.PersistClaims()
	if got, _, _ := view(t, restarted, root, "memory.md", "s_a"); got != "# Memory\n- A note\n" {
		t.Fatalf("A view after restart:\n%s", got)
	}
	restarted.SetLiveScopes(func(scope string) bool { return scope != "s_b" })
	if got, _, _ := view(t, restarted, root, "memory.md", "s_a"); got != "# Memory\n- B note\n- A note\n" {
		t.Fatalf("A view once B ended:\n%s", got)
	}
}

// Folding a commit of one session's note keeps the other sessions' pending
// replacements of the same line intact.
func TestLineFoldKeepsPendingReplacementChain(t *testing.T) {
	const rel = "backlog/0001.md"
	root := linesRepo(t, map[string]string{rel: taskDoc})
	s := NewService()
	a, b, c := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b"), s.NewScopedToken("s_c", "c")
	edit(t, s, root, rel, a, replace("status: todo", "status: in_progress"))
	edit(t, s, root, rel, b, replace("status: in_progress", "status: blocked"))
	edit(t, s, root, rel, c, appendLine("- C note"))
	cText, _, _ := view(t, s, root, rel, "s_c")
	commitFile(t, root, rel, cText)
	for _, tt := range []struct{ scope, status string }{{"s_a", "in_progress"}, {"s_b", "blocked"}} {
		want := strings.Replace(cText, "status: todo", "status: "+tt.status, 1)
		if got, mine, ok := view(t, s, root, rel, tt.scope); !mine || !ok || got != want {
			t.Errorf("%s view = %q, want %q", tt.scope, got, want)
		}
	}
}

// One write changing a few lines of a large file attributes only those lines.
func TestLineViewOfLargeFileKeepsUnchangedLinesAttribution(t *testing.T) {
	const rel = "memory.md"
	original := "top\n" + strings.Repeat("unchanged\n", 2100) + "bottom\n"
	root := linesRepo(t, map[string]string{rel: original})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	edit(t, s, root, rel, a, func(text string) string { return text[:len(text)/2] + "A note\n" + text[len(text)/2:] })
	edit(t, s, root, rel, b, func(text string) string {
		return strings.Replace(strings.Replace(text, "top\n", "B top\n", 1), "bottom\n", "B bottom\n", 1)
	})
	got, _, _ := view(t, s, root, rel, "s_b")
	if strings.Contains(got, "A note") || !strings.HasPrefix(got, "B top\n") || !strings.HasSuffix(got, "B bottom\n") {
		t.Fatalf("B view took A's note or lost its own lines")
	}
}

// Rewriting far more lines than the in-process diff budget around another
// session's untouched note still leaves that note its own.
func TestLineViewOfLargeRewriteKeepsUntouchedLines(t *testing.T) {
	const rel = "memory.md"
	original := strings.Repeat("old prefix\n", 1200) + "middle\n" + strings.Repeat("old suffix\n", 1200)
	root := linesRepo(t, map[string]string{rel: original})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	edit(t, s, root, rel, a, replace("middle\n", "middle\nA note\n"))
	edit(t, s, root, rel, b, func(text string) string { return strings.ReplaceAll(text, "old ", "new ") })
	if got, _, _ := view(t, s, root, rel, "s_b"); strings.Contains(got, "A note") || strings.Contains(got, "old ") {
		t.Fatal("B view took A's note or lost its rewrite")
	}
}

// A user's diff configuration cannot widen the fallback diff's hunks.
func TestLargeRewriteIgnoresDiffConfiguration(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "diff.interHunkContext")
	t.Setenv("GIT_CONFIG_VALUE_0", "5")
	t.Setenv("GIT_CONFIG_KEY_1", "diff.algorithm")
	t.Setenv("GIT_CONFIG_VALUE_1", "histogram")
	TestLineViewOfLargeRewriteKeepsUntouchedLines(t)
}

// A line inserted under a heading another session added keeps that heading,
// but not the other session's own lines under it.
func TestLineViewKeepsTheSectionALineSitsUnder(t *testing.T) {
	const rel = "memory.md"
	root := linesRepo(t, map[string]string{rel: "# Memory\n\n## Lessons\n- old\n"})
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	edit(t, s, root, rel, a, appendLine("\n## Gotchas\n- A gotcha"))
	edit(t, s, root, rel, b, appendLine("- B gotcha"))
	if got, _, _ := view(t, s, root, rel, "s_b"); got != "# Memory\n\n## Lessons\n- old\n## Gotchas\n- B gotcha\n" {
		t.Fatalf("B view:\n%s", got)
	}
}

// A view of a HEAD that has since moved is refused rather than re-anchoring
// the record backwards.
func TestLineViewRefusesAStaleHead(t *testing.T) {
	const rel = "backlog/0001.md"
	root := linesRepo(t, map[string]string{rel: taskDoc})
	out, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	stale := strings.TrimSpace(string(out))
	s := NewService()
	a, b := s.NewScopedToken("s_a", "a"), s.NewScopedToken("s_b", "b")
	edit(t, s, root, rel, a, replace("status: todo", "status: in_progress"))
	edit(t, s, root, rel, b, appendLine("- B note"))
	aText, _, _ := view(t, s, root, rel, "s_a")
	commitFile(t, root, rel, aText)
	if _, mine, ok := view(t, s, root, rel, "s_b"); !mine || !ok {
		t.Fatal("B lost its note after A's commit")
	}
	if _, _, _, _, err := s.LineView(root, stale, rel, "s_c", LineViewOptions{}); err == nil {
		t.Fatal("a stale view was not refused")
	}
	if _, mine, ok := view(t, s, root, rel, "s_b"); !mine || !ok {
		t.Fatal("a stale view erased B's attribution")
	}
}

// A scope that claims a file whole (a shell write, recorded as unattributed
// lines) takes the unattributed changes as its own, so a shell-only change
// is in its view even while another live scope has line changes there. With
// no live scope's line change recorded, the file stays undecided (ok false)
// for the claim rules to settle.
func TestClaimedLineViewTakesUnattributedChanges(t *testing.T) {
	const rel = "spec.md"
	const doc = "# Spec\n\n## A\n\nold a\n\n## B\n\nold b\n"
	root := linesRepo(t, map[string]string{rel: doc})
	out, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	head := strings.TrimSpace(string(out))
	s := NewService()
	a := s.NewScopedToken("s_a", "a")
	edit(t, s, root, rel, a, replace("old a", "new a"))
	// B's shell rewrites section B; nobody records it.
	path := filepath.Join(root, rel)
	data, _ := os.ReadFile(path)
	writeFile(t, path, strings.Replace(string(data), "old b", "new b", 1))

	if _, _, mine, ok, err := s.LineView(root, head, rel, "s_b", LineViewOptions{}); err != nil || !ok || mine {
		t.Fatalf("unclaimed view: mine=%v ok=%v err=%v; want excluded", mine, ok, err)
	}
	got, _, mine, ok, err := s.LineView(root, head, rel, "s_b", LineViewOptions{Claimed: true})
	if err != nil || !ok || !mine || got == nil || string(got) != strings.Replace(doc, "old b", "new b", 1) {
		t.Fatalf("claimed view: mine=%v ok=%v err=%v:\n%s", mine, ok, err, got)
	}
	if got, mine, ok := view(t, s, root, rel, "s_a"); !ok || !mine || got != strings.NewReplacer("old a", "new a", "old b", "new b").Replace(doc) {
		t.Fatalf("A view mine=%v ok=%v:\n%s", mine, ok, got)
	}
	s.SetLiveScopes(func(scope string) bool { return scope != "s_a" })
	if _, _, _, ok, err := s.LineView(root, head, rel, "s_b", LineViewOptions{Claimed: true}); err != nil || ok {
		t.Fatalf("claimed view with no live line change: ok=%v err=%v; want undecided", ok, err)
	}
}

// LinesAccountFor tells a recorded write from an unrecorded (shell) one: the
// record accounts for the file only while it holds the file's content and no
// unattributed change was recorded after the mark, whether a later recorded
// write or an inspection folded it in.
func TestLinesAccountForRecordedContentOnly(t *testing.T) {
	const rel = "docs/ops.md"
	root := linesRepo(t, map[string]string{rel: "# Ops\n\nstep\n"})
	out, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	head := strings.TrimSpace(string(out))
	s := NewService()
	a := s.NewScopedToken("s_a", "a")
	path := filepath.Join(root, rel)
	current := func() []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if s.LinesAccountFor(root, rel, current(), 0) {
		t.Fatal("an unrecorded file is accounted for")
	}
	mark := s.LineMark(root)
	edit(t, s, root, rel, a, appendLine("A step"))
	if !s.LinesAccountFor(root, rel, current(), mark) {
		t.Fatal("a recorded edit is not accounted for")
	}
	mark = s.LineMark(root)
	writeFile(t, path, string(current())+"shell step\n")
	if s.LinesAccountFor(root, rel, current(), mark) {
		t.Fatal("an unrecorded shell write is accounted for")
	}
	// An inspection folds the shell's change in as unattributed lines; so
	// does a later recorded write. Neither hides it from a mark before it.
	if _, _, _, _, err := s.LineView(root, head, rel, "s_a", LineViewOptions{Record: true}); err != nil {
		t.Fatal(err)
	}
	if s.LinesAccountFor(root, rel, current(), mark) {
		t.Fatal("a shell write folded in by an inspection is accounted for")
	}
	edit(t, s, root, rel, a, appendLine("A second step"))
	if s.LinesAccountFor(root, rel, current(), mark) {
		t.Fatal("a shell write folded in by a recorded write is accounted for")
	}
	if !s.LinesAccountFor(root, rel, current(), s.LineMark(root)) {
		t.Fatal("recorded content is not accounted for from a later mark")
	}
}

// Hunk numbers keep growing when a record is dropped and started again, so a
// mark taken before still sees the new record's unattributed changes.
func TestLineMarkSurvivesARestartedRecord(t *testing.T) {
	const rel = "docs/ops.md"
	const doc = "# Ops\n\nstep\n"
	root := linesRepo(t, map[string]string{rel: doc})
	out, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	head := strings.TrimSpace(string(out))
	s := NewService()
	a := s.NewScopedToken("s_a", "a")
	edit(t, s, root, rel, a, appendLine("A step"))
	edit(t, s, root, rel, a, appendLine("A step 2"))
	mark := s.LineMark(root)
	// Reverted to HEAD: an inspection drops the record.
	writeFile(t, filepath.Join(root, rel), doc)
	if _, _, _, ok, _ := s.LineView(root, head, rel, "s_a", LineViewOptions{Record: true}); ok {
		t.Fatal("a clean file still has a record")
	}
	writeFile(t, filepath.Join(root, rel), doc+"shell step\n")
	edit(t, s, root, rel, a, appendLine("A again"))
	data, _ := os.ReadFile(filepath.Join(root, rel))
	if s.LinesAccountFor(root, rel, data, mark) {
		t.Fatal("a restarted record reused hunk numbers below an earlier mark")
	}
}

// A file an unrecorded write deleted (or moved) keeps its record while a live
// scope's lines are pending there: the view leaves it undecided, and
// ForeignLines still reports them to other scopes.
func TestDeletedFileKeepsLiveScopesLines(t *testing.T) {
	const rel = "docs/old.md"
	root := linesRepo(t, map[string]string{rel: "# Old\n"})
	out, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	head := strings.TrimSpace(string(out))
	s := NewService()
	edit(t, s, root, rel, s.NewScopedToken("s_a", "a"), appendLine("A line"))
	if err := os.Remove(filepath.Join(root, rel)); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"s_b", "s_a"} {
		if _, _, _, ok, err := s.LineView(root, head, rel, scope, LineViewOptions{Record: true, Claimed: true, LineDoc: true}); err != nil || ok {
			t.Fatalf("%s view of the deleted file: ok=%v err=%v; want undecided", scope, ok, err)
		}
	}
	if !s.ForeignLines(root, rel, "s_b") || s.ForeignLines(root, rel, "s_a") {
		t.Fatal("ForeignLines lost or misattributed A's lines")
	}
	// Once A has ended nothing is pending: the record goes.
	s.SetLiveScopes(func(scope string) bool { return scope != "s_a" })
	s.LineView(root, head, rel, "s_b", LineViewOptions{Record: true, Claimed: true, LineDoc: true})
	if s.ForeignLines(root, rel, "s_b") {
		t.Fatal("an ended scope's lines still count")
	}
}

// diffLines yields a shortest edit script: its hunks turn a into b and touch
// exactly the lines outside a longest common subsequence.
func TestDiffLinesIsAShortestEditScript(t *testing.T) {
	t.Run("myers", func(t *testing.T) { checkShortestEditScripts(t, 2000) })
	t.Run("git fallback", func(t *testing.T) {
		saved := maxDiffEdits
		maxDiffEdits = 0
		defer func() { maxDiffEdits = saved }()
		checkShortestEditScripts(t, 200)
	})
}

func checkShortestEditScripts(t *testing.T, iterations int) {
	rng := rand.New(rand.NewSource(1))
	gen := func() []string {
		out := make([]string, rng.Intn(12))
		for i := range out {
			out[i] = string(rune('a'+rng.Intn(4))) + "\n"
		}
		return out
	}
	for iter := 0; iter < iterations; iter++ {
		a, b := gen(), gen()
		var got []string
		edits, last := 0, 0
		hunks, ok := diffLines(a, b)
		if !ok {
			t.Fatalf("no diff for %q -> %q", a, b)
		}
		for _, h := range hunks {
			got = append(append(got, a[last:h.a0]...), b[h.b0:h.b1]...)
			edits += h.a1 - h.a0 + h.b1 - h.b0
			last = h.a1
		}
		got = append(got, a[last:]...)
		if strings.Join(got, "") != strings.Join(b, "") {
			t.Fatalf("hunks of %q -> %q produce %q", a, b, got)
		}
		lcs := make([][]int, len(a)+1)
		for i := range lcs {
			lcs[i] = make([]int, len(b)+1)
		}
		for i := len(a) - 1; i >= 0; i-- {
			for j := len(b) - 1; j >= 0; j-- {
				if a[i] == b[j] {
					lcs[i][j] = lcs[i+1][j+1] + 1
				} else {
					lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
				}
			}
		}
		if want := len(a) + len(b) - 2*lcs[0][0]; edits != want {
			t.Fatalf("%q -> %q: %d edited lines, want %d", a, b, edits, want)
		}
	}
}

func TestDiffLinesFindsMinimalHunks(t *testing.T) {
	a := []string{"a\n", "b\n", "c\n", "d\n"}
	b := []string{"a\n", "x\n", "c\n", "d\n", "e\n"}
	got, _ := diffLines(a, b)
	want := []lineHunk{{1, 2, 1, 2}, {4, 4, 4, 5}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("hunks = %v, want %v", got, want)
	}
}

// A claimed shell replacement of another scope's line takes that scope's
// change along, as an own replacement does: the line the other scope
// replaced does not come back.
func TestClaimedShellReplacementDoesNotResurrectTheReplacedLine(t *testing.T) {
	const rel = "docs/ops.md"
	root := linesRepo(t, map[string]string{rel: "# Ops\n\nold\n"})
	out, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	head := strings.TrimSpace(string(out))
	s := NewService()
	edit(t, s, root, rel, s.NewScopedToken("s_a", "a"), replace("old", "draft"))
	writeFile(t, filepath.Join(root, rel), "# Ops\n\nfinal\n") // B's shell
	got, _, mine, ok, err := s.LineView(root, head, rel, "s_b", LineViewOptions{Claimed: true})
	if err != nil || !ok || !mine || string(got) != "# Ops\n\nfinal\n" {
		t.Fatalf("B's claimed view mine=%v ok=%v err=%v:\n%s", mine, ok, err, got)
	}
}

// A file line attribution will not read (here a symlink to a FIFO) is left
// undecided at once, and its record is kept: other scopes' lines there still
// count.
func TestLineViewDoesNotReadSpecialFiles(t *testing.T) {
	const rel = "docs/ops.md"
	root := linesRepo(t, map[string]string{rel: "# Ops\n"})
	out, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	head := strings.TrimSpace(string(out))
	s := NewService()
	edit(t, s, root, rel, s.NewScopedToken("s_a", "a"), appendLine("A line"))
	path := filepath.Join(root, rel)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v: %s", err, out)
	}
	if err := os.Symlink(fifo, path); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		_, _, _, ok, _ := s.LineView(root, head, rel, "s_b", LineViewOptions{LineDoc: true})
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok || !s.ForeignLines(root, rel, "s_b") {
			t.Fatalf("view of a FIFO link: ok=%v, record kept=%v", ok, s.ForeignLines(root, rel, "s_b"))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("LineView blocked on a FIFO")
	}
}
