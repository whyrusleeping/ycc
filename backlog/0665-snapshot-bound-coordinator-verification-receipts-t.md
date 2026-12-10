---
id: "0665"
title: Snapshot-bound coordinator verification receipts to avoid redundant reviewer rebuilds
status: todo
priority: 3
created: "2026-12-09"
updated: "2026-12-09"
depends_on:
    - "0593"
    - "0675"
spec_refs:
    - spec.md#7.3
    - spec.md#10
---

## Description
Current state: todo, not started; waits on 0593 (candidate tree, todo, not started). The user accepted it on 2026-12-09 in s_breezy-lemur-ff3c ("Suggestions 2, 3 and 4 make sense though", event 158; "Lets file backlogs for them all", event 182); it is part of suggestion 4 of that review of the "unhobbling agent harnesses" post.

Avoid paying every `standard` review to rebuild and re-run full test suites when the coordinator has already run them cleanly on the exact same Git tree.

Builds on 0593 (candidate tree for verification, review, and commit in shared worktrees), where the coordinator's verification commands run against the isolated candidate tree.

## Acceptance criteria
- A coordinator verification command executed against the exact candidate/review snapshot tree records a daemon-trusted execution receipt bound to that Git tree hash (command, exit status, tree hash, receipt id), parallel to reviewer `source_bound=true` receipts.
- `spawn_reviewers` and `re_review` attach matching tree-bound coordinator receipts to the review snapshot evidence; any subsequent edit that changes the tree hash invalidates prior receipts.
- `reviewerSystem` and `submit_review` distinguish daemon-verified coordinator receipts for the exact assigned tree from unverified plain-text claims, allowing reviewers on `standard` tiers to accept them without redundantly re-running identical build/test suites (while keeping `source_bound=true` available for independent checks or high-risk tiers).
- Spec §7.3 and §10 document the receipt trust model; tests verify tree-hash invalidation and that tampered/mismatched receipts are rejected.

## Work log
- 2026-12-09 groom: added a current-state line with the 0593 dependency and the acceptance events (s_breezy-lemur-ff3c events 158 and 182).
