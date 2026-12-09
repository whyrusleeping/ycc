---
id: "0664"
title: Audit and trim system prompts, tool-schema duplication, and global memory.md injection
status: todo
priority: 2
created: "2026-12-09"
updated: "2026-12-09"
depends_on: []
spec_refs:
    - spec.md#6.3
    - spec.md#9
    - spec.md#10
---

## Description
Reduce prompt bloat, duplicated instructions, and irrelevant context injection across agent modes while preserving real behavioral guardrails.

## Acceptance criteria
- Deduplicate rules currently repeated between system prompts and tool schemas: `boardGuidance` vs. `notice` tool description (`internal/orchestrator/coordination.go`), `chatFinishGuidance` vs. `commit` tool description (`internal/orchestrator/chatcommit.go`), and owner-task rules repeated across `workSystem`, `unattendedGuidance`, `workLoopPrompt`, `create_task`, and `update_task`.
- Slim `chatModeSystem` by keeping routine task-splitting and backlog-bookkeeping rules on the backlog tools and `work`/`pm` modes rather than every chat turn.
- Scope `memory.md` injection in `assemble()` (`internal/orchestrator/modes.go`) so reviewers and read-only subagents do not receive unrelated coordinator operational gotchas.
- Audit historical procedural patches in `workSystem` and `workLoopPrompt` (e.g. split-at-most-once rules and parallel-session inference caveats) and remove any that no longer prevent observed failures; record before/after prompt sizes and any `internal/modeleval` results in the work log.
- Existing orchestrator prompt and behavior tests pass (updating assertions only where prompt wording intentionally changed).

## Work log
