---
id: "0635"
title: Open web task detail from bare IDs and inspected backlog files
status: done
priority: 3
created: "2026-11-28"
updated: "2026-11-28"
depends_on: []
spec_refs: []
---

## Description

In web conversation text, a standalone canonical task number should open the task when it exists in that project, without requiring a # prefix. A Markdown link to a backlog file should still open the file inspector, with a shortcut there to the matching task detail.

## Outcome

Standalone canonical task numbers link only when present in the current project's backlog. Backlog-file links still open the file; the inspector offers Open task with Back to the file, including worktree copies. Verified by the production web build, 529 web tests and go test ./internal/web.

Commit: Open web task detail from bare IDs and backlog file previews
