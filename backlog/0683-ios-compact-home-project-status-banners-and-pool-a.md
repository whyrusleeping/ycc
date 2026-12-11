---
id: "0683"
title: 'iOS: compact home/project status banners and pool-aware allowance warning'
status: todo
priority: 2
created: "2026-12-11"
updated: "2026-12-11"
depends_on: []
spec_refs:
    - docs/design/ios-client.md#Navigation and interaction
    - docs/design/ios-client.md#Size classes and the fold
---

## Description
## Current state

Todo. Accepted by the user on 2026-12-11 (session `s_lush-flint-b92a`) after a live-data UX review on the iPhone Duo cover screen (`466×678 pt`, `84 pt` trailing rail).

## Problem

On a project screen with active status banners (observed on `robots`), chrome and banners occupy ~76% of the `678 pt` cover display (`y = 517` before the first session row):

1. `LandingView.sessionList` places `OwnerTasksBanner`, `HealthBanner`, `ProjectLoopStatusLine`, and `ProjectDigestCard` in four separate inset-grouped `Section` blocks, adding ~35 pt of empty gutter between each card (~100+ pt of blank whitespace).
2. `OwnerTasksBanner` renders the global cross-project count (`4 tasks waiting on you`) verbatim at the top of every scoped project screen (`robots`, `wheeler`, etc.), not just `Needs you` / `Recent`.
3. `ProjectLoopStatusLine` uses a full 52 pt section row whose concatenated summary truncates mid-word on the cover width (`Work loop · 1/1 working, 0 waiting · 1 se…`), whereas Backlog's compact `Loop · 1/1 working, 0 waiting` pill fits cleanly.
4. `SubscriptionAllowanceMeterModel` / `SubscriptionAllowanceSummary.needsAttention` pins a red `Allowance 100% · 7 day` banner across every home and project screen whenever any single pooled account hits 100% / cooldown (e.g. `Anthropic · work` at 100% while `Anthropic · Personal` is at 76% and `OpenAI Pro` is at 39%).

## Scope

- Combine the above-list status rows in `LandingView` into a single compact grouped section (or tight header stack) instead of separate `Section` islands.
- Scope `OwnerTasksBanner` so the global count does not repeat inside every project view (either omit it inside scoped projects or show only that project's open owner-task count when non-zero; keep the global count in `Needs you` / `Recent`).
- Make the project view's active work-loop indicator compact (matching Backlog's concise format) so its status text does not truncate mid-word on the `362 pt` cover column.
- Refine `SubscriptionAllowanceSummary.needsAttention` (and the home warning pill) for pooled subscription accounts: only show the persistent home warning banner when a provider's usable pool is near/at limit (not when a single pooled account is in cooldown while sibling accounts for that provider remain usable), and identify the affected provider in the pill text. Keep full per-account status visible in the Workspace drawer meter and Usage screen.

## Acceptance criteria

- On the Duo cover screen (`466×678 pt`) with an active work loop, unseen project digest (0660, "Since you last looked" project digest), and open owner tasks, at least two session rows are visible above the fold on a project view, with no multi-section empty gutters between status banners.
- Scoped project views do not display the unrelated global cross-project owner-task count.
- The active work-loop status row on a project view displays without mid-word truncation on the Duo cover screen.
- When one pooled account is in cooldown/100% while another account on the same provider still has headroom, the home/project views do not show a red `Allowance 100%` banner; when a provider's pool is genuinely constrained, the banner names the provider.
- Unit tests cover the pooled-account `needsAttention` logic in `YccKitTests`, and `xcodebuild` / `swift test` pass on the configured Mac with zero new warnings; light and dark screenshots verified on the Duo cover screen.

## Work log
