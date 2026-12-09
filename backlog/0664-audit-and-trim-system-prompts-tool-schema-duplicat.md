---
id: "0664"
title: Audit and trim system prompts, tool-schema duplication, and global memory.md injection
status: done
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

Current state: todo, not started. The user accepted it on 2026-12-09 in s_breezy-lemur-ff3c ("Suggestions 2, 3 and 4 make sense though", event 158; "Lets file backlogs for them all", event 182); this is suggestion 3 of that review of the "unhobbling agent harnesses" post.

Reduce prompt bloat, duplicated instructions, and irrelevant context injection across agent modes while preserving real behavioral guardrails.

## Acceptance criteria

- Deduplicate rules currently repeated between system prompts and tool schemas: `boardGuidance` vs. `notice` tool description (`internal/orchestrator/coordination.go`), `chatFinishGuidance` vs. `commit` tool description (`internal/orchestrator/chatcommit.go`), and owner-task rules repeated across `workSystem`, `unattendedGuidance`, `workLoopPrompt`, `create_task`, and `update_task`.
- Slim `chatModeSystem` by keeping routine task-splitting and backlog-bookkeeping rules on the backlog tools and `work`/`pm` modes rather than every chat turn.
- Scope `memory.md` injection in `assemble()` (`internal/orchestrator/modes.go`) so reviewers and read-only subagents do not receive unrelated coordinator operational gotchas.
- Audit historical procedural patches in `workSystem` and `workLoopPrompt` (e.g. split-at-most-once rules and parallel-session inference caveats) and remove any that no longer prevent observed failures; record before/after prompt sizes and any `internal/modeleval` results in the work log.
- Existing orchestrator prompt and behavior tests pass (updating assertions only where prompt wording intentionally changed).

## Outcome

Deduplicated system prompts against tool schemas (boardGuidance vs notice -52.6%/-23.9%, chatFinishGuidance vs commit -53.0%, owner-task rules consolidated across workSystem/create_task/update_task/workLoopPrompt and removed from unattendedGuidance), slimmed chatModeSystem (-32.4%; combined chat -39.9%) by keeping routine task-splitting/backlog bookkeeping on backlog tools and work/pm modes, scoped memory.md and Write/Edit workspace notes out of inspectSys (reviewers and read-only subagents retain AGENTS.md/CLAUDE.md), and trimmed historical procedural patches in workSystem (-17.2%) and workLoopPrompt (-29.8%; combined work-loop -24.0%). Verified with full go test on internal/orchestrator, internal/session, internal/modeleval, internal/docs, plus liveeval compile check.

Commit: Trim system prompts, deduplicate tool schemas, and scope memory.md out of read-only subagents (0664)
