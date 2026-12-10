---
id: "0663"
title: Unattended problem-reporting tool for harness and environment friction
status: done
priority: 2
created: "2026-12-09"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md#8
    - spec.md#9.1
    - spec.md#9.2
---

## Description

Current state: todo, not started. The user accepted it on 2026-12-09 in s_breezy-lemur-ff3c ("Suggestions 2, 3 and 4 make sense though", event 158; "Lets file backlogs for them all", event 182); this is suggestion 2 of that review of the "unhobbling agent harnesses" post.

Add a lightweight, non-blocking problem-reporting tool for unattended runs (`work` loop, `watch`, and auto-groom sessions) so agents can log harness, tool, credential, task, or environment friction without polluting `memory.md` or filing noisy proposed backlog tasks.

## Acceptance criteria

- Unattended sessions receive a `report_problem` tool accepting structured fields: `category` (`environment | credentials | tool | harness | task`), `summary`, `details`, and optional `task_id` / `tool_name`.
- Calling `report_problem` appends a durable JSONL record (with timestamp, session id, origin/mode, and workspace) to `<workspace>/.ycc/harness-reports.jsonl` (owner-only permissions) and does not stop or block the session.
- Reports are never injected into model system prompts; unattended prompts note the tool so harness bugs are logged there rather than written into `memory.md`.
- Work-loop digests include a count/summary of harness reports filed during the loop, and `ycc analytics` (or a CLI subcommand) can inspect recent reports.
- Spec §8 and §9.1/§9.2 document the tool and storage path; tests cover append durability, permissions, digest rollup, and absence from prompt injection.

## Outcome

Unattended sessions (work loop, automatic grooms, integration recovery) and watch runs get report_problem (category environment/credentials/tool/harness/task, summary, details, task_id, tool_name), plus a fixed system-prompt note. Each call appends one synced JSON line (time, session, origin, mode, workspace) to the primary tree's .ycc/harness-reports.jsonl, mode 0600. It closes a torn tail first, refuses FIFOs and symlinks without blocking, and never stops the session. Reports never enter prompts. The loop outcome and completion digest count the loop sessions' reports by category. `ycc problems` lists recent reports (docs/cli.md). Spec §8, §9.1 and §9.2 are updated. Tests cover durability, permissions, torn tails, non-regular paths, the tool and prompt note, prompt isolation, a real unattended session, the digest rollup and the CLI. No proto or client change: the count travels in the existing outcome string.

Commit: Add report_problem for unattended sessions and watch runs (0663)
