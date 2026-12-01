---
id: "0649"
title: 'iOS hardware keyboard, phase 2: ⌘K Go-to switcher'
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
Status: todo, waits on 0648 (iOS hardware keyboard phase 1: action registry and core keymap). Phase 2 of the hardware-keyboard work accepted by the user on 2026-12-01 (session s_mild-lobster-08f5).

⌘K opens a Go-to switcher on iOS, matching the web's command palette: fuzzy-match sessions (loaded home list across projects), projects (selecting scopes the list), project screens (backlog, work loop, workstreams, watches, history, files, memory, usage, live sessions, settings) and the registered actions from 0648's registry. ↑/↓ (and ⌃n/⌃p) move, Return runs, Esc closes. Screens open through `HomeRouter` exactly as their touch entry points do.

It is a separate task because it is a new surface with its own ranking and UI, while 0648 delivers the shortcut layer it lists.

## Acceptance criteria
- [ ] ⌘K opens the switcher from any screen, including while typing in a composer.
- [ ] Every overflow-menu destination of the home list and session screen is reachable by name.
- [ ] Ranking logic unit-tested in YccKit; checked on the Duo simulator (inner and cover) with a hardware keyboard; ⌘/ lists ⌘K.

## Work log
