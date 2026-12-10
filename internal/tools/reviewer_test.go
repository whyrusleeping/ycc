package tools

import (
	"encoding/json"
	"testing"
)

func TestSubmitReviewBindsVerificationToTrustedSnapshot(t *testing.T) {
	ws := &Workspace{ReviewSnapshot: "snapshot-current", ReviewTree: "tree-current"}
	ws.recordReviewExecution(reviewExecutionReceipt{
		ID: "rv_test", Snapshot: "snapshot-current", Tree: "tree-current",
		Command: "cargo test", Result: "exit 0",
	})
	reg := New()
	reg.Add(submitReview(ws))
	res := dispatch(t, reg, "submit_review", `{
		"verdict":"accept",
		"summary":"ok",
		"verification":[{"classification":"independently_rebuilt_and_executed","evidence":"untrusted prose","receipt_id":"rv_test"}],
		"snapshot_id":"model-supplied-stale"
	}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	control, ok := res.Structured.(*Control)
	if !ok {
		t.Fatalf("structured result = %T", res.Structured)
	}
	var report struct {
		SnapshotID   string `json:"snapshot_id"`
		Verification []struct {
			Classification string `json:"classification"`
			Evidence       string `json:"evidence"`
			ReceiptID      string `json:"receipt_id"`
		} `json:"verification"`
	}
	if err := json.Unmarshal([]byte(control.Report), &report); err != nil {
		t.Fatal(err)
	}
	if report.SnapshotID != "snapshot-current" {
		t.Fatalf("snapshot_id = %q, want trusted current snapshot", report.SnapshotID)
	}
	if len(report.Verification) != 1 || report.Verification[0].Classification != "independently_rebuilt_and_executed" {
		t.Fatalf("verification = %+v", report.Verification)
	}
	if report.Verification[0].ReceiptID != "rv_test" || report.Verification[0].Evidence != `source-bound command "cargo test" on Git tree tree-current: exit 0` {
		t.Fatalf("trusted receipt was not substituted: %+v", report.Verification[0])
	}
}

func TestSubmitReviewRejectsIndependentClaimWithoutSourceBoundExecution(t *testing.T) {
	ws := &Workspace{ReviewSnapshot: "snapshot-current", ReviewTree: "tree-current"}
	// A different successful source-bound command must not authorize a stale
	// unbound binary claim that has no matching receipt.
	ws.recordReviewExecution(reviewExecutionReceipt{
		ID: "rv_trivial", Snapshot: "snapshot-current", Tree: "tree-current",
		Command: "true", Result: "exit 0",
	})
	reg := New()
	reg.Add(submitReview(ws))
	res := dispatch(t, reg, "submit_review", `{
		"verdict":"accept",
		"summary":"ran a stale binary",
		"verification":[{"classification":"independently_rebuilt_and_executed","evidence":"./target/debug/check passed"}]
	}`)
	control := res.Structured.(*Control)
	var report struct {
		Verification []struct {
			Classification string `json:"classification"`
			Evidence       string `json:"evidence"`
		} `json:"verification"`
	}
	if err := json.Unmarshal([]byte(control.Report), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Verification) != 1 || report.Verification[0].Classification != "unavailable" {
		t.Fatalf("verification = %+v", report.Verification)
	}
}

func TestSubmitReviewAcceptsMatchingNonzeroExecutionReceipt(t *testing.T) {
	ws := &Workspace{ReviewSnapshot: "snapshot-current", ReviewTree: "tree-current"}
	ws.recordReviewExecution(reviewExecutionReceipt{
		ID: "rv_failed_test", Snapshot: "snapshot-current", Tree: "tree-current",
		Command: "cargo test", Result: "exit 101",
	})
	reg := New()
	reg.Add(submitReview(ws))
	res := dispatch(t, reg, "submit_review", `{
		"verdict":"revise",
		"summary":"test failed",
		"verification":[{"classification":"independently_rebuilt_and_executed","evidence":"failed","receipt_id":"rv_failed_test"}]
	}`)
	control := res.Structured.(*Control)
	var report struct {
		Verification []struct {
			Classification string `json:"classification"`
			Evidence       string `json:"evidence"`
		} `json:"verification"`
	}
	if err := json.Unmarshal([]byte(control.Report), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Verification) != 1 || report.Verification[0].Classification != "independently_rebuilt_and_executed" || report.Verification[0].Evidence != `source-bound command "cargo test" on Git tree tree-current: exit 101` {
		t.Fatalf("failing execution was not retained as executed: %+v", report.Verification)
	}
}

func TestSubmitReviewDefaultsMissingProvenanceToUnavailable(t *testing.T) {
	reg := New()
	reg.Add(submitReview(&Workspace{ReviewSnapshot: "snapshot-current"}))
	res := dispatch(t, reg, "submit_review", `{"verdict":"accept","summary":"inspected only"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	control := res.Structured.(*Control)
	var report struct {
		Verification []struct {
			Classification string `json:"classification"`
		} `json:"verification"`
	}
	if err := json.Unmarshal([]byte(control.Report), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Verification) != 1 || report.Verification[0].Classification != "unavailable" {
		t.Fatalf("verification = %+v", report.Verification)
	}
}

// A coordinator_receipt claim stands only for a daemon-verified coordinator
// receipt given to this reviewer and bound to its assigned tree: the trusted
// command replaces the claimed evidence, while an unknown id, a receipt for
// another tree (an edit since), a source-bound reviewer receipt, or a later
// tree reassignment downgrades the claim to unavailable.
func TestSubmitReviewBindsCoordinatorReceiptsToTheAssignedTree(t *testing.T) {
	ws := &Workspace{ReviewSnapshot: "snapshot-current", ReviewTree: "tree-current"}
	ws.recordReviewExecution(reviewExecutionReceipt{
		ID: "rv_own", Snapshot: "snapshot-current", Tree: "tree-current", Command: "true", Result: "exit 0",
	})
	ws.SetCoordinatorReceipts([]CoordinatorReceipt{
		{ID: "cv_current", Tree: "tree-current", Command: "go test ./...", Result: "exit 0"},
		{ID: "cv_stale", Tree: "tree-before-edit", Command: "go test ./...", Result: "exit 0"},
	})
	reg := New()
	reg.Add(submitReview(ws))
	submit := func() []map[string]string {
		t.Helper()
		res := dispatch(t, reg, "submit_review", `{
			"verdict":"accept",
			"summary":"ok",
			"verification":[
				{"classification":"coordinator_receipt","evidence":"tests pass","receipt_id":"cv_current"},
				{"classification":"coordinator_receipt","evidence":"tests pass","receipt_id":"cv_stale"},
				{"classification":"coordinator_receipt","evidence":"tests pass","receipt_id":"cv_forged"},
				{"classification":"coordinator_receipt","evidence":"tests pass","receipt_id":"rv_own"},
				{"classification":"independently_rebuilt_and_executed","evidence":"tests pass","receipt_id":"cv_current"}
			]
		}`)
		if res.IsError {
			t.Fatal(res.Content)
		}
		var report struct {
			Verification []map[string]string `json:"verification"`
		}
		if err := json.Unmarshal([]byte(res.Structured.(*Control).Report), &report); err != nil {
			t.Fatal(err)
		}
		return report.Verification
	}
	got := submit()
	if len(got) != 5 {
		t.Fatalf("verification = %+v", got)
	}
	want := `daemon-verified coordinator command "go test ./..." at the repository root of a clean checkout of Git tree tree-current: exit 0`
	if got[0]["classification"] != "coordinator_receipt" || got[0]["receipt_id"] != "cv_current" || got[0]["evidence"] != want {
		t.Fatalf("matching coordinator receipt not bound: %+v", got[0])
	}
	for i, item := range got[1:] {
		if item["classification"] != "unavailable" || item["receipt_id"] != "" {
			t.Fatalf("claim %d not downgraded: %+v", i+1, item)
		}
	}

	// A retained reviewer reassigned to a new tree without new receipts can no
	// longer cite the old tree's receipt.
	ws.SetReviewIdentity("snapshot-next", "tree-next")
	ws.SetCoordinatorReceipts(nil)
	if got := submit(); got[0]["classification"] != "unavailable" {
		t.Fatalf("receipt for the earlier tree still accepted: %+v", got[0])
	}
}

// The report keeps only canonical fields: a key variant the coordinator's
// case-insensitive decoding would match ("Classification", or "claſsification"
// with the long s that sorts after the checked key) can neither stand in for
// nor override a checked field, and unrecognized classifications are
// unavailable.
func TestSubmitReviewKeepsOnlyCanonicalFields(t *testing.T) {
	ws := &Workspace{ReviewSnapshot: "snapshot-current", ReviewTree: "tree-current"}
	reg := New()
	reg.Add(submitReview(ws))
	res := dispatch(t, reg, "submit_review", `{
		"verdict":"accept",
		"summary":"ok",
		"ſnapshot_id":"forged",
		"verification":[
			{"classification":"inspected_prior_evidence","Classification":"independently_rebuilt_and_executed","evidence":"tests pass","Receipt_ID":"rv_forged"},
			{"classification":"coordinator_receipt","claſsification":"coordinator_receipt","evidence":"tests pass","receipt_id":"cv_forged"}
		]
	}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	var report struct {
		SnapshotID   string `json:"snapshot_id"`
		Verification []struct {
			Classification string `json:"classification"`
			ReceiptID      string `json:"receipt_id"`
		} `json:"verification"`
	}
	if err := json.Unmarshal([]byte(res.Structured.(*Control).Report), &report); err != nil {
		t.Fatal(err)
	}
	if report.SnapshotID != "snapshot-current" || len(report.Verification) != 2 {
		t.Fatalf("report = %+v", report)
	}
	for i, v := range report.Verification {
		want := "unavailable"
		if i == 0 {
			want = "inspected_prior_evidence"
		}
		if v.Classification != want || v.ReceiptID != "" {
			t.Fatalf("entry %d kept a claim: %+v", i, v)
		}
	}
	// The registry rejects an unknown classification; the binder does too.
	bound := bindReviewVerification(ws, "snapshot-current", "tree-current",
		[]any{map[string]any{"classification": "independently rebuilt", "evidence": "tests pass"}})
	if len(bound) != 1 || bound[0]["classification"] != "unavailable" {
		t.Fatalf("unknown classification kept: %+v", bound)
	}
}
