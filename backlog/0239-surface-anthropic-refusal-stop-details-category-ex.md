---
id: "0239"
title: Surface Anthropic refusal stop_details (category/explanation, fallback credit) via gollama
status: blocked
priority: 3
created: "2026-08-05"
updated: "2026-11-29"
depends_on: []
spec_refs: []
---

## Description
Current state: blocked since 2026-11-29 15:44 UTC, set from the iOS task menu (analytics `task.status` to `blocked`; the file's mtime matches). No blocker is recorded; see the 0550 (backlog groom decisions) flag. Not started: gollama `c6eaaa5` (the version in go.mod) and ycc's internal/ have no `stop_details` or `fallback_credit` handling.

Anthropic refusals carry a `stop_details` object (`{type, category, explanation}`, arriving on the `message_delta` stream event) plus a `fallback_credit_token` that makes a manual retry on another model not re-pay prompt-cache cost. gollama (local checkout at ~/code/gollama) does not parse `stop_details` at all, so ycc's kind:"refusal" session_error cannot say WHY the classifier fired. Add StopDetails to gollama's response/stream assembly, plumb it into engine Result / the model_turn + session_error event data, and (optionally) redeem the fallback credit when SetRoleConfig auto-retries on a new model.

## Acceptance criteria
- gollama parses `stop_details` from both non-streaming responses and `message_delta` stream events.
- ycc includes the category/explanation in the refusal `session_error` msg when present.

## Work log
- 2026-11-21 groom: moved the inline acceptance criteria under the empty Acceptance criteria heading. Still open: neither ~/code/gollama nor ycc's internal/ mentions `stop_details` or `fallback_credit`. Still proposed.
- 2026-11-30 groom: added a current-state line for the 2026-11-29 move to blocked, which carries no recorded blocker, and flagged it in 0550.
