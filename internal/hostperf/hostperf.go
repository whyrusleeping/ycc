// Package hostperf samples host CPU, memory and GPU utilization and keeps the
// last hour of samples in memory.
//
// The daemon runs one History.Run goroutine for its lifetime; RPC handlers
// read snapshots with Samples. Metrics come from Linux /proc, DRM sysfs and
// nvidia-smi. A metric the host cannot report (non-Linux, no GPU, a probe
// failure) is nil in a Sample, never zero.
package hostperf

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Interval is the time between samples.
	Interval = 10 * time.Second
	// Window is how long History retains samples.
	Window = time.Hour

	maxSamples   = int(Window/Interval) + 1
	probeTimeout = 5 * time.Second
)

// Sample is one reading of host metrics. Nil fields were unavailable.
// Samples are shared between readers: treat the pointed-to values as
// immutable.
type Sample struct {
	// Time is the UTC wall-clock time the probe started.
	Time time.Time
	// CPUPercent is the busy share of all CPUs together (0-100) since the
	// previous sample. It is nil on the first sample of a Run and after the
	// kernel's counters go backwards.
	CPUPercent *float64
	// MemoryUsedBytes is MemTotal minus MemAvailable, so reclaimable page
	// cache does not count as used.
	MemoryUsedBytes  *uint64
	MemoryTotalBytes *uint64
	// GPUPercent is the unweighted mean busy percentage (0-100) of every GPU
	// that reported one: NVIDIA GPUs via nvidia-smi and DRM GPUs exposing
	// gpu_busy_percent (e.g. amdgpu). Nil when no GPU reported.
	GPUPercent *float64
}

// History is the retained sample window. The zero value is ready to use.
type History struct {
	mu      sync.Mutex
	samples []Sample // oldest first
}

// Run samples now and then every Interval until ctx is cancelled. Call it
// from a single goroutine.
func (h *History) Run(ctx context.Context) {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	var prev *cpuTimes
	gpuBusy := make(chan struct{}, 1)
	for ctx.Err() == nil {
		s := Sample{Time: time.Now().UTC()}
		if data, err := os.ReadFile("/proc/stat"); err != nil {
			prev = nil
		} else if cur, ok := parseCPU(string(data)); !ok {
			prev = nil
		} else {
			if prev != nil {
				s.CPUPercent = cpuPercent(*prev, cur)
			}
			prev = &cur
		}
		if data, err := os.ReadFile("/proc/meminfo"); err == nil {
			s.MemoryUsedBytes, s.MemoryTotalBytes = parseMem(string(data))
		}
		s.GPUPercent = sampleGPU(ctx, gpuBusy)
		if ctx.Err() != nil {
			return // probes may have been cut short
		}
		h.add(s)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Samples returns the retained samples, oldest first. The slice is the
// caller's; the pointed-to values are shared and must not be modified.
func (h *History) Samples() []Sample {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.samples)
}

// add appends s, keeping the window ordered (samples newer than s, left by a
// wall clock stepping backwards, are dropped) and bounded by age and count.
func (h *History) add(s Sample) {
	h.mu.Lock()
	defer h.mu.Unlock()
	end := len(h.samples)
	for end > 0 && h.samples[end-1].Time.After(s.Time) {
		end--
	}
	h.samples = append(h.samples[:end], s)
	cutoff := s.Time.Add(-Window)
	start := max(0, len(h.samples)-maxSamples)
	for h.samples[start].Time.Before(cutoff) {
		start++
	}
	if start > 0 {
		h.samples = slices.Delete(h.samples, 0, start)
	}
}

type cpuTimes struct{ idle, total uint64 }

// parseCPU reads the aggregate first line of /proc/stat: user nice system
// idle iowait irq softirq steal [guest guest_nice]. Guest time is already
// included in user and nice, so it is left out of the total.
func parseCPU(stat string) (cpuTimes, bool) {
	line, _, _ := strings.Cut(stat, "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuTimes{}, false
	}
	var t cpuTimes
	for i, f := range fields[1:min(len(fields), 9)] {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return cpuTimes{}, false
		}
		t.total += v
		if i == 3 || i == 4 { // idle, iowait
			t.idle += v
		}
	}
	return t, true
}

// cpuPercent is the busy share between two readings, or nil when no time
// passed or the counters went backwards.
func cpuPercent(prev, cur cpuTimes) *float64 {
	if cur.total <= prev.total || cur.idle < prev.idle || cur.idle-prev.idle > cur.total-prev.total {
		return nil
	}
	dTotal := float64(cur.total - prev.total)
	pct := (dTotal - float64(cur.idle-prev.idle)) / dTotal * 100
	return &pct
}

// parseMem returns used and total bytes from /proc/meminfo. Used is nil when
// MemAvailable is missing; both are nil without MemTotal.
func parseMem(meminfo string) (used, total *uint64) {
	var memTotal, memAvail *uint64
	for line := range strings.Lines(meminfo) {
		key, rest, _ := strings.Cut(line, ":")
		var dst **uint64
		switch key {
		case "MemTotal":
			dst = &memTotal
		case "MemAvailable":
			dst = &memAvail
		default:
			continue
		}
		kb, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		if err == nil {
			b := kb * 1024
			*dst = &b
		}
		if memTotal != nil && memAvail != nil {
			break
		}
	}
	if memTotal == nil || *memTotal == 0 {
		return nil, nil
	}
	if memAvail != nil && *memAvail <= *memTotal {
		u := *memTotal - *memAvail
		used = &u
	}
	return used, memTotal
}

// A driver can block even a sysfs file read, which does not take a context.
// Leave at most one such probe in flight and keep recording CPU and memory.
func sampleGPU(parent context.Context, busy chan struct{}) *float64 {
	select {
	case busy <- struct{}{}:
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	result := make(chan *float64, 1)
	go func() {
		defer func() { <-busy }()
		result <- readGPU(ctx)
	}()
	select {
	case v := <-result:
		return v
	case <-ctx.Done():
		return nil
	}
}

// readGPU averages DRM sysfs and nvidia-smi utilization across all GPUs.
func readGPU(ctx context.Context) *float64 {
	var vals []string
	paths, _ := filepath.Glob("/sys/class/drm/card*/device/gpu_busy_percent")
	for _, p := range paths {
		if data, err := os.ReadFile(p); err == nil {
			vals = append(vals, string(data))
		}
	}
	// Preserve DRM readings even when nvidia-smi times out.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=utilization.gpu", "--format=csv,noheader,nounits")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil {
		vals = append(vals, strings.Split(string(out), "\n")...)
	}
	return meanPercent(vals)
}

// meanPercent averages the values that parse as a percentage (0-100),
// skipping placeholders such as nvidia-smi's "[N/A]". Nil if none parse.
func meanPercent(vals []string) *float64 {
	var sum float64
	n := 0
	for _, s := range vals {
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err == nil && v >= 0 && v <= 100 {
			sum += v
			n++
		}
	}
	if n == 0 {
		return nil
	}
	mean := sum / float64(n)
	return &mean
}
