---
id: "0634"
title: 'Web sessions: filter for manual chats and work with user follow-ups'
status: done
priority: 3
created: "2026-11-28"
updated: "2026-11-28"
depends_on: []
spec_refs: []
---

## Description

Add a Manual filter to the web session sidebar. Show manually started chat sessions and work sessions where the user sent a follow-up message, without including work sessions solely because they were manually launched or flagged. Keep the default inbox unchanged.

## Outcome

Manual shows user-started chats plus work sessions with an actual non-opening user message. A manual work launch, bookmark, or agent question/answer alone does not qualify. Uses live and persisted history, with no change to the default inbox. Verified with the web and Go test suites, a Chromium check against an isolated daemon, and Swift tests/app build.

Commit: Web sidebar: filter for manual chats and work sessions with user messages
