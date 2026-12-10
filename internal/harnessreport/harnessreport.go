// Package harnessreport stores the problem reports unattended sessions file
// with report_problem: harness, tool, credential, task, or environment friction
// worth a human's look. Reports go to an owner-only JSONL file in the project's
// .ycc directory; they are never read back into model prompts.
package harnessreport

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// FileName is the report file inside a project's .ycc directory.
const FileName = "harness-reports.jsonl"

// Categories are the accepted report categories, in display order.
var Categories = []string{"environment", "credentials", "tool", "harness", "task"}

// Field bounds keep one report a short note, not a transcript dump.
const (
	MaxSummary = 300
	MaxDetails = 4000
	maxShort   = 120
)

// Report is one filed problem report.
type Report struct {
	Time      time.Time `json:"time"`
	SessionID string    `json:"session_id"`
	Origin    string    `json:"origin,omitempty"`
	Mode      string    `json:"mode,omitempty"`
	Workspace string    `json:"workspace"`
	Category  string    `json:"category"`
	Summary   string    `json:"summary"`
	Details   string    `json:"details,omitempty"`
	TaskID    string    `json:"task_id,omitempty"`
	ToolName  string    `json:"tool_name,omitempty"`
}

// Path returns the report file of the project whose primary tree is root.
func Path(root string) string { return filepath.Join(root, ".ycc", FileName) }

// ValidCategory reports whether c is one of Categories.
func ValidCategory(c string) bool {
	for _, k := range Categories {
		if c == k {
			return true
		}
	}
	return false
}

// Validate trims r's fields and checks the category, the required summary and
// the field bounds.
func Validate(r *Report) error {
	r.Category = strings.TrimSpace(r.Category)
	r.Summary = strings.TrimSpace(r.Summary)
	r.Details = strings.TrimSpace(r.Details)
	r.TaskID = strings.TrimSpace(r.TaskID)
	r.ToolName = strings.TrimSpace(r.ToolName)
	if !ValidCategory(r.Category) {
		return fmt.Errorf("category must be one of %s", strings.Join(Categories, ", "))
	}
	if r.Summary == "" {
		return errors.New("summary is required")
	}
	if n := utf8.RuneCountInString(r.Summary); n > MaxSummary {
		return fmt.Errorf("summary is %d characters; keep it to one line of at most %d and put the rest in details", n, MaxSummary)
	}
	if n := len(r.Details); n > MaxDetails {
		return fmt.Errorf("details are %d bytes; shorten them to at most %d", n, MaxDetails)
	}
	if utf8.RuneCountInString(r.TaskID) > maxShort || utf8.RuneCountInString(r.ToolName) > maxShort {
		return fmt.Errorf("task_id and tool_name must be at most %d characters", maxShort)
	}
	return nil
}

// appendMu serializes this process's appends so each record is one whole line.
var appendMu sync.Mutex

// Append validates r and appends it as one JSON line to Path(root), creating
// the file owner-only (0600) and tightening an existing file's mode to that.
// A torn last line (no trailing newline) is closed first so the new record
// stays readable. The write is synced before Append returns.
func Append(root string, r Report) error {
	if err := Validate(&r); err != nil {
		return err
	}
	if r.Time.IsZero() {
		r.Time = time.Now()
	}
	r.Time = r.Time.UTC()
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	path := Path(root)
	appendMu.Lock()
	defer appendMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := openRegular(path, os.O_CREATE|os.O_RDWR|os.O_APPEND)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			return err
		}
	}
	if size := fi.Size(); size > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, size-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// openRegular opens path without following a final symlink or blocking on a
// FIFO, and refuses anything but a regular file.
func openRegular(path string, flag int) (*os.File, error) {
	f, err := os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, nil
}

// Read returns the reports in Path(root) filed at or after since (zero for
// all), oldest first. A missing file is no reports; unparseable lines are
// skipped.
func Read(root string, since time.Time) ([]Report, error) {
	f, err := openRegular(Path(root), os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Report
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		var r Report
		if len(line) > 0 && json.Unmarshal(line, &r) == nil && r.Category != "" &&
			(since.IsZero() || !r.Time.Before(since)) {
			out = append(out, r)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}

// CountLine summarizes reports as "N harness problem report(s) (tool 2,
// environment 1)", categories by count; "" for none.
func CountLine(reports []Report) string {
	if len(reports) == 0 {
		return ""
	}
	counts := map[string]int{}
	for _, r := range reports {
		counts[r.Category]++
	}
	cats := make([]string, 0, len(counts))
	for c := range counts {
		cats = append(cats, c)
	}
	sort.Slice(cats, func(i, j int) bool {
		if counts[cats[i]] != counts[cats[j]] {
			return counts[cats[i]] > counts[cats[j]]
		}
		return cats[i] < cats[j]
	})
	parts := make([]string, len(cats))
	for i, c := range cats {
		parts[i] = fmt.Sprintf("%s %d", c, counts[c])
	}
	noun := "reports"
	if len(reports) == 1 {
		noun = "report"
	}
	return fmt.Sprintf("%d harness problem %s (%s)", len(reports), noun, strings.Join(parts, ", "))
}
