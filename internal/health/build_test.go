package health

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/config"
)

// The daemon build check names the revision, its state, the binary and start
// times, and uptime, and is always OK so it never raises an alert.
func TestDaemonCheckReportsBuildAndUptime(t *testing.T) {
	started := time.Date(2026, 12, 6, 9, 10, 0, 0, time.UTC)
	b := buildFacts{
		Revision: "1a2b3c4d5e6f", CommitTime: time.Date(2026, 12, 5, 14, 2, 0, 0, time.UTC), Modified: true,
		GoVersion: "go1.26.10", BinaryTime: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC), Started: started,
	}
	c := daemonCheck(b, started.Add(26*time.Hour+5*time.Minute+30*time.Second))
	want := "Revision 1a2b3c4d5e6f with uncommitted changes, committed 2026-12-05 14:02 UTC; " +
		"binary built 2026-12-06 09:00 UTC; up 1d 2h since 2026-12-06 09:10 UTC; go1.26.10."
	if c.Status != StatusOK || c.Detail != want || c.Remedy != "" {
		t.Fatalf("got %+v\nwant detail %q", c, want)
	}

	c = daemonCheck(buildFacts{Started: started}, started.Add(30*time.Second))
	if c.Status != StatusOK || c.Detail != "Revision unknown (built without VCS info); up under a minute since 2026-12-06 09:10 UTC." {
		t.Fatalf("without build info: %+v", c)
	}
	for d, want := range map[time.Duration]string{
		59 * time.Second:                "under a minute",
		12*time.Minute + 59*time.Second: "12m",
		2*time.Hour + 5*time.Minute:     "2h 5m",
		49 * time.Hour:                  "2d 1h",
	} {
		if got := formatUptime(d); got != want {
			t.Errorf("formatUptime(%v) = %q, want %q", d, got, want)
		}
	}
}

// The build check is live: listed first, never pending, never probed by the
// scheduler, and fresh on every snapshot.
func TestDaemonTargetIsLiveAndFirst(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	if all := Targets(Sources{Registry: config.NewRegistry(&config.Config{})})(); len(all) == 0 || all[0].ID != DaemonID || !all[0].Live {
		t.Fatalf("standard targets = %+v, want the live daemon check first", all)
	}
	m := New(func() []Target { return []Target{daemonTarget()} })
	snap := m.Snapshot()
	if len(snap) != 1 || snap[0].ID != DaemonID || snap[0].Status != StatusOK || snap[0].CheckedAt.IsZero() {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !strings.HasPrefix(snap[0].Detail, "Revision ") || !strings.Contains(snap[0].Detail, "; up ") {
		t.Fatalf("detail = %q", snap[0].Detail)
	}
	m.runDue(context.Background())
	m.Refresh(context.Background())
	if len(m.results) != 0 || len(m.last) != 0 {
		t.Fatalf("live target was scheduled: results=%+v", m.results)
	}
}
