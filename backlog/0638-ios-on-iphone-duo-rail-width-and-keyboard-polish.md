---
id: "0638"
title: 'iOS on iPhone Duo: rail, width and keyboard polish'
status: done
priority: 3
created: "2026-11-28"
updated: "2026-11-28"
depends_on: []
spec_refs: []
---

## Description

Status: proposed; nothing implemented. Smaller findings from the 2026-11-28 iPhone Duo simulator review (harness and screenshots in untracked `.ycc/tmp/duo/`). Independent of the two-pane layout task proposed the same day; items 2 and 3 matter less once that lands.

On the Duo the status items and toolbar buttons form a vertical rail on the trailing edge (84 pt safe-area inset) on the cover display and on the inner display in landscape.

1. **Horizontal scrollers run under the rail.** The home project-chip row and the backlog board scroll edge to edge, so chips and column headers pass behind the clock and between the rail's buttons (with the live daemon's 14 projects the fourth chip is cut by the clock on the cover). Both end clear of the rail when scrolled to the end. Clip or fade them at the trailing safe-area edge.
2. **Line length on the inner display.** Transcript text and the finished-answer card span 835 pt, about 110 characters per line. Cap the transcript's readable width (about 700 pt) and centre it. Tool rows cut their summary at a character count and leave about a third of the row empty.
3. **Sheets on the inner display.** The project pickers ("New chat", "Backlog") open at the medium detent, which is about 380 pt high there: three rows fit and the confirm button covers the fourth.
4. **Vertical space with the keyboard up.** The transcript keeps about 190 pt on the cover and 230 pt on the inner display in landscape. The "Session idle" line takes 30 pt of that and could hide while the composer has focus.
5. **Connect screen.** On the inner display the keyboard for the token field (taller than the URL keyboard) covers the focused field; on the cover the Connect button ends up under the keyboard and Return only dismisses it. Submit on Return and keep the focused row visible.
6. **Cover display is narrower than current iPhones.** Usable width is 382 pt (402 on an iPhone 18 Pro) and the area under the rail's buttons is empty. Long monospace paths wrap heavily; check whether transcript margins can shrink at this width.

## Acceptance criteria

- [ ] Each item fixed or dropped with a reason, checked on both Duo displays and an ordinary iPhone simulator.

## Outcome

Items 1–5 fixed, item 6 dropped. (1) The home chip row and the backlog board are masked to the horizontal safe area with a 12 pt fade on a side that has an inset, so nothing draws under the rail; edges without an inset are unchanged. (2) The transcript and input bar are capped at a 752 pt centred column; tool and Thinking previews are cut by the row's width instead of at 90/70 characters. (3) The project pickers rest at half the available height but at least 450 pt, which shows four rows on both Duo displays (ordinary iPhone: 13 pt taller than before). (4) The "Session idle" line hides while the composer has focus. (5) Connect: Return moves Name→URL→token and connects from the token field; the focused row, and Connect from the token field, scroll above the keyboard. (6) Dropped: cover margins are 16 pt as on other iPhones and a width rule would also hit 375 pt phones for a 2–4% gain. Verified on the iPhone Duo simulator (cover, cover landscape, inner landscape and portrait) and an iPhone 18 Pro simulator in portrait; app tests and 715 YccKit tests pass; 0636 behaviour re-checked. Not verified: ordinary iPhone in landscape, where the two scrollers now fade at the side insets; a long Bash command row (the mock model only issues short ones).

Commit: iOS: iPhone Duo polish for the status rail, wide transcripts, pickers, keyboard and connect screen
