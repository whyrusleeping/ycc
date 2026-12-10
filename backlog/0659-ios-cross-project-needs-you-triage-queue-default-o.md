---
id: "0659"
title: 'iOS: cross-project "Needs you" triage queue (default on Duo outer portrait)'
status: done
priority: 2
created: "2026-12-08"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - docs/design/ios-client.md
---

## Description

Current state: todo, not started. Accepted on 2026-12-08: a concurrency and usage audit (s_gusty-basalt-8b89) proposed it as plan item 7, the user answered "Go fix those" (event 530, 00:36 UTC), and the session filed it as todo. Coordinate with 0656 (iOS non-modal answer panel, todo) and 0654 (two-week review of the web "To revisit" trial, deferred to 2026-12-21).

Usage analytics over 2026-11-08 to 2026-12-08 show iOS is primarily used for brief check-ins (97 visits/day, 6 s median session dwell) focused on answering pending questions (344 answers, 84% option taps) and scanning across projects via rapid scope-chip flipping (150 back-to-back `scope.select` taps). On the iPhone Duo outer portrait display, home accounts for 25% of dwell time.

## Acceptance criteria

- iOS provides a cross-project "Needs you" view combining pending `ask_user` questions (including watch questions) and finished/revisit sessions awaiting review across all projects.
- Option-based pending questions can be answered directly in one tap from the queue (or via the non-modal answer panel from 0656).
- On iPhone Duo outer portrait (or compact home), the queue is surfaced as the primary attention-first entry point without requiring manual project-chip flipping.
- Unit tests in YccKit cover queue ordering/filtering and Mac `xcodebuild` + simulator verification pass with zero Swift warnings.
- `docs/design/ios-client.md` is updated to match.

## Outcome

iOS has a first "Needs you" chip. Its queue gathers questions from every project: live asks, watch runs, and stopped sessions' restorable asks. Single questions with options are answered in one tap; the daemon checks AnswerQuestion.expected_question_seq against SessionViewState.pending_question_seq, and older daemons fall back to "Answer in the session". Replies to revisit get Done/Undo. ListHomeSessions pin_needs_you reaches rows past page one, which stay out of the lists and badges. In phone portrait (Duo cover included) the home opens on the queue when it holds anything. Spec, ios-client.md and web-client.md are updated; Go, Swift (821) and web tests pass; checked on iPhone and Duo simulators; sol accepted in round 4.

Commit: iOS "Needs you" queue: cross-project questions with guarded one-tap answers and replies to revisit with Done/Undo, default on compact portrait; daemon answer guard by ask seq and pin_needs_you (0659)
