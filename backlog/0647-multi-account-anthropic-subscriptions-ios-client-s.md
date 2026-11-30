---
id: "0647"
title: 'Multi-account Anthropic subscriptions: iOS client support'
status: done
priority: 3
created: "2026-11-30"
updated: "2026-11-30"
depends_on: []
spec_refs:
    - 13. Models, credentials, and review tiers
---

## Description

Add multi-account Anthropic subscription management, live soft/hard 7-day bound editing, and per-account allowance cards with cap markers to the native iOS client (`clients/ios`).

## Acceptance criteria

- `YccKit` wraps `ListSubscriptionAccounts`, `UpdateSubscriptionAccount`, `RemoveSubscriptionAccount`, and multi-account `Begin/CompleteAnthropicLogin` and extended `SubscriptionUsageAccount` fields.
- `GlobalSettingsView` and `AnthropicLoginView` allow adding named Claude accounts, reconnecting specific accounts, editing 7-day soft/hard bounds, toggling enabled/disabled, and removing accounts.
- `UsageView` renders per-account cards with account label, pool status badge, and visual soft/hard cap markers.
- Built and tested on the configured Mac (`swift test` in `YccKit`, `xcodegen generate` + `xcodebuild` with zero new warnings) and verified in the iOS simulator.

## Outcome

Implemented YccKit RPC wrappers and SubscriptionAccountsModel with locale-safe 7-day soft/hard limit validation, multi-account AnthropicLoginModel/View with duplicate warning display, Claude subscriptions section and account editor in GlobalSettingsView, and per-account UsageView cards with 7-day cap markers. Verified on macOS with fresh swift test (745 tests, 0 failures, 0 new warnings), fresh xcodegen + xcodebuild build test (0 Swift warnings), light/dark simulator screenshots, and neon review.

Commit: Add multi-account Anthropic subscription management and cap markers to iOS client
