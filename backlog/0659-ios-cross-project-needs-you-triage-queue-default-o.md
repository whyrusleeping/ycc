---
id: "0659"
title: 'iOS: cross-project "Needs you" triage queue (default on Duo outer portrait)'
status: todo
priority: 2
created: "2026-12-08"
updated: "2026-12-08"
depends_on: []
spec_refs:
    - docs/design/ios-client.md
---

## Description
Current state: accepted on 2026-12-08 (audit follow-up; user confirmed "Go fix those"). Ready to start once coordinated with 0656 (iOS non-modal answer panel) and 0654 (two-week review of the web "To revisit" trial).

Usage analytics over 2026-11-08 to 2026-12-08 show iOS is primarily used for brief check-ins (97 visits/day, 6 s median session dwell) focused on answering pending questions (344 answers, 84% option taps) and scanning across projects via rapid scope-chip flipping (150 back-to-back `scope.select` taps). On the iPhone Duo outer portrait display, home accounts for 25% of dwell time.

## Acceptance criteria
- iOS provides a cross-project "Needs you" view combining pending `ask_user` questions (including watch questions) and finished/revisit sessions awaiting review across all projects.
- Option-based pending questions can be answered directly in one tap from the queue (or via the non-modal answer panel from 0656).
- On iPhone Duo outer portrait (or compact home), the queue is surfaced as the primary attention-first entry point without requiring manual project-chip flipping.
- Unit tests in YccKit cover queue ordering/filtering and Mac `xcodebuild` + simulator verification pass with zero Swift warnings.
- `docs/design/ios-client.md` is updated to match.

## Work log
