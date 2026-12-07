---
id: "0658"
title: 'Wheeler: convert owner-blocked tasks to owner tasks with depends_on edges'
status: todo
priority: 3
created: "2026-12-07"
updated: "2026-12-07"
depends_on:
    - "0657"
spec_refs:
    - Backlog
---

## Description
**Current state:** todo, waits on 0657 (owner-assigned backlog tasks). Requested by the user on 2026-12-07 (s_deft-jaguar-fe8f) as the follow-up to 0657.

## Description
Delivers 0657's model to an existing backlog. It is a separate task because it edits another project (~/code/wheeler) and needs the user's approval of each conversion, not code review. On 2026-12-07 wheeler had 28 `blocked` tasks, all mentioning the owner or the user, with the asks in prose (e.g. 0517, X scraping pilot logged-in and datacenter leg: research accounts and datacenter egress spend) and blocks between tasks unrecorded (0377, scraping-tier design, blocked on 0517 with empty `depends_on`).

## Acceptance criteria
- Each wheeler `blocked` task is classified as waiting on an owner action, an owner decision, another task, or an external event, with the evidence (task text, work log) cited.
- For owner actions and decisions, owner tasks are created, with one owner task shared where several tasks need the same thing (e.g. one egress purchase), and the blocked tasks gain `depends_on` edges to them; blocks on other tasks become `depends_on` edges. Only tasks left waiting on an external event stay `blocked`.
- The user approves the proposed conversions before they are applied; the run makes no status change the user did not approve.
- Wheeler's "Your tasks" list (from 0657) then shows the owner asks, including the 0517 egress and accounts ask with 0377 among the tasks it unblocks.

## Work log
