---
id: "0645"
title: 'Multi-account Anthropic subscriptions: session stickiness, failover, work-loop, and health integration'
status: done
priority: 2
created: "2026-11-30"
updated: "2026-11-30"
depends_on: []
spec_refs:
    - 13. Models, credentials, and review tiers
    - 9.1 Unattended work loop
---

## Description

Wire the `subpool` router and pooled subscription execution into `config.Registry`, live sessions, subagents, work loops, daemon lifecycle, health checks, and `ycc doctor`.

## Acceptance criteria

- `config.Registry.BuildContext` builds pooled Anthropic OAuth clients backed by `subpool.Router`, honoring optional per-model `subscription` pins, session/actor stickiness, passive response-header observation, and switch callbacks.
- Coordinators stay pinned to their assigned subscription account across turns, daemon restarts, and session reopens (persisted in session events and replayed); forked sessions inherit the parent's account when eligible; spawned subagents round-robin independently and stay sticky across retained `send_to_agent` follow-ups.
- Mid-session account switches record durable events and a concise session notice without leaking credential values.
- Daemon startup wires `subusage.Service` and `subpool.Router` together and starts/stops the background usage poller cleanly.
- Work loops treat all-capped / cooled-down `PoolExhaustedError` as provider rate-limit waits using the earliest known reset time when available.
- Health monitor reports per-account Anthropic subscription status and `ycc doctor` lists all stored subscription accounts and bounds.

## Outcome

Wired subpool.Router and subusage.Service into config.Registry.BuildWithOptions with passive header observation, dual-key redaction, and lease refcounting; added sticky coordinator assignment/switch events with reopen/restart/fork replay, independent subagent round-robin, shared daemon background poller, work-loop PoolExhaustedError reset-time pacing, per-account health checks, and multi-account ycc doctor reporting. Verified with go test -race and neon review.

Commit: Wire multi-account Anthropic subscriptions into sessions, daemon, work loops, health, and doctor
