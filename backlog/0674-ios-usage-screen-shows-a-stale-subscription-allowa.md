---
id: "0674"
title: iOS Usage screen shows a stale subscription allowance on revisits
status: done
priority: 2
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs: []
---

## Description

The Usage screen force-refreshes the provider allowance only on the first visit of a connection; later visits show that first snapshot until pull-to-refresh, while the home allowance pill reads the daemon's cached snapshot every minute. On 2026-12-10 the pill said "Allowance 100%" (work account capped, in cooldown) while Usage showed 37%/94% with no cooldown badge.

Acceptance:
- Revisiting Usage reads the daemon's cached allowance (`refresh: false`); the provider force-refresh stays limited to the first load and pull-to-refresh.
- The allowance meter stores what it fetches in AppDataCache so Usage opens with the freshest known snapshot.
- YccKit tests cover both; the app builds warning-free on the Mac.

## Outcome

Usage revisits now call GetSubscriptionUsage(refresh: false) instead of showing the first-visit snapshot for the app's lifetime; force-refresh stays on first load and pull-to-refresh. The allowance meter stores its reads in AppDataCache (generation-guarded, never over a fresher snapshot). App build clean on the Mac; YccKit 810 tests pass.

Commit: iOS: Usage screen rereads the daemon's allowance on revisits; meter shares its reads
