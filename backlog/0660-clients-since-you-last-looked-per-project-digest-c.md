---
id: "0660"
title: 'Clients: "Since you last looked" per-project digest card'
status: done
priority: 3
created: "2026-12-08"
updated: "2026-12-10"
depends_on:
    - "0657"
spec_refs:
    - spec.md#3.1
    - docs/design/ios-client.md
    - docs/design/web-client.md
---

## Description

Current state: todo, not started. Accepted on 2026-12-08: a concurrency and usage audit (s_gusty-basalt-8b89) proposed it as plan item 9, the user answered "Go fix those" (event 530, 00:36 UTC), and the session filed it as todo. It depends on 0657 (owner-assigned backlog tasks, done) so the digest can include human-owned tasks waiting on the owner.

Session forensics over 2026-11-08 to 2026-12-07 found 15 manual ad-hoc chat sessions asking agents for status summaries ("what have we gotten done this past day or two?", "check up on all the backgrounded sessions…"), driven by heavy multi-slot parallel work loops.

## Acceptance criteria

- Web and iOS project home/backlog views show a compact, dismissible "Since you last looked" digest card summarizing recent completions, newly blocked or in-review tasks, recent work-loop outcomes, and open owner-assigned tasks from 0657.
- The digest derives from existing daemon state (task status transitions, work-loop runs, owner tasks) without running an LLM turn.
- Both clients hide the card cleanly when nothing changed since the last visit.
- Unit tests cover digest summary derivation in Go/web/YccKit, and Mac `xcodebuild` + web tests pass.

## Outcome

Daemon GetProjectDigest/MarkProjectDigestSeen derive, without a model turn, what changed in a project since the user's shared seen mark: tasks completed/blocked/in review, open owner tasks (new = became one after the mark), and the latest work loop as it stood at as_of. A status journal in .ycc/project-digest.json dates changes by file mtime (ms, within (previous scan or mark, as_of]; first scan capped by the updated day). Web /p/<project> and the iOS project list show a dismissible card hidden when nothing changed; the mark advances only once the card is on screen (visible tab; iOS home list visible and app active). Spec §18.5, remote-api, web/iOS design docs updated. Verified: go test ./..., web-build (605 tests), Mac xcodebuild + YccKit 826 tests, Playwright and simulator checks against a scratch daemon. Sol accepted in round 3. Not deployed.

Commit: "Since you last looked" project digest card: daemon status journal + GetProjectDigest/MarkProjectDigestSeen, web and iOS cards (0660)
