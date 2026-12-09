---
id: "0666"
title: 'Streamline sub-agent delegation: optional delegate mode, disjoint mutating subagents in work mode, and prune narrow wrappers'
status: todo
priority: 3
created: "2026-12-09"
updated: "2026-12-09"
depends_on: []
spec_refs:
    - spec.md#7.3
    - spec.md#8
    - spec.md#10
---

## Description
Loosen rigid sub-agent constraints so frontier models can choose whether and how to parallelize work instead of following fixed delegation mandates or thin single-purpose wrappers.

## Acceptance criteria
- In `delegate` work mode (`internal/orchestrator/prompts.go`), frame `spawn_implementer` as an optional delegation tool rather than mandating that the coordinator delegate all non-trivial edits.
- Allow `work` mode coordinators to spawn `spawn_agent(mutating=true)` for disjoint files (reusing child `workspacelease` tokens for per-session attribution), so direct-mode coordinators can parallelize independent coding subtasks while keeping review and commit scoped to the session's combined changeset.
- Evaluate thin single-purpose wrappers in coordinator toolsets—starting with `propose_plan` (`internal/orchestrator/orchestrator.go`)—and remove or fold those where ordinary `Edit`/`Write` suffices without losing durable event/UI invariants.
- Spec §7.3, §8, and §10 are updated to match; tests cover disjoint mutating subagent attribution into `spawn_reviewers` and `commit` in `work` mode.

## Work log
