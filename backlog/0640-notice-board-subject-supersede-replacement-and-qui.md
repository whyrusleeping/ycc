---
id: "0640"
title: 'Notice board: subject/supersede replacement and quieter mid-turn session-notice digests'
status: done
priority: 2
created: "2026-11-30"
updated: "2026-12-01"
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

On 2026-11-30 at 21:00 UTC, `wheeler` held 43 active timed notices (about 19k characters). Two more mechanisms drove that:
3. Fourteen notices said "the next normalize-v2 release must include X". All of them stayed active after n193 announced that release, until the user cleared them by hand.
4. Many notices were commit reports for one or two named sessions ("commit X took your hunks whole; nothing to undo"). Every session received them.

The user accepted this task on 2026-11-30 and widened it to cover 3 and 4 ("we should figure out how to prevent that from happening so much").

## Acceptance criteria

- Timed notices support replacing prior active notices for the same target (via explicit `supersedes` ids or subject-keyed replacement with a clear tool-result note; exact semantics settled in spec §7.3) so repeated release/status notices for one service do not stack.
- Mid-turn checkpoint digests stop interrupting sessions on every peer session-notice edit (either limiting mid-turn pushes to timed notices and overlap notices while keeping session notices in the opening board and `list_sessions`/`list_backlog`, or coalescing/rate-limiting session-notice pushes).
- Tool description and prompt guidance steer routine status notices to shorter TTLs (e.g., 2–4 hours), reserving 12–24 hours for multi-hour maintenance windows or overnight hazards.
- The project as a whole has a bound on active timed notices. Past it, a post is refused or asks the poster to supersede or clear first, or the opening board shows only the newest notices plus a count and a pointer to `list_sessions`; spec §7.3 settles which.
- A post's tool result lists the poster's own and others' active notices that share its subject or tasks, so the poster can clear the ones it replaces.
- A notice can be addressed to tasks or sessions. Only the sessions focused on those tasks, or the named sessions, get it in digests; `list_sessions` still shows it. Guidance discourages posting commit reports that need no action.
- Tests cover superseding/replacement and the quieter digest behavior; spec §7.3 is updated.

## Outcome

notice gains supersedes (clears replaced notices atomically, freeing cap room) and to (task/session addressing; only named sessions or sessions focused on named tasks get it in digests, list_sessions shows all). Posts list related active notices sharing subject/tasks (poster's 3 most recent focus tasks); project bound of 12 active timed notices (user included), refusals list related ids. Session-notice changes are delivered only at a run's first checkpoint, not mid-turn. Tool description and prompt steer routine status to 2-4h TTLs and discourage no-action commit reports. Spec §7.3 updated; tests cover supersede, bound, addressing and run-start digests. go test ./... passes.

Commit: Notice board: supersedes, addressed notices, project bound, run-start session-notice digests
