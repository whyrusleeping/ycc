package git

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAdoptedFileCommitPreservesOtherBaselineWork(t *testing.T) {
	for _, state := range []string{"untracked", "unstaged", "staged"} {
		t.Run(state, func(t *testing.T) {
			r, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const task = "project/backlog/0001-task.md"
			seedTracked(t, r, map[string]string{"source.go": "original\n"})
			if state != "untracked" {
				seedTracked(t, r, map[string]string{task: "original task\n"})
			}
			writeFile(t, filepath.Join(r.Dir, task), "selected task\n")
			if state == "staged" {
				gitAt(t, r.Dir, "add", task)
			}
			writeFile(t, filepath.Join(r.Dir, "source.go"), "user source\n")
			gitAt(t, r.Dir, "add", "source.go")
			writeFile(t, filepath.Join(r.Dir, "project/backlog/0002-other.md"), "other task\n")
			// Open inside the workspace subdirectory; scope paths must still name
			// the correct repository-relative file, including during revalidation.
			r, err = Open(filepath.Join(r.Dir, "project"))
			if err != nil {
				t.Fatal(err)
			}
			baseline := r.OpenBaseline()
			if err := r.PersistBaseline("adopt", baseline); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ChangesIncluding(baseline, "backlog/0001-task.md"); err != nil {
				t.Fatalf("preexisting %s document cannot be adopted: %v", state, err)
			}
			writeFile(t, filepath.Join(r.Dir, "backlog/0001-task.md"), "selected task\nimplementation evidence\n")
			writeFile(t, filepath.Join(r.Dir, "new.go"), "task source\n")
			// Without explicit adoption, the changed dirty document still rides
			// along whole and is reported as preexisting.
			if strict, err := r.Changes(baseline); err != nil || !reflect.DeepEqual(strict.Preexisting, []string{task}) {
				t.Fatalf("changed dirty task not included as preexisting: %+v, %v", strict, err)
			}
			changes, err := r.ChangesIncluding(baseline, "backlog/0001-task.md")
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{task, "project/new.go"}; !reflect.DeepEqual(changes.Paths, want) {
				t.Fatalf("scope = %v, want %v", changes.Paths, want)
			}
			if !strings.Contains(changes.Diff, "+selected task") || !strings.Contains(changes.Diff, "+implementation evidence") {
				t.Fatalf("incomplete adopted document: %s", changes.Diff)
			}
			// Reload exactly the persisted baseline, not a recapture of edited work.
			r, err = OpenExisting(r.Dir)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := r.LoadBaseline("adopt")
			if err != nil {
				t.Fatal(err)
			}
			resumed, err := r.ChangesIncluding(restored, filepath.Join(r.Dir, "backlog/0001-task.md"))
			if err != nil {
				t.Fatal(err)
			}
			if resumed.ID != changes.ID || restored.ID != baseline.ID {
				t.Fatal("reopen changed ownership identity")
			}
			if _, err := r.Commit(resumed, "adopt selected task"); err != nil {
				t.Fatal(err)
			}
			if got := gitAt(t, r.Dir, "show", "HEAD:"+task); got != "selected task\nimplementation evidence" {
				t.Fatalf("committed task: %q", got)
			}
			if got := gitAt(t, r.Dir, "show", ":source.go"); got != "user source" {
				t.Fatalf("lost staged source: %q", got)
			}
			if got := gitAt(t, r.Dir, "show", "HEAD:source.go"); got != "original" {
				t.Fatalf("committed unrelated source: %q", got)
			}
			if got := gitAt(t, r.Dir, "ls-tree", "HEAD", "--", "backlog/0002-other.md"); got != "" {
				t.Fatalf("committed unrelated doc: %q", got)
			}
		})
	}
}

