---
id: "0669"
title: Show daemon host performance on iOS
status: done
priority: 4
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs: []
---

## Description

Expose the host history from 0668 (daemon sampler and web performance page) in the native iOS app. From a connected daemon, show current CPU, memory and GPU readings and their recent history, distinguishing unavailable readings from zero.

## Outcome

Settings → Host performance shows live CPU utilization, memory used versus capacity, and average reporting GPU utilization with up to an hour of daemon history. Missing readings are unavailable, not zero. Verified navigation and live data in an iPhone simulator; all 809 YccKit and 5 hosted app tests passed.

Commit: Add native iOS host performance charts in Settings
