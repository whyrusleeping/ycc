---
id: "0649"
title: 'iOS hardware keyboard, phase 2: ⌘K Go-to switcher'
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

Status: todo, waits on 0648 (iOS hardware keyboard phase 1: action registry and core keymap). Phase 2 of the hardware-keyboard work accepted by the user on 2026-12-01 (session s_mild-lobster-08f5).

⌘K opens a Go-to switcher on iOS, matching the web's command palette: fuzzy-match sessions (loaded home list across projects), projects (selecting scopes the list), project screens (backlog, work loop, workstreams, watches, history, files, memory, usage, live sessions, settings) and the registered actions from 0648's registry. ↑/↓ (and ⌃n/⌃p) move, Return runs, Esc closes. Screens open through `HomeRouter` exactly as their touch entry points do.

It is a separate task because it is a new surface with its own ranking and UI, while 0648 delivers the shortcut layer it lists.

## Acceptance criteria

- [ ] ⌘K opens the switcher from any navigation screen, including while typing in a session's message box. Sheets (New chat, a question, settings) keep their own keys: Esc first, then ⌘K (narrowed by the user on 2026-12-01).
- [ ] Every overflow-menu destination of the home list and session screen is reachable by name.
- [ ] Ranking logic unit-tested in YccKit; checked on the Duo simulator (inner and cover) with a hardware keyboard; ⌘/ lists ⌘K.

## Outcome

⌘K opens a Go-to switcher on iOS, the counterpart of the web command palette. It works from every navigation screen, including while typing in a session's message box. Sheets keep their own keys, as the user decided on 2026-12-01. The switcher fuzzy-matches the loaded sessions of all projects, with waiting and unread ones boosted and the open one demoted. It also lists the projects (picking one scopes the list), project screens and Settings, and the registered actions, including chordless entries for every home and session overflow item. ↑/↓ or ⌃N/⌃P move, Return opens through the touch entry's router path, and Esc or ⌘K closes and restores focus. A leading > or @ narrows the list. Ranking lives in YccKit's GoToCatalog/FuzzyMatcher and KeyResolver.switcherActions, with 16 new unit tests. Checked on the iPhone Duo simulator (cover and inner displays) with AXe key input; ⌘/ lists ⌘K. Documented in docs/design/ios-client.md.

Commit: ios: ⌘K Go-to switcher over sessions, projects, screens and actions (0649)
