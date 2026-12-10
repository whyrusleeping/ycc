package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/whyrusleeping/gollama"
)

// Inspect returns the read/inspect tools: Read, Search, and Bash. Bash covers
// listing, builds/tests, and searches outside Search's textual contract, so
// reviewers and authoring modes can understand a workspace without write/edit
// tools.
func Inspect(ws *Workspace) []*gollama.Tool {
	return []*gollama.Tool{readFile(ws), search(ws), bash(ws)}
}

// ReadOnly returns a minimal read-only tool set: just the file Read tool (no
// shell, no edits). Used by the quick-add backlog capture agent,
// which should be able to ground a new task in existing files without the power
// to run commands or mutate the workspace.
func ReadOnly(ws *Workspace) []*gollama.Tool {
	return []*gollama.Tool{readFile(ws)}
}

// ReadOnlyInspect returns Read and Search plus a sandboxed shell and the web
// tools for general-purpose inspection agents, whose main use is research.
// Unlike Inspect, shell commands cannot mutate the workspace; on hosts without
// byte-and-mode confinement the shell fails closed while Read and Search remain
// available. The web tools report an error when EXA_API_KEY is unset.
func ReadOnlyInspect(ws *Workspace) []*gollama.Tool {
	return append([]*gollama.Tool{readFile(ws), search(ws), sandboxedBash(ws)}, Web()...)
}

// Reviewer returns the tool set for a review subagent: Read, Search, a sandboxed
// Bash (see internal/sandbox), and submit_review, a control tool that
// ends the review with a structured verdict. Reviewers must not modify the change
// under review: the sandboxed Bash mounts the workspace read-only so mutation is
// hard-enforced, and fails closed where no qualifying mechanism is available.
// Reviewers deliberately lack the web tools: verdicts rest on the assigned
// snapshot and its source-bound evidence, and the coordinator supplies any
// external facts in the review handoff.
func Reviewer(ws *Workspace) []*gollama.Tool {
	return []*gollama.Tool{readFile(ws), search(ws), sandboxedBash(ws), submitReview(ws)}
}

// reviewReportKeys are the submit_review fields carried into the report;
// verification is rebuilt and snapshot_id set by the daemon.
var reviewReportKeys = []string{"verdict", "summary", "pending_criteria", "findings", "resolved", "verification"}

// verificationClasses are the submit_review verification classifications.
var verificationClasses = map[string]bool{
	"independently_rebuilt_and_executed": true, coordinatorReceiptClassification: true,
	"inspected_prior_evidence": true, "unavailable": true,
}

// bindReviewVerification rebuilds the reviewer's verification entries from
// their canonical fields only, binding receipt claims to the trusted snapshot
// and tree. Other keys are dropped: the coordinator decodes the report
// case-insensitively, so a variant such as "Classification" must not
// override, or stand in for, a field that was checked here.
func bindReviewVerification(ws *Workspace, snapshot, tree string, value any) []map[string]any {
	items, ok := value.([]any)
	if !ok {
		return []map[string]any{{"classification": "unavailable", "evidence": "reviewer reported verification in an invalid form"}}
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			out = append(out, map[string]any{"classification": "unavailable", "evidence": "invalid verification entry: " + fmt.Sprint(item)})
			continue
		}
		class, _ := entry["classification"].(string)
		evidence := ""
		if raw, present := entry["evidence"]; present && raw != nil {
			if text, isText := raw.(string); isText {
				evidence = text
			} else {
				evidence = fmt.Sprint(raw)
			}
		}
		id, _ := entry["receipt_id"].(string)
		bound := map[string]any{"classification": class, "evidence": evidence}
		switch {
		case !verificationClasses[class]:
			bound["classification"] = "unavailable"
			bound["evidence"] = fmt.Sprintf("unrecognized verification classification %q; claimed evidence: %s", class, evidence)
		case class == coordinatorReceiptClassification:
			receipt, found := ws.coordinatorReceipt(id, tree)
			if !found {
				bound["classification"] = "unavailable"
				bound["evidence"] = "no daemon-verified coordinator receipt with that id was given for the assigned Git tree; claimed evidence: " + evidence
				break
			}
			bound["receipt_id"] = receipt.ID
			bound["evidence"] = CoordinatorReceiptEvidence(receipt)
		case class == "independently_rebuilt_and_executed":
			receipt, found := ws.reviewExecution(id, snapshot, tree)
			if !found {
				bound["classification"] = "unavailable"
				bound["evidence"] = "no matching source-bound execution receipt exists for the assigned snapshot; claimed evidence: " + evidence
				break
			}
			// Replace free-form evidence with the trusted command receipt. This keeps a
			// stale or unbound binary claim from borrowing an unrelated successful run;
			// the coordinator sees exactly what command actually ran and how it exited.
			bound["receipt_id"] = receipt.ID
			bound["evidence"] = fmt.Sprintf("source-bound command %q on Git tree %s: %s", receipt.Command, receipt.Tree, receipt.Result)
		}
		out = append(out, bound)
	}
	return out
}

// coordinatorReceiptClassification is the submit_review verification class
// of a check the reviewer relied on through a daemon-verified coordinator
// receipt for its assigned tree instead of re-running it.
const coordinatorReceiptClassification = "coordinator_receipt"

