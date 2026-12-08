package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/jobs"
)

func TestDispatchRejectsInvalidDestructiveArguments(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)
	path := filepath.Join(root, "existing.txt")
	const original = "keep this text"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		tool  string
		args  string
		field string
	}{
		{"Write missing content", "Write", `{"file_path":"existing.txt"}`, "content"},
		{"Write non-string content", "Write", `{"file_path":"existing.txt","content":false}`, "content"},
		{"Edit missing replacement", "Edit", `{"file_path":"existing.txt","old_string":"keep"}`, "new_string"},
		{"Edit non-string replacement", "Edit", `{"file_path":"existing.txt","old_string":"keep","new_string":7}`, "new_string"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res := dispatch(t, reg, test.tool, test.args)
			if !res.IsError || !strings.Contains(res.Content, test.field) {
				t.Fatalf("result = %q (error=%v), want field-specific validation error", res.Content, res.IsError)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != original {
				t.Fatalf("invalid call changed file: content=%q err=%v", got, err)
			}
		})
	}
}

func TestDispatchAllowsExplicitEmptyDestructiveStrings(t *testing.T) {
	root := t.TempDir()
	reg := workerReg(root)

	path := filepath.Join(root, "edit.txt")
	if err := os.WriteFile(path, []byte("remove me"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := dispatch(t, reg, "Edit", `{"file_path":"edit.txt","old_string":"remove me","new_string":""}`)
	if res.IsError {
		t.Fatalf("empty Edit replacement rejected: %s", res.Content)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatalf("edited file = %q, err=%v", data, err)
	}
}

func TestDispatchRejectsNullArgumentRoot(t *testing.T) {
	calls := 0
	reg := New()
	reg.Add(&gollama.Tool{
		Name:   "optional_only",
		Params: Obj(map[string]any{"enabled": BoolProp("optional flag")}),
		Call: func(_ context.Context, _ any) (*gollama.ToolResult, error) {
			calls++
			return OkResult("called"), nil
		},
	})

	res := dispatch(t, reg, "optional_only", `null`)
	if !res.IsError || !strings.Contains(res.Content, "JSON object") {
		t.Fatalf("null result = %q (error=%v), want object validation error", res.Content, res.IsError)
	}
	if calls != 0 {
		t.Fatalf("null arguments reached handler %d time(s)", calls)
	}

	res = dispatch(t, reg, "optional_only", `{}`)
	if res.IsError || calls != 1 {
		t.Fatalf("empty object result = %q (error=%v), calls=%d", res.Content, res.IsError, calls)
	}
}

func TestDispatchValidatesNestedCollectionsAndEnums(t *testing.T) {
	reg := New()
	reg.Add(submitReview())

	for _, test := range []struct {
		name  string
		args  string
		field string
	}{
		{
			"nested item type",
			`{"verdict":"revise","summary":"bad finding","findings":[{"severity":"major","message":9}]}`,
			"findings[0].message",
		},
		{
			"nested required field",
			`{"verdict":"revise","summary":"bad finding","findings":[{"severity":"major"}]}`,
			"findings[0].message",
		},
		{
			"top-level enum",
			`{"verdict":"maybe","summary":"uncertain","findings":[]}`,
			"verdict",
		},
		{
			"nested enum",
			`{"verdict":"revise","summary":"bad finding","findings":[{"severity":"urgent","message":"fix"}]}`,
			"findings[0].severity",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := dispatch(t, reg, "submit_review", test.args)
			if !res.IsError || !strings.Contains(res.Content, test.field) {
				t.Fatalf("result = %q (error=%v), want validation error for %s", res.Content, res.IsError, test.field)
			}
			if ControlOf(res) != nil {
				t.Fatal("invalid review reached handler")
			}
		})
	}
}

func TestDispatchValidatesBoundsAndBooleanWithoutExecuting(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	reg := New()
	reg.Add(Worker(&Workspace{Root: root, Jobs: jobs.NewRegistry()})...)

	for _, test := range []struct {
		name string
		args string
	}{
		{"below minimum", `{"command":"touch ran","timeout_s":0}`},
		{"above maximum", `{"command":"touch ran","timeout_s":3601}`},
		{"background below minimum", `{"command":"touch ran","run_in_background":true,"timeout_s":0}`},
		{"string boolean", `{"command":"touch ran","run_in_background":"true"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := dispatch(t, reg, "Bash", test.args)
			if !res.IsError {
				t.Fatalf("invalid call succeeded: %q", res.Content)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("invalid call executed command; stat err=%v", err)
			}
		})
	}
}

func TestDispatchRejectsLeakedInvalidSibling(t *testing.T) {
	reg := New()
	reg.Add(&gollama.Tool{
		Name: "repaired",
		Params: Obj(map[string]any{
			"message": StrProp("message"),
			"count":   map[string]any{"type": "integer"},
		}, "message", "count"),
		Call: func(_ context.Context, _ any) (*gollama.ToolResult, error) {
			t.Fatal("invalid repaired call reached handler")
			return nil, nil
		},
	})
	res := dispatch(t, reg, "repaired", `{"message":"hello</message><parameter name=\"count\">not-a-number"}`)
	if !res.IsError || !strings.Contains(res.Content, "count") || !strings.Contains(res.Content, "resend") {
		t.Fatalf("result = %q (error=%v)", res.Content, res.IsError)
	}
}

// An over-cap Bash timeout points at background jobs (which have no runtime
// limit) when this Bash offers them, and an over-cap Search context points at
// Read; under-minimum values and Bash without background get no such advice.
func TestDispatchBoundsErrorsSuggestAlternatives(t *testing.T) {
	root := t.TempDir()
	withJobs := New()
	withJobs.Add(Worker(&Workspace{Root: root, Jobs: jobs.NewRegistry()})...)
	noJobs := workerReg(root)
	for _, test := range []struct {
		name     string
		reg      *Registry
		tool     string
		args     string
		want     string
		withHint bool
	}{
		{"bash over cap", withJobs, "Bash", `{"command":"true","timeout_s":7200}`, "run_in_background: true and omit timeout_s", true},
		{"background bash over cap", withJobs, "Bash", `{"command":"true","run_in_background":true,"timeout_s":7200}`, "no runtime limit", true},
		{"bash under minimum", withJobs, "Bash", `{"command":"true","timeout_s":0}`, "run_in_background", false},
		{"bash without background", noJobs, "Bash", `{"command":"true","timeout_s":7200}`, "run_in_background", false},
		{"search over cap", noJobs, "Search", `{"pattern":"x","context":20}`, "Read the file with offset/limit", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := dispatch(t, test.reg, test.tool, test.args)
			if !res.IsError || !strings.Contains(res.Content, "must be") {
				t.Fatalf("result = %q (error=%v), want a bounds error", res.Content, res.IsError)
			}
			if got := strings.Contains(res.Content, test.want); got != test.withHint {
				t.Fatalf("result = %q, contains %q = %v, want %v", res.Content, test.want, got, test.withHint)
			}
		})
	}
	// The handlers give the same advice when called without schema validation.
	for _, tool := range Worker(&Workspace{Root: root}) {
		if tool.Name != "Search" {
			continue
		}
		res, _ := tool.Call(context.Background(), map[string]any{"pattern": "x", "context": float64(11)})
		if !res.IsError || !strings.Contains(res.Content, "got 11") || !strings.Contains(res.Content, "Read the file") {
			t.Fatalf("Search handler context=11: %q", res.Content)
		}
	}
	if res := bashTimeoutError(7200, true); !res.IsError || !strings.Contains(res.Content, "got 7200") || !strings.Contains(res.Content, "no runtime limit") {
		t.Fatalf("bash handler timeout error: %q", res.Content)
	}
}
