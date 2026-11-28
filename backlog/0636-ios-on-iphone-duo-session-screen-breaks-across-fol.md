---
id: "0636"
title: 'iOS on iPhone Duo: session screen breaks across fold, rotation and rail poses'
status: done
priority: 2
created: "2026-11-28"
updated: "2026-11-28"
depends_on: []
spec_refs: []
---

## Description

Status: proposed; nothing implemented. Found on 2026-11-28 while driving HEAD (eedd9006) on the iPhone Duo simulator (iOS 27.1, Xcode 27.1). Harness and screenshots: untracked `.ycc/tmp/duo/` (README, `report/`).

Device facts measured there: cover display 466×678 pt, inner display 951×669 pt (669×951 rotated). With the iOS 27.1 SDK the status items and the navigation bar's buttons (Back included) sit in a vertical rail, giving the app an 84 pt trailing safe-area inset on the cover and on the inner display in landscape; with the cover in landscape the rail and inset are on the leading side.

## Acceptance criteria

- [ ] Folding, unfolding and rotating with a session open, in any order and with the keyboard up or down, leaves the input bar at the bottom and the transcript at its previous position.
- [ ] A closed drawer is invisible and the rail's buttons are usable with the rail on either side.
- [ ] The quick-reply menu opens from a swipe that starts on its handle, on both displays.
- [ ] The session title uses the available bar width and keeps it across posture changes.
- [ ] Checked on the iPhone Duo simulator (both displays, cover landscape) and an ordinary iPhone simulator; Split View on the inner display was not tested in the review and is checked here.

## Outcome

Fixed all four defects. KeyboardObserver now measures against the hosting view's window, re-measures when that view resizes, and ignores zero-height frames and frames from the other display (logging showed UIKit posting a zero-height frame above the window on every unfold, which set a 659 pt overlap). The closed drawer slides past the leading safe-area inset. The quick-reply swipe strip starts at the content's trailing edge. The session title's cap follows the content width. Verified on the iPhone Duo simulator: composer at y=591 on 8 of 8 unfolds including cover-landscape excursions (agent: 18 more, plus keyboard-up and Split View), closed drawer at x=-320 with Back usable in cover landscape, menu opens from the handle on both displays, title 835/350/562 pt across postures. iPhone 18 Pro simulator checked in portrait; app tests pass. Not verified: landscape on an ordinary iPhone. Not reproduced: the 168 pt transcript shift.

Commit: iOS: keep the session screen intact across iPhone Duo fold, rotation and rail poses
