---
id: "0636"
title: 'iOS on iPhone Duo: session screen breaks across fold, rotation and rail poses'
status: proposed
priority: 2
created: "2026-11-28"
updated: "2026-11-28"
depends_on: []
spec_refs: []
---

## Description
Status: proposed; nothing implemented. Found on 2026-11-28 while driving HEAD (eedd9006) on the iPhone Duo simulator (iOS 27.1, Xcode 27.1). Harness and screenshots: untracked `.ycc/tmp/duo/` (README, `report/`).

Device facts measured there: cover display 466×678 pt, inner display 951×669 pt (669×951 rotated). With the iOS 27.1 SDK the status items and the navigation bar's buttons (Back included) sit in a vertical rail, giving the app an 84 pt trailing safe-area inset on the cover and on the inner display in landscape; with the cover in landscape the rail and inset are on the leading side.

## Defects

1. **Composer stranded after unfolding.** With a session open, unfolding sometimes leaves the input bar under the navigation bar and the transcript off screen (`Message…` at y=35 or y=422 instead of 591 on the inner display; 5 of the 6 unfolds made after the cover had first been rotated to landscape and back; none of the 3 before that). The bar cannot be tapped there; the screen stays that way until the session is closed and reopened. Rotating the open device also clears it. Authoring agent's inference, not confirmed in a debugger: `KeyboardObserver` applies a `keyboardWillChangeFrame` frame from the other display to the new window (169 pt of stray padding equals 669 − 466 − 34, the cover-landscape keyboard origin measured against the inner window), and no later notification resets `overlap`.
2. **Drawer leaks with a leading inset.** With the cover in landscape, the closed `WorkspaceDrawer` shows an 84 pt strip at the leading edge and covers the rail, so Back and the session buttons are hidden. The drawer is laid out from the safe-area leading edge and offset by only its own width. In the same pose the transcript was once seen shifted 168 pt right and clipped, and stayed shifted after rotating back; a second run did not reproduce the shift.
3. **Quick-reply swipe starts 70 pt away from its handle.** The handle is drawn at the trailing safe-area edge (x≈374 of 466) while `TrailingEdgeSwipe` only accepts touches within 24 pt of the root view's trailing edge (x≥442), inside the rail. A swipe from the screen edge opens the menu; a swipe starting on the handle does nothing.
4. **Session title.** `titleLabel` is capped at 250 pt, so the title truncates on the 951 pt display, and after a fold/unfold cycle the principal item becomes narrower still (162 pt, subtitle truncated).

The app sets no `UISupportedInterfaceOrientations`, so landscape is allowed on every iPhone; defect 2 may predate the Duo.

## Acceptance criteria

- [ ] Folding, unfolding and rotating with a session open, in any order and with the keyboard up or down, leaves the input bar at the bottom and the transcript at its previous position.
- [ ] A closed drawer is invisible and the rail's buttons are usable with the rail on either side.
- [ ] The quick-reply menu opens from a swipe that starts on its handle, on both displays.
- [ ] The session title uses the available bar width and keeps it across posture changes.
- [ ] Checked on the iPhone Duo simulator (both displays, cover landscape) and an ordinary iPhone simulator; Split View on the inner display was not tested in the review and is checked here.

## Work log
