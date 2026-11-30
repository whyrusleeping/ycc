---
id: "0644"
title: 'Multi-account Anthropic subscriptions: core auth, config, subusage, and subpool routing'
status: done
priority: 2
created: "2026-11-30"
updated: "2026-11-30"
depends_on: []
spec_refs:
    - 13. Models, credentials, and review tiers
---

## Description

Implement the daemon-side core for multiple named Anthropic subscriptions with 7-day soft/hard utilization bounds and round-robin routing, structured provider-neutrally so OpenAI subscriptions can plug in later.

## Acceptance criteria

- `internal/credenv` reserves and scrubs named OAuth secret keys (`ANTHROPIC_OAUTH`, `OPENAI_OAUTH`, `GOOGLE_OAUTH` and their `:` / `_` suffixed variants) so they cannot be referenced as `key_env` or leaked to subprocesses.
- `internal/anthropicauth` supports multiple named accounts with per-account locking, independent CAS refresh persistence, account listing/removal, and optional non-secret identity metadata (`email`, `org_name`, `account_uuid`), while preserving backward compatibility for the `"default"` account at `ANTHROPIC_OAUTH`.
- `internal/config` supports `[subscriptions.<provider>.<id>]` (`label`, `disabled`, `soft_limit`, `hard_limit`) and optional `subscription` pin on `[models.<name>]`, validates bounds (`0..100`, `soft_limit <= hard_limit`), persists mutations via `Registry`, and updates `MissingCredential` and `DiscoverConnModels` for multi-account Anthropic OAuth.
- `internal/subusage` tracks and caches usage per `(provider, account_id)` concurrently, supports non-blocking cache snapshots, passive rate-limit header observation, cache invalidation, and a bounded background poller.
- `internal/subpool` implements provider-neutral round-robin account selection, soft/hard 7-day bound evaluation, fail-open behavior when usage telemetry is unavailable, auth-failure and 429 cooldown tracking, and structured `PoolExhaustedError` integrated with `engine.ClassifyAPIError`.
- `internal/anthropicauth.Turner` supports pooled sticky-account execution with pre-turn eligibility checks and pre-output reactive failover on persistent 401 or quota 429 without breaking prompt cache on short burst 429s or 529 overloads.

## Outcome

Implemented account-keyed Anthropic OAuth storage with per-account locking and credenv prefix protection, ycc.toml [subscriptions.<provider>.<id>] 7-day soft/hard utilization bounds and per-model subscription pins, concurrent per-account subusage caching with header observer and background poller, provider-neutral subpool.Router with tiered round-robin and PoolExhaustedError classification, and pooled anthropicauth.Turner with pre-output 401/429 failover. Verified with go test -race across all six package groups and neon review.

Commit: Add multi-account Anthropic subscription auth, config, subusage, and subpool core
