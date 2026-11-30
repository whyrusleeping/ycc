---
id: "0643"
title: 'Commit: do not sweep untouched dirty backlog files whole when line attribution is undecided'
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

On `wheeler` on 2026-11-29–30, at least five `commit` calls (for `wheeler`'s own tasks 0654, 0633, 0606, 0630 and 0621, plus session `s_dainty-banyan-79b7`) swept other sessions' uncommitted `backlog/*.md` edits whole (`included whole, with changes already uncommitted before this session`), triggering a wave of 12-hour apology notices on the project board (`n90`, `n98`, `n101`, `n106`, `n109`).

In `internal/git/changeset.go` (`ChangesFor`, line 569), when `lineVersions` (`internal/git/lines.go`) leaves a baseline-dirty bookkeeping path undecided (`ok == false` from `attr.Lines`) and the file changed again before commit, the `attr.Bookkeeping(path)` branch unconditionally routes the whole file into `preexisting` even when the committing session never edited that file. (Non-bookkeeping shared docs such as `docs/operations.md` and `spec.md` are tracked separately in 0591, line-attribute all docs-layer Markdown.)

## Acceptance criteria
- Identify why `attr.Lines` returns `ok == false` for dirty `backlog/*.md` (and `memory.md`) files edited by concurrent or ended sessions, and prevent `ChangesFor` from sweeping an untouched bookkeeping file whole into `preexisting`.
- When a session commits its own work while unrelated `backlog/*.md` files have uncommitted edits from another live or ended session (including edits made before or during the session), only the committing session's own bookkeeping lines are committed and the unrelated dirty backlog files remain uncommitted in the worktree.
- Regression tests in `internal/git` and `internal/orchestrator` reproduce the baseline-dirty plus concurrent/ended-session edit scenario and verify no sweep-in occurs.
- Spec §7.3 is updated if line-attribution fallback rules change.

## Work log

- 2026-11-30 groom: added the session event for the user's request, and marked 0654, 0633, 0606, 0630 and 0621 as `wheeler` task ids (ycc's own 0606, 0621, 0630 and 0633 are unrelated tasks).
