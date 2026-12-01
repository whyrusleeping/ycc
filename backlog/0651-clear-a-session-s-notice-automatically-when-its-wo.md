---
id: "0651"
title: Clear a session's notice automatically when its work completes
status: done
priority: 3
created: "2026-12-01"
updated: "2026-12-01"
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description

Current state: a session notice (the one-line live status set by `notice` without `expires_in`) is cleared only by the session itself or when the session ends. Committing the focused task does not clear it, and neither does finishing a run; `declareIntent` is the only writer. Idle reaping (`gc.idle_timeout_minutes`) is off by default, so a finished chat or work session stays live and idle. Its notice ("Implementing 0648…") stays in every new session's opening board and in the `list_backlog` footer, and keeps the session listed indefinitely, because a session notice keeps a quiet session listed (spec §7.3).

The user accepted this on 2026-12-01 after asking whether completed work sessions should clear their notices.

## Acceptance criteria

- When the `commit` tool finalizes a session's task, that session's notice is cleared, and the commit result says so.
- When a work-mode session finishes, its notice is cleared.
- A chat session that is idle while waiting for the user keeps its notice; finishing a chat turn alone clears nothing.
- Timed notices are never cleared automatically. The commit result lists the session's own active timed notices that name the committed task (in its tasks or `to`), as a prompt to clear or supersede them.
- Spec §7.3 describes when a session notice is cleared. Tests cover clearing on commit and on a work-mode finish, and that the chat idle case keeps its notice.

## Outcome

New Deps.WorkDone hook (Session.workDone) clears the session notice when finalizeTask actually completes a finalization (work or chat commit; replays and already-done no-ops excluded) and when a work coordinator calls finish (wrapped finish in CoordinatorTools; pm finish and chat turn ends untouched). The commit result notes the clear and lists the session's own active timed notices naming the task (tasks or to), which are never cleared automatically. Spec §7.3, the notice tool description and the notice-set result text updated. Tests: TestCommitReportsWorkDone (incl. replay keeps notice), TestWorkFinishReportsWorkDone, TestWorkDoneClearsSessionNoticeAndListsTaskNotices, TestSessionNoticeClearedOnWorkFinishKeptOnChatIdle.

Commit: Clear a session's notice when its work completes (commit finalizing a task, work-mode finish)
