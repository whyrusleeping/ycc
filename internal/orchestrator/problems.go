package orchestrator

import (
	"context"

	"github.com/whyrusleeping/gollama"

	"github.com/whyrusleeping/ycc/internal/harnessreport"
	"github.com/whyrusleeping/ycc/internal/tools"
)

// problemReportGuidance tells sessions that have report_problem what it is for.
// The reports themselves never enter a prompt.
const problemReportGuidance = "\n\nHARNESS PROBLEMS: when a ycc tool, the harness, credentials, the environment, or a task's text " +
	"gets in the way, log it with report_problem and carry on; it does not stop or block this session. Log harness " +
	"and tool bugs there rather than in memory.md, and file no backlog task only to report friction."

func reportProblem(d *Deps) *gollama.Tool {
	return &gollama.Tool{
		Name: "report_problem",
		Description: "Log harness, tool, credential, task, or environment friction for the project owner to review " +
			"later, then continue working: it records a report and never stops or blocks the session. Use it for " +
			"problems the owner should fix (a broken tool, a missing credential, an unclear task); keep memory.md for " +
			"durable project learnings. Name credentials by KEY_ENV, never their values.",
		Params: tools.Obj(map[string]any{
			"category":  map[string]any{"type": "string", "enum": harnessreport.Categories, "description": "what got in the way"},
			"summary":   tools.StrProp("one line: what went wrong"),
			"details":   tools.StrProp("optional: what you tried, the exact error, and any workaround you used"),
			"task_id":   tools.StrProp("optional backlog task the problem affected"),
			"tool_name": tools.StrProp("optional tool that misbehaved"),
		}, "category", "summary"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			var r harnessreport.Report
			r.Category, _ = tools.GetString(params, "category")
			r.Summary, _ = tools.GetString(params, "summary")
			r.Details, _ = tools.GetString(params, "details")
			r.TaskID, _ = tools.GetString(params, "task_id")
			r.ToolName, _ = tools.GetString(params, "tool_name")
			if err := harnessreport.Validate(&r); err != nil {
				return tools.ErrResult("report_problem: %v", err), nil
			}
			if d.ReportProblem == nil {
				return tools.ErrResult("report_problem: this session cannot file problem reports"), nil
			}
			msg, err := d.ReportProblem(r)
			if err != nil {
				return tools.ErrResult("report_problem: %v; carry on with the work", err), nil
			}
			return tools.OkResult(msg), nil
		},
	}
}
