---
id: "0639"
title: 'Session notices: auto-clear on commit, idle expiry, and cross-day timestamps'
status: done
priority: 2
created: "2026-11-30"
updated: "2026-12-08"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description
Current state: done on 2026-12-08 (accepted during the cross-project concurrency & usage audit follow-up).

Spec §7.3 keeps any quiet session with an active session notice in session listings and notice-board deliveries until the session stops or clears the notice. In the 2026-11-20–30 audit across `ycc` (134 sessions) and `wheeler` (359 sessions), 55% of `wheeler` sessions and 20% of `ycc` sessions that set a session notice left it set when going idle. On `wheeler` (2026-11-29 23:30 UTC, `s_ashen-dove-2698`), 19 of 24 listed session notices had been idle over 1 hour, 13 over 24 hours (up to 47.3 hours), and 12 had already committed. On `ycc`, `s_ochre-beetle-723c` and `s_rustic-ferret-9cdb` stayed broadcast 44–47 hours after committing `add0da37` and `a238e4bf`. Rendered timestamps omit the date (`set 01:38 UTC`), making multi-day-old notices look recent.

## Acceptance criteria
- A successful `commit` clears the session's active session notice automatically (a subsequent `notice(text)` call in the same session still sets a new one).
- Quiet sessions with no running background job and no held lease drop out of session-notice broadcasts and `list_sessions` / `list_backlog` listings after an inactivity cutoff (e.g., 1–2 hours; exact cutoff settled in spec §7.3).
- Session-notice timestamps include the date or relative age once older than ~12 hours or from an earlier UTC day.
- Unit and integration tests cover auto-clear on commit, idle expiry with and without active jobs or leases, and cross-day timestamp formatting.
- Spec §7.3 is updated to match.

## Outcome

Successful chat commits without a task now clear the session's active session notice alongside task-finalizing commits; quiet sessions without running jobs or held leases drop out of session-notice broadcasts, listings, and `ListProjectNotices` intents after 2 hours idle (reappearing if active again); notice and lease timestamps include `YYYY-MM-DD HH:MM UTC` once 12 hours old or from an earlier UTC day. Updated `spec.md` §7.3 and verified with `go test -race ./internal/session/... ./internal/orchestrator/...`.
