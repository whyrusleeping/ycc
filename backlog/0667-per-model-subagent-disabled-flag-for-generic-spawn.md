---
id: "0667"
title: Per-model subagent_disabled flag for generic spawn_agent
status: done
priority: 3
created: "2026-12-09"
updated: "2026-12-09"
depends_on: []
spec_refs:
    - spec.md#13. Models, credentials, and review tiers
---

## Description

The user wants some logical models usable for their own sessions but kept out of generic `spawn_agent` delegation by default, without picking a per-session allowlist each time.

## Acceptance criteria

- `[models.X] subagent_disabled = true` (negative flag; existing configs unchanged) drops X from the `spawn_agent` catalog/enum when the session's subagent selection is unset, and spawning X is refused.
- An explicit New Session selection that includes X still permits it (default-off, not a hard block).
- Coordinator, implementer and review-tier roles ignore the flag.
- `ModelConfig`/`ModelInfo` carry the flag (omission preserves stored state); the web and iOS model editors toggle it, and the New Session subagent pickers mark such models as off by default.
- iOS change built and checked on the Mac; spec §13 updated.

## Outcome

[models.X] subagent_disabled = true leaves a model out of the spawn_agent catalog and refuses spawning it when the session's subagent selection is unset. An explicit New Session selection may still include it, and coordinator, implementer and review roles ignore the flag. ModelInfo and ModelConfig carry the flag; an omitted value keeps the stored state. The web and iOS model editors have an "Offer to subagents" toggle, and the New Session pickers mark flagged models "off by default". Verified with Go tests for session/server/config/orchestrator, web build plus 601 tests, and an iOS build plus YccKit tests on the Mac. Simulator and Playwright screenshots against a scratch daemon showed the editor round-tripping the flag and the pickers' defaults.

Commit: Add per-model subagent_disabled flag: keep models out of spawn_agent by default