// CoordinatorReceiptEvidence describes a coordinator receipt as trusted
// verification evidence.
func CoordinatorReceiptEvidence(receipt CoordinatorReceipt) string {
	return fmt.Sprintf("daemon-verified coordinator command %q %s of a clean checkout of Git tree %s: %s", receipt.Command, receipt.Where(), receipt.Tree, receipt.Result)
}

// submitReview is a control tool. It serializes the reviewer's structured verdict
// and verification provenance into Control.Report as JSON for the coordinator to
// parse, and stops the review loop. The trusted snapshot identifier and execution
// details come from the reviewer workspace rather than model-supplied arguments.
func submitReview(workspaces ...*Workspace) *gollama.Tool {
	ws := &Workspace{}
	if len(workspaces) > 0 && workspaces[0] != nil {
		ws = workspaces[0]
	}
	return &gollama.Tool{
		Name: "submit_review",
		Description: "Submit one verdict per review: accept when correct/complete, revise for substantive defects, " +
			"ready_to_deploy when the code is correct but criteria needing operational evidence (deploy, run, measure, report) remain; name them in pending_criteria. " +
			"On a later round, give a restated prior ledger finding its id and list prior findings verified fixed in resolved. " +
			"Independent execution requires the receipt_id from that exact source-bound Bash call, including failed checks. " +
			"A check relied on through a daemon-verified coordinator receipt listed for the assigned tree is coordinator_receipt with that receipt_id. " +
			"Classify prior logs as inspected_prior_evidence and checks that could not run as unavailable.",
		Params: obj(map[string]any{
			"verdict": map[string]any{"type": "string", "enum": []string{"accept", "ready_to_deploy", "revise"}, "description": "accept, ready_to_deploy, or revise"},
			"summary": strProp("one-paragraph overall assessment"),
			"pending_criteria": map[string]any{
				"type":        "array",
				"description": "ready_to_deploy only: the acceptance criteria that still need operational evidence after deployment or a run",
				"items":       map[string]any{"type": "string"},
			},
			"findings": map[string]any{
				"type":        "array",
				"description": "specific issues found (empty if none)",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"severity": map[string]any{"type": "string", "enum": []string{"blocker", "major", "minor", "nit"}},
						"message":  map[string]any{"type": "string"},
						"id":       strProp("review ledger id (e.g. F2) of the prior finding this restates; omit for a new finding"),
					},
					"required": []string{"severity", "message"},
				},
			},
			"resolved": map[string]any{
				"type":        "array",
				"description": "review ledger ids of prior findings you verified fixed in this snapshot",
				"items":       map[string]any{"type": "string"},
			},
			"verification": map[string]any{
				"type":        "array",
				"description": "checks/evidence considered, each with truthful provenance and result or unavailability reason",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"classification": map[string]any{"type": "string", "enum": []string{"independently_rebuilt_and_executed", coordinatorReceiptClassification, "inspected_prior_evidence", "unavailable"}},
						"evidence":       map[string]any{"type": "string", "description": "command and result, inspected artifact, or reason unavailable"},
						"receipt_id":     map[string]any{"type": "string", "description": "source-bound Bash receipt for independently executed evidence, or the coordinator receipt for coordinator_receipt"},
					},
					"required": []string{"classification", "evidence"},
				},
			},
		}, "verdict", "summary"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			report, ok := params.(map[string]any)
			if !ok {
				return errResult("submit_review: invalid arguments"), nil
			}
			if report["verdict"] == "ready_to_deploy" && !hasPendingCriterion(report["pending_criteria"]) {
				return errResult("submit_review: ready_to_deploy needs pending_criteria naming the acceptance criteria that still need operational evidence; otherwise submit accept or revise"), nil
			}
			// Only the canonical fields are kept (see bindReviewVerification):
			// a case variant of a key must not override a checked field.
			copy := make(map[string]any, len(reviewReportKeys)+2)
			for _, key := range reviewReportKeys {
				if value, ok := report[key]; ok {
					copy[key] = value
				}
			}
			snapshot, tree := ws.reviewIdentity()
			if _, ok := copy["verification"]; ok {
				copy["verification"] = bindReviewVerification(ws, snapshot, tree, copy["verification"])
			} else {
				copy["verification"] = []map[string]any{{
					"classification": "unavailable",
					"evidence":       "reviewer did not report verification provenance",
				}}
			}
			copy["snapshot_id"] = snapshot
			raw, err := json.Marshal(copy)
			if err != nil {
				return errResult("submit_review: %v", err), nil
			}
			ws.reviewMu.Lock()
			ws.submittedReview = string(raw)
			ws.reviewMu.Unlock()
			return &gollama.ToolResult{Content: "review submitted", Structured: &Control{Stop: true, Report: string(raw)}}, nil
		},
	}
}

// TakeSubmittedReview returns and clears the report of the latest successful
// submit_review call. A reviewer's run report that equals it came from the
// tool, with its validation and trusted snapshot and receipt binding, rather
// than from a plain-text reply.
func (w *Workspace) TakeSubmittedReview() string {
	w.reviewMu.Lock()
	defer w.reviewMu.Unlock()
	report := w.submittedReview
	w.submittedReview = ""
	return report
}

// hasPendingCriterion reports whether value is a list with a non-blank string.
func hasPendingCriterion(value any) bool {
	items, _ := value.([]any)
	for _, item := range items {
		if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}
