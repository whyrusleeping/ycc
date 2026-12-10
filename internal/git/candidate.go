package git

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CheckoutTree makes workTree hold exactly tree's tracked files, recording them
// in the private index file indexFile. It uses only that index and work tree:
// the repository's own index, worktree and HEAD are never read or moved. A
// later call with another tree rewrites only the files that differ from what
// the index recorded (or were changed in workTree since), removes files the
// new tree drops, and leaves untracked files such as build outputs in place,
// like a checkout in an ordinary worktree. Sparse checkout settings are
// ignored, so every file of tree is written.
func (r *Repo) CheckoutTree(tree, workTree, indexFile string) error {
	if !filepath.IsAbs(workTree) || !filepath.IsAbs(indexFile) {
		return fmt.Errorf("checkout tree: work tree and index must be absolute paths")
	}
	if err := r.requireObject(tree, "tree"); err != nil {
		return err
	}
	if err := os.MkdirAll(workTree, 0o755); err != nil {
		return err
	}
	_, err := r.runEnv([]string{"GIT_INDEX_FILE=" + indexFile},
		"-c", "core.sparseCheckout=false", "--work-tree="+workTree,
		"read-tree", "--reset", "-u", tree)
	return err
}

// TreeHasFile reports whether tree holds a file at the repository-relative
// path (a regular file, executable or symlink). An error means the lookup
// failed, not that the file is absent.
func (r *Repo) TreeHasFile(tree, path string) (bool, error) {
	if err := r.requireObject(tree, "tree"); err != nil {
		return false, err
	}
	out, err := r.run("--literal-pathspecs", "ls-tree", "--full-tree", tree, "--", path)
	if err != nil {
		return false, err
	}
	fields := strings.Fields(out)
	return len(fields) >= 2 && fields[1] == "blob", nil
}

// Prefix is the repository-relative slash path of r.Dir with a trailing
// slash, or "" at the repository root (git rev-parse --show-prefix).
func (r *Repo) Prefix() (string, error) {
	out, err := r.run("rev-parse", "--show-prefix")
	return strings.TrimSpace(out), err
}
