---
id: "0662"
title: Surface elapsed time and enforced wall-clock deadlines to agents
status: done
priority: 2
created: "2026-12-09"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md#7.3
    - spec.md#8
    - spec.md#9.2
---

## Description

Current state: todo, not started. The user accepted it on 2026-12-09 in s_breezy-lemur-ff3c, a review of the "unhobbling agent harnesses" post: "Lets think about giving the model notions of elapsed time where that makes sense, but I'm not worried about telling it budgets" (event 158), then "Lets file backlogs for them all" (event 182). Spend budgets (session and loop cost/token caps) are therefore out of scope; the deadlines here are the existing hard timeouts of watch runs and capture.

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

## Outcome

Agents now see real elapsed time and hard deadlines, always as tool results or tail messages, so system prompts stay cache-stable. Job reports show known runtimes ([job job_1 done, 2m14s]) from this daemon, a supervised exit record, or the recorded elapsed_ms; lost jobs show none. job_output and wait show running ages; wait says how long it waited only at its deadline and documents the 10-minute work-loop shell cap, which the loop prompt also states. Foreground Bash adds [elapsed: …] at 5s or more. A new time_note event gives the current UTC time once per gap of 5 minutes or more, at between-turn checkpoints only. Watch runs state their 1h active-time limit, warn once at 50m, persist active_ms across reopen, and get a follower before launch. Capture states its 5m timeout. Spec §7.3/§9.2 updated. Tests cover all of this; go vet and the full go test ./... pass. Accepted by sol after 5 rounds.

Commit: Surface elapsed time and real deadlines to agents (0662)
