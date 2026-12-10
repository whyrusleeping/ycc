---
id: "0654"
title: Review the "To revisit" web trial with the user (two weeks of use)
status: todo
priority: 2
created: "2026-12-07"
updated: "2026-12-07"
not_before: 2026-12-21T09:00:00Z
depends_on: []
spec_refs:
    - docs/design/web-client.md#To revisit
---

## Description
Current state: todo, deferred until 2026-12-21 (`not_before`); nothing to do before then. Filed by the 0653 work session (s_olive-anchor-b01b) because one of 0653's acceptance criteria required this review task two weeks after the list landed.

Task 0653 shipped the web "To revisit" list on 2026-12-07 as a trial. This task judges it on two weeks of actual use.

## What to do

Go over the actual rows and the analytics with the user:

- Rows: the done marks in each project's `.ycc/session-done-marks.json`, set against the sessions whose turns ended since `baseline_at`.
- Analytics (`ycc analytics --days 14`): the `sessions.done` action, `sessions.done_undo`, and `sessions.open_revisit`. Clicks and the row key carry `from` (`list`, `session`, `row_key`). The open session's registered action records no `from`; it shows up as `via` `shortcut` or `palette`.

Ask the user:

1. Which investigations did the list recover, that he would otherwise have dropped?
2. Which rows were only clearance chores?
3. What still went missing?

## Decision rule

If routine finishes dominate the rows (work-loop follow-ups or quick replies that needed nothing from the user), narrow the entry rule first, before adding anything else. Snooze or notes (0447), a feed of routine completions, and the iOS client wait for this review.

## Acceptance criteria

- The user's answers to the three questions are recorded in this task.
- The outcome is recorded: keep, narrow the rule, or drop. Any follow-up work is filed as a backlog task (proposed unless the user accepts it).

## Work log
- 2026-12-09 groom: added a current-state line (deferred to 2026-12-21; filed under 0653's acceptance criteria by s_olive-anchor-b01b).
