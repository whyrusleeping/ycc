---
id: "0550"
title: 'Backlog groom: decisions needed'
status: proposed
priority: 3
created: "2026-11-14"
updated: "2026-12-09"
depends_on: []
spec_refs: []
---

## Description
Unattended backlog grooms record here the questions that evidence could not settle. Each entry gives the task, the problem, the evidence, and the decision needed. An entry is dropped once it is answered.

## Flags

- **0548 (TestGetBacklogGroom fix, proposed, p2).**
  - Problem: the fix landed while the task was still proposed. The task is now stale.
  - Evidence: `4d38b28` (2026-11-19, "server: TestGetBacklogGroom expects done tasks to be excluded from groom churn") changed the fixture to expect `PendingChanged == 2`. `go test ./internal/server/ -run TestGetBacklogGroom` passed on 2026-11-21.
  - Decision needed: close 0548 as done with `4d38b28` as its outcome, or delete it. A groom does not change a proposed task's status without the user.
- **0511 (protect live session state from working-tree git operations, proposed, p3), after 0568 (shared-HEAD warnings, done).**
  - Problem: one of 0511's "harden" options is to have tools refuse git operations that rewrite `.ycc` paths. 0568 has since shipped a Bash-tool detector for HEAD rewrites, branch switches and stashes on a shared HEAD, but it does not look at `.ycc` session state. The two could share one detector.
  - Evidence: the 0511 Description options list; 0568's Outcome (Bash brackets commands with HEAD and refs/stash snapshots and appends a `[shared HEAD]` warning; spec §7.3).
  - Decision needed: extend the 0568 detector to git operations that would rewrite or roll back `.ycc` session state and narrow 0511 to relocating that state, or keep 0511 as filed.
- **0286 (TUI settings: edit review tiers and per-reviewer focus prompts, proposed, p4).**
  - Problem: the task is superseded. It asks for a tier editor in the TUI, which no longer exists, and the outcome already ships in the other clients.
  - Evidence: `6ce9e51` (2026-11-10, 0481) retired the TUI. `ListReviewTiers` / `UpsertReviewTier` / `RemoveReviewTier` exist in proto/ycc/v1/ycc.proto. The web `TierEditor.tsx` (`257af00`, 0416) and iOS `ReviewTiersView.swift` (`b38f56d`) edit tiers and slots with model, label, focus prompt and thinking.
  - Decision needed: close 0286 as done by those commits, or delete it.
- **0325 (transactional Patch tool, proposed, p3) and 0350 (Bash yield policy and structured shell outcomes, proposed, p3).**
  - Problem: both were accepted (todo) and had been attempted by work sessions, then moved back to proposed with no recorded reason. Their work logs read as if they were still queued work.
  - Evidence: `4d28017` (2026-10-03, a bulk commit "Add iOS Anthropic reconnect, work-loop fixes, and web client plans") changed both from `status: todo` to `status: proposed`. No session log in this project records the change. Neither is implemented; part of 0325's groundwork landed through 0348 (Read `source_revision`, Write `expected_revision`).
  - Decision needed: re-accept either task as todo, keep it proposed, or close it.
- **0586 (line attribution of code files in shared worktrees, proposed, p3), absorbed by 0593 (candidate tree for verification, review and commit, todo, p2).**
  - Problem: near-duplicate. 0593's Description says it would absorb 0586, and one of its acceptance criteria is that 0586's criteria are met or 0586 is closed as superseded. 0593 is now accepted, so 0586 sits in the proposed list as an idea already covered by accepted work.
  - Evidence: the 0593 Description and acceptance criteria. 0586 was proposed in `bd15d9d` (with 0585, the non-blocking review note); 0593 came later from `docs/reports/shared-tree-concurrency-2026-11.md` and was moved to todo on 2026-12-08 after the user's "Go fix those" (s_gusty-basalt-8b89 events 530 and 586, `a82fc4ed`).
  - Decision needed: delete 0586 or close it as superseded by 0593 now, or keep it proposed until 0593 lands.
