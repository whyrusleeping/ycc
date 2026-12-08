package health

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// DaemonID is the check id reporting the running daemon's build and uptime.
const DaemonID = "daemon:build"

// buildFacts identifies the running daemon binary.
type buildFacts struct {
	Revision   string    // short VCS revision; empty when built without VCS info
	CommitTime time.Time // vcs.time: the revision's commit time
	Modified   bool      // vcs.modified: built from a tree with uncommitted changes
	GoVersion  string
	BinaryTime time.Time // the executable's modification time: when it was built or installed
	Started    time.Time
}

// running is read once at process start, so a binary replaced on disk later
// (a pending redeploy) does not change what the running daemon reports.
var running = readBuildFacts()

func readBuildFacts() buildFacts {
	b := buildFacts{GoVersion: runtime.Version(), Started: time.Now()}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.GoVersion != "" {
			b.GoVersion = info.GoVersion
		}
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				b.Revision = s.Value
				if len(b.Revision) > 12 {
					b.Revision = b.Revision[:12]
				}
			case "vcs.time":
				b.CommitTime, _ = time.Parse(time.RFC3339, s.Value)
			case "vcs.modified":
				b.Modified = s.Value == "true"
			}
		}
	}
	if exe, err := os.Executable(); err == nil {
		if fi, err := os.Stat(exe); err == nil {
			b.BinaryTime = fi.ModTime()
		}
	}
	return b
}

// daemonTarget reports which build the daemon is running and for how long. It
// is informational and local, so it is live (computed on every snapshot) and
// always OK: it must never raise an alert or mask a real one.
func daemonTarget() Target {
	return Target{
		ID: DaemonID, Label: "Daemon build", Live: true,
		Run: func(context.Context) Check { return daemonCheck(running, time.Now()) },
	}
}

func daemonCheck(b buildFacts, now time.Time) Check {
	var parts []string
	rev := "Revision unknown (built without VCS info)"
	if b.Revision != "" {
		rev = "Revision " + b.Revision
		if b.Modified {
			rev += " with uncommitted changes"
		}
		if !b.CommitTime.IsZero() {
			rev += ", committed " + formatStamp(b.CommitTime)
		}
	}
	parts = append(parts, rev)
	if !b.BinaryTime.IsZero() {
		parts = append(parts, "binary built "+formatStamp(b.BinaryTime))
	}
	if !b.Started.IsZero() {
		parts = append(parts, "up "+formatUptime(now.Sub(b.Started))+" since "+formatStamp(b.Started))
	}
	if b.GoVersion != "" {
		parts = append(parts, b.GoVersion)
	}
	return Check{Status: StatusOK, Detail: strings.Join(parts, "; ") + "."}
}

func formatStamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

func formatUptime(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	d = d.Truncate(time.Minute)
	days, hours, mins := int(d/(24*time.Hour)), int(d/time.Hour)%24, int(d/time.Minute)%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}
