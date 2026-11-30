---
id: "0641"
title: 'Exclusive leases: warn on token-overlapping target names at acquire_lease'
status: proposed
priority: 3
created: "2026-11-30"
updated: "2026-11-30"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description
Current state: proposed on 2026-11-30 from the parallel agent communication audit (session s_gilded-caribou-3126; the user asked to file the audit recommendations, event 94: "File these please"). Not yet accepted.

Exclusive leases (0599, exclusive named leases for deploys and shared services) enforce mutual exclusion only on exact case-insensitive name match. Across 107 `acquire_lease` calls from 2026-11-20–30 (`ycc`: 5, `wheeler`: 102), agents invented 54 distinct names in `wheeler` and 4 in `ycc` for overlapping resources: for example, `restart normalize-v2`, `cubey normalize-v2`, `cubey-normalize-v2`, and `normalize-v2`; `wheeler-meme-app`, `restart wheeler-meme-app`, `cloverleaf meme-app`, and `wheeler-meme-app (cloverleaf)`; and `web-dist` vs `web dist` in `ycc`. Zero calls hit lock contention; collisions were avoided only because 33 `wheeler` sessions saw held leases in `list_sessions`/`list_backlog` and deferred voluntarily. Under simultaneous acquires, mismatched names allow two sessions to hold leases on the same target at once.

## Acceptance criteria
- `acquire_lease` compares the requested name against active leases held by other sessions using normalized non-stopword tokens (splitting on whitespace and `-`/`_`/`/`, ignoring generic action verbs such as `restart` or `deploy`).
- When another session holds a lease with overlapping target tokens, `acquire_lease` warns prominently naming the overlapping lease(s), holder(s), and expiry (or refuses unless explicitly confirmed; policy settled in spec §7.3).
- Tool description recommends a consistent concise target format (e.g., `<host>:<service>`).
- Unit tests cover punctuation/verb variants (`web-dist` vs `web dist`, `cubey normalize-v2` vs `restart normalize-v2`) and confirm unrelated names do not false-trigger; spec §7.3 is updated.

## Work log

- 2026-11-30 groom: added the session event for the user's request to file the audit recommendations.
