---
id: "0650"
title: 'iOS hardware keyboard, phase 3: backlog, task, question sheet and quick-reply keys'
status: done
priority: 3
created: "2026-12-01"
updated: "2026-12-01"
depends_on:
    - "0648"
spec_refs:
    - docs/design/ios-client.md#Navigation and interaction
---

## Description

Status: todo, waits on 0648 (iOS hardware keyboard phase 1: action registry and core keymap). Phase 3 of the hardware-keyboard work accepted by the user on 2026-12-01 (session s_mild-lobster-08f5).

Screen-specific keys registered through 0648's registry, mirroring the web where it has them:
- Backlog: j/k/↑/↓ cursor (list), h/l/←/→ across board lanes, ⇧←/⇧→ move the card to the adjacent status, Return opens the task, / focuses the filter, Esc back.
- Task detail: ⌘E edit, ⌘↩ save, Esc cancels editing / closes.
- Question sheet: ⌘⇧A opens it from a session; 1–9 pick an option of the current question, Tab/⇧Tab next/previous question, ⌘↩ submit, Esc cancel.
- Quick replies: ⌃1–⌃9 send quick reply N through the existing undo window; ⌘Z undoes while it is open.
- ⌘⇧N captures a task (QuickCaptureView) for the current project (the web's Alt+N; ⌥N types a character in the iOS composer).
- Other sheets with a submit (watch editor, notice form, capture): ⌘↩ submit, Esc cancel.

Split from 0648 so the core navigation lands and is used before per-screen keymaps are tuned.

## Acceptance criteria

- [ ] Each binding above works on the Duo simulator with a hardware keyboard and appears in the ⌘/ cheat sheet on its screen.
- [ ] No touch-driven behaviour changes.

## Outcome

Screen keymaps on the 0648 registry. Backlog: j/k/↑/↓ cursor, h/l/←/→ lanes, ⇧←/⇧→ status move (cursor follows, list scrolls to it), Return opens, `/` keyboard-only filter (BacklogModel.filter), ⌘⇧N capture. Task: ⌘E edit, editor ⌘↩ save / Esc cancel, Esc closes the task. Session: ⌘⇧A opens the question; sheet 1–9 options, Tab/⇧Tab questions (also from answer fields), ⌘↩ submit, Esc cancel; ⌃1–⌃9 quick replies via the undo window, ⌘Z undo. Shell ⌘⇧N capture (project chooser from Recent). Capture/watch editor ⌘↩/Esc; notice form ⌘↩ post, Esc discards. New KeyActionSpec.fromTextFields lets Esc act from sheet text fields; ⌘/ works on sheets (keyboardShortcutHelp). Touch paths unchanged. YccKit tests pass (779); verified on the Duo sim (both displays) via AXe; docs/design/ios-client.md updated. Sol review accepted after 5 rounds.

Commit: ios: hardware-keyboard keys for backlog, tasks, questions, quick replies and form sheets (0650)
