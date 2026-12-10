---
id: "0673"
title: Sessions started in a repo with no commits can review and commit once a first commit exists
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

A session whose git baseline is captured while the branch has no commits gets "git baseline for session … is unavailable: capture baseline HEAD: git rev-parse HEAD … unknown revision; review and commit are disabled because change ownership cannot be …" on every commit for the rest of its life. robots s_steady-minnow-cd08 (2026-12-08) made the first commit by hand at 03:42 (`df2fca3`) and was still refused at 03:52 and 08:08. jamapp s_glossy-bobcat-7283 hit the same on 2026-12-03. New projects reach this through onboarding, where the first session usually starts in a freshly initialised repo.

## Acceptance criteria

- A session that started on an unborn branch can commit through the commit tool: either the first commit itself, with the empty tree as baseline, or later commits once HEAD exists, with the baseline captured lazily. Which of the two is a design choice, recorded in spec §7.3.
- Its changes are attributed as for any other session (file-tool claims and shell claims made before the first commit still count).
- A test starts a session in an empty repo, writes a file, and commits it.

## Outcome

On an unborn branch the session baseline is anchored at the empty tree (HEAD resolved through an exact branch lookup, so worktree files or tags named HEAD or like the branch cannot stand in). The commit tool makes the first commit itself as a root commit, installed only while the branch still does not exist; a first commit made by hand or by another session is absorbed by the existing baseline rebase. Missing .git/index is handled, persisted baselines and snapshot cleanup accept the empty-tree head, and line attribution (LineView, RecordLines, newHeadState) resolves the unborn HEAD the same way. Design recorded in spec §7.3. Tests: git TestUnbornBaselineCommitsRootThenChild / TestUnbornBaselineAfterManualFirstCommit, session TestChatStartsInUnbornRepositoryAndCommitsRoot (Write + create_task + memory.md in a git-init repo, chat commit → root commit). git/workspacelease/orchestrator/session/tools/server tests pass; sol accepted on round 3.

Commit: Sessions in a repo with no commits can review and commit (empty-tree baseline, root commit)
