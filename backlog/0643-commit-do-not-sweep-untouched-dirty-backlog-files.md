---
id: "0643"
title: 'Commit: do not sweep untouched dirty backlog files whole when line attribution is undecided'
status: done
priority: 2
created: "2026-11-30"
updated: "2026-12-08"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description

Current state: proposed on 2026-11-30 from the parallel agent communication audit (session s_gilded-caribou-3126; the user asked to file the audit recommendations, event 94: "File these please"). Not yet accepted.

On `wheeler` on 2026-11-29–30, at least five `commit` calls (for `wheeler`'s own tasks 0654, 0633, 0606, 0630 and 0621, plus session `s_dainty-banyan-79b7`) swept other sessions' uncommitted `backlog/*.md` edits whole (`included whole, with changes already uncommitted before this session`), triggering a wave of 12-hour apology notices on the project board (`n90`, `n98`, `n101`, `n106`, `n109`).

In `internal/git/changeset.go` (`ChangesFor`, line 569), when `lineVersions` (`internal/git/lines.go`) leaves a baseline-dirty bookkeeping path undecided (`ok == false` from `attr.Lines`) and the file changed again before commit, the `attr.Bookkeeping(path)` branch unconditionally routes the whole file into `preexisting` even when the committing session never edited that file. (Non-bookkeeping shared docs such as `docs/operations.md` and `spec.md` are tracked separately in 0591, line-attribute all docs-layer Markdown.)

## Acceptance criteria

- Identify why `attr.Lines` returns `ok == false` for dirty `backlog/*.md` (and `memory.md`) files edited by concurrent or ended sessions, and prevent `ChangesFor` from sweeping an untouched bookkeeping file whole into `preexisting`.
- When a session commits its own work while unrelated `backlog/*.md` files have uncommitted edits from another live or ended session (including edits made before or during the session), only the committing session's own bookkeeping lines are committed and the unrelated dirty backlog files remain uncommitted in the worktree.
- Regression tests in `internal/git` and `internal/orchestrator` reproduce the baseline-dirty plus concurrent/ended-session edit scenario and verify no sweep-in occurs.
- Spec §7.3 is updated if line-attribution fallback rules change.

## Outcome

Left untouched dirty backlog/memory files out of commits in Changeset.Untouched when line attribution is undecided (0643), alongside 0639 (notice auto-clear/idle expiry/cross-day timestamps), 0641 (lease overlap warnings & idempotent release), 0642 (background-job shell attribution & review paths opt-in), daemon:build health check, tool-boundary polish, and web/iOS analytics + allowance meter + iOS background stream pause, direct project open, and pinned chips. Verified: go vet + go test ./cmd/... ./internal/... + race tests, web build + 600 tests, Mac YccKit 805 tests + clean xcodebuild (0 Swift warnings).

Commit: Audit fixes: concurrency (0639, 0641, 0642, 0643), tool ergonomics, daemon build health, and web/iOS analytics & UX