// A baseline-dirty path changed again rides along whole (Preexisting); a
// distinct staged variant still refuses, and every change invalidates the
// reviewed snapshot.
func TestAdoptionIncludesChangedDirtyPathsAndRefusesDistinctStagedVariants(t *testing.T) {
	for _, conflict := range []string{"source", "other task", "baseline index", "current index"} {
		t.Run(conflict, func(t *testing.T) {
			r, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			seedTracked(t, r, map[string]string{"task.md": "head\n", "source.go": "head\n"})
			writeFile(t, filepath.Join(r.Dir, "task.md"), "selected\n")
			writeFile(t, filepath.Join(r.Dir, "source.go"), "user source\n")
			writeFile(t, filepath.Join(r.Dir, "other.md"), "other task\n")
			if conflict == "baseline index" {
				gitAt(t, r.Dir, "add", "task.md")
				writeFile(t, filepath.Join(r.Dir, "task.md"), "different worktree\n")
			}
			baseline, err := r.CaptureBaseline()
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(r.Dir, "task.md"), "task update\n")
			var reviewed *Changeset
			if conflict != "baseline index" {
				reviewed, err = r.ChangesIncluding(baseline, "task.md")
				if err != nil {
					t.Fatal(err)
				}
			}
			switch conflict {
			case "source":
				writeFile(t, filepath.Join(r.Dir, "source.go"), "overlap\n")
			case "other task":
				writeFile(t, filepath.Join(r.Dir, "other.md"), "overlap\n")
			case "current index":
				writeFile(t, filepath.Join(r.Dir, "task.md"), "staged variant\n")
				gitAt(t, r.Dir, "add", "task.md")
				writeFile(t, filepath.Join(r.Dir, "task.md"), "task update\n")
			}
			index := readIndex(t, r)
			head := gitAt(t, r.Dir, "rev-parse", "HEAD")
			current, err := r.ChangesIncluding(baseline, "task.md")
			switch conflict {
			case "source", "other task":
				want := map[string]string{"source": "source.go", "other task": "other.md"}[conflict]
				if err != nil || !reflect.DeepEqual(current.Preexisting, []string{want, "task.md"}) || !strings.Contains(current.Diff, "+overlap") {
					t.Fatalf("changed dirty path not included whole: %+v, %v", current, err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "distinct staged content") {
					t.Fatalf("unsafe adoption accepted: %v", err)
				}
			}
			if reviewed != nil {
				if _, err := r.Commit(reviewed, "unsafe"); err == nil {
					t.Fatal("commit skipped scope revalidation")
				}
			}
			if !bytes.Equal(index, readIndex(t, r)) || head != gitAt(t, r.Dir, "rev-parse", "HEAD") {
				t.Fatal("refusal changed index or HEAD")
			}
		})
	}
}

func TestAdoptionIsExactFileScopeAndPartOfIdentity(t *testing.T) {
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTracked(t, r, map[string]string{"backlog/task.md": "task\n"})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	strict, err := r.Changes(baseline)
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := r.ChangesIncluding(baseline, "backlog/task.md")
	if err != nil {
		t.Fatal(err)
	}
	if strict.ID == adopted.ID {
		t.Fatal("scope missing from identity")
	}
	for _, path := range []string{".", "../outside"} {
		if _, err := r.ChangesIncluding(baseline, path); err == nil {
			t.Fatalf("accepted non-file scope %q", path)
		}
	}
}

