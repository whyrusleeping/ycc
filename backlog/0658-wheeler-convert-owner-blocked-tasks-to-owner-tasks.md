---
id: "0658"
title: 'Wheeler: convert owner-blocked tasks to owner tasks with depends_on edges'
status: blocked
priority: 3
created: "2026-12-07"
updated: "2026-12-10"
depends_on:
    - "0657"
spec_refs:
    - Backlog
---

## Description
**Current state:** blocked on the user's approval of the proposed conversion (work log 2026-12-10); nothing in wheeler has been changed. Requested by the user on 2026-12-07 (s_deft-jaguar-fe8f event 34, answering "File it as a todo for ycc …, with the wheeler cleanup as a follow-up") as the follow-up to 0657.

Delivers 0657's model to an existing backlog. It is a separate task because it edits another project (~/code/wheeler) and needs the user's approval of each conversion, not code review. On 2026-12-07 wheeler had 28 `blocked` tasks, all mentioning the owner or the user, with the asks in prose (e.g. 0517, X scraping pilot logged-in and datacenter leg: research accounts and datacenter egress spend) and blocks between tasks unrecorded (0377, scraping-tier design, blocked on 0517 with empty `depends_on`).

## Acceptance criteria
- Each wheeler `blocked` task is classified as waiting on an owner action, an owner decision, another task, or an external event, with the evidence (task text, work log) cited.
- For owner actions and decisions, owner tasks are created, with one owner task shared where several tasks need the same thing (e.g. one egress purchase), and the blocked tasks gain `depends_on` edges to them; blocks on other tasks become `depends_on` edges. Only tasks left waiting on an external event stay `blocked`.
- The user approves the proposed conversions before they are applied; the run makes no status change the user did not approve.
- Wheeler's "Your tasks" list (from 0657) then shows the owner asks, including the 0517 egress and accounts ask with 0377 among the tasks it unblocks.

## Work log
- 2026-12-09 groom: the current-state line still said it waits on 0657, which is done; updated it and cited the request event (s_deft-jaguar-fe8f event 34). Removed the duplicate Description heading. Not started: on 2026-12-09 wheeler had 33 `blocked` tasks and no `assignee: owner` task.
- 2026-12-10: classified all 34 wheeler `blocked` tasks read-only, each with the task-file evidence (three sol readers read every file in full and checked referenced task statuses). None waits on an external event. 3 are stale and become plain todo (0263, 0455, 0447). 0513 becomes an owner task itself. The other 30 become todo behind 28 proposed owner tasks; four of these are shared (Bootes sudo window: 0384 and 0398; promotion confirmation: 0396, 0786 and 0787; cloverleaf root-disk budget: 0707 and 0890; Cubey on-site visit: 0859 and 0860). Task edges: 0377 on 0517 (which depends on the X accounts and egress owner task), and 0758 and 0786 on 0783. The proposal, with per-task evidence, is in the untracked `.ycc/tmp/0658/proposal.md`; it stays out of git because it names private hosts. Blocked: (1) the user must approve it or say what to change (asked unattended, no answer); (2) applying it and the "Your tasks" check need a daemon that includes 0657 (8ec4dfb1). The daemon running on 2026-12-10 was built on 2026-12-08 and lacks it. Next: after approval and a redeploy, apply it in a wheeler session as the proposal's last section describes. Re-check the list first, since wheeler's backlog changes daily.