- **0239 (surface Anthropic refusal `stop_details` via gollama, blocked, p3).**
  - Problem: the task moved from proposed to blocked with no recorded blocker, so a reader cannot tell what would unblock it or whether it was accepted.
  - Evidence: the iOS client's analytics (`~/.local/state/ycc/analytics/events-2026-11.jsonl`) log `task.status` to `proposed`, `proposed` and `blocked` within 42 ms at 2026-11-29 15:44:14 UTC from the task menu; the file's mtime is 15:44:14.4 and no session event touches 0239 then. Three status actions in one instant may be a stray or repeated menu action rather than an intended choice (the authoring groom's inference). The work itself is not started: gollama `c6eaaa5` and ycc have no `stop_details` handling.
  - Decision needed: keep it blocked and name the blocker (for example the gollama change, which a ycc session cannot write directly), return it to proposed, or accept it as todo.
- **0661 (iOS native push via APNs plus an Alertmanager intake, todo, p3).**
  - Problem: the task names the owner's server (`cloverleaf`), says its ycc.toml has an empty `[notify]`, and describes wheeler's private alert routing (Alertmanager on that host to a private ntfy.sh topic). A stored user preference asks to keep personal deployment inventory and access details out of this open-source workspace. 0641 (done) also names the host.
  - Evidence: 0661's Description "Current state" bullets; memory note m-dmirglydlq3g (user-stated, 2026-10-31). The task file is uncommitted (written by hand from wheeler session s_even-crocus-294a, event 420). A groom does not remove facts from a task.
  - Decision needed: generalize those bullets (for example "the owner's server" and "a private push topic") before the file is committed, or keep them.
- **0423 (GetWorkingChanges: diff workstream sessions against base_commit, proposed, p3).**
  - Problem: the reported failure is gone, so only the base_commit diff remains, and that may already be covered.
  - Evidence: `cf4b1443` (2026-11-10, 0462) re-anchors a stale changeset baseline on the moved HEAD instead of failing (`inspectIncluding` in internal/git/changeset.go). PreviewMerge returns a workstream's integrated diff against its base. Workstreams are rarely used: an audit on 2026-12-08 counted 993 of 994 recent sessions in the primary worktree (s_gusty-basalt-8b89 event 528).
  - Decision needed: close 0423, or keep it for showing a committed workstream's changes in the Working changes view.
- **0666 (streamline sub-agent delegation, todo, p3) and 0593 (candidate tree, todo, p2).**
  - Problem: the review that produced 0666 suggested allowing mutating subagents in `work` mode "once candidate-tree attribution (0593) lands", but 0666 was filed with no `depends_on`. The other two parts (optional delegate mode, pruning thin wrappers) do not need 0593.
  - Evidence: s_breezy-lemur-ff3c model reply at event 180 (2026-12-09 17:29 UTC); 0666's acceptance criteria.
  - Decision needed: add `depends_on: 0593` to 0666, split the mutating-subagent criterion into a task that depends on 0593, or keep 0666 as filed.

## Work log
- 2026-11-21 groom: kept the 0471 and 0520 flags, which still apply. Rewrote the 0548 flag, because its fix landed in `4d38b28`. Added the 0568/0511 overlap flag. Removed an empty Acceptance criteria heading.
- 2026-11-22 groom: kept the 0471, 0520, 0548 and 0568/0511 flags, which still apply. Added flags for 0286 (superseded by the web and iOS tier editors) and for 0322's overlap with 0577, 0578 and 0579.
- 2026-11-23 groom: dropped the 0471 flag (done in `8628914`; file restore split out to proposed 0589) and the 0520 flag (done in `d786bef` with pictures and New chat actions). Rewrote the 0568/0511 flag because 0568 is done, and noted that 0577–0579 are done in the 0322 flag. Added flags for 0325/0350 (moved from todo to proposed without a recorded reason) and the 0593/0586 merge. Kept the 0548 and 0286 flags.
- 2026-11-30 groom: kept the 0548, 0511, 0286, 0322, 0325/0350 and 0593/0586 flags, which still apply (all those tasks are still proposed). Added flags for 0239 (blocked with no recorded blocker) and the 0641/0256 lease-naming overlap.
- 2026-12-09 groom: dropped the 0322 flag (the user accepted 0322 as todo on 2026-12-09, s_breezy-lemur-ff3c event 182) and the 0641/0256 flag (0641 was accepted and is done, `a82fc4ed`). Rewrote the 0593/0586 flag because 0593 is now todo. Kept the 0548, 0511, 0286, 0325/0350 and 0239 flags, which still apply. Added flags for 0661 (owner host and private alert routing in an open-source task), 0423 (reported failure gone since `cf4b1443`) and 0666 (no dependency on 0593 for mutating subagents).
