---
id: "0656"
title: 'iOS: answer a question without hiding the transcript (non-modal, collapsible answer panel)'
status: done
priority: 2
created: "2026-12-07"
updated: "2026-12-10"
depends_on: []
spec_refs: []
---

## Description

Status: in progress; accepted by the user on 2026-12-07 in the chat session that filed 0655 (questions
show the pictures and files they reference): s_cozy-banyan-3bf5 event 104, 16:17 UTC, "Do 1 + 2 now,
and file 3 as a task with screenshots first". The user picked candidate B, the docked panel, on
2026-12-10 ("I think b looks better but worry about it working on the duo well").

## Acceptance criteria

- With a question pending, the user can scroll the transcript, open a picture or file from it, and
  expand folded steps without dismissing or losing the answer UI or a typed answer.
- The answer UI can be collapsed to a small bar and restored, and still opens by itself when a
  question arrives.
- Single questions, batches, option keys on a hardware keyboard, answers given from another client,
  and a failed answer's rollback keep working.
- Before the mechanism is settled, the user sees simulator screenshots of the candidates on a
  phone-sized display and the iPhone Duo inner display, and picks one.

## Outcome

The iOS answer sheet is replaced by QuestionPanel, docked in the composer's place as on the web (the user picked this candidate from simulator boards). The transcript stays scrollable and its pictures and files open over the panel. The panel folds to an "A question is waiting" bar and keeps its drafts through folding and a failed answer's rollback. A new question opens it by itself, and an answer given elsewhere closes it. Batches step through their questions. Hardware keys 1–9, Tab, ⌘↩ and Esc (fold) work; the message box's keys stand down while the panel shows. For the iPhone Duo, options go in two columns on wide panes and the panel's height is capped on short screens. Stopped sessions' restorable questions are answerable. Checked on the iPhone 18 Pro and iPhone Duo simulators (inner and cover displays); YccKit tests pass and the build has no warnings. Real-device use is pending.

Commit: iOS: answer questions in a panel docked in the composer's place (0656)
