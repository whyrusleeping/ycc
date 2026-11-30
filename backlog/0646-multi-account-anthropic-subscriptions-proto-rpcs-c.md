---
id: "0646"
title: 'Multi-account Anthropic subscriptions: proto/RPCs, CLI, web UI, and spec updates'
status: done
priority: 2
created: "2026-11-30"
updated: "2026-11-30"
depends_on: []
spec_refs:
    - 13. Models, credentials, and review tiers
---

## Description

Expose multi-account Anthropic subscription login, management, and 7-day soft/hard utilization bounds over Connect RPC, CLI, and the embedded web client, and update `spec.md`.

## Acceptance criteria

- `proto/ycc/v1/ycc.proto` (with regenerated Go, Swift, and web bindings) extends `BeginAnthropicLogin`/`CompleteAnthropicLogin` with account id/label, extends `SubscriptionUsageAccount` with account id, label, email, soft/hard limits, pool status, and cooldown, and adds provider-neutral `ListSubscriptionAccounts`, `UpdateSubscriptionAccount`, and `RemoveSubscriptionAccount` RPCs.
- `internal/server` implements the RPCs with validation, persistence to `ycc.toml`, credential removal from `secrets.json`, and safe error redaction.
- CLI supports `ycc login anthropic [--account <id>] [--label <name>]` and `ycc subscription list|set|enable|disable|rm` commands.
- Web client Settings -> Subscriptions lists all Claude accounts with status, active session count, live-editable soft/hard 7-day bounds, enable/disable, reconnect, remove, and "Add Claude account…"; Usage -> Subscription Allowance shows per-account cards with soft/hard cap markers.
- `internal/web/dist` is rebuilt via `scripts/web-build.sh` and `spec.md` §13 is updated to match the implemented design.

## Outcome

Extended ycc.proto (with regenerated Go, Swift, and web bindings) with multi-account Anthropic login, extended SubscriptionUsageAccount fields, ModelConfig.subscription, and provider-neutral List/Update/RemoveSubscriptionAccount RPCs; implemented server handlers, ycc login --account/--label and ycc subscription CLI commands, web Settings account management and Usage 7-day cap markers (with rebuilt internal/web/dist), and updated spec.md and docs/remote-api.md. Verified with buf regeneration idempotency, npm run typecheck, scripts/web-build.sh (535 vitest tests), go test -race, and neon review.

Commit: Expose multi-account Anthropic subscriptions via RPC, CLI, web UI, and spec
