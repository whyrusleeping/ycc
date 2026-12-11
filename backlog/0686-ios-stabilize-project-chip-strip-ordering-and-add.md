---
id: "0686"
title: 'iOS: stabilize project chip strip ordering and add edge fades'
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

Two visual and interaction issues affect the horizontal project chip strip at the top of `LandingView`:

1. Chips clip abruptly mid-character at both edges of the scroll viewport (e.g. `wheele`, `ent 38`, `robots ▪ 2` cut off right beside the Duo cover screen's `84 pt` trailing rail) with no horizontal fade mask.
2. Project chips dynamically reorder whenever another project's session becomes live (e.g. `ycc` jumping ahead of `robots` mid-use), causing repeated taps on the same chip position to hit a different project.

## Scope

- Add subtle leading/trailing horizontal edge fades on the chip strip (only on edges where more chips exist off-screen, or cleanly masked over the scroll view) so clipped chips never terminate with hard sliced letters against the trailing rail.
- Stabilize project chip ordering so active/live changes update badges in place without jumping projects under the user's thumb while browsing (keep `Needs you` and `Recent` anchored, and order projects stably across live-status churn, e.g. registry order or stable session-start order rather than re-sorting on every live tick).

## Acceptance criteria

- On the Duo cover screen in light and dark mode, off-screen chips fade cleanly at the leading and trailing edges of the strip with no hard mid-letter cut against the trailing rail.
- Starting or stopping a session in another project updates that project's live indicator without shifting the positions of adjacent project chips during active use.
- `YccKitTests` and `xcodebuild` pass on the configured Mac with zero new warnings; light and dark screenshots verified on the Duo cover screen.

## Work log
