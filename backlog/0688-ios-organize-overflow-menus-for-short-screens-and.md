---
id: "0688"
title: 'iOS: organize overflow menus for short screens and surface Send file in composer'
status: todo
priority: 3
created: "2026-12-11"
updated: "2026-12-11"
depends_on: []
spec_refs:
    - docs/design/ios-client.md#Navigation and interaction
---

## Description
## Current state

Todo. Accepted by the user on 2026-12-11 (session `s_lush-flint-b92a`) after a live-data UX review on the iPhone Duo cover screen (`466×678 pt`).

## Problem

1. Both the project `More` overflow menu (12 items) and `Session actions` menu (11+ items) exceed the `678 pt` cover screen height, clipping bottom actions (`Check docs against code`, `Mark all read`, `Send file to project…`) behind an internal popover scrollbar.
2. In `Session actions`, session-scoped actions (`Flag for follow-up`, `Session settings`, `Session usage`, `Activity`) and project-wide destinations (`Work loop`, `Workstreams`, `Usage`, `Memory`, `View working changes`, `Browse files`, `Send file to project…`) are not clearly separated, leaving `Session usage` and `Usage` visually mixed in one flat list.
3. `Send file to project…` (0677, iOS send-file flow) sits at the very bottom of the scrolling overflow menu, far from the session composer's attachment button (`Add pictures`), making it hard to discover during a chat.

## Scope

- Group and structure the project `More` menu and `Session actions` menu with explicit `Section`s / submenus (e.g., grouping less-frequent project navigation or maintenance actions under a submenu) so the top-level menu fits cleanly on the `678 pt` cover screen without vertical scrolling.
- Clearly separate session-scoped actions from project-scoped destinations in `Session actions` (eliminating confusion between `Session usage` and project `Usage`).
- Surface `Send file to project…` directly from the session composer's attachment control (e.g., a `+` / attachment menu offering Photo Library and Send file to project, inserting the uploaded `@path` into the composer) in addition to project-level access.

## Acceptance criteria

- Opening the project `More` menu or `Session actions` menu on the Duo cover screen (`466×678 pt`) shows all top-level items without clipping or requiring popover scrolling.
- Session-scoped actions and project-scoped navigation are clearly separated in `Session actions`.
- Users can launch `Send file to project…` directly from the session composer's attachment button, and the existing chunked upload + `@path` insertion flow (0677) continues to work.
- `xcodebuild` and `swift test` pass on the configured Mac with zero new warnings; screenshots verified on the Duo cover screen.

## Work log
