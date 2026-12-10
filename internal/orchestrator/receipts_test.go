package orchestrator

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

var receiptIDPattern = regexp.MustCompile(`coordinator verification receipt (cv_[0-9a-f]{32})`)

// A candidate command records a daemon-verified receipt bound to the tree it
// ran on. spawn_reviewers gives it to reviewers of exactly that tree, whose
// coordinator_receipt citation binds to it; after an edit changes the tree, a
// re_review attaches no receipt and the same citation is downgraded.
func TestCoordinatorReceiptsBindToTheReviewedTree(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
	d, store := bookkeepingSession(t, ws, workspacelease.NewService(), "s_a")
	reg, _ := BuildMode("work", d, true)
	path := filepath.Join(ws, "p.go")
	editLineDoc(t, reg, path, "return 2", "return 20")
	task, err := store.Create("receipts", "Body.", 3, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if holder := d.claimFocus(task.ID); holder != "" {
		t.Fatal(holder)
	}

	res := callTool(t, reg, "Bash", map[string]any{"command": "grep -q 'return 20' p.go", "candidate": true})
	match := receiptIDPattern.FindStringSubmatch(res.Content)
	if res.IsError || match == nil || !strings.Contains(res.Content, ": exit 0;") {
		t.Fatalf("candidate Bash recorded no receipt:\n%s", res.Content)
	}
	receiptID := match[1]
	if !strings.Contains(res.Content, "at the repository root") {
		t.Fatalf("receipt does not name its directory:\n%s", res.Content)
	}
	long := callTool(t, reg, "Bash", map[string]any{"command": "true " + strings.Repeat("x", maxReceiptCommandBytes), "candidate": true})
	if receiptIDPattern.MatchString(long.Content) || !strings.Contains(long.Content, "no verification receipt: the command is longer") {
		t.Fatalf("over-long command got a receipt:\n%s", long.Content)
	}

	citation := `{"verdict":"accept","summary":"ok","verification":[{"classification":"coordinator_receipt","evidence":"tests pass","receipt_id":"` + receiptID + `"}]}`
	reviewer := &scripted{resp: []*gollama.ResponseMessageGenerate{call("submit_review", citation), call("submit_review", citation)}}
	d.Reviewers = []AgentSpec{{Name: "reviewer", Model: "m", NewClient: func(string) engine.Turner { return reviewer }}}

	res = callTool(t, reg, "spawn_reviewers", map[string]any{"task_id": task.ID})
	if res.IsError {
		t.Fatal(res.Content)
	}
	firstRound := len(reviewer.messages)
	seed := joinedContent(reviewer.messages)
	if !strings.Contains(seed, "DAEMON-VERIFIED COORDINATOR RECEIPTS") || !strings.Contains(seed, receiptID) {
		t.Fatalf("reviewer seed lacks the receipt:\n%s", seed)
	}
	if !strings.Contains(res.Content, "coordinator_receipt [receipt "+receiptID+"]") ||
		!strings.Contains(res.Content, "daemon-verified coordinator command") ||
		!strings.Contains(res.Content, "given to the reviewers for the reviewed tree: "+receiptID) {
		t.Fatalf("spawn_reviewers result:\n%s", res.Content)
	}

	editLineDoc(t, reg, path, "return 20", "return 21")
	res = callTool(t, reg, "re_review", map[string]any{"task_id": task.ID})
	if res.IsError {
		t.Fatal(res.Content)
	}
	if prompt := joinedContent(reviewer.messages[firstRound:]); !strings.Contains(prompt, "Inspect the revised scoped snapshot") ||
		strings.Contains(prompt, "DAEMON-VERIFIED COORDINATOR RECEIPTS") {
		t.Fatalf("receipt for the earlier tree attached after an edit:\n%s", prompt)
	}
	if strings.Contains(res.Content, "coordinator_receipt [receipt") || !strings.Contains(res.Content, "no daemon-verified coordinator receipt") ||
		strings.Contains(res.Content, "given to the reviewers") {
		t.Fatalf("re_review result still binds the earlier tree's receipt:\n%s", res.Content)
	}

	// A new candidate run receipts the current tree, and a fresh reviewer of
	// that tree gets it.
	res = callTool(t, reg, "Bash", map[string]any{"command": "grep -q 'return 21' p.go", "candidate": true})
	match = receiptIDPattern.FindStringSubmatch(res.Content)
	if match == nil || match[1] == receiptID {
		t.Fatalf("candidate Bash on the new tree:\n%s", res.Content)
	}
	reviewer.resp = append(reviewer.resp, call("submit_review", strings.ReplaceAll(citation, receiptID, match[1])))
	res = callTool(t, reg, "re_review", map[string]any{"task_id": task.ID, "context_mode": "fresh"})
	if res.IsError || !strings.Contains(res.Content, "coordinator_receipt [receipt "+match[1]+"]") {
		t.Fatalf("fresh re_review did not bind the current tree's receipt:\n%s", res.Content)
	}
	if seed := joinedContent(reviewer.messages); !strings.Contains(seed, match[1]) || strings.Contains(seed, receiptID) {
		t.Fatalf("fresh reviewer seed receipts:\n%s", seed)
	}
}

// A candidate command starts from a clean checkout: untracked files an earlier
// command left are removed (ignored output stays). A command that shares the
// tree with another one gets no receipt, nor does the one it joined.
func TestCandidateReceiptsNeedACleanUnsharedRun(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile, ".gitignore": "out/\n"})
	d, _ := bookkeepingSession(t, ws, workspacelease.NewService(), "s_a")
	tree := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD^{tree}"))
	first, err := d.candidate.acquire(d.Repo, ws, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"out/bin", "stray.go"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(first.dir, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(first.dir, rel), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !first.alone() {
		t.Fatal("a command alone in a clean checkout is not eligible for a receipt")
	}
	joined, err := d.candidate.acquire(d.Repo, ws, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	if first.alone() || joined.alone() || joined.cleanErr == "" {
		t.Fatalf("shared candidate commands eligible for receipts: first %v joined %v (%q)", first.alone(), joined.alone(), joined.cleanErr)
	}
	joined.release()
	first.release()

	next, err := d.candidate.acquire(d.Repo, ws, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	defer next.release()
	if !next.alone() {
		t.Fatalf("next command not clean: %s", next.cleanErr)
	}
	if _, err := os.Stat(filepath.Join(next.dir, "stray.go")); !os.IsNotExist(err) {
		t.Fatalf("untracked file of an earlier command kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(next.dir, "out/bin")); err != nil {
		t.Fatalf("ignored build output removed: %v", err)
	}
}

func joinedContent(messages []gollama.Message) string {
	var b strings.Builder
	for _, message := range messages {
		b.WriteString(message.Content)
		b.WriteString("\n")
	}
	return b.String()
}

// Whatever an earlier command left in place of the candidate source or
// scratch root (a symlink to an unrelated directory) is never followed by the
// next checkout or clean, and Git metadata it left at the source root is
// removed before the checkout counts as clean.
func TestCandidatePreparationStaysInsideScratch(t *testing.T) {
	ws := lineDocTree(t, map[string]string{"p.go": codeLinesFile})
	d, _ := bookkeepingSession(t, ws, workspacelease.NewService(), "s_a")
	t.Cleanup(d.RemoveCandidate)
	tree := strings.TrimSpace(gitRun(t, ws, "rev-parse", "HEAD^{tree}"))
	target := t.TempDir()
	sentinel := filepath.Join(target, "unrelated.txt")
	if err := os.WriteFile(sentinel, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkTarget := func(step string) {
		t.Helper()
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("%s: file outside the scratch root removed: %v", step, err)
		}
		if _, err := os.Stat(filepath.Join(target, "p.go")); !os.IsNotExist(err) {
			t.Fatalf("%s: checkout wrote outside the scratch root: %v", step, err)
		}
	}

	use, err := d.candidate.acquire(d.Repo, ws, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	use.release()
	if err := os.RemoveAll(use.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, use.dir); err != nil {
		t.Fatal(err)
	}
	use, err = d.candidate.acquire(d.Repo, ws, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	checkTarget("symlinked source")
	if !use.alone() || !realDirectory(use.dir) {
		t.Fatalf("source not restored as a clean directory: %s", use.cleanErr)
	}
	gitRun(t, use.dir, "init", "-q")
	use.release()

	use, err = d.candidate.acquire(d.Repo, ws, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(use.dir, ".git")); !os.IsNotExist(err) || !use.alone() {
		t.Fatalf("root Git metadata kept (%v) or checkout not clean: %s", err, use.cleanErr)
	}
	use.release()

	root := d.candidate.dir
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	use, err = d.candidate.acquire(d.Repo, ws, "", tree)
	if err != nil {
		t.Fatal(err)
	}
	defer use.release()
	checkTarget("symlinked scratch root")
	if d.candidate.dir == root || !use.alone() {
		t.Fatalf("symlinked scratch root reused: %s", d.candidate.dir)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("symlinked scratch root kept: %v", err)
	}
}

// In a workspace below the repository root, candidate commands start in that
// subdirectory of the candidate tree, their receipts name it, and Git
// metadata an earlier command left there is removed before the next one.
func TestCandidateReceiptsInASubdirectoryWorkspace(t *testing.T) {
	root := lineDocTree(t, map[string]string{"app/p.go": codeLinesFile})
	ws := filepath.Join(root, "app")
	d, _ := bookkeepingSession(t, ws, workspacelease.NewService(), "s_a")
	t.Cleanup(d.RemoveCandidate)
	reg, _ := BuildMode("work", d, true)
	res := callTool(t, reg, "Bash", map[string]any{"command": "git init -q && test -f p.go", "candidate": true})
	if !receiptIDPattern.MatchString(res.Content) || !strings.Contains(res.Content, "in app/ of Git tree") {
		t.Fatalf("subdirectory candidate command:\n%s", res.Content)
	}
	res = callTool(t, reg, "Bash", map[string]any{"command": "test ! -e .git && ! git rev-parse --git-dir", "candidate": true})
	if !receiptIDPattern.MatchString(res.Content) || !strings.Contains(res.Content, ": exit 0;") {
		t.Fatalf("Git metadata left in the command directory:\n%q", res.Content)
	}
}
