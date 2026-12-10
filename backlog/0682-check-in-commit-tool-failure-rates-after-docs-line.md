---
id: "0682"
title: 'Check-in: commit-tool failure rates after docs line attribution (0591) went live'
status: todo
priority: 2
created: "2026-12-10"
updated: "2026-12-10"
not_before: 2026-12-14T09:00:00Z
depends_on: []
spec_refs:
    - spec.md#7.3
---

## Description
Current state: todo, deferred until 2026-12-14 09:00 UTC. The user asked for this check-in on 2026-12-10 19:20 UTC in session s_ruddy-dahlia-047d after the deploy.

## Background
A survey of commit-tool calls across all projects (2026-11-25 to 2026-12-10) found 73 failures out of 782 calls. Wheeler had 41 of them, and 39 of those were the `refuseLiveShared` refusal: "another live session also has uncommitted changes in files this session changed". 33 wheeler sessions were refused; 16 were blocked only by shared Markdown docs (`docs/operations.md`, `docs/discovery.md`, `docs/mastodon-adapter.md`, …). Four sessions gave up and deferred their task. Fixes:
- 0591 (docs line attribution), `5e29908e`: Edit/Write of docs-layer Markdown records lines instead of claiming the path. It adds a new refusal when a doc taken whole has another live session's recorded lines, and a refusal of partial views that leave a code fence open.
- 4ddfcdfe: keeps untracked `.ycc` state out of changesets (the robots failures). Robots `5a8cb2b` untracked about 300 swept-in state files.
- The daemon serving these projects restarted at 2026-12-10 18:50 UTC, so the window to measure starts then.

## What to check
- Rerun `python3 .ycc/tmp/commitinv/scan.py 2026-12-10` (writes `commits.json`; `summarize.py` and `after.py` in the same directory classify refusals and what sessions did next). If the scripts are gone, re-derive the scan from `tool_call`/`tool_result` events named `commit` in `~/code/*/.ycc/sessions/*/events.jsonl`.
- Compare refusals per day after 18:50 UTC 2026-12-10 with the survey's rate (wheeler about 3/day). Count Markdown-only refusals separately; they should be near zero.
- Look for new failure kinds from 0591: the whole-doc-with-foreign-lines refusal, the code-fence refusal, "line attribution failed", and docs Markdown showing as partial or left out unexpectedly. Spot-check a few wheeler commits that list a doc as "committed only this session's lines" with `git show --stat` and the diff, to confirm no other session's lines were taken and none of the session's own were dropped.
- Check whether sessions still work around the commit tool by hand (`git hash-object`/`update-index`, `git commit` in Bash) or post "carry my hunk" notices; scan model text for "commit tool".
- Note progress on 0672 (directory in `paths`), 0673 (repos with no commits) and 0593 (candidate tree, the planned fix for shared code files), and whether their failures still occur.

## Acceptance criteria
- A short report in the work log: failure counts by kind before and after, any 0591-caused problems with session ids and evidence, and recommended follow-ups (filed as tasks, or proposed when they are new ideas).
- Wheeler `memory.md` notes about commit-tool workarounds for shared docs that 0591 made obsolete are listed for the user, not edited here; they are in another project.

## Work log