// A named directory adopts the changed files under it — added, modified and
// deleted, tracked or not — leaving out ignored files, ycc state and
// oversized untracked files; one with no changed file adds nothing and is
// reported, not refused.
func TestAdoptedDirectoryExpandsToItsChangedFiles(t *testing.T) {
	lowerSnapshotLimit(t, 64)
	r, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, ".gitignore"), "*.log\n")
	seedTracked(t, r, map[string]string{
		"dist/app.js": "old app\n", "dist/old.js": "old\n", "dist/sub/keep.css": "keep\n",
		"docs/readme.md": "docs\n", "other.go": "other\n",
	})
	baseline, err := r.CaptureBaseline()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "dist/app.js"), "new app\n")
	if err := os.Remove(filepath.Join(r.Dir, "dist/old.js")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Dir, "dist/sub/new.js"), "new\n")
	writeFile(t, filepath.Join(r.Dir, "dist/build.log"), "ignored\n")
	writeFile(t, filepath.Join(r.Dir, "dist/huge.bin"), strings.Repeat("x", 100))
	writeFile(t, filepath.Join(r.Dir, ".ycc/tmp/scratch/notes.md"), "state\n")
	writeFile(t, filepath.Join(r.Dir, "other.go"), "unattributed\n")
	// Every change was a shell's while another scope's shell ran: only naming
	// takes any of it.
	attr := &Attribution{Mine: map[string]bool{}, Unattributed: map[string]bool{
		"dist/app.js": true, "dist/old.js": true, "dist/sub/new.js": true, "other.go": true,
	}}
	changes, err := r.ChangesFor(baseline, attr, "dist/", filepath.Join(r.Dir, ".ycc/tmp/scratch"), "docs", "missing")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"dist/app.js", "dist/old.js", "dist/sub/new.js"}; !reflect.DeepEqual(changes.Paths, want) {
		t.Fatalf("paths = %q, want %q", changes.Paths, want)
	}
	if want := []string{".ycc/tmp/scratch", "docs"}; !reflect.DeepEqual(changes.EmptyDirs, want) {
		t.Fatalf("empty dirs = %q, want %q", changes.EmptyDirs, want)
	}
	if want := []string{"other.go"}; !reflect.DeepEqual(changes.Unattributed, want) {
		t.Fatalf("unattributed = %q, want %q", changes.Unattributed, want)
	}
	if want := []string{"dist/huge.bin"}; !reflect.DeepEqual(changes.Oversized, want) {
		t.Fatalf("oversized = %q, want %q", changes.Oversized, want)
	}
	if _, err := r.Commit(changes, "dist"); err != nil {
		t.Fatal(err)
	}
	if got := gitAt(t, r.Dir, "show", "--format=", "--name-status", "HEAD"); got != "M\tdist/app.js\nD\tdist/old.js\nA\tdist/sub/new.js" {
		t.Fatalf("committed:\n%s", got)
	}
	// With nothing changed under it the directory is only reported.
	again, err := r.ChangesFor(baseline, attr, "dist")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Paths) != 0 || !reflect.DeepEqual(again.EmptyDirs, []string{"dist"}) {
		t.Fatalf("after commit: paths %q, empty dirs %q", again.Paths, again.EmptyDirs)
	}
}

// A file and a directory replacing each other under a named directory are
// refused, since their staged entries and untracked contents cannot be
// separated safely; a file whose replacing directory holds only an oversized
// untracked file commits as the deletion the snapshot shows (the oversized
// file stays out).
func TestAdoptedDirectoryRefusesFileDirectoryReplacements(t *testing.T) {
	lowerSnapshotLimit(t, 64)
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, dir string)
	}{
		{"file by directory", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "dist/node")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "dist/node/child.txt"), "child\n")
		}},
		{"directory by file", func(t *testing.T, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, "dist/dir")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "dist/dir"), "now a file\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			seedTracked(t, r, map[string]string{"dist/node": "file\n", "dist/dir/a.txt": "a\n"})
			baseline, err := r.CaptureBaseline()
			if err != nil {
				t.Fatal(err)
			}
			tc.replace(t, r.Dir)
			if _, err := r.ChangesIncluding(baseline, "dist"); err == nil || !strings.Contains(err.Error(), "replace each other") {
				t.Fatalf("replacement under a named directory: %v", err)
			}
		})
	}
	t.Run("only oversized under the replacement", func(t *testing.T) {
		r, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		seedTracked(t, r, map[string]string{"dist/node": "file\n"})
		baseline, err := r.CaptureBaseline()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(r.Dir, "dist/node")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(r.Dir, "dist/node/huge.bin"), strings.Repeat("x", 100))
		changes, err := r.ChangesIncluding(baseline, "dist")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(changes.Paths, []string{"dist/node"}) || !reflect.DeepEqual(changes.Oversized, []string{"dist/node/huge.bin"}) {
			t.Fatalf("paths %q, oversized %q", changes.Paths, changes.Oversized)
		}
		if _, err := r.Commit(changes, "remove node"); err != nil {
			t.Fatal(err)
		}
		if got := gitAt(t, r.Dir, "ls-tree", "-r", "--name-only", "HEAD", "--", "dist"); got != "" {
			t.Fatalf("committed under dist: %q", got)
		}
	})
}
