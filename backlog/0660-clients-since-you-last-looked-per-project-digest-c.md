---
id: "0660"
title: 'Clients: "Since you last looked" per-project digest card'
status: todo
priority: 3
created: "2026-12-08"
updated: "2026-12-08"
depends_on:
    - "0657"
spec_refs:
    - spec.md#3.1
    - docs/design/ios-client.md
    - docs/design/web-client.md
---

## Description
Current state: accepted on 2026-12-08 (audit follow-up; user confirmed "Go fix those"). Depends on 0657 (owner-assigned backlog tasks) so the digest can include human-owned tasks waiting on the owner.

Session forensics over 2026-11-08 to 2026-12-07 found 15 manual ad-hoc chat sessions asking agents for status summaries ("what have we gotten done this past day or two?", "check up on all the backgrounded sessions…"), driven by heavy multi-slot parallel work loops.

## Acceptance criteria
- Web and iOS project home/backlog views show a compact, dismissible "Since you last looked" digest card summarizing recent completions, newly blocked or in-review tasks, recent work-loop outcomes, and open owner-assigned tasks from 0657.
- The digest derives from existing daemon state (task status transitions, work-loop runs, owner tasks) without running an LLM turn.
- Both clients hide the card cleanly when nothing changed since the last visit.
- Unit tests cover digest summary derivation in Go/web/YccKit, and Mac `xcodebuild` + web tests pass.

## Work log
