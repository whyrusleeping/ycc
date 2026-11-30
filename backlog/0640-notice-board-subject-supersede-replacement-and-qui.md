---
id: "0640"
title: 'Notice board: subject/supersede replacement and quieter mid-turn session-notice digests'
status: proposed
priority: 2
created: "2026-11-30"
updated: "2026-11-30"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description
Current state: proposed on 2026-11-30 from the parallel agent communication audit (session s_gilded-caribou-3126; the user asked to file the audit recommendations, event 94: "File these please"). Not yet accepted.

In the 2026-11-20–30 audit, `wheeler` delivered 2.36 MB (~591k tokens) across 1,169 `coordination_notice` events, peaking at 29 simultaneous active timed notices and 17.8 KB (~4.5k tokens, overflowing the 20-change cap) on a single opening board (`s_ashen-dove-2698`). Individual work sessions absorbed up to 56.6 KB (~14.2k tokens across 49 deliveries, `s_lilac-donkey-aed4`), and short `watch` runs averaged 4.5 KB per wake-up.

Two mechanisms drive most of this volume:
1. Timed status notices with 12–24 hour TTLs accumulate without clearing superseded notices on the same service (on 2026-11-30 01:00 UTC, five active notices `n76`, `n78`, `n92`, `n94`, `n102` simultaneously reported different live `cubey normalize-v2` images).
2. After commit `279e5000` began pushing session-notice updates in mid-turn digests, 54% of post-Nov-26 `wheeler` deliveries (506/930) were session-notice-only mid-turn pushes.

## Acceptance criteria
- Timed notices support replacing prior active notices for the same target (via explicit `supersedes` ids or subject-keyed replacement with a clear tool-result note; exact semantics settled in spec §7.3) so repeated release/status notices for one service do not stack.
- Mid-turn checkpoint digests stop interrupting sessions on every peer session-notice edit (either limiting mid-turn pushes to timed notices and overlap notices while keeping session notices in the opening board and `list_sessions`/`list_backlog`, or coalescing/rate-limiting session-notice pushes).
- Tool description and prompt guidance steer routine status notices to shorter TTLs (e.g., 2–4 hours), reserving 12–24 hours for multi-hour maintenance windows or overnight hazards.
- Tests cover superseding/replacement and the quieter digest behavior; spec §7.3 is updated.

## Work log

- 2026-11-30 groom: added the session event for the user's request to file the audit recommendations.
