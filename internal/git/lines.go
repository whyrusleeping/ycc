package git

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/whyrusleeping/ycc/internal/credenv"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

// lineVersion is a scope's line-attributed version of a bookkeeping or
// line-doc path.
type lineVersion struct {
	mode, blob string // blob is empty when the version has no file
	partial    bool   // differs from the worktree file: other scopes' lines stay there
}

// lineDecisions records which line-attributed paths Attribution.Lines decided:
// include holds this scope's versions that differ from HEAD; excluded holds
// paths only other live scopes changed; decided covers both plus paths whose
// version equals HEAD.
type lineDecisions struct {
	include  map[string]lineVersion
	excluded map[string]bool
	decided  map[string]bool
}

// lineVersions decides the line-attributed candidates by Attribution.Lines.
// worktreeTree is the worktree snapshot: a line doc whose mode there differs
// from HEAD's (a chmod no line view carries) is left undecided, so the claim
// rules take it whole.
func (r *Repo) lineVersions(attr *Attribution, head, worktreeTree string, record bool, candidates ...map[string]struct{}) (lineDecisions, error) {
	out := lineDecisions{include: map[string]lineVersion{}, excluded: map[string]bool{}, decided: map[string]bool{}}
	if attr == nil || attr.Lines == nil || attr.Bookkeeping == nil && attr.LineDocs == nil && attr.LineCode == nil {
		return out, nil
	}
	bookkeeping := func(path string) bool { return attr.Bookkeeping != nil && attr.Bookkeeping(path) }
	whole, err := r.canonicalAdoptedPaths(attr.Whole)
	if err != nil {
		return out, err
	}
	skip := make(map[string]bool, len(whole))
	for _, path := range whole {
		skip[path] = true
	}
	// A named directory stands for the paths under it (expandNamed).
	named := func(path string) bool {
		for dir := path; ; {
			if skip[dir] {
				return true
			}
			i := strings.LastIndexByte(dir, '/')
			if i < 0 {
				return false
			}
			dir = dir[:i]
		}
	}
	// A BookkeepingOnly changeset takes no line docs or code.
	lineDocs := func(path string) bool {
		return !attr.BookkeepingOnly && (attr.LineDocs != nil && attr.LineDocs(path) || attr.LineCode != nil && attr.LineCode(path))
	}
	seen := map[string]bool{}
	var paths []string
	for _, set := range candidates {
		for path := range set {
			if !seen[path] && !named(path) && (bookkeeping(path) || lineDocs(path)) {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	sort.Strings(paths)
	top := ""
	for _, path := range paths {
		// A path claim counts toward a line doc's view only: legacy claims on
		// bookkeeping never change its view.
		claimed := !bookkeeping(path) && attr.Mine[path]
		if !bookkeeping(path) {
			changed, err := r.modeChanged(head, worktreeTree, path)
			if err != nil {
				return out, err
			}
			if changed {
				continue
			}
		}
		content, exists, mine, ok, err := attr.Lines(head, path, record, claimed)
		if err != nil {
			return out, err
		}
		if !ok {
			continue
		}
		out.decided[path] = true
		if !mine {
			out.excluded[path] = true
			continue
		}
		entry, err := r.run("--literal-pathspecs", "ls-tree", "--full-tree", head, "--", path)
		if err != nil {
			return out, err
		}
		mode, headBlob := "100644", ""
		if fields := strings.Fields(entry); len(fields) >= 3 {
			mode, headBlob = fields[0], fields[2]
		}
		version := lineVersion{mode: mode}
		if exists {
			if version.blob, err = r.hashBlob(path, content); err != nil {
				return out, fmt.Errorf("record line-attributed %s: %w", path, err)
			}
		}
		if version.blob == headBlob {
			continue // nothing of this scope's left to commit
		}
		// Compared with the current file (a write may have landed since the
		// worktree snapshot), read without following a link or blocking on a
		// FIFO; one that cannot be read counts as partial.
		if top == "" {
			if top, err = r.TopLevel(); err != nil {
				return out, err
			}
		}
		current, _, err := workspacelease.ReadRegularFile(filepath.Join(top, filepath.FromSlash(path)), 0)
		version.partial = err != nil || !exists || !bytes.Equal(current, content)
		out.include[path] = version
	}
	return out, nil
}

// modeChanged reports whether path's mode in tree differs from its mode at
// head (a file absent from head counts as 100644); a path absent from tree
// has no mode to compare.
func (r *Repo) modeChanged(head, tree, path string) (bool, error) {
	after, _, err := r.treeEntry(tree, path)
	if err != nil || after == "" {
		return false, err
	}
	before, _, err := r.treeEntry(head, path)
	if err != nil {
		return false, err
	}
	if before == "" {
		before = "100644"
	}
	return before != after, nil
}

// treeEntry returns path's mode and object in tree ("" when absent).
func (r *Repo) treeEntry(tree, path string) (mode, object string, err error) {
	entry, err := r.run("--literal-pathspecs", "ls-tree", "--full-tree", tree, "--", path)
	if fields := strings.Fields(entry); err == nil && len(fields) >= 3 {
		return fields[0], fields[2], nil
	}
	return "", "", err
}

// hashBlob stores worktree-form content as path's blob, applying its clean
// filters and line-ending conversion as `git add` would.
func (r *Repo) hashBlob(path string, content []byte) (string, error) {
	top, err := r.TopLevel()
	if err != nil {
		return "", err
	}
	cmd := exec.Command("git", "hash-object", "-w", "--stdin", "--path="+path)
	cmd.Dir = top
	cmd.Env = credenv.Scrub(os.Environ())
	cmd.Stdin = bytes.NewReader(content)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git hash-object: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// overlayLineVersions writes the line-attributed versions into tree.
func (r *Repo) overlayLineVersions(tree string, include map[string]lineVersion) (string, error) {
	if len(include) == 0 {
		return tree, nil
	}
	var info bytes.Buffer
	for path, v := range include {
		if v.blob == "" {
			fmt.Fprintf(&info, "0 %s\t%s\x00", strings.Repeat("0", len(tree)), path)
		} else {
			fmt.Fprintf(&info, "%s %s\t%s\x00", v.mode, v.blob, path)
		}
	}
	return r.overlayTree(tree, info.Bytes())
}
