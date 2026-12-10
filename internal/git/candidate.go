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
		exactCheckoutArgs(workTree, "read-tree", "--reset", "-u", tree)...)
	return err
}

// exactCheckoutArgs runs a git command on the scratch work tree workTree so
// that it holds the tree's executable bits, symlinks and every path whatever
// the repository configures (with core.fileMode=false, Git would neither
// restore nor notice a changed executable bit).
func exactCheckoutArgs(workTree string, args ...string) []string {
	return append([]string{"-c", "core.sparseCheckout=false", "-c", "core.fileMode=true", "-c", "core.symlinks=true",
		"--work-tree=" + workTree}, args...)
}

// CleanUntracked removes the files and directories in workTree that are
// neither tracked in the private index indexFile nor ignored, nested
// repositories included, so a checkout made by CheckoutTree holds exactly its
// tree plus ignored output such as build caches. Like CheckoutTree it never
// touches the repository's own index, worktree or HEAD.
func (r *Repo) CleanUntracked(workTree, indexFile string) error {
	if !filepath.IsAbs(workTree) || !filepath.IsAbs(indexFile) {
		return fmt.Errorf("clean checkout: work tree and index must be absolute paths")
	}
	_, err := r.runEnv([]string{"GIT_INDEX_FILE=" + indexFile},
		exactCheckoutArgs(workTree, "clean", "-f", "-f", "-d", "-q")...)
	return err
}

// CheckoutDifferences lists how workTree differs from the tree recorded in
// the private index indexFile: tracked paths whose content, executable bit or
// symlink differs, then untracked paths that are not ignored (an untracked
// directory as one entry). An empty list means the checkout holds exactly
// that tree plus ignored files.
func (r *Repo) CheckoutDifferences(workTree, indexFile string) ([]string, error) {
	if !filepath.IsAbs(workTree) || !filepath.IsAbs(indexFile) {
		return nil, fmt.Errorf("compare checkout: work tree and index must be absolute paths")
	}
	env := []string{"GIT_INDEX_FILE=" + indexFile}
	if _, err := r.runEnv(env, exactCheckoutArgs(workTree, "update-index", "-q", "--refresh")...); err != nil {
		return nil, err
	}
	var paths []string
	for _, args := range [][]string{
		{"diff-files", "--name-only", "-z"},
		{"ls-files", "--others", "--exclude-standard", "--directory", "-z"},
	} {
		out, err := r.runEnv(env, exactCheckoutArgs(workTree, args...)...)
		if err != nil {
			return nil, err
		}
		for _, path := range strings.Split(out, "\x00") {
			if path != "" {
				paths = append(paths, path)
			}
		}
	}
	return paths, nil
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
