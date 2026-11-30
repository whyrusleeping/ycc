---
id: "0642"
title: 'Shell attribution: stop background jobs from unattributing foreground writes and allow review opt-in'
status: proposed
priority: 2
created: "2026-11-30"
updated: "2026-11-30"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description
Current state: proposed on 2026-11-30 from the parallel agent communication audit (session s_gilded-caribou-3126; the user asked to file the audit recommendations, event 94: "File these please"). Not yet accepted.

After 0627 (drop `release_claim`; unattributed concurrent shell writes), `internal/workspacelease/shells.go` (`BeginShell`/`EndShell`) treats any other session's running background job as an overlapping shell in the worktree (`internal/tools/shellclaims.go`). On `wheeler`, where `max_waiting = 8` keeps remote SSH/monitoring/soak background jobs running nearly continuously, 141 of 143 post-0627 `[shell attribution]` warnings were triggered by `(background job)` overlaps, producing 30 `UNATTRIBUTED — excluded` hits across 28 sessions.

Because unattributed paths are omitted from review snapshots as well as default commit scopes, sessions whose writes or deletions happened in a shell had code excluded from review. For example, `s_arid-crane-4cd9` (2026-11-29) had all code changes excluded from its review snapshot, rewrote 24 files identically with `Write` to re-claim them, and still could not attribute `rm vlegacy.py`. This re-introduces the background-job interference that 0609 (narrowest-window shell attribution) previously addressed.

## Acceptance criteria
- Non-writing background jobs (such as remote SSH, soak timers, or read-only monitors) do not cause concurrent foreground shell writes in other sessions to become unattributed (either by restoring 0609's rule that background jobs do not overlap foreground shells, or by only treating a background job as a co-writer once it has dirtied the worktree).
- Coordinators have an explicit way to opt legitimate unattributed shell-written or deleted paths into the review snapshot (not only `commit.paths`), so sessions do not have to rewrite files via `Write`.
- Tests cover foreground shell writes and deletions while another session runs a background job, genuine concurrent foreground shell overlap, and opting unattributed paths into review.
- Spec §7.3 is updated to match.

## Work log

- 2026-11-30 groom: added the session event for the user's request to file the audit recommendations.
