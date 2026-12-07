---
id: "0657"
title: 'Owner-assigned backlog tasks: track human actions as tasks that agent tasks depend on'
status: todo
priority: 2
created: "2026-12-07"
updated: "2026-12-07"
depends_on: []
spec_refs:
    - Backlog
    - Unattended work loop
    - Backlog browser
---

## Description
**Current state:** todo, not started. Decided by the user on 2026-12-07 (s_deft-jaguar-fe8f): owner tasks plus `depends_on`, rather than a `waiting_on`/`needs` field on the blocked task.

## Description
The backlog cannot represent work only the human can do: buying a service, creating accounts, running sudo commands on a host, giving a verdict. Agents mark such tasks `blocked` and write the ask as prose. In wheeler on 2026-12-07, 28 tasks were `blocked` and all of them mention the owner or the user. Examples: 0517 (X scraping pilot, logged-in and datacenter leg) lists "Needs from the owner: research accounts and datacenter egress spend" in its description; 0384 (bootes failed Prometheus units) waits on the owner running sudo commands; 0171 and 0396 wait on owner spot-check verdicts. Consequences:
- Nothing lists what the user has to do; it is found by reading each blocked task.
- Blocks are not structured: 0377 (scraping-tier design) is blocked on 0517 only in prose, with `depends_on: []`, so finishing 0517 would not make it ready.
- The home-menu "blocked — waiting on you" count from 0101 (TUI blocked-task indicator) counts every blocked task, mixing owner asks with external blockers.

Design: a task frontmatter field `assignee: owner` marks a task as the human's. Agent tasks that need it list it in `depends_on`. Completing the owner task (with a short outcome note) makes its dependents ready through the existing dependency gate. `blocked` stays for unscheduled external events no one in the project controls.

## Acceptance criteria
- Spec §6.2 (Backlog) defines `assignee: owner`: an owner task uses the normal statuses, is never ready for the work loop, and is completed by the user with an outcome note that dependents' agents can read. The note names credentials by KEY_ENV (set via `ycc token set`), never their values.
- Spec §9.1 and the loop/agent guidance say that when progress needs the user's action or decision, the agent creates an owner task (or reuses an open one asking for the same thing) and adds it to its task's `depends_on`, instead of marking the task `blocked` with prose. `blocked` remains for external events.
- `create_task` and `update_task` can set the assignee; `list_backlog` shows it and does not report owner tasks as actionable work-loop tasks.
- A "Your tasks" view lists open owner tasks across registered projects, each with the tasks it unblocks (direct and transitive dependents), ordered by that count. The TUI home, web, and iOS clients show it; it replaces 0101's blocked-task count as the "waiting on you" indicator. Completing an owner task with a note is possible from each client.
- Creating an owner task triggers the existing best-effort daemon notification.
- The backlog-groom preset flags `blocked` tasks whose text asks the owner for something, proposing an owner task plus `depends_on` edge.
- Tests cover loop eligibility (owner tasks never ready; dependents become ready when the owner task is done) and the cross-project listing.

## Work log
