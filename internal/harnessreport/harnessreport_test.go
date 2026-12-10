package harnessreport

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAppendIsDurableOwnerOnlyAndReadable(t *testing.T) {
	root := t.TempDir()
	first := Report{SessionID: "s_a", Origin: "work_loop", Mode: "work", Workspace: root,
		Category: "tool", Summary: " Search ignored --glob ", ToolName: "Search"}
	if err := Append(root, first); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("report file mode = %v, want 0600", fi.Mode().Perm())
	}
	// A file left with broader permissions is tightened on the next append.
	if err := os.Chmod(Path(root), 0o644); err != nil {
		t.Fatal(err)
	}
	second := Report{SessionID: "s_b", Origin: "watch", Mode: "watch", Workspace: root,
		Category: "credentials", Summary: "EXA_API_KEY missing", Details: "web_search failed", TaskID: "0001"}
	if err := Append(root, second); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(Path(root)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode after append to a 0644 file = %v, %v; want 0600", fi.Mode().Perm(), err)
	}
	// A torn or foreign line is skipped, not fatal.
	f, err := os.OpenFile(Path(root), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{not json\n")
	f.Close()

	got, err := Read(root, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("read %d reports, want 2: %+v", len(got), got)
	}
	if got[0].Summary != "Search ignored --glob" || got[0].ToolName != "Search" || got[0].SessionID != "s_a" || got[0].Time.IsZero() {
		t.Fatalf("first report = %+v", got[0])
	}
	if got[1].Category != "credentials" || got[1].TaskID != "0001" || got[1].Origin != "watch" || got[1].Workspace != root {
		t.Fatalf("second report = %+v", got[1])
	}
	if later, _ := Read(root, time.Now().Add(time.Hour)); len(later) != 0 {
		t.Fatalf("reports since a future time = %+v", later)
	}
	if dir, _ := os.Stat(filepath.Dir(Path(root))); dir == nil || !dir.IsDir() {
		t.Fatal("no .ycc directory")
	}
}

func TestAppendRejectsInvalidReportsWithoutWriting(t *testing.T) {
	root := t.TempDir()
	for _, r := range []Report{
		{Category: "weather", Summary: "x"},
		{Category: "tool", Summary: "  "},
		{Category: "tool", Summary: strings.Repeat("a", MaxSummary+1)},
		{Category: "tool", Summary: "x", Details: strings.Repeat("d", MaxDetails+1)},
	} {
		if err := Append(root, r); err == nil {
			t.Fatalf("Append(%+v) succeeded", r)
		}
	}
	if _, err := os.Stat(Path(root)); !os.IsNotExist(err) {
		t.Fatalf("invalid reports created the file: %v", err)
	}
	if got, err := Read(root, time.Time{}); err != nil || got != nil {
		t.Fatalf("Read of a missing file = %+v, %v", got, err)
	}
}

// A record appended after a torn, unterminated last line stays readable.
func TestAppendAfterTornTail(t *testing.T) {
	root := t.TempDir()
	if err := Append(root, Report{Category: "tool", Summary: "first"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(Path(root), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"summary":"partial`)
	f.Close()
	if err := Append(root, Report{Category: "tool", Summary: "after the tear"}); err != nil {
		t.Fatal(err)
	}
	got, err := Read(root, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Summary != "first" || got[1].Summary != "after the tear" {
		t.Fatalf("reports = %+v", got)
	}
}

// A FIFO or symlink at the report path is refused at once, without blocking.
func TestReportPathMustBeARegularFile(t *testing.T) {
	fifo := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(Path(fifo)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(Path(fifo), 0o600); err != nil {
		t.Fatal(err)
	}
	link := t.TempDir()
	os.MkdirAll(filepath.Dir(Path(link)), 0o700)
	target := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	os.WriteFile(target, nil, 0o600)
	if err := os.Symlink(target, Path(link)); err != nil {
		t.Fatal(err)
	}
	for name, root := range map[string]string{"fifo": fifo, "symlink": link} {
		done := make(chan [2]error, 1)
		go func() {
			_, readErr := Read(root, time.Time{})
			done <- [2]error{Append(root, Report{Category: "tool", Summary: "x"}), readErr}
		}()
		select {
		case errs := <-done:
			if errs[0] == nil || errs[1] == nil {
				t.Fatalf("%s: Append err %v, Read err %v; want both refused", name, errs[0], errs[1])
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: Append or Read blocked", name)
		}
	}
	if data, _ := os.ReadFile(target); len(data) != 0 {
		t.Fatalf("Append wrote through the symlink: %q", data)
	}
}

func TestCountLine(t *testing.T) {
	if CountLine(nil) != "" {
		t.Fatal("CountLine(nil) not empty")
	}
	got := CountLine([]Report{{Category: "tool"}, {Category: "environment"}, {Category: "tool"}})
	if want := "3 harness problem reports (tool 2, environment 1)"; got != want {
		t.Fatalf("CountLine = %q, want %q", got, want)
	}
	if got := CountLine([]Report{{Category: "task"}}); got != "1 harness problem report (task 1)" {
		t.Fatalf("CountLine one = %q", got)
	}
}
