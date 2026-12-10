---
id: "0666"
title: 'Streamline sub-agent delegation: optional delegate mode, disjoint mutating subagents in work mode, and prune narrow wrappers'
status: done
priority: 3
created: "2026-12-09"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md#7.3
    - spec.md#8
    - spec.md#10
---

## Description

Current state: todo, not started. The user accepted it on 2026-12-09 in s_breezy-lemur-ff3c ("Suggestions 2, 3 and 4 make sense though", event 158; "Lets file backlogs for them all", event 182); it is part of suggestion 4 of that review of the "unhobbling agent harnesses" post. That review suggested allowing mutating subagents in `work` mode "once candidate-tree attribution (0593) lands"; this task has no `depends_on` on 0593 (candidate tree for verification, review and commit, todo).

Loosen rigid sub-agent constraints so frontier models can choose whether and how to parallelize work instead of following fixed delegation mandates or thin single-purpose wrappers.

## Acceptance criteria

- In `delegate` work mode (`internal/orchestrator/prompts.go`), frame `spawn_implementer` as an optional delegation tool rather than mandating that the coordinator delegate all non-trivial edits.
- Allow `work` mode coordinators to spawn `spawn_agent(mutating=true)` for disjoint files (reusing child `workspacelease` tokens for per-session attribution), so direct-mode coordinators can parallelize independent coding subtasks while keeping review and commit scoped to the session's combined changeset.
- Evaluate thin single-purpose wrappers in coordinator toolsets—starting with `propose_plan` (`internal/orchestrator/orchestrator.go`)—and remove or fold those where ordinary `Edit`/`Write` suffices without losing durable event/UI invariants.
- Spec §7.3, §8, and §10 are updated to match; tests cover disjoint mutating subagent attribution into `spawn_reviewers` and `commit` in `work` mode.

## Outcome

Delegate mode's prompt frames spawn_implementer/send_to_implementer as optional. Work coordinators (direct and delegate) get the chat spawn_agent/send_to_agent with mutating=true; mutating agents write under child tokens in the session's attribution scope, so their files join review and commit. spawn_reviewers, re_review and commit refuse while a write-access agent or background implementer is still running. propose_plan was evaluated and kept for its plan_proposed event (timelines, export, rollover); no other coordinator tool is a thin file wrapper. Spec §7.3, §8, §10 updated; TestWorkModeGenericAgentsMayMutate and TestWorkModeMutatingAgentJoinsReviewAndCommit cover it; go test ./... passes.

Commit: Work coordinators may spawn mutating subagents attributed to the session; delegate mode makes the implementer optional; review/commit wait for live writers (0666)
