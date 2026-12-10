---
id: "0423"
title: 'GetWorkingChanges: diff workstream sessions against base_commit instead of failing on a stale baseline'
status: proposed
priority: 3
created: "2026-10-06"
updated: "2026-10-06"
depends_on: []
spec_refs: []
---

## Description
Current state (2026-12-09 groom): proposed. The failure described below no longer happens: since `cf4b1443` (2026-11-10, 0462 commit-tool rework) changeset inspection (`inspectIncluding` in internal/git/changeset.go) re-anchors a stale baseline on the moved HEAD instead of failing, so GetWorkingChanges on a workstream session that has committed returns its uncommitted changes (empty right after the commit). The remaining want is the first criterion, showing the diff against the workstream's base_commit; it is not built. PreviewMerge already previews a workstream's committed changes against its base.

Found during the browser smoke of web 0415 (desktop web: projects, file browser, memory and plans): GetWorkingChanges for a workstream session fails once its agent has committed — `failed_precondition: changeset baseline … is stale: HEAD moved`. Every client (web, iOS) then shows an error for "Working changes" on a finished/in-flight-committed workstream, which is the most useful moment to look at its changes.

Proposal: for workstream sessions, when the commit-tool baseline is stale because the workstream branch advanced, fall back to diffing the worktree against the workstream's base_commit (clearly labelled as such in the response scope), rather than failing.

## Acceptance criteria
- [ ] Working changes on a workstream session that has committed returns the diff vs base_commit with an explanatory scope string.
- [ ] Non-workstream stale-baseline behavior is unchanged.

## Work log
- 2026-12-09 groom: added a current-state line (the stale-baseline error is gone since `cf4b1443`; the base_commit diff is not built) and glossed 0415. Flagged in 0550 (backlog groom decisions) whether the remaining want still justifies the task.
