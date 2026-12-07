---
id: "0656"
title: 'iOS: answer a question without hiding the transcript (non-modal, collapsible answer panel)'
status: todo
priority: 2
created: "2026-12-07"
updated: "2026-12-07"
depends_on: []
spec_refs: []
---

## Description
Status: todo; accepted by the user on 2026-12-07 in the chat session that filed 0655 (questions
show the pictures and files they reference). Nothing is built. The mechanism is not settled: the
user asked to see simulator screenshots before it is.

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
