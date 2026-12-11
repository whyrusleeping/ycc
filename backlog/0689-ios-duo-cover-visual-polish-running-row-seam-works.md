---
id: "0689"
title: 'iOS: Duo cover visual polish (running-row seam, Workspaces badge, Recap rows, Host perf, Quick replies)'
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

Five small visual and interaction rough edges surfaced across screens during the Duo cover-screen walkthrough:

1. **Running-session green glow seam (`LandingView` / session rows):** Consecutive running sessions in `Recent` clip their outer green glow flat against the shared row boundary, forming a harsh double-bright seam between rows (most noticeable in dark mode).
2. **`Workspaces` hamburger button badges:** Inside the circular Liquid Glass button, the green unread dot sits right on the outer rim while the `▪ N` working count crowds the bottom edge of the circle.
3. **`ProjectRecapSheet` tap targets (0660, project digest recap):** Only the small `View task` and `View work loop` text buttons are tappable; tapping the task title or card body does nothing.
4. **`Host performance` above-the-fold layout:** The 3-line sampling explainer occupies a full grouped card above `CPU utilization`, pushing `Memory used` almost entirely below the fold on the `678 pt` cover screen.
5. **Quick-replies edge tab (`SessionView`):** The thin green vertical sliver at the bottom-right edge of the transcript bubble reads like a stray scroll indicator until the user already knows to swipe it.

## Scope

- Replace the outer green glow on running session rows with a cleaner inset treatment or leading accent bar that never creates a bright seam between adjacent running rows.
- Refine badge placement on the `Workspaces` toolbar button so unread and working indicators sit cleanly within or clear of the circular button bounds.
- Make the entire task row and work-loop row tappable in `ProjectRecapSheet` (with standard disclosure affordance) while keeping VoiceOver labels accurate.
- Move `Host performance`'s sampling note into a section footer (or compact caption) so both CPU and Memory charts sit above the fold on the Duo cover screen.
- Give the quick-replies edge tab in `SessionView` a clearer affordance (e.g., subtle grip/chevron pill or cleaner alignment away from the bubble border) without obstructing transcript text.

## Acceptance criteria

- Adjacent running sessions in `Recent` show no clipped double-bright glow seam in light or dark mode.
- `Workspaces` button badges sit cleanly without crowding the circular rim.
- Tapping anywhere on a task row or work-loop row in `ProjectRecapSheet` opens that destination.
- `Host performance` shows both CPU and Memory charts above the fold on the Duo cover screen (`466×678 pt`).
- The quick-replies affordance in `SessionView` is visually distinct from a scroll indicator and easy to trigger.
- `xcodebuild` and `swift test` pass on the configured Mac with zero new warnings; light and dark screenshots verified on the Duo cover screen.

## Work log
