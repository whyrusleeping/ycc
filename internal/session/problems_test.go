package session

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/harnessreport"
	"github.com/whyrusleeping/ycc/internal/notify"
	"github.com/whyrusleeping/ycc/internal/project"
)

func loopToolNames(s *Session) map[string]bool {
	names := map[string]bool{}
	for _, def := range s.currentLoop().Tools.APIDefs() {
		if def.Function != nil {
			names[def.Function.Name] = true
		}
	}
	return names
}

// An unattended session files a report_problem record carrying its session,
// origin, mode and workspace, and keeps going; an attended chat has no
// report_problem tool.
func TestUnattendedSessionFilesProblemReport(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ws := t.TempDir()
	sessionGitAt(t, ws, "init", "-q")
	sessionGitAt(t, ws, "config", "user.name", "t")
	sessionGitAt(t, ws, "config", "user.email", "t@example.invalid")
	sessionGitAt(t, ws, "commit", "-q", "--allow-empty", "-m", "init")
	stub := scriptedToolStub(t, []*[2]string{
		{"report_problem", `{"category":"credentials","summary":"EXA_API_KEY is not set","tool_name":"web_search"}`},
		{"", "Carried on without web search."},
	})
	m := NewManager(stubRegistry(t, stub.URL), ws)
	m.SetProjects(project.NewMemory())
	if _, err := m.AddProject(ws, "proj"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.ReclaimAll)

	s, err := m.Start(Config{Project: "proj", Mode: "pm", Prompt: "groom", Unattended: true, Origin: OriginAutomation})
	if err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, s, 1)
	if !loopToolNames(s)["report_problem"] {
		t.Fatal("unattended session lacks report_problem")
	}
	reports, err := harnessreport.Read(ws, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
	r := reports[0]
	if r.SessionID != s.ID || r.Origin != OriginAutomation || r.Mode != "pm" || r.Workspace != ws ||
		r.Category != "credentials" || r.ToolName != "web_search" || r.Summary != "EXA_API_KEY is not set" {
		t.Fatalf("report = %+v", r)
	}
	if fi, err := os.Stat(harnessreport.Path(ws)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("report file mode: %v, %v", fi, err)
	}
	if idle := eventsOf(s, event.SessionIdle); len(idle) == 0 || !strings.Contains(fmt.Sprint(idle[len(idle)-1].Data["report"]), "Carried on") {
		t.Fatalf("session did not carry on after report_problem: %+v", idle)
	}

	chat, err := m.Start(Config{Project: "proj", Mode: "chat", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitIdleCount(t, chat, 1)
	if loopToolNames(chat)["report_problem"] {
		t.Fatal("attended chat has report_problem")
	}
	if all, _ := harnessreport.Read(ws, time.Time{}); len(all) != 1 {
		t.Fatalf("attended chat filed a report: %+v", all)
	}
}

// The loop's outcome and completion digest count the reports its own sessions
// filed during the loop, by category; other sessions' reports are left out.
func TestWorkLoopDigestCountsHarnessReports(t *testing.T) {
	var ws string
	factory := func(wl *workLoop) func(context.Context) (loopSessRec, bool, error) {
		return func(ctx context.Context) (loopSessRec, bool, error) {
			store := docs.NewStore(ws)
			tasks, _ := store.List()
			id := topReadyTask(tasks)
			if id == "" {
				return loopSessRec{}, false, nil
			}
			_, _ = store.Update(id, func(tk *docs.Task) { tk.Status = docs.StatusDone })
			sid := "sess_" + id
			for _, cat := range []string{"tool", "environment"} {
				if err := harnessreport.Append(ws, harnessreport.Report{SessionID: sid, Origin: OriginWorkLoop, Category: cat, Summary: "friction"}); err != nil {
					t.Error(err)
				}
			}
			if err := harnessreport.Append(ws, harnessreport.Report{SessionID: "s_other_chat", Category: "harness", Summary: "not the loop's"}); err != nil {
				t.Error(err)
			}
			return loopSessRec{id: sid, focus: id, updated: []string{id}}, false, nil
		}
	}
	m, sink, dir := loopTestManager(t, factory)
	ws = dir
	store := docs.NewStore(ws)
	for _, title := range []string{"one", "two"} {
		if _, err := store.Create(title, "", 3, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.StartWorkLoop("demo"); err != nil {
		t.Fatal(err)
	}
	final := waitLoopFinished(t, m, "demo")
	want := "4 harness problem reports (environment 2, tool 2) (`ycc problems`)"
	if !strings.Contains(final.Outcome, want) {
		t.Fatalf("outcome = %q, want it to contain %q", final.Outcome, want)
	}
	m.loopWG.Wait()
	m.notifier.Flush()
	var body string
	for _, r := range sink.all() {
		if r.tags == notify.KindDigest {
			body = r.body
		}
	}
	if !strings.Contains(body, want) {
		t.Fatalf("digest body = %q, want it to contain %q", body, want)
	}
}
