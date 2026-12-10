---
id: "0322"
title: Review-loop circuit breaker and accepted-finding ledger
status: done
priority: 1
created: "2026-08-12"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - §7.3 Subagents and asynchronous jobs
    - §10 Work orchestration
---

## Description

Current state: todo, not started. The user accepted it on 2026-12-09 ("Lets file backlogs for them all", s_breezy-lemur-ff3c event 182, answering a review of the "unhobbling agent harnesses" post that listed this circuit breaker). 0577 (coordinator handoff delivered to reviewers), 0578 (review-loop prompt calibration) and 0579 (`ready_to_deploy` verdict for operational criteria) are done. The remaining scope is the normalized finding ledger, the configured round-cap circuit breaker (attended runs today get only the prompt's "about three unsuccessful review rounds" line in `internal/orchestrator/prompts.go`; unattended runs are told not to exit on a round count), and unavailable-reviewer handling.

Make iterative review converge instead of allowing unbounded retain/revise/re-review cycles. Record normalized findings with stable ids and dispositions (accepted, disputed, fixed, deferred, duplicate), pass only unresolved accepted blocker/major findings into revision handoffs, and require an explicit terminal decision after a configured number of review rounds. The terminal choices are: commit when criteria are met, mark in_review with remaining findings/evidence gate, split a newly discovered tractable subproblem, or block on a genuine external decision. Do not keep asking reviewers to restate already resolved nits or immutable temporal/hardware gates.

## Acceptance criteria

- Review results expose structured finding identity/severity/disposition across rounds.
- Re-review handoffs contain unresolved accepted findings and a concise changed-since-last-round summary, not the whole historical transcript.
- After the configured round cap (default aligned with the prompt's current ~3 rounds), work sessions cannot silently enter another ordinary revision round; they must record a structured circuit-breaker decision.
- Provider-unavailable reviewer slots are reported as unavailable and do not manufacture an `unknown` finding that forces another identical round.
- Tests cover duplicate/restated findings, a persistent external evidence gate, mixed reviewer verdicts, and the terminal in_review/split/commit paths.

## Outcome

Work sessions keep a per-task review finding ledger: stable ids (F1…), severity and disposition (accepted, disputed, fixed, deferred, duplicate) shown in review results and review_submitted events, matched by reviewer-supplied id or normalized wording. Fixed via submit_review resolved, or by silence of the same reviewer slots. Later rounds and implementer revisions get only unresolved accepted blocker/major findings plus a changed-since delta. The new review_decision tool sets dispositions and records breaker decisions. After reviews.max_rounds (default 3; negative disables) rounds without acceptance, re_review, spawn_reviewers, spawn_implementer and send_to_implementer are refused and commit needs a commit decision. Decisions are commit, in_review, block, split or continue; split and continue are bounded. Acceptance is derived live from the ledger. Failed reviewer runs are reported unavailable, not unknown, and an all-unavailable round is not counted. Spec §7.3/§10/§11/§13.1 updated; tests in internal/orchestrator/reviewledger_test.go.

Commit: Add a review finding ledger and a review-round circuit breaker
