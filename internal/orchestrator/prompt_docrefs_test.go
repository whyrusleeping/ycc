package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Prompts name CONTRIBUTING.md and docs/design/doc-style.md only when the
// workspace has them, so agents elsewhere do not probe for missing files.
func TestPromptsNameOptionalProjectDocsOnlyWhenPresent(t *testing.T) {
	// The adapted clauses must stay in the prompt text they adapt.
	for name, pair := range map[string][2]string{
		"changeGuidance":           {changeGuidance, contributingClause},
		"projectDocsGuidance":      {projectDocsGuidance, docStyleClause},
		"backlogGroomPresetPrompt": {backlogGroomPresetPrompt, groomStyleClause},
	} {
		if !strings.Contains(pair[0], pair[1]) {
			t.Fatalf("%s no longer contains %q", name, pair[1])
		}
	}

	bare := t.TempDir()
	full := t.TempDir()
	if err := os.MkdirAll(filepath.Join(full, "docs", "design"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{contributingFile, docStyleFile} {
		if err := os.WriteFile(filepath.Join(full, filepath.FromSlash(rel)), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A directory of that name is not the file.
	dirOnly := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirOnly, contributingFile), 0o755); err != nil {
		t.Fatal(err)
	}

	prompts := func(root string) map[string]string {
		return map[string]string{
			"chat":     sys(chatModeSystem, false, root),
			"work":     sys(coordinatorSystem, false, root),
			"pm":       sys(pmModeSystem, false, root),
			"impl":     sys(implementerSystem, false, root),
			"reviewer": inspectSys(reviewerSystemFocused(""), root),
			"groom":    BacklogAutoGroomPrompt(root, 3, []string{"0001"}, 0),
		}
	}
	for _, root := range []string{bare, dirOnly, ""} {
		for name, p := range prompts(root) {
			if strings.Contains(p, contributingFile) || strings.Contains(p, "doc-style") {
				t.Errorf("%s prompt without the docs (root %q) names them:\n%s", name, root, p)
			}
			if name != "groom" && !strings.Contains(p, noContributingClause) {
				t.Errorf("%s prompt without CONTRIBUTING.md lost the conventions sentence", name)
			}
		}
	}
	for name, p := range prompts(full) {
		if name != "groom" && !strings.Contains(p, contributingClause) {
			t.Errorf("%s prompt with CONTRIBUTING.md does not name it", name)
		}
		if (name == "chat" || name == "work" || name == "pm" || name == "groom") && !strings.Contains(p, docStyleFile) {
			t.Errorf("%s prompt with doc-style.md does not name it", name)
		}
		if strings.Contains(p, "when present.") || strings.Contains(p, "(when the project has it)") {
			t.Errorf("%s prompt hedges on a file that exists", name)
		}
	}
	if g := BacklogAutoGroomPrompt(bare, 3, nil, 0); !strings.Contains(g, "Groom this project's backlog as a fresh reader. Edit only") {
		t.Errorf("groom prompt without doc-style.md:\n%s", g)
	}

	for root, want := range map[string]bool{bare: false, full: true} {
		d := depsFor(t)
		d.Workspace = root
		for _, desc := range []string{createTask(d).Description, captureCreateTask(d).Description} {
			if got := strings.Contains(desc, docStyleFile); got != want {
				t.Errorf("create_task description names doc-style = %v, want %v: %q", got, want, desc)
			}
		}
	}
}
