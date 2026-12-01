---
id: "0650"
title: 'iOS hardware keyboard, phase 3: backlog, task, question sheet and quick-reply keys'
status: todo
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

## Work log
