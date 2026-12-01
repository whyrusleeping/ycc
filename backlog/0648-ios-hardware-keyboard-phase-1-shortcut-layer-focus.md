---
id: "0648"
title: 'iOS hardware keyboard, phase 1: shortcut layer, focus model and core keymap'
status: done
priority: 2
created: "2026-12-01"
updated: "2026-12-01"
depends_on: []
spec_refs:
    - docs/design/ios-client.md#Navigation and interaction
---

## Description

Status: in progress. First of three phases making the iOS app usable from a Bluetooth keyboard (the user drives an iPhone Duo with a Keychron B11). Phase 2 is the ⌘K Go-to switcher and phase 3 the screen-specific keymaps; both build on this task's action registry.

Accepted by the user on 2026-12-01 (session s_mild-lobster-08f5) as proposed, with Return in the composer staying a newline and ⌘↩ added to send.

## Acceptance criteria

- [ ] The keymap above works on the Duo simulator with a hardware keyboard, on the inner (two-pane) and cover displays.
- [ ] No touch-driven behaviour changes; Return in both composers still inserts a newline.
- [ ] ⌘B is verified not to be swallowed by the composer (else a different chord is chosen and documented).
- [ ] Registry matching is unit-tested in YccKit; app builds with no new warnings; screenshots of the focus markers and cheat sheet.
- [ ] docs/design/ios-client.md gains a hardware-keyboard paragraph.

## Outcome

The iOS app works from a Bluetooth keyboard; touch behaviour is unchanged. Screens register shortcuts (KeyResolver in YccKit, unit-tested; KeyboardHub in App/HardwareKeyboard.swift). ⌘ chords are installed on the root view controller; plain keys come only from the app's own responders, so they never swallow text or an alert's Esc/Return. The app tracks focus across list, transcript and message box, with visible markers. Keymap: ⌘/ ⌘N ⌘B ⌘F(iOS 18+) ⌘0 ⌘1-9 ⌘\ ⌘, ⌘[, Tab/⇧Tab, ⌃Tab, ⌥Tab (needs-you queue), Esc, list j/k/Return, transcript scrolling, ⌘↩ send (Return stays a newline), ⌘. ⌘. stop, ⌥⌘. pause, ⌘R. Verified on the iPhone Duo simulator (cover and inner displays) with AXe key input, plus a sol review whose findings were fixed. Documented in docs/design/ios-client.md "Hardware keyboard".

Commit: ios: hardware-keyboard shortcuts, focus areas and core keymap (0648)
