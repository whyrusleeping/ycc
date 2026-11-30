---
id: "0618"
title: Fix flaky TestGenericAgentToolsetSurvivesReopen/explicit_none
status: done
priority: 3
created: "2026-11-26"
updated: "2026-11-30"
depends_on: []
spec_refs: []
---

## Description

`internal/session` `TestGenericAgentToolsetSurvivesReopen/explicit_none` (subagent_models_test.go:90-92) fails intermittently with "reopened spawn_agent present=true, want false" and "reopened policy nil=true". A reviewer measured 15/30 failures on baseline ef64fa9 (before 0613) and 9/30 with 0613, so it predates 0613 (graceful daemon SIGINT/SIGTERM shutdown, `7d1f750a`). The likely cause is that Reopen after Stop sometimes replays a log that does not yet contain session_started's subagent_models.

## Acceptance criteria

- Find the root cause (a race in the test, or one in Reopen/replay of subagent_models) and fix it.
- `go test -count=50 -run TestGenericAgentToolsetSurvivesReopen ./internal/session/` passes, with and without `-race`.

## Outcome

Root cause: Session.Stop closed the log without joining run, so a Stop that beat run's startup left a log with no session_started; Reopen then lost subagent_models (and mode). The start record moved into a sync.Once-guarded recordStart, which run, Stop and reap call; the model identity is read under the loop lock via the new engine.Loop.Identity(). TestGenericAgentToolsetSurvivesReopen passes -count=50 with and without -race (it failed 4/30 before), and the full -race session and engine suites pass.

Commit: 0618: record a fresh session's start before Stop/reap close its log
