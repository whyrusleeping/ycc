---
id: "0656"
title: 'iOS: answer a question without hiding the transcript (non-modal, collapsible answer panel)'
status: blocked
priority: 2
created: "2026-12-07"
updated: "2026-12-10"
depends_on: []
spec_refs: []
---

## Description
Status: blocked on the user's pick between the two candidates; accepted by the user on 2026-12-07 in the chat session that filed 0655 (questions
show the pictures and files they reference): s_cozy-banyan-3bf5 event 104, 16:17 UTC, "Do 1 + 2 now,
and file 3 as a task with screenshots first". Both candidates are prototyped (work log,
2026-12-10). Blocked until the user picks one from the simulator boards in `.ycc/tmp/q0656/`.

## Problem

The iOS answer sheet for an `ask_user` question is a full-height modal that opens by itself and
covers the transcript. Agents usually put the explanation, and sometimes the pictures, in the reply
just before the question, so the user cancels the sheet, scrolls, and taps the card to reopen it,
often several times while thinking. In 30 days of iOS analytics (to 2026-12-07) the sheet was
opened 464 times for 316 answers. The web client has no such problem: its answer panel takes the
composer's place and the transcript stays scrollable above it.

0655 made a question's own pictures and file paths render in the sheet and the transcript card. It
left the sheet modal, so context in earlier messages is still hidden. This task removes that.

## Acceptance criteria

- With a question pending, the user can scroll the transcript, open a picture or file from it, and
  expand folded steps without dismissing or losing the answer UI or a typed answer.
- The answer UI can be collapsed to a small bar and restored, and still opens by itself when a
  question arrives.
- Single questions, batches, option keys on a hardware keyboard, answers given from another client,
  and a failed answer's rollback keep working.
- Before the mechanism is settled, the user sees simulator screenshots of the candidates on a
  phone-sized display and the iPhone Duo inner display, and picks one.

## Candidates (authoring agent's suggestions, unevaluated)

- Keep the sheet, with a medium detent and background interaction enabled up to it, plus a small
  collapsed detent.
- Replace the sheet with a panel docked where the composer is, as the web client does.

## Notes from 0655 (observed on the simulator, 2026-12-07)

- The sheet repeats a question's pictures at up to 360 pt each, so two portrait mockups push the
  options below the fold. With the transcript card visible behind a smaller panel, the panel may not
  need to repeat them.
- Cancelling the sheet discards a typed answer; reopening it starts empty.
- The untracked `.ycc/tmp/q0655` harness (see `.ycc/tmp/README.md`) parks sessions on questions
  with pictures and file links.

## Work log
- 2026-12-09 groom: cited the acceptance event (s_cozy-banyan-3bf5 event 104). Not started; no iOS change found.
- 2026-12-10 work loop: built both candidates as one prototype and shot them on sims `ycc-0659`
  (iPhone 18 Pro) and `ycc-0659-duo` (inner display). Boards: `.ycc/tmp/q0656/board-phone.png` and
  `board-duo.png`. Code: `.ycc/tmp/q0656/prototype.patch` (new `App/QuestionPanel.swift` plus
  SessionView changes, switched by the `questionAnswerUI` default). It applies cleanly to 21ff5fe0.
  The tree was reverted. The harness is in `.ycc/tmp/README.md` ("Answer panel candidates").
  - A, the sheet with `.height(140)`/medium/large detents, `presentationBackgroundInteraction(upThrough:
    .medium)` and `interactiveDismissDisabled`. The transcript scrolls behind it. Typing jumps it to
    full height. Tapping a picture in the transcript swaps the question sheet out for the image
    sheet and back, and the typed answer was lost. On the Duo it floats over both panes with the
    answer field below the fold.
  - B, `QuestionPanel` docked in `bottomChrome` in the composer's place, as on the web. The
    transcript scrolls, pictures open over it, typing rides the keyboard (`answerTyping` joins
    `keyboardRaised`), and the chevron or Esc folds it to a bar ("A question is waiting · answer
    drafted", Show) with the composer back. Drafts live in SessionView (`questionDrafts`), so they
    survive folding and rollback. Batches step one question at a time. Option keys 1…9, Tab and ⌘↩
    are ported but not run on a keyboard yet.
  - Asked the user to pick (unattended, so no answer): blocked. Recommendation: B.
  - Next, after B is picked: apply the patch and drop candidate A (the AppStorage switch, detents,
    the sheet and its presentation machinery). Then check hardware keys, an answer from another
    client, and a failed answer's rollback. Tune the Duo panel height (about half of the pane now)
    and the faint disabled "N left" batch button. Review, then commit.
