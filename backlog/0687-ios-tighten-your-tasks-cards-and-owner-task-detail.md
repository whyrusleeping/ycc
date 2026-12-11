---
id: "0687"
title: 'iOS: tighten Your tasks cards and Owner task detail layout'
status: todo
priority: 3
created: "2026-12-11"
updated: "2026-12-11"
depends_on: []
spec_refs:
    - docs/design/ios-client.md#Navigation and interaction
    - docs/design/ios-client.md#Size classes and the fold
---

## Description
## Current state

Todo. Accepted by the user on 2026-12-11 (session `s_lush-flint-b92a`) after a live-data UX review on the iPhone Duo cover screen (`466×678 pt`).

## Problem

Observed across `YourTasksView` and `TaskDetailView` (updated in commit `48aca95f`, owner tasks inline reply and chat):

1. `YourTasksView` wraps every owner task in its own inset-grouped `Section`, inserting ~35 pt of blank whitespace between cards. On the `678 pt` cover screen only ~2 cards fit (and ~1.5 once body previews render).
2. In `YourTasksView`, `Reply` uses `.buttonStyle(.bordered).tint(.primary)` (dark gray fill) while `Chat` uses default accent tint (green label on lighter fill), making `Reply` read visually like a disabled control beside `Chat`.
3. In `TaskDetailView`, `Created` and `Updated` each occupy a full 52 pt `List` row (`104 pt` total) above `Details`, pushing `Description` halfway down the cover screen and `Your response` completely below the fold.
4. Empty Markdown sections in `Details` render bare headings (`Acceptance criteria`, `Work log`) with no content underneath.
5. On the Duo cover screen, `Edit` floats in the top-right nav bar while `Back` and `More` sit on the vertical trailing rail, splitting actions into two separate control clusters.

## Scope

- Tighten vertical spacing between cards in `YourTasksView` (single section with dividers or compact card list) and give `Reply` and `Chat` visually balanced peer button styling in light and dark mode.
- Compact `Created` and `Updated` in `TaskDetailView` into a single compact metadata line (e.g. `Created Dec 11 · Updated Dec 11`) so `Description` and `Your response` appear much higher on short screens.
- Suppress empty Markdown section headings (such as empty `Acceptance criteria` / `Work log`) when rendering task details.
- Align `TaskDetailView`'s `Edit` control placement with the screen's toolbar/rail conventions on the Duo cover screen so controls don't split across two corners.

## Acceptance criteria

- On the Duo cover screen (`466×678 pt`), `YourTasksView` shows noticeably tighter card spacing and balanced `Reply` / `Chat` buttons in both light and dark mode.
- Opening an owner task in `TaskDetailView` shows compact single-line metadata, omits empty Markdown headings, and keeps controls cleanly grouped.
- `xcodebuild` and `swift test` pass on the configured Mac with zero new warnings; light and dark screenshots verified on the Duo cover screen.

## Work log
