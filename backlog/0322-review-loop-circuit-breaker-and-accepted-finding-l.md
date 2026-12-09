---
id: "0322"
title: Review-loop circuit breaker and accepted-finding ledger
status: todo
priority: 1
created: "2026-08-12"
updated: "2026-12-09"
depends_on: []
spec_refs:
    - §7.3 Subagents and asynchronous jobs
    - §10 Work orchestration
---

## Description
Make iterative review converge instead of allowing unbounded retain/revise/re-review cycles. Record normalized findings with stable ids and dispositions (accepted, disputed, fixed, deferred, duplicate), pass only unresolved accepted blocker/major findings into revision handoffs, and require an explicit terminal decision after a configured number of review rounds. The terminal choices are: commit when criteria are met, mark in_review with remaining findings/evidence gate, split a newly discovered tractable subproblem, or block on a genuine external decision. Do not keep asking reviewers to restate already resolved nits or immutable temporal/hardware gates.

## Acceptance criteria
- Review results expose structured finding identity/severity/disposition across rounds.
- Re-review handoffs contain unresolved accepted findings and a concise changed-since-last-round summary, not the whole historical transcript.
- After the configured round cap (default aligned with the prompt's current ~3 rounds), work sessions cannot silently enter another ordinary revision round; they must record a structured circuit-breaker decision.
- Provider-unavailable reviewer slots are reported as unavailable and do not manufacture an `unknown` finding that forces another identical round.
- Tests cover duplicate/restated findings, a persistent external evidence gate, mixed reviewer verdicts, and the terminal in_review/split/commit paths.

## Work log
- 2026-11-22 groom: moved the acceptance list under the empty Acceptance criteria heading. Flagged in 0550 its overlap with 0577, 0578 and 0579 (review-cycle follow-ups); no other change.
- 2026-12-09: promoted to `todo` by user decision. 0577 (coordinator handoff delivery), 0578 (review-loop prompt calibration), and 0579 (`ready_to_deploy` verdict for operational criteria) are now done; remaining scope here is the normalized finding ledger, the configured round-cap circuit breaker (including unattended runs), and unavailable-reviewer handling.
