package notify

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/whyrusleeping/ycc/internal/config"
)

const pageFiring = `{
  "version": "4", "status": "firing", "receiver": "ycc",
  "groupLabels": {"alertname": "DiskFull"},
  "commonLabels": {"alertname": "DiskFull", "severity": "page"},
  "commonAnnotations": {},
  "alerts": [
    {"status": "firing", "labels": {"alertname": "DiskFull", "severity": "page", "instance": "a"},
     "annotations": {"summary": "/ is 97% full on a", "description": "Free space below 3% for 10m."}},
    {"status": "firing", "labels": {"alertname": "DiskFull", "severity": "page", "instance": "b"},
     "annotations": {"summary": "/ is 98% full on b", "description": "Second description."}}
  ]
}`

const warnFiring = `{
  "version": "4", "status": "firing",
  "commonLabels": {"alertname": "SlowScrape", "severity": "warn"},
  "commonAnnotations": {"summary": "scrape took 40s"},
  "alerts": [{"status": "firing", "labels": {"alertname": "SlowScrape", "severity": "warn"}, "annotations": {}}]
}`

const pageResolved = `{
  "version": "4", "status": "resolved",
  "commonLabels": {"alertname": "DiskFull", "severity": "page"},
  "alerts": [{"status": "resolved", "labels": {"alertname": "DiskFull", "severity": "page"},
              "annotations": {"summary": "/ is 97% full on a"}}]
}`

func mustGroup(t *testing.T, body string) AlertGroup {
	t.Helper()
	g, err := ParseAlertGroup([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestAlertGroupMessages(t *testing.T) {
	page := mustGroup(t, pageFiring).Message("wheeler")
	if page.Kind != KindAlert || page.Priority != PriorityUrgent || !page.Sound {
		t.Fatalf("page = %+v", page)
	}
	if page.Title != "DiskFull (2 firing)" {
		t.Fatalf("page title = %q", page.Title)
	}
	if page.Body != "/ is 97% full on a\n/ is 98% full on b\nFree space below 3% for 10m." {
		t.Fatalf("page body = %q", page.Body)
	}
	if page.Link != "ycc://project/wheeler" || page.Project != "wheeler" {
		t.Fatalf("page link = %q project %q", page.Link, page.Project)
	}

	warn := mustGroup(t, warnFiring).Message("wheeler")
	if warn.Priority != PriorityLow || warn.Sound || warn.Title != "SlowScrape (1 firing)" || warn.Body != "scrape took 40s" {
		t.Fatalf("warn = %+v", warn)
	}

	resolved := mustGroup(t, pageResolved).Message("wheeler")
	if resolved.Priority != PriorityLow || resolved.Sound || resolved.Title != "DiskFull resolved" || resolved.Body != "/ is 97% full on a" {
		t.Fatalf("resolved = %+v", resolved)
	}
	if lvl := interruptionLevel(warn.Priority); lvl != "passive" {
		t.Fatalf("warn interruption level %q", lvl)
	}
	if lvl := interruptionLevel(page.Priority); lvl != "time-sensitive" {
		t.Fatalf("page interruption level %q", lvl)
	}
}

func TestParseAlertGroupRejectsBadPayloads(t *testing.T) {
	for _, body := range []string{
		`not json`,
		`{"version":"3","status":"firing","alerts":[{}]}`,
		`{"version":"4","status":"pending","alerts":[{}]}`,
		`{"version":"4","status":"firing","alerts":[]}`,
	} {
		if _, err := ParseAlertGroup([]byte(body)); err == nil {
			t.Errorf("ParseAlertGroup(%s) succeeded", body)
		}
	}
}

func TestAlertIntakeHandler(t *testing.T) {
	hook := newSink(t)
	n := New(config.Notify{URL: hook.URL, MuteProjects: []string{"quiet"}}, nil)
	h := AlertIntake{
		Token: "s3cret",
		Project: func(name string) (string, error) {
			if name == "" {
				return "wheeler", nil
			}
			return name, nil
		},
		Notifier: n,
	}
	post := func(auth, query, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/hooks/alertmanager"+query, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := post("", "", pageFiring); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no auth: %d", rec.Code)
	}
	if rec := post("Bearer wrong", "", pageFiring); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	if rec := post("Bearer s3cret", "", "{}"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad body: %d", rec.Code)
	}
	rec := post("Bearer s3cret", "", pageFiring)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"delivered":true`) {
		t.Fatalf("page: %d %s", rec.Code, rec.Body)
	}
	rec = post("Bearer s3cret", "?project=quiet", warnFiring)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"delivered":false`) {
		t.Fatalf("muted project: %d %s", rec.Code, rec.Body)
	}
	n.Flush()
	got := hook.all()
	if len(got) != 1 {
		t.Fatalf("webhook got %d posts, want 1 (muted project skipped)", len(got))
	}
	if got[0].title != "DiskFull (2 firing)" || got[0].priority != PriorityUrgent || got[0].tags != KindAlert ||
		got[0].click != "ycc://project/wheeler" {
		t.Fatalf("webhook post = %+v", got[0])
	}
}
