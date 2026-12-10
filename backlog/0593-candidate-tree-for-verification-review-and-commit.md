---
id: "0593"
title: Candidate tree for verification, review and commit in shared worktrees (HEAD plus this session's changes)
status: done
priority: 2
created: "2026-11-23"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description

Current state: in progress (2026-12-10), split once: this task keeps line attribution of shared code files in the review snapshot and commit (0586's scope); 0675 (todo, depends on this task) holds the scratch candidate tree for the coordinator's verification, the pre-review check that a separated candidate builds, and the tree's cleanup. Proposed on 2026-11-22 from `docs/reports/shared-tree-concurrency-2026-11.md` (the user asked for it to be filed as a proposal in session s_fc31ffbed8395135, event 164, 2026-11-23 02:07 UTC). Accepted on 2026-12-08: a concurrency and usage audit (s_gusty-basalt-8b89) listed it as plan item 4 ("move parallel work-loop slots to isolated candidate trees"), the user answered "Go fix those" (event 530, 00:36 UTC), and the session moved it to todo (event 586; commit `a82fc4ed`). It would absorb 0586 (line attribution of code files, still proposed), whose open question is whether a mix of two sessions' hunks builds; building the candidate answers it. 0665 (tree-bound coordinator verification receipts) depends on this task.

In the shared tree, review snapshots and reviewers' read-only shells see other sessions' in-progress work. From 18:38 to 19:15 UTC on 2026-11-22 that cost about 6 extra review rounds and 7 blockers that belonged to other tasks; for example, every 0582 round had the blocker that 0461's handler broke the build. It also led to 5 commits landed by hand. Three sessions (0461, 0580, 0582) each built a `/tmp` `git worktree add --detach` copy to test or commit their change alone. Each did so only after the conflict appeared. 0582 landed as `b5c61d7` without a reviewer accept, after `update-ref` and `git reset` in the shared tree.

Proposed direction: when the tree is shared, the daemon builds a candidate tree, a scratch worktree with HEAD plus only this session's changeset.
- The coordinator's verification commands and the reviewers' read-only shells run there.
- The commit takes exactly the reviewed candidate, then publishes into the shared index as today.
- Code files that another session also changed contribute only this session's hunks. For file-tool writes the hunks come from the write record. For shell edits of a file another scope claims, the before and after file contents are stored (for example as git blobs), but only for those files.
- Hunks that cannot be separated fall back to the current whole-file behaviour, with the other-work note (0585, non-blocking review note) and the commit refusal (0567, refusing commits of shared files).

## Acceptance criteria

- With another live session's uncommitted changes in a shared code file, the review snapshot, the reviewers' shell and the commit see only this session's changes, and the other session's lines stay uncommitted in the worktree.
- A build or test failure caused only by another session's in-progress work in a shared code file does not appear in this session's review snapshot (which reviewers build with `source_bound=true`).
- Hunks that overlap or cannot be attributed fall back to the whole-file behaviour, with the existing note.
- spec §7.3 describes code-file line attribution; 0586's acceptance criteria are met or 0586 is closed as superseded.
- Moved to 0675 on 2026-12-10: the coordinator's verification in the candidate tree, the pre-review report of a separated candidate that does not build, and removing the candidate tree after the commit or review.

## Outcome

When two live sessions edit one code file, each review snapshot and commit now takes HEAD plus only that session's lines, and the other's lines stay uncommitted in the worktree. A file is line-recorded once a file-tool write hits a path another live session claims. The earlier diff is the claimant's only if its in-memory write chain proves it. File-tool writes, and shells that ran strictly alone from a record that accounted for the file, are recorded as lines. Anything unproven, overlapping, binary, mode-changed, or touching a re-anchored record falls back to the whole file with the existing refusal and note. Separated line versions skip the claim refusal, and claims of fully committed sessions are retired. Spec §7.3 updated. 0586 closed as superseded. Coordinator candidate-tree verification split to 0675; 0665 depends on it. Reviewed by opus and sol over 4 rounds; go test ./... passes.

Commit: Attribute shared code files by line so each session reviews and commits only its own lines (0593; closes 0586 as superseded; files 0675)
