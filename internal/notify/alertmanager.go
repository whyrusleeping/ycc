package notify

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxAlertBodyBytes bounds an Alertmanager webhook request body.
const maxAlertBodyBytes = 1 << 20

// AlertGroup is an Alertmanager webhook (version 4) payload: one alert group.
type AlertGroup struct {
	Version           string            `json:"version"`
	Status            string            `json:"status"` // firing | resolved
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []Alert           `json:"alerts"`
}

// Alert is one alert of a group.
type Alert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// ParseAlertGroup decodes an Alertmanager webhook body.
func ParseAlertGroup(data []byte) (AlertGroup, error) {
	var g AlertGroup
	if err := json.Unmarshal(data, &g); err != nil {
		return AlertGroup{}, fmt.Errorf("invalid Alertmanager payload: %v", err)
	}
	if g.Version != "" && g.Version != "4" {
		return AlertGroup{}, fmt.Errorf("unsupported Alertmanager payload version %q", g.Version)
	}
	switch g.Status {
	case "firing", "resolved":
	default:
		return AlertGroup{}, fmt.Errorf("unknown alert group status %q", g.Status)
	}
	if len(g.Alerts) == 0 {
		return AlertGroup{}, errors.New("alert group has no alerts")
	}
	return g, nil
}

// severityRank orders severity labels: 2 pages (urgent, with sound), 1 warns
// (passive, silent), 0 is anything else (active, silent).
func severityRank(sev string) int {
	switch strings.ToLower(sev) {
	case "page", "critical", "crit", "emergency", "error":
		return 2
	case "warning", "warn":
		return 1
	}
	return 0
}

// Message renders the group as one notification for project: the alert name
// with a count as title, the distinct summaries plus the first description as
// body. Firing pages are urgent with sound, warnings passive and silent, and a
// resolved group a short silent follow-up.
func (g AlertGroup) Message(project string) Message {
	alerts := g.alertsWithStatus(g.Status)
	if len(alerts) == 0 {
		alerts = g.Alerts
	}
	name := g.CommonLabels["alertname"]
	if name == "" {
		name = g.GroupLabels["alertname"]
	}
	if name == "" {
		name = alerts[0].Labels["alertname"]
	}
	if name == "" {
		name = "alert"
	}

	msg := Message{Kind: KindAlert, Project: project}
	if project != "" {
		msg.Link = "ycc://project/" + url.PathEscape(project)
	}
	if g.Status == "resolved" {
		msg.Title = name + " resolved"
		if len(alerts) > 1 {
			msg.Title = fmt.Sprintf("%s resolved (%d)", name, len(alerts))
		}
		msg.Priority = PriorityLow
		if s := g.summaries(alerts); len(s) > 0 {
			msg.Body = s[0]
		} else {
			msg.Body = "resolved"
		}
		return msg
	}

	rank := 0
	for _, a := range alerts {
		if r := severityRank(a.Labels["severity"]); r > rank {
			rank = r
		}
	}
	switch rank {
	case 2:
		msg.Priority, msg.Sound = PriorityUrgent, true
	case 1:
		msg.Priority = PriorityLow
	default:
		msg.Priority = PriorityDefault
	}
	msg.Title = fmt.Sprintf("%s (%d firing)", name, len(alerts))
	lines := g.summaries(alerts)
	if d := g.firstDescription(alerts); d != "" {
		lines = append(lines, d)
	}
	if len(lines) == 0 {
		lines = []string{name + " firing"}
	}
	msg.Body = strings.Join(lines, "\n")
	return msg
}

func (g AlertGroup) alertsWithStatus(status string) []Alert {
	var out []Alert
	for _, a := range g.Alerts {
		if a.Status == status {
			out = append(out, a)
		}
	}
	return out
}

// summaries returns the alerts' distinct summary annotations in order,
// falling back to the group's common summary.
func (g AlertGroup) summaries(alerts []Alert) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range alerts {
		s := strings.TrimSpace(a.Annotations["summary"])
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		if s := strings.TrimSpace(g.CommonAnnotations["summary"]); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (g AlertGroup) firstDescription(alerts []Alert) string {
	for _, a := range alerts {
		if d := strings.TrimSpace(a.Annotations["description"]); d != "" {
			return d
		}
	}
	return strings.TrimSpace(g.CommonAnnotations["description"])
}

// AlertIntake is the authenticated Alertmanager webhook endpoint. Token is the
// bearer credential Alertmanager sends; Project resolves the request's
// ?project= value (empty for the configured default) to a project name or
// fails; Notifier delivers the result.
type AlertIntake struct {
	Token    string
	Project  func(name string) (string, error)
	Notifier *Notifier
}

// ServeHTTP accepts one Alertmanager group and pushes one notification for it.
func (h AlertIntake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !bearerMatches(r.Header.Get("Authorization"), h.Token) {
		http.Error(w, "invalid or missing bearer token", http.StatusUnauthorized)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAlertBodyBytes))
	if err != nil {
		http.Error(w, "request body too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	group, err := ParseAlertGroup(data)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	project, err := h.Project(r.URL.Query().Get("project"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	delivered := h.Notifier.Deliver(group.Message(project))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"delivered": delivered})
}

// bearerMatches compares an Authorization header with the expected token in
// constant time. An empty expected token never matches.
func bearerMatches(header, token string) bool {
	if token == "" {
		return false
	}
	got, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}
