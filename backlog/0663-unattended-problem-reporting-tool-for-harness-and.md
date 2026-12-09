---
id: "0663"
title: Unattended problem-reporting tool for harness and environment friction
status: todo
priority: 2
created: "2026-12-09"
updated: "2026-12-09"
depends_on: []
spec_refs:
    - spec.md#8
    - spec.md#9.1
    - spec.md#9.2
---

## Description
Add a lightweight, non-blocking problem-reporting tool for unattended runs (`work` loop, `watch`, and auto-groom sessions) so agents can log harness, tool, credential, task, or environment friction without polluting `memory.md` or filing noisy proposed backlog tasks.

## Acceptance criteria
- Unattended sessions receive a `report_problem` tool accepting structured fields: `category` (`environment | credentials | tool | harness | task`), `summary`, `details`, and optional `task_id` / `tool_name`.
- Calling `report_problem` appends a durable JSONL record (with timestamp, session id, origin/mode, and workspace) to `<workspace>/.ycc/harness-reports.jsonl` (owner-only permissions) and does not stop or block the session.
- Reports are never injected into model system prompts; unattended prompts note the tool so harness bugs are logged there rather than written into `memory.md`.
- Work-loop digests include a count/summary of harness reports filed during the loop, and `ycc analytics` (or a CLI subcommand) can inspect recent reports.
- Spec §8 and §9.1/§9.2 document the tool and storage path; tests cover append durability, permissions, digest rollup, and absence from prompt injection.

## Work log
