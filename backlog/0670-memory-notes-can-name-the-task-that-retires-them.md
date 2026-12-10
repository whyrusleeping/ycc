---
id: "0670"
title: Memory notes can name the task that retires them
status: proposed
priority: 3
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - docs/design/project-memory.md#Write and grooming policy
---

## Description
Current state: proposed, not started. Filed on 2026-12-10 at the user's request ("File both as proposed tasks") after a review of Anthropic's post "The political economy of multi-agent governance" (2026-12-09, https://www.anthropic.com/research/multi-agent-governance).

## Why
Many memory notes are workarounds for a known defect, and they stay active after the defect is fixed. On 2026-12-10 about 7 of the roughly 33 active notes worked around the commit tool and file claims sweeping in other sessions' files or hunks: m-dmrfzcj6x58s, m-dn1ytaarr90p, m-dn32xx54joai, m-dn34bhozwyxm, m-dn86kl0dr9ci, m-dn87qbgietjl and m-dn1asuhb4k79. Some of them patch or contradict each other. The structural fix is tracked in 0593 (candidate tree for verification, review and commit, todo) and in the proposed tasks 0586 (line attribution of code files), 0591 (line attribution of docs Markdown) and 0592 (generated outputs as derived files). Nothing links the notes to those tasks. Today a note is retired only when a size-triggered memory groom judges it obsolete, or when an agent calls `forget`.

The post reports the same pattern in Claude Code. Claude added a rule in more than 1 in 5 sessions with subagents and deleted one in about 1 in 100. In an experiment, caps, sunset clauses and costlier rule creation reduced accumulation, but a single reviewing agent did not.

## Proposed direction
- `remember` takes an optional list of task ids that make the note obsolete (for example `retire_when: ["0593"]`). The ids are stored in the note's metadata comment and shown in its rendered tag.
- When all named tasks are done, the note becomes a retirement candidate. Either the daemon retires it with an audit reason naming the task and commit, or the next memory groom gets it as a candidate to retire or rewrite. Which one is an open design question.
- The memory groom may add `retire_when` links to existing workaround notes when it finds a matching open task.

## Acceptance criteria
- A note recorded with `retire_when` keeps those ids in `memory.md` and shows them in prompt rendering.
- Once every linked task is done, the note is retired automatically or surfaced to the groom, following the chosen design. A retired note's audit record names the task.
- A note linked to an id that does not exist is refused when written, or reported.
- docs/design/project-memory.md describes the field and when it fires.

## Work log
