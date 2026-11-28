---
id: "0637"
title: 'iOS: two-pane layout on regular width (iPhone Duo inner display)'
status: done
priority: 3
created: "2026-11-28"
updated: "2026-11-28"
depends_on: []
spec_refs: []
---

## Description

Status: proposed; nothing implemented. From the 2026-11-28 iPhone Duo simulator review (harness and screenshots in untracked `.ycc/tmp/duo/`).

The Duo's inner display is 951×669 pt in landscape and 669×951 in portrait; Apple's "Prepare your app for iPhone Duo" tech talk gives it regular horizontal and vertical size classes (not read back from the app in this review). The app shows its phone layout stretched across it: the home list is one 847 pt column with about four sessions visible, the session transcript runs about 110 characters per line, and the workspace drawer still slides over the content from the leading edge while the button that opens it sits in the trailing rail, 870 pt away. `project.yml` targets device family 1 with the comment "iPhone-only; no iPad/universal layouts (design §2 non-goals)", though `docs/design/ios-client.md` no longer has such a section; the Duo makes regular width reachable on an iPhone, so the app needs a stated position on it. Apple's guidance ("Preparing your app for iPhone Duo") is that the inner display should look like an extension of the iPad layout, built on `NavigationSplitView` or `ArrangementView` so the fold and partially open poses are handled by the system.

On regular width, show the session list beside the open session: sidebar (project scope plus recent sessions, replacing the drawer and the chip row) and detail (session, backlog, task detail). Compact width keeps today's stack and drawer. Opening a session on the cover and unfolding keeps that session in the detail pane; folding keeps it on top of the stack.

Open points for the design pass: whether the pane boundary sits on the fold (hinge at x≈475 leaves 392 pt for the detail beside the rail) or at a narrower sidebar; behaviour at 90° (book and tabletop poses), where the app currently lays text straight across the fold; and how the custom drawer and `HomeRouter` map onto split-view columns.

## Acceptance criteria

- [ ] Design section in `docs/design/ios-client.md` covering size-class behaviour, the fold, and what replaces the drawer; the `project.yml` comment is brought in line.
- [ ] Inner display, landscape and portrait: list and session visible together; selecting a session does not push over the list.
- [ ] Fold and unfold keep the open session, its scroll position and any draft.
- [ ] Cover display and ordinary iPhones are unchanged.

## Outcome

On regular width and height (the iPhone Duo inner display), the home screen now has a sidebar beside a detail column. The sidebar is the workspace list with the scoped session list pushed over it, and it replaces the drawer and the scope chips. The detail column is the same navigation stack as on a phone, so fold and unfold keep the open screen, its scroll position and its draft. Sidebar picks replace the detail stack (HomeRouter.select). In book pose the column boundary moves onto the fold, using the iOS 27.1 hinge and division-region APIs. Compact layouts are unchanged. The design section "Size classes and the fold" was added to docs/design/ios-client.md and the project.yml comment was corrected. Verified on the iPhone Duo simulator (iOS 27.1) in inner landscape and portrait, book pose, fold and unfold in both directions, and cover portrait and landscape. Also verified on an iPhone 18 Pro Max (iOS 27.0) in portrait. xcodebuild test passed and the build has no warnings. Not run: Pro Max landscape (regular width with compact height, so the phone layout applies by construction).

Commit: iOS: two-pane home layout on the iPhone Duo inner display
