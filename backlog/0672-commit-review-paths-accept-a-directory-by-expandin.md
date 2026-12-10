---
id: "0672"
title: 'Commit/review paths: accept a directory by expanding it to the changed files under it'
status: done
priority: 3
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description

Current state: todo, not started. Filed 2026-12-10 from a commit-tool failure survey (all projects, 2026-11-25 to 2026-12-10); the user asked for it to be filed as todo in this session.

The commit tool refuses a directory in `paths` with "unsafe changeset: adoption requires an individual file, not directory X" (`internal/git/changeset.go`, adoption loop). It happened 5 times in the survey: ycc `internal/web/dist` (twice, 2026-11-27 and 2026-12-10, s_dusky-oriole-40bd), wheeler `internal/adapter/forum/testdata` and `third_party`, and jamapp `server`, `ios/Art` and `ios/Jam/Assets.xcassets/Glyphs`. Each session then retried with every file listed by hand, e.g. the six hashed `internal/web/dist` bundle files.

## Acceptance criteria

- A directory named in commit `paths` (and review paths, when they go through the same adoption) expands to the changed tracked and untracked, non-ignored files under it. The expansion respects the existing exclusions (ycc state paths, the size limit for untracked files).
- A named directory with no changed files under it is reported in the result, not treated as an error.
- Tests cover a directory with added, modified and deleted files.

## Outcome

A directory named in commit or review paths stands for the changed tracked/untracked files under it (added, modified, deleted), excluding ignored, ycc state and oversized untracked files; a directory with none is listed (EmptyDirs) in the manifest, commit result and review note, and a chat commit naming only such directories is an OK no-op. Named directories also name their files for line attribution and the live-shared refusal. The scoped tree now takes the snapshot's exact entries (scopedTree), so a replacing directory's oversized files cannot leak; a file and a directory replacing each other under a named directory are refused. Spec §7.3 updated; tests in internal/git and internal/orchestrator.

Commit: Commit/review paths accept a directory, expanding it to the changed files under it (0672)
