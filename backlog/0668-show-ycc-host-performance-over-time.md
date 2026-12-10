---
id: "0668"
title: Show ycc host performance over time
status: done
priority: 4
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs: []
---

## Description

Add a Host performance page for the machine running the ycc daemon. The page is host-wide, not tied to a project or session.

## Acceptance criteria

- Opening the page shows current CPU utilization and memory usage alongside their recent history, including samples from before the page was opened when available.
- GPU utilization appears over the same time range when the host reports it. Missing GPU telemetry is labeled unavailable rather than plotted as zero; CPU and memory remain visible.

## Outcome

Added More → Host performance to the web app. The daemon retains an hour of CPU, memory and GPU samples at ten-second intervals, with unavailable readings kept distinct from zero. Verified live browser charts and preexisting history on a Linux daemon both with and without GPU telemetry; Go and web tests passed and regenerated Swift bindings built on macOS.

Commit: Show recent daemon host performance in the web app
