---
id: "0653"
title: 'Web: "To revisit" list of the user''s conversations awaiting them, with daemon-held Done marks'
status: done
priority: 2
created: "2026-12-07"
updated: "2026-12-07"
depends_on: []
spec_refs:
    - docs/design/web-client.md#To revisit
---

## Description

Current state: todo, not started. Accepted by the user on 2026-12-07 (session s_lucid-marmot-f5da: "Yes, web first" to filing this slice), after a second opinion from the astra model in the same session.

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

## Outcome

The daemon now works out "To revisit" for live and persisted sessions. SessionSummary gains to_revisit, turn_ended_at (full precision), turn_end_seq and reply_preview. The rule is the Manual-filter owner, a turn ended by a reply or an error, not running, paused, awaiting its jobs (or a persisted progress report) or waiting on a question, and a turn end later than the done mark. Done marks live in .ycc/session-done-marks.json with a baseline written by the first listing; a corrupt file gets a fresh baseline. MarkSessionDone moves marks forward only, advances the read mark, and restores the old mark for Undo. Pins are opt-in through pin_to_revisit, so iOS and ListHomeSessions are unchanged. Web: a To revisit section with a count, the reply's age and a preview, Done by button or Alt+Shift+D, a Done beside the loaded reply in the session view, and an Undo toast. Rows listed only for To revisit stay out of chip counts and notifications. Spec §18.6 and the design are updated, and review task 0654 is filed for 2026-12-21.

Commit: web+daemon: "To revisit" list with daemon-held Done marks (0653)
