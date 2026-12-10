package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/harnessreport"
)

func TestRenderProblemsNewestFirstFilteredAndCapped(t *testing.T) {
	at := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	reports := []harnessreport.Report{
		{Time: at, SessionID: "s_old", Category: "tool", Summary: "old tool bug"},
		{Time: at.Add(time.Minute), SessionID: "s_env", Origin: "work_loop", Category: "environment", Summary: "node is v12", Details: "tsc failed\nused nvm"},
		{Time: at.Add(2 * time.Minute), SessionID: "s_new", Category: "tool", Summary: "new tool bug", ToolName: "Search", TaskID: "0001"},
	}
	var out bytes.Buffer
	if err := renderProblems(&out, reports, "tool", 1, false, "/w/.ycc/harness-reports.jsonl"); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"1 harness problem report (tool 1)", "s_new", "task 0001", "tool Search", "new tool bug", "1 older reports not shown"} {
		if !strings.Contains(got, want) {
			t.Fatalf("output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "node is v12") || strings.Contains(got, "old tool bug") {
		t.Fatalf("filter or limit ignored:\n%s", got)
	}

	out.Reset()
	if err := renderProblems(&out, reports, "", 0, false, "p"); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Index(got, "new tool bug") > strings.Index(got, "old tool bug") || !strings.Contains(got, "    used nvm") || !strings.Contains(got, "(work_loop)") {
		t.Fatalf("unfiltered output:\n%s", got)
	}

	out.Reset()
	if err := renderProblems(&out, nil, "", 0, false, "p"); err != nil || !strings.Contains(out.String(), "no harness problem reports") {
		t.Fatalf("empty output %q, %v", out.String(), err)
	}
}
