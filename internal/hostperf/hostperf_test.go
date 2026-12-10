package hostperf

import (
	"context"
	"testing"
	"time"
)

func TestParseCPUAndPercent(t *testing.T) {
	prev, ok := parseCPU("cpu  100 10 50 800 40 0 0 0 7 3\ncpu0 1 2 3 4 5 6 7 8 0 0\n")
	if !ok || prev != (cpuTimes{idle: 840, total: 1000}) { // guest excluded
		t.Fatalf("parseCPU = %+v, %v", prev, ok)
	}
	for _, bad := range []string{"", "cpu0 1 2 3 4\n", "cpu 1 2 3\n", "cpu 1 x 3 4\n"} {
		if _, ok := parseCPU(bad); ok {
			t.Errorf("parseCPU(%q) ok", bad)
		}
	}
	if got := cpuPercent(prev, cpuTimes{idle: 870, total: 1200}); got == nil || *got != 85 {
		t.Errorf("cpuPercent = %v, want 85", got)
	}
	for _, cur := range []cpuTimes{{840, 1000}, {700, 1100}, {900, 900}, {1200, 1100}} {
		if got := cpuPercent(prev, cur); got != nil {
			t.Errorf("cpuPercent(%+v) = %v, want nil", cur, *got)
		}
	}
}

func TestParseMem(t *testing.T) {
	used, total := parseMem("MemTotal:       1000 kB\nMemFree:  100 kB\nMemAvailable:    400 kB\n")
	if used == nil || *used != 600*1024 || total == nil || *total != 1000*1024 {
		t.Fatalf("parseMem = %v, %v", used, total)
	}
	if used, total := parseMem("MemTotal: 1000 kB\n"); used != nil || total == nil {
		t.Errorf("total only = %v, %v", used, total)
	}
	for _, bad := range []string{"", "MemAvailable: 1 kB\n", "MemTotal: 0 kB\n"} {
		if used, total := parseMem(bad); used != nil || total != nil {
			t.Errorf("parseMem(%q) = %v, %v", bad, used, total)
		}
	}
}

func TestMeanPercent(t *testing.T) {
	// sysfs values plus nvidia-smi output with an unavailable GPU.
	if got := meanPercent([]string{"20\n", "60\n", "70", "[N/A]", "", "150", "NaN"}); got == nil || *got != 50 {
		t.Errorf("meanPercent = %v, want 50", got)
	}
	if got := meanPercent([]string{"No devices were found", ""}); got != nil {
		t.Errorf("meanPercent with no GPUs = %v, want nil", *got)
	}
}

func TestHistoryRetention(t *testing.T) {
	var h History
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 2 * maxSamples {
		h.add(Sample{Time: start.Add(time.Duration(i) * Interval)})
	}
	got := h.Samples()
	if len(got) != maxSamples || got[len(got)-1].Time.Sub(got[0].Time) != Window {
		t.Fatalf("kept %d samples spanning %v", len(got), got[len(got)-1].Time.Sub(got[0].Time))
	}

	// Age: a gap evicts everything older than Window, whatever the count.
	last := got[len(got)-1].Time
	h.add(Sample{Time: last.Add(Window - Interval/2)})
	if got := h.Samples(); len(got) != 2 || !got[0].Time.Equal(last) {
		t.Fatalf("after gap: %v", got)
	}

	// Count: samples closer together than Interval are capped.
	h = History{}
	for i := range maxSamples + 5 {
		h.add(Sample{Time: start.Add(time.Duration(i) * time.Second)})
	}
	if got := h.Samples(); len(got) != maxSamples || !got[0].Time.Equal(start.Add(5*time.Second)) {
		t.Fatalf("count cap: %d samples from %v", len(got), got[0].Time)
	}

	// A wall clock stepping back drops the now-future samples, keeping order.
	step := start.Add(99500 * time.Millisecond)
	h.add(Sample{Time: step})
	got = h.Samples()
	for i := 1; i < len(got); i++ {
		if !got[i].Time.After(got[i-1].Time) {
			t.Fatalf("out of order at %d: %v, %v", i, got[i-1].Time, got[i].Time)
		}
	}
	if n := len(got); n != 96 || !got[n-1].Time.Equal(step) {
		t.Fatalf("after clock step: %d samples ending %v", n, got[n-1].Time)
	}

	// Snapshots do not alias the history, which add rewrites in place.
	h.add(Sample{Time: start.Add(50 * time.Second)})
	if !got[46].Time.Equal(start.Add(51*time.Second)) || len(h.Samples()) != 47 {
		t.Fatal("snapshot changed by a later add")
	}
}

func TestRunCancelled(t *testing.T) {
	var h History
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.Run(ctx)
	if got := h.Samples(); len(got) != 0 {
		t.Fatalf("cancelled Run recorded %d samples", len(got))
	}
}
