---
id: "0685"
title: 'iOS: widen Needs you "to revisit" rows on narrow screens'
status: todo
priority: 2
created: "2026-12-11"
updated: "2026-12-11"
depends_on: []
spec_refs:
    - docs/design/ios-client.md#Navigation and interaction
    - docs/design/ios-client.md#Size classes and the fold
---

## Description
## Current state

Todo. Accepted by the user on 2026-12-11 (session `s_lush-flint-b92a`) after a live-data UX review on the iPhone Duo cover screen (`466×678 pt`, ~`362 pt` card width).

## Problem

In `NeedsYouRevisitRow` (introduced in 0659, "Needs you" queue), two elements permanently carve horizontal width out of every row on narrow screens:

1. A leading green `↩` icon (`20 pt`) repeats on every row even though the section header already displays `↩ to revisit`.
2. A permanently visible bordered `Done` button (`60 pt` + `10 pt` spacing) sits to the right of the entire text stack.

On the Duo cover screen this leaves only ~`235 pt` for the metadata line, session title, and reply preview, causing tight line wrapping and premature truncation.

## Scope

- Remove the redundant per-row leading `↩` icon in `NeedsYouRevisitRow` (relying on the section header for section identity, keeping the row's text column flush with the card margin).
- Reclaim the horizontal column occupied by the side-mounted `Done` button so the title and reply preview span the full card width — for example by moving `Done` to a trailing swipe action plus a compact inline action on the metadata header line (beside `replied 6h`) or below the preview, preserving one-tap completion and the existing timed Undo receipt.
- Verify `NeedsYouQuestionRow` alignment and separator insets stay consistent after removing the revisit row's gutter icon.

## Acceptance criteria

- On the Duo cover screen (`466×678 pt`), `NeedsYouRevisitRow` titles and reply previews span the full usable card width without a right-hand `Done` column squeezing text to ~235 pt.
- One-tap `Done` completion and the timed `Undo` banner continue to work from the `Needs you` list (and swipe action if added), with full VoiceOver accessibility labels/hints.
- `xcodebuild` and `swift test` pass on the configured Mac with zero new warnings; light and dark screenshots verified on the Duo cover screen.

## Work log
