---
id: "0662"
title: Surface elapsed time and enforced wall-clock deadlines to agents
status: todo
priority: 2
created: "2026-12-09"
updated: "2026-12-09"
depends_on: []
spec_refs:
    - spec.md#7.3
    - spec.md#8
    - spec.md#9.2
---

## Description
Give agents accurate elapsed-time and real wall-clock deadline signals without breaking provider prompt caching or adding artificial countdowns to unbounded sessions.

All dynamic timing information must appear in tail messages or tool results (never in the system prompt or by mutating earlier turns).

## Acceptance criteria
- `jobs.Report` and `FormatJobReport` (`internal/tools/jobs.go`) include elapsed duration on finished job reports (e.g. `[job job_1 done, 2m14s]`), and `job_output` includes running elapsed time on in-flight jobs.
- `wait` timeout responses include each still-running job's total elapsed runtime, and the `wait` tool description / work-loop prompt documents `loopShellWaitCap` (10m) rather than silently clamping `timeout_s`.
- Foreground `Bash` appends elapsed duration when a command takes at least a short threshold (e.g. 5s) so agents see build/test latency without cluttering trivial commands.
- Watch runs (`internal/session/watch.go`) state the 1-hour active-time limit (`watchRunTimeout`, pausing during `ask_user`) in `watchRunContext`, and inject one near-deadline checkpoint warning (e.g. at 50m active time) so a long run can file a partial `watch_report` instead of being hard-stopped.
- Capture (`internal/orchestrator/capture.go`) states `CaptureTimeout` (5m) alongside `captureMaxTurns` in its prompt.
- Sessions resuming after a noticeable gap (`job_notified`, answered `ask_user`, or `session_reopened`) include the current UTC timestamp and elapsed gap since the prior turn.
- Tests cover formatted durations, watch near-deadline checkpoint delivery, and prompt-cache prefix stability (system prompt unchanged across turns).

## Work log
