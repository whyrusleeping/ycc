---
id: "0684"
title: 'iOS: unify Needs you, Your tasks, and Workspace drawer navigation'
status: todo
priority: 2
created: "2026-12-11"
updated: "2026-12-11"
depends_on: []
spec_refs:
    - docs/design/ios-client.md#Navigation and interaction
---

## Description
## Current state

Todo. Accepted by the user on 2026-12-11 (session `s_lush-flint-b92a`) after a live-data UX review on the iPhone Duo cover screen.

## Problem

Recent additions (0659, "Needs you" queue; owner tasks / "Your tasks"; 0660, project digest recap) left three overlapping entry points with mismatched navigation:

1. On the `Needs you` screen, the nav title is `Needs you`, the active chip reads `Needs you 3` (counting only questions + replies to revisit), and right underneath sits `4 tasks waiting on you` — which also needs the user, is excluded from the `3` badge, and pushes into a separate `Your tasks` screen. Meanwhile `ProjectRecapSheet` titles owner tasks `"Needs you"`.
2. `WorkspaceDrawer` lists `Recent sessions` and projects, but omits `Needs you` (and `Your tasks`) entirely. Opening the drawer while on `Needs you` shows no selected row, and there is no way to return to `Needs you` from the drawer when deep in a project.

## Scope

- Add `Needs you` to `WorkspaceDrawer` above `Recent sessions`, reflecting its live badge count and active selection state (both in the phone slide-over drawer and the two-pane sidebar).
- Reconcile `Your tasks` (owner tasks) with `Needs you` so the user has one coherent mental model: include owner tasks cleanly in `Needs you` (either as a dedicated section / unified entry inside the `Needs you` inbox with consistent counts and terminology across `Needs you`, `Your tasks`, and `ProjectRecapSheet`) and provide clear navigation from the drawer when open owner tasks exist.
- Preserve existing `HomeRouter` / deep-link routing (`ycc://...`) and hardware-keyboard shortcuts (`⌘1`, etc.).

## Acceptance criteria

- `WorkspaceDrawer` displays `Needs you` above `Recent sessions` with accurate active selection highlighting and count badge; tapping it switches to `Needs you` from any project or destination.
- `Needs you` no longer presents a contradictory `Needs you N` chip count beside a disconnected `M tasks waiting on you` banner; the relationship and counts between questions, replies to revisit, and owner tasks are consistent across `Needs you`, the chip/drawer badges, and `ProjectRecapSheet`.
- `YccKitTests` and `xcodebuild` pass on the configured Mac with zero new warnings; light and dark screenshots verified on the Duo cover screen (and drawer).

## Work log
