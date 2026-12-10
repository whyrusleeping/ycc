package git

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// CheckoutTree checks a tree out into a scratch work tree through a private
// index: a later tree rewrites changed and locally modified files, drops
// removed ones and keeps untracked build output, and the repository's HEAD,
// index and worktree are never touched.
func TestCheckoutTreeUsesOnlyItsOwnIndexAndWorkTree(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"a.txt": "a1\n", "gone.txt": "gone\n", "dir/b.txt": "b1\n"})
	first := strings.TrimSpace(gitAt(t, r.Dir, "rev-parse", "HEAD^{tree}"))
	writeFile(t, filepath.Join(r.Dir, "a.txt"), "a2\n")
	if err := os.Remove(filepath.Join(r.Dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	gitAt(t, r.Dir, "add", "-A")
	second := strings.TrimSpace(gitAt(t, r.Dir, "write-tree"))
	gitAt(t, r.Dir, "reset", "-q")
	headBefore := gitAt(t, r.Dir, "rev-parse", "HEAD")
	statusBefore := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall")
	indexBefore := readIndex(t, r)

	scratch := t.TempDir()
	work, index := filepath.Join(scratch, "src"), filepath.Join(scratch, "index")
	if err := r.CheckoutTree(first, work, index); err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(work, rel))
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return string(data)
	}
	if read("a.txt") != "a1\n" || read("gone.txt") != "gone\n" || read("dir/b.txt") != "b1\n" {
		t.Fatalf("first checkout: a=%q gone=%q b=%q", read("a.txt"), read("gone.txt"), read("dir/b.txt"))
	}
	writeFile(t, filepath.Join(work, "dir/b.txt"), "edited in scratch\n")
	writeFile(t, filepath.Join(work, "build.out"), "output\n")
	if err := r.CheckoutTree(second, work, index); err != nil {
		t.Fatal(err)
	}
	if read("a.txt") != "a2\n" || read("dir/b.txt") != "b1\n" || read("build.out") != "output\n" {
		t.Fatalf("second checkout: a=%q b=%q build.out=%q", read("a.txt"), read("dir/b.txt"), read("build.out"))
	}
	if _, err := os.Stat(filepath.Join(work, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("file the tree dropped is still checked out: %v", err)
	}
	if got := gitAt(t, r.Dir, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("HEAD moved: %s -> %s", headBefore, got)
	}
	if got := gitAt(t, r.Dir, "status", "--porcelain=v1", "-uall"); got != statusBefore {
		t.Fatalf("worktree status changed:\nbefore %q\nafter  %q", statusBefore, got)
	}
	if got := readIndex(t, r); !bytes.Equal(got, indexBefore) {
		t.Fatal("repository index changed")
	}
	if err := r.CheckoutTree("not-a-tree", work, index); err == nil {
		t.Fatal("invalid tree id accepted")
	}
}
