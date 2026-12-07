---
id: "0653"
title: 'Web: "To revisit" list of the user''s conversations awaiting them, with daemon-held Done marks'
status: todo
priority: 2
created: "2026-12-07"
updated: "2026-12-07"
depends_on: []
spec_refs:
    - docs/design/web-client.md#To revisit
---

## Description
Current state: todo, not started. Accepted by the user on 2026-12-07 (session s_lucid-marmot-f5da: "Yes, web first" to filing this slice), after a second opinion from the astra model in the same session.

## Problem

The user runs about eleven projects in parallel and keeps dropping sessions he meant to come back to. In his words (2026-12-07), these are most often "a session I started to investigate something with an agent, or sometimes a work loop session that I opened, then followed up with the agent on."

Two causes, both checked on 2026-12-07:

- Unread is the only automatic signal, and opening a session clears it (`read_through`, spec §18.6). The obligation to respond or decide starts when the reply is read, so the signal ends at the wrong moment.
- The follow-up flag has to be set by hand at that moment. `ycc analytics --days 60` showed about 24 flag sets (11 iOS, 13 web) against about 495 question answers and about 25 uses of "mark all read". Only two flags existed, both in the wheeler project.

## Outcome

The design is in docs/design/web-client.md, section "To revisit". In short: a session of the user's own whose coordinator turn has ended stays in a "To revisit" section until the user replies or marks it Done. Opening it does not remove it. The daemon derives the state and holds the Done marks, so a later iOS client can use the same contract.

This task delivers the daemon contract and the web client. It is a trial: the design is judged on two weeks of use (see the last criterion).

## Not in scope

- iOS. It ignores the new fields until the trial has been reviewed.
- Snooze, notes or remind-at (0447, the proposed follow-up flag extras). The flag stays as it is.
- Backlog tasks in the list. The user said he was "very skeptical", and astra's review agreed that in review is a stage and not a request to the user.
- A prompt on leaving a session, a bulk "mark all done", expiry or caps.
- Changes to pushes, browser notifications, chip counts or unread rules.
- A feed of routine completions (work-loop task titles). It is the likely next slice, since the user also asked to keep seeing those.

## Acceptance criteria

- The daemon reports on `SessionSummary`, for live and persisted sessions alike, whether a session is to revisit, when the latest coordinator turn ended, and a one-line preview of that turn's reply. The rule is the one in the design section: the Manual filter's ownership rule, turn ended (reply or error), not running, paused or awaiting its own jobs, no pending question, and turn end later than the done mark.
- Done marks are daemon-held per session in the project's root workspace, with a baseline recorded when the first mark is written. Turns that ended before the baseline are not listed, so enabling the feature does not list old history.
- An RPC marks sessions Done through a given turn-end stamp and can restore the previous mark (Undo). A Done carrying an older stamp than the session's latest turn end leaves the session listed. Done also advances the read mark.
- The first bounded history page pins to-revisit rows that fall beyond it, as it does live and flagged rows.
- The web sidebar inbox and the main session list show a "To revisit" section below "Needs answer" and above "Follow up", in every scope, oldest reply first, with each session appearing once. Rows show project, how long ago the agent replied, and the preview. The heading shows the count.
- Done works from the row (button and a keyboard shortcut listed in the help overlay) and from beside the latest reply in the open session, and raises a toast with Undo. Sending a message removes the row while the session runs; it returns when the turn ends.
- Usage analytics record Done, Undo, and opening a session from the section, with enum-valued attributes only (docs/design/usage-analytics.md privacy rule).
- Go tests cover the derivation (each clause of the rule, a persisted session, an error-ended turn), the baseline, stale Done, Undo, a corrupt marks file, and pinning. Web unit tests cover sectioning and the optimistic Done and Undo.
- Go, Swift and web protobuf outputs are regenerated together and the web bundle is rebuilt.
- Spec §18.6 states the daemon contract, and the "not yet built" line is removed from the design section.
- A review task is filed with `not_before` two weeks after the day this lands. It asks the user, over the actual rows and the analytics: which investigations did the list recover, which rows were only clearance chores, and what still went missing? It records that the entry rule is to be narrowed first if routine finishes dominate.

## Work log
