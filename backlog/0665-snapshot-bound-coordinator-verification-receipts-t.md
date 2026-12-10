---
id: "0665"
title: Snapshot-bound coordinator verification receipts to avoid redundant reviewer rebuilds
status: done
priority: 3
created: "2026-12-09"
updated: "2026-12-10"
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

## Outcome

A candidate=true Bash command that starts alone in a verified-clean checkout (tracked files and modes restored with fileMode/symlinks forced, unignored untracked files and nested repos removed, Git metadata on the path to the start directory removed, symlinked scratch/src never followed) and is at most 2048 bytes gets a daemon receipt cv_<id> with tree hash, start directory, whole command and outcome. spawn_reviewers/re_review (retained, fresh, retries) attach receipts whose tree equals the assigned snapshot tree and give them to the reviewer workspace; submit_review's new coordinator_receipt class binds only to those, else downgrades to unavailable; plain-text claims too. submit_review reports now keep only canonical fields, closing case-insensitive key-variant overrides. Reviewer/work prompts, Bash description and spec §7.3/§10 (trust model) updated. Tests cover tree-hash invalidation, forged/mismatched receipts and candidate hygiene. sol accepted in round 4; daemon not rebuilt.

Commit: Coordinator verification receipts: candidate Bash runs get daemon receipts bound to the Git tree, attached to reviewers of exactly that tree (0665)
