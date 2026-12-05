---
id: "0652"
title: 'Web: adopt iOS patterns in session list, transcript, new session, and task detail'
status: done
priority: 2
created: "2026-12-05"
updated: "2026-12-05"
depends_on: []
spec_refs:
    - docs/design/web-client.md#Desktop-first layout
    - docs/design/web-client.md#Visual language
---

## Description

Accepted by the user on 2026-12-05 after a screen-by-screen comparison of the web and iOS clients (shots and notes in the untracked `.ycc/tmp/cmp/`). The sidebar scope chips landed earlier in ea58fcc3.

## Acceptance criteria

1. Transcript user turns render as right-aligned tinted bubbles with their delivery state as a quiet caption, as on iOS, instead of a full-width block with a left accent bar and a "you" label. Pictures, row actions and screen-reader labelling keep working.
2. New session shows its options as a row of chips directly above the prompt: project, Workstream toggle, Plan only toggle, model and thinking level, and a control that opens the remaining advanced options. The model is visible without opening Advanced.
3. The main-pane session list uses the same row anatomy as the sidebar and iOS (gutter mark, mono project/task line with age or state right-aligned, two-line title, bold when unread), keeping its page-only affordances.
4. The unread mark is a small accent square, not a round dot.
5. The folded model-thinking row and the level pickers use one name, "Thinking", as iOS does.
6. Task detail offers "Start work on this task" as a prominent accent action.
7. The selected scope chip follows navigation: arriving at a page of another project while scoped to a project moves the scope to that project. The All scope stays, and picking a chip while a session is open does not get undone.
8. `docs/design/web-client.md` and `plans/web-client-smoke.md` describe the new behaviour; web tests and typecheck pass; `internal/web/dist` is rebuilt; light and dark screenshots checked.

## Outcome

Web client now shares these iOS patterns: main-pane session rows use the sidebar row (gutter mark, mono project/task line, two-line title, lowercase mono section headings); unread mark is a 7px accent square; transcript user turns are right-aligned --user-bubble bubbles with a time/delivery caption (Delivered/Queued; Sending/Sent/Not sent); the folded row and level pickers are named Thinking; New session has option chips above the prompt (project, Workstream, Plan only, model + thinking, more options); task detail's Start work is a full-width primary button; a project scope follows navigation to another project's page (scopeAfterNavigation), All stays for sessions and new-session pages. Project list and section pages still set the scope to their project as before (pages.tsx, unchanged). Declined review finding: a per-row Mark read for a session that is both waiting and unread (one attention mark per row). Verified by typecheck, 543 vitest tests, Playwright light/dark shots and keyboard checks, bundle rebuilt.

Commit: web: adopt iOS patterns in list rows, transcript, new session and task detail (0652)
