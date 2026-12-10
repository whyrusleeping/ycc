---
id: "0671"
title: Age-based sunset for unconfirmed memory notes
status: proposed
priority: 4
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - docs/design/project-memory.md#Automatic grooming
---

## Description
Current state: proposed, not started. Filed on 2026-12-10 at the user's request ("File both as proposed tasks") after a review of Anthropic's post "The political economy of multi-agent governance" (2026-12-09, https://www.anthropic.com/research/multi-agent-governance).

## Why
Memory grooming starts only on size: when active memory crosses the 16 KB soft budget, or when a session starts in a project already over it (docs/design/project-memory.md, Automatic grooming). A stale note under the budget stays in every prompt until someone happens to retire it. Active notes include some recorded on 2026-11-10 about tool behavior that may have changed since. In the post's rule-accumulation experiment, sunset clauses were among the interventions that reduced accumulation: entries lapsed after a week unless they were renewed. A single agent reviewing the rulebook failed to reduce it.

## Proposed direction
- A note counts as confirmed on the date it was recorded. An agent re-confirms it by recording a superseding note, or through a lighter-weight confirm action; whether to add one is an open question.
- Notes not confirmed within a configurable period (for example 60 days, `memory.sunset_days` in `ycc.toml`, 0 to disable) become sunset candidates.
- The memory groom also starts when sunset candidates exist (within the existing cooldown), even when memory is under budget. It retires each candidate or re-confirms it with a note of its current evidence. User-stated preferences are exempt, or only flagged, never auto-retired.

## Acceptance criteria
- Notes past the sunset period are reported as candidates, and the groom starts for them under the existing cooldown rules.
- The groom either retires each candidate with an audit reason or re-confirms it, and a re-confirmed note's date moves forward.
- User-stated notes are never retired by sunset alone.
- Setting the period to 0 restores purely size-triggered grooming.
- docs/design/project-memory.md describes the sunset.

## Work log
