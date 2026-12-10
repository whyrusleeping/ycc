package session

import (
	"fmt"
	"time"

	"github.com/whyrusleeping/ycc/internal/harnessreport"
)

// recordProblemReport appends a report_problem record for session id to the
// project's report file in its primary tree, so a workstream session's reports
// land with the project's.
func (m *Manager) recordProblemReport(absWS, id, origin, mode string, r harnessreport.Report) (string, error) {
	r.Time = time.Now()
	r.SessionID, r.Origin, r.Mode, r.Workspace = id, origin, mode, absWS
	root := m.primaryTreeFor(absWS)
	if err := harnessreport.Append(root, r); err != nil {
		return "", err
	}
	return fmt.Sprintf("recorded a %s problem report in %s for the project owner; carry on with the work", r.Category, harnessreport.Path(root)), nil
}

// harnessReportLine summarizes the problem reports the loop's sessions filed
// since the loop started, or "" when there are none or the file is unreadable.
func (wl *workLoop) harnessReportLine() string {
	wl.mu.Lock()
	ids := map[string]bool{}
	for _, s := range wl.sessions {
		ids[s.id] = true
	}
	for _, w := range wl.waiters {
		ids[w.id] = true
	}
	since := wl.startedAt
	wl.mu.Unlock()
	reports, err := harnessreport.Read(wl.m.primaryTreeFor(wl.workspace), since)
	if err != nil {
		return ""
	}
	var mine []harnessreport.Report
	for _, r := range reports {
		if ids[r.SessionID] && r.SessionID != "" {
			mine = append(mine, r)
		}
	}
	if line := harnessreport.CountLine(mine); line != "" {
		return line + " (`ycc problems`)"
	}
	return ""
}
