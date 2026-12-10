---
id: "0675"
title: 'Candidate tree: run coordinator verification against HEAD plus this session''s changeset, and check a separated candidate builds before review'
status: done
priority: 2
created: "2026-12-10"
updated: "2026-12-10"
depends_on:
    - "0593"
spec_refs:
    - spec.md#7.3
---

## Description

Current state: todo, not started. Split on 2026-12-10 from 0593 (candidate tree for verification, review and commit in shared worktrees, accepted 2026-12-08), which keeps line attribution of code files (the review snapshot and commit side). This task holds the rest of 0593's accepted criteria: the scratch candidate tree itself and the coordinator's verification there. 0665 (tree-bound coordinator verification receipts) builds on it.

Reviewers already build and test the exact review tree with `source_bound=true` Bash (a private scratch copy of the snapshot's Git tree). The coordinator has no such place: its Bash runs in the shared worktree, so its builds and tests see other sessions' in-progress files, and three sessions in November built `/tmp` `git worktree add --detach` copies by hand (`docs/reports/shared-tree-concurrency-2026-11.md`).

Proposed direction: the daemon materializes a candidate tree, a scratch tree holding HEAD plus only this session's changeset (the same tree `spawn_reviewers` would review, line versions of shared files included), and the coordinator can run verification commands there (for example a Bash option). The tree is rebuilt when the changeset changes and removed after the commit or when the review ends. For shell edits of a code file another scope claims while shells overlap, the before and after contents could be stored (as Git blobs, only for those files) so the hunks stay attributable instead of falling back to the whole file. 0593's review noted two related limits: a session that first changes a file by shell (a generator) and only then with a file tool has no unbroken write chain, so its earlier lines are unattributed once a second session joins; and `CodeShellStart` reads every chained and line-recorded file at each shell start.

## Acceptance criteria

- The coordinator can run a verification command against the candidate tree (HEAD plus this session's changeset only); a build or test failure caused only by another session's in-progress work does not appear there.
- A candidate that does not build when separated from the other work is reported before reviewers start, naming the files (the line versions of shared files).
- The candidate tree is removed after the commit or when the review ends; it never moves the shared HEAD except through the commit's existing compare-and-swap.
- spec §7.3 describes the candidate tree.

## Outcome

Work and chat coordinators' Bash gains candidate=true (+candidate_paths): a foreground command runs in a per-session scratch checkout outside the workspace of exactly the tree spawn_reviewers reviews (private index via git read-tree; shared index/worktree/HEAD untouched; rechecked out per command, untracked output kept). spawn_reviewers/re_review run [review] candidate_check (else go vet ./... for a Go module) in a fresh checkout when the snapshot differs from the worktree (new git.Changeset.Separated); a failure or failed lookup/checkout refuses the review naming line versions and left-out files, repeat proceeds; background reviews run the check inside the job and a superseded job starts no reviewers. The tree is removed after commit/finish, review end and session end. Spec §7.3 updated; sol accepted in round 4. Daemon not rebuilt.

Commit: Candidate tree: coordinator Bash candidate=true runs in HEAD plus only this session's changes, and a separated snapshot must pass a candidate check before review (0675)
