---
id: "0668"
title: Show ycc host performance over time
status: proposed
priority: 4
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs: []
---

## Description
Add a Host performance page for the machine running the ycc daemon. The page is host-wide, not tied to a project or session.

Acceptance criteria:
- Opening the page shows current CPU utilization and memory usage alongside their recent history, including samples from before the page was opened when available.
- GPU utilization appears over the same time range when the host reports it. Missing GPU telemetry is labeled unavailable rather than plotted as zero; CPU and memory remain visible.

## Acceptance criteria

## Work log
