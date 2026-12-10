package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/whyrusleeping/gollama"

	"github.com/whyrusleeping/ycc/internal/harnessreport"
)

// report_problem is offered only with Deps.ReportProblem, records validated
// reports without stopping the session, and filed reports never reach a
// rebuilt system prompt.
func TestReportProblemToolAndPromptNote(t *testing.T) {
	d := depsFor(t)
	reg, system := BuildMode("work", d, true)
	if hasTool(reg, "report_problem") || strings.Contains(system, "report_problem") {
		t.Fatal("report_problem offered without Deps.ReportProblem")
	}

	var got []harnessreport.Report
	d.ReportProblem = func(r harnessreport.Report) (string, error) {
		r.SessionID = "s_test"
		if err := harnessreport.Append(d.Workspace, r); err != nil {
			return "", err
		}
		got = append(got, r)
		return "recorded", nil
	}
	for _, mode := range []string{"work", "pm", "watch", "chat"} {
		reg, system := BuildMode(mode, d, mode != "watch")
		if !hasTool(reg, "report_problem") {
			t.Fatalf("%s mode with ReportProblem lacks report_problem", mode)
		}
		if !strings.Contains(system, "report_problem") || !strings.Contains(system, "rather than in memory.md") {
			t.Fatalf("%s system prompt lacks the report_problem note", mode)
		}
	}

	reg, before := BuildMode("work", d, true)
	call := func(args string) *gollama.ToolResult {
		return reg.Dispatch(context.Background(), gollama.ToolCall{ID: "c", Type: "function",
			Function: gollama.ToolCallFunction{Name: "report_problem", Arguments: args}})
	}
	if res := call(`{"category":"weather","summary":"x"}`); !res.IsError || len(got) != 0 {
		t.Fatalf("invalid category: %+v, recorded %d", res, len(got))
	}
	res := call(`{"category":"tool","summary":"UNIQUE-REPORT-MARKER Search dropped --glob","details":"rg exited 2","tool_name":"Search","task_id":"0001"}`)
	if res.IsError || res.Content != "recorded" {
		t.Fatalf("report_problem result = %+v", res)
	}
	if res.Structured != nil {
		t.Fatalf("report_problem must not stop the session: %+v", res.Structured)
	}
	if len(got) != 1 || got[0].Category != "tool" || got[0].ToolName != "Search" || got[0].TaskID != "0001" || got[0].Details != "rg exited 2" {
		t.Fatalf("recorded = %+v", got)
	}
	if _, after := BuildMode("work", d, true); after != before || strings.Contains(after, "UNIQUE-REPORT-MARKER") {
		t.Fatal("a filed report changed or entered the system prompt")
	}
}
