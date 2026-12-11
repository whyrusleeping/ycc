# ycc — a docs-driven coding harness

> Status: implemented and actively developed. This document records the current design.

## 1. Vision and principles

`ycc` is a personal coding harness whose durable project state lives in committed design
documents and a structured backlog. A coordinator agent transforms that state by delegating
implementation and review work, while an append-only session log makes the process observable
and resumable.

The design follows these principles:

- The spec is maintained with the code. A contradiction between them is a defect.
- Planning, testing, documentation, and review effort are proportional to the risk they address.
  The repository policy is in `CONTRIBUTING.md`.
- Human involvement is available at any point, but unattended work does not wait forever for a
  client.
- Sessions are portable projections of an event log. Local, CLI, web, and iOS clients consume
  the same daemon API rather than owning agent state.
- Git remains the source of code history and diffs; ycc does not replace it.

## 2. Core concepts

- **Workspace** — a git repository operated on by ycc. It contains the design docs, backlog,
  plans, memory, and code.
- **Project** — a daemon registry entry mapping a stable name to a workspace path.
- **Session** — a continuous interaction with an id, a mode, and an append-only event log.
- **Mode** — a coordinator prompt, tool set, and state machine.
- **Coordinator** — the top-level agent. In delegated work it assigns mutations to an
  implementer; in direct work it edits through the worker tools itself.
- **Subagent** — an agent with its own model, prompt, tools, history, and actor-tagged event
  stream. Implementers mutate; reviewers inspect.
- **Workstream** — an isolated git worktree, branch, and work session belonging to a project.

## 3. Architecture

```
 ┌──────────────────────── workspace machine ──────────────────────────┐
 │  ycc daemon                                                         │
 │    project/session managers ─ event logs ─ projections              │
 │    mode coordinator ─ implementer/reviewer loops ─ workspace + git  │
 │    model registry ─ docs store ─ workstream integration queue       │
 │                  Connect RPC over HTTP                              │
 └──────────────────────────────▲───────────────────────────────────────┘
                                │
             ┌──────────────────┼──────────────────┐
             │                  │                  │
             CLI           embedded web       native iOS
```

The daemon owns model execution, filesystem mutation, event persistence, project state, and
workstream integration. Clients are replaceable projections: they subscribe to events and issue
commands. This boundary lets sessions continue when a client disconnects and prevents client
suspension from becoming session suspension. Client-specific rationale is retained in
`docs/design/web-client.md` and `docs/design/ios-client.md`.

Connect RPC is used because one protobuf service supports Go, Swift, browser-compatible HTTP,
unary commands, and server streaming. `proto/ycc/v1/ycc.proto` is the authoritative wire schema;
`docs/remote-api.md` documents the HTTP surface for client authors.

### 3.1 Daemon lifecycle and projects

Persistence is opt-in:

- `ycc daemon` runs a persistent multi-project service explicitly (`--web` also serves the web
  client); run it under tmux or a service manager to outlive the shell.
- CLI commands attach to a reachable persistent local daemon when one exists; otherwise they run
  an in-process daemon tied to that command's lifetime. The current directory is its sole ordinary
  named project.
- Plain `ycc` with no command prints help pointing at `ycc daemon --web` and `ycc login`.
- `ycc --addr <URL>` attaches to the specified daemon.

A persistent daemon stores its project name-to-path registry in its state directory. Projects may
be added, renamed, and removed without changing workspace contents. Adding a project registers an
existing directory, or first makes a new one: an empty git repository (`git init`) or a clone. A
clone runs on the daemon host without prompting, through an authenticated `gh` for GitHub
repositories when one is available and plain git with the daemon user's credentials otherwise.
The add flow suggests the most recently active git repositories beside registered projects and
defaults new ones to the directory holding most projects. Starting a session in an
unknown workspace registers it. `ycc daemon` registers its startup directory when it is named with
`--workspace`, or when it is a git work tree other than the home directory; a daemon started from
an arbitrary shell directory therefore does not adopt it (or `~`) as a project. A request may
omit the project only when exactly one project is
registered; ambiguity is an error. The exception is `GetUsage`: an omitted project requests the
all-project rollup even when several projects are registered.

A persistent daemon starts in four phases (`docs/design/daemon-restart.md` §1). It first takes an
exclusive lock on `<state-dir>/daemon.lock` and binds its listener; if either fails it exits
without writing state, so a second daemon on the same state directory cannot start. It then loads
its registries and validates workstream worktrees, prepares recovered state while session
execution is held, and finally releases held sessions, derives workstream readiness (skipping
sessions idle while awaiting background jobs), and starts watches, the GC reaper, and the health
monitor. RPCs return `Unavailable` until startup finishes.

`SIGINT` or `SIGTERM` shuts a persistent daemon down gracefully, and so does a signal received
during startup, which then releases nothing further and never opens RPC admission. Every new RPC
returns `Unavailable`; open subscriptions last until their sessions close. Git sync, the
integration queue, grooms, watches, and the GC reaper stop, leaving their sessions running. Work
loops start no more sessions and stop following theirs, which keep running, and are suspended with
them (§9.1). Admitted RPCs, active model turns, foreground tools, and subagents then get
one window, `--shutdown-drain` from the signal (default `30s`, `0` skips it), to finish or reach a
clean boundary. A coordinator that is idle, paused, parked on `ask_user`, or blocked in `wait` does
not delay the drain, and neither does a subagent blocked in `wait`. A second signal ends the drain,
and a later one exits at once. Every session is then suspended for restart. A blocked `wait` (the
coordinator's or a subagent's) or `ask_user` exits with no result and claims no job report, so the
coordinator's `tool_call` stays unresolved in the log, and reopen resumes it (§5.1). Subagents,
and background jobs other than the coordinator's supervised shells (which keep running), are
killed and joined without `session_stopped`, workstream watchers are joined, and the log closes
last. Stop, idle reaping, fail-stop, and the one-shot in-process daemon keep ordinary
cancel-and-kill teardown.

A persistent daemon runs background shells under detached supervisors, so they outlive it; the
one-shot in-process daemon keeps them as child processes. Once every session is suspended,
graceful shutdown writes the restart manifest `<state-dir>/restart-state.json` (`0600`, atomic
rename, stamped with a unique `restart_id`): the sessions blocked in `wait` or idle awaiting
background jobs (`waiting_sessions`), those whose turn it cut short (`interrupted_sessions`), each
with its log's `last_seq`, and the unexpired leases without a job (`unbound_leases`, §7.3).
Sessions parked on `ask_user`, or held after an error or a pause, stay closed until a human acts,
and work-loop, watch, groom and workstream integration sessions are left to their workers. Each
suspended work loop's scheduler checkpoint carries the manifest's `restart_id`, and the manifest
lists the loop (`suspended_loops`, §9.1).
If the manifest cannot be written, the daemon logs it, records the kept leases as ended, and exits
anyway.
The next daemon's startup consumes it while execution is still held: it holds the leases again
and reopens each listed session, recording its `session_reopened` with `restart_id` before any
run starts, then removes the file. A waiting session resumes its `wait` or its awaiting idle state
(§5.1). An interrupted one goes on with the turn its history still owes; if it owes none, one
synthetic `restart_context` note, recorded just before the reopen marker (model context only,
never user input; clients do not show it), lets it continue. An entry whose log already records a
reopen for that `restart_id`, has no event at `last_seq`, or moved on past it, is skipped, so a
startup that crashes and runs again neither reopens nor nudges a session twice. A malformed entry,
or one two startups failed to prepare, is set aside in `restart-state.json.quarantined` without
affecting the others; an entry whose preparation could not be logged stays listed alone (without
the leases, which the opened daemon may release) for a startup after a crash; an unreadable manifest is moved to `restart-state.json.unreadable`. After a crash there is
no manifest: startup still holds surviving jobs and job-bound leases, but starts no model turn by
itself. A persistent daemon that cannot set up job supervision (its private runtime directory for
supervisor control sockets) does not start.

Project status is computed from local workspace state without blocking on the network. Project
metadata reports whether onboarding is still needed (no substantive configured spec entry point and
no backlog tasks), allowing clients to omit the onboarding suggestion for established projects. Git
status comes from local refs; a daemon-owned poller caches fetch-dependent metadata. No upstream,
offline operation, authentication failure, and non-git directories remain non-fatal and appear as
unavailable or stale status.

## 4. Session flow

1. A client starts a session with a project, mode, optional preset/model override, prompt, and
   optional images.
2. The daemon creates the event log and coordinator, then returns the session id.
3. Clients subscribe from a persisted sequence number. Replay is followed by live events.
4. The coordinator runs model turns and tools. Tool use, user input, subagent activity, decisions,
   document updates, and commits are events.
5. A structured question suspends attended work until an answer RPC records the response.
6. Completion records an idle report. The log remains browsable and may be reopened on the same
   history.

No session depends on an attached subscriber. A disconnected client can resume from its last
persisted sequence without asking the daemon to replicate or transfer ownership of the log.

## 5. Event log

### 5.1 Storage and durability

Each session's source of truth is append-only JSONL at:

```
<workspace>/.ycc/sessions/<session-id>/events.jsonl
```

A versioned SQLite presentation index at `<workspace>/.ycc/session-view.sqlite` accelerates remote
session opening, but it never replaces or leads the log: live catch-up is capped by the event
log's post-fsync sequence/byte boundary and ignores unterminated records. It transactionally records an
indexed-through sequence, current presentation state, stable row positions and row-update
sequences. Schema/source mismatch rebuilds it from JSONL; otherwise catch-up starts at its durable
byte offset, so a warm page does not replay prior history. Snapshot state and rows are read
atomically; snapshot and earlier-page RPCs bound complete encoded responses by both rows and bytes.
Details are fetched by stable row id, while per-row update sequences and coalesced live changes
through each advertised watermark prevent stale page/detail races and preserve edits to older or
unloaded rows. The database and its containing directory are owner-only on Unix.

On Unix, session-state directories are owner-only and event logs are owner-readable/writable only
because transcripts may contain prompts, source excerpts, tool output, and credentials echoed by
external programs. Opening legacy state repairs these modes best-effort.

Durable emission is fail-stop: once appending the event log fails, the session must not continue
mutating state that can no longer be represented. A failed append or sync is rolled back to the
last committed byte offset (truncation needs no free space), so disk exhaustion never leaves an
unacknowledged record behind. The log has one appender, so the committed boundary is both the
expected size of the file and the identity of the file this process opened: a different size, or a
different file now at that path (a working-tree checkout or a restore rewrites the log in place or
replaces it), means something outside the process rewrote it, and emission fail-stops there too
rather than appending a record past the hole or into a file no reader will follow. Readers face the
reverse case, a log that already lost events or gained records from somewhere else: a forward
sequence gap preserves ordering and leaves sequence numbers valid cursors, so indexing continues
over the survivors and records the gap, and a repeated or backwards number keeps the first event
recorded for it and drops the later ones. The log stays the transcript of record while the index
stays total, because a presentation index must never be the reason a session cannot open.
An event is committed only once its full newline-terminated line is written and synced, so an
unterminated final record is always an uncommitted torn append: readers ignore it, and opening the
log for append first preserves it in an owner-only `events.jsonl.torn-<utc>` sidecar and then
truncates it away (refusing to open, unmodified, if the sidecar cannot be written). Reopening a
live session whose log has fail-stopped releases that instance and replays a fresh one from disk
rather than requiring a daemon restart. Reopening replays model turns, tool calls and
results, user input, reasoning/provider state, focus, and lifecycle markers into a valid model
history, then appends to the same log. Multimodal bytes are never embedded in events. User-sent
pictures are retained as bounded, owner-only files beside the session log for authenticated client
display; events carry opaque
attachment references plus metadata. Model replay remains text-only because the retained payloads
are presentation data rather than reconstructed provider history. Every image entering model
history — user pictures and file-tool reads alike — is downscaled at ingestion to at most 2000
pixels per side (`internal/imagefit`): providers apply that strict per-image cap once a request
carries many images, and since images accumulate in history, one oversize screenshot would
otherwise poison every later request in the session.

A persisted session reported as running without a matching in-memory session is treated as
stopped after daemon restart, unless a planned restart's manifest reopens it (§3.1). Optional GC settings can reclaim idle in-memory sessions and old
on-disk logs; retention is disabled unless configured.

A supervised background job keeps its evidence in `<session-dir>/jobs/<job-id>/`, which is
owner-only. The directory holds the spec (never the environment), rotating tail segments, a
bounded head capture and an atomic exit record, so the job can outlive the daemon
(`docs/design/daemon-restart.md` §2). Reopen reconciles these jobs before replay
(`docs/design/async-jobs.md`):

- A downtime finish or a loss of supervision is recorded as `job_finished` (`recovered: true`)
  ahead of `session_reopened`.
- `session_reopened` lists the jobs still running in `surviving_jobs`. It sets `awaiting_jobs`
  when the session reopens idle and waiting on them: its last lifecycle boundary was a
  `session_idle` with `awaiting_jobs` (or such a reopen), with no pause, error or refusal, fork,
  question, turn or input since, and a job continuation is still pending. Their completion then
  wakes it as it would have before.
- When both fields are omitted, the reopen means what it always did: nothing survived it.

A `wait` records `wait_started` before it blocks: the call id, the resolved job ids, `for`, and
the RFC3339 deadline after its default timeout and any work-loop shell cap. A log that ends inside
that wait (a graceful restart suspended it, or a crash or stop cut it off) reopens into it rather
than giving the model a placeholder result: `session_reopened` sets `wait_restored`, the wait runs
on to its recorded deadline (or, already past it, collects at once), and its `tool_result`
(`restored: true`) continues the turn. Reports it had already claimed are returned without a second
`job_claimed`. Messages queued during that run but never delivered, and input sent while it waits,
end it early and are delivered after its result in order, as with a live `wait`. Any reopen that
goes on with a cut-off run (a restored `wait`, or history that still owes a model response) puts
that run's undelivered queued messages back first and lists them in
`session_reopened.requeued_inputs`; a session whose last turn finished reopens idle even when its
history ends on a tool result, such as `report_blocked`.

A reopen by planned restart recovery (§3.1) records `restart_id` on `session_reopened`, before the
session runs. An interrupted session whose history owes no model response then gets one
`restart_context` event (data: `text`, `restart_id`), which replay places as user-role context like
`job_notified`; it is not user input.

Persistent startup holds the supervised jobs of sessions that stay closed in a passive table, and
writes nothing to their logs. Those jobs guard their workstream's worktree and count as running
shells there until their exit is confirmed or a reopen takes them over (`docs/design/async-jobs.md`).

### 5.2 Event contract

A durable event has a monotonically increasing per-session `seq`, timestamp, session id, actor,
type, and type-specific data. Important event families are:

- lifecycle: `session_started`, `session_idle`, `session_error`, interruption/resume, reopen, fork;
- conversation: user input, model turns, reasoning summaries, questions and answers;
- execution: tool calls/results, jobs, subagent lifecycle, decisions, reviews, commits;
- durable project effects: document updates, task focus, workstream lifecycle, budget state.

Events from subagents use distinct actors and may interleave, but replay reconstructs each agent's
history independently. A final `session_idle` report is the canonical completion message; clients
coalesce an immediately repeated final model turn rather than displaying it twice.

### 5.3 Transient events

Transient events are live hints, not durable facts. They have `seq: 0`, are never written or
replayed, and may be dropped under backpressure. They therefore never advance a reconnect cursor.

`turn_delta` carries the full accumulated text snapshot for an in-progress model turn. Optional
append hints are valid only when the client's current UTF-8 length matches the supplied base;
otherwise the full snapshot wins. Clients keep an independent transient tail per actor so concurrent
subagent turns do not replace one another; a terminal delta or durable model turn clears only its
actor's tail. `retry` reports a live backoff. Durable completion or failure remains authoritative in
both cases.

## 6. Project documents

### 6.1 Design document set

A project has one well-known design entry point, `spec.md` by default, and may include an
existing documentation tree. Agents adopt the repository's established convention rather than
creating a parallel one. `.ycc/config.toml` may set a workspace-relative `spec_path` and
`doc_globs`; escaping paths are ignored. Design files are plain committed Markdown edited with
the ordinary file tools.

The spec states durable behavior, architecture, interfaces, and invariants. Design notes retain
rationale and rejected alternatives that would be noisy in the spec. `docs/design/doc-style.md`
defines the register of design docs, memory, and backlog tasks. Operational instructions belong in
the README or a reusable runbook, not in the design set.

### 6.2 Backlog

The backlog stores one Markdown file per task under `backlog/`, with YAML frontmatter for id,
title, status, priority, dates, dependencies, and spec references. Active-task bodies carry a
description, acceptance criteria, an optional plan, and a work log. On accepted completion the body
is compacted in place to the original intent, acceptance criteria when present, the outcome, and the
commit subject (the message's first line, shortened to 240 characters; git keeps the full message).
Session event logs are the source of detailed execution and usage history; git
retains the prior task body and is the reversible migration/rollback path. Backlog summaries and
dependency checks read frontmatter only, while lookup by id loads the selected body in full.

An optional `not_before` frontmatter field defers a `todo` or `in_progress` task until that
instant. `create_task` and `update_task` take RFC 3339 timestamps, stored in UTC; `update_task`
with an empty `not_before` clears it. The field is omitted when unset. Once the time is reached,
eligibility depends on the usual status and dependency gates without a task file change.

Task-sizing guidance favors coherent, independently verifiable outcomes over per-step tasks.
Ordinary implementation steps stay within the current task; separate deliverable, dependency,
risk-isolation, or evidenced context/resource boundaries justify splitting. Further splits are
reassessed against the parent's connected outcome and preserve its original acceptance criteria.
Parent closure checks those criteria and integration seams against valid existing evidence, with
repeat verification for concrete gaps, relevant changes, or regression risks—not merely because
children finished. Child statuses alone do not establish parent completion.

The selected task's canonical document is explicitly included in its changeset even when it was
untracked, unstaged, or staged at session startup. Review sees its full change against HEAD, and
acceptance commits it with the implementation. Backlog task files and `memory.md`, the task's own
document included, are committed line by line where another live session's line changes are recorded
in them (§7.3): the commit takes HEAD plus only this session's and unattributed lines, and the other
session's lines stay uncommitted in the worktree. Other baseline-dirty files stay excluded while
unchanged. Once the session changes one again, it is included whole, earlier uncommitted changes and
all, and the manifest and commit result list it as preexisting; precise hunk attribution is not
attempted. The `commit` tool's optional `paths` adopts further whole files the same way, such as
another task's work that must land together, and a bookkeeping file named there is taken whole. A
directory named there (or in review `paths`) stands for the changed files under it: tracked and
untracked, added, modified or deleted, leaving out ignored files, ycc state and oversized untracked
files; one with no changed file adds nothing and is listed in the manifest and commit result, and a
file and a directory replacing each other under it are refused, to be committed by hand. A
file another live session also changed is committed only when named there (§7.3). Review likewise
takes such files whole, and never waits on them: when the snapshot holds code files another session
also changed or that were already dirty before this session, every reviewer round is told which
files hold that other work and to judge only this task's changes, so another task's partial edits
or the build failures they cause do not block this one; the review result names the same files for
the coordinator, who names the other work at commit. A
commit may therefore carry other uncommitted work in shared files: the agent names co-included tasks
in its message or outcome rather than splitting or abandoning work to avoid it. Files the session
neither changed nor named are never committed, and whole-tree commits are never made. Inclusion
refuses a baseline index version distinct from both HEAD and the baseline worktree, or a new staged
version distinct from HEAD, the accepted baseline index, and the current worktree. Normal
bookkeeping can thus update an already-staged task without discarding independently staged content.
Worktree snapshots (the session baseline, changesets, and the initial commit of a workspace ycc
initializes) leave out untracked, non-ignored files over 100 MiB rather than hashing them into the
object store. Session start shows a warning naming them, and commit results list any still present;
they are never reviewed or committed by ycc.
The persisted baseline is unchanged; explicit task identity restores the same scope after reopen,
without relying on session focus. A preexisting dirty `done` task alone is not proof of acceptance.

Acceptance is a recoverable ordered operation: a repository-private journal first retains the
original task and completion intent, the compact task is applied, the exact scoped tree and created
commit identity are persisted, HEAD advances, only the selected index paths are published, and
acceptance events are emitted last. A failure before the HEAD update restores the active task; a
rejected attempt with no created commit may renew its scoped snapshot after source or task-evidence
fixes. A later session retrying a journal prepared under an earlier session baseline re-anchors it on
its own baseline and explicitly adopts the files the journal scoped, so accepted work is carried
rather than narrowed. Once a commit identity is created, retries remain bound to it unless HEAD has since moved
past its parent without containing it (another session committed first); that identity is then
abandoned and the scoped changes are re-inspected and committed on the new HEAD. After HEAD advances the
completed task is truthful and retries finish pending index/event publication without creating another
commit or broadening scope; if newer commits already sit on top, only selected index paths still at
the reviewed parent are advanced, to HEAD's versions. Git, event append, and journal checkpointing are not transactionally atomic. A
crash after an event append but before its checkpoint may append that event again on retry, so
finalization events carry a stable identity for consumer deduplication and publication failures are
reported as pending. A terminal event-log error prevents any new finalization mutation until the
session is reopened.

Statuses are `proposed`, `todo`, `in_progress`, `in_review`, `done`, and `blocked`. A proposed task
is captured but not accepted scope and is never ready; promotion to todo is the acceptance act.
Ready tasks are accepted active agent work whose dependencies are done.

An optional `assignee: owner` frontmatter field marks an owner task: an action only the user can
take, such as buying a service, creating an account, running sudo on a host, or giving a verdict.
It uses the normal statuses but is never ready for the work loop or listed as actionable. Agent
tasks that need it list it in `depends_on`. The user completes it with an outcome note, which
becomes its `## Outcome` section (headings in it demoted to level 3) and marks it done; a plain
status change to done or an agent `commit` of the task is refused, and an agent relaying the user's
completion passes the note as `update_task`'s `outcome`. Its dependents then become ready through the ordinary dependency gate,
and `get_task` on a dependent shows the notes of its completed owner dependencies. Backlog
summaries report an open owner task as not ready. A note names credentials by the `KEY_ENV` set with `ycc token set`, never their
values. `blocked` stays for unscheduled external events no one in the project controls.
`create_task` and `update_task` set the assignee (an empty value makes an agent task), and
`update_task`'s `add_depends_on` adds dependency edges. Creating an owner task, by an agent or
over `CreateTask`, sends the best-effort `blocked`-kind daemon notification (§14).

Ids are daemon-allocated per project. Because independent branches can still create duplicate
ids, every store scan deterministically preserves the oldest claimant and moves later claimants
to fresh ids, renaming their files and recording the repair. Dependency references to the shared
old id remain attached to its oldest claimant because any other interpretation would be a guess.
`ycc doctor` reports repairs so they can be committed.

The daemon grooms backlogs unattended once they have churned. When a session starts, it compares
content fingerprints of the project's primary-tree task files with the baseline recorded after the
last finished groom. Once 10 or more open tasks have been created or changed (in_progress tasks,
which a work session owns, and done tasks, already compacted at completion, neither count nor get
reviewed), it starts an unattended `backlog-groom` pm session in the primary tree. Like memory
grooming (§6.3), it uses the preset binding, else the default coordinator, runs at most one per
project, and waits out a persisted 24-hour cooldown from its last start, whatever that run's
outcome. The trigger is churn rather than elapsed time
because drift arrives in bursts of agent work, and an idle project then costs nothing. Counting
changed files rather than tool calls covers every writer: RPCs, agents' edits, the CLI, and merges.
The first check only records a baseline, so an existing backlog is not counted as churn. Each run
reviews the changed tasks first, oldest id first, up to 15, and fills the rest of its batch with
the oldest open tasks that have no `groom:` work-log entry. The work-log entries record progress
across runs. A finished run acknowledges only the tasks it reviewed, meaning those that gained a
`groom:` entry during the run. Every other change stays churn for the next run: changed tasks beyond
the batch, tasks it skipped, and edits other sessions made meanwhile. A run that does not finish
leaves the baseline unchanged. Unattended runs apply only fixes that
evidence settles: debris, glosses of insider references, run-together text re-derived from
evidence, and stale or contradictory state. They never change status or meaning otherwise and
never promote proposed work. Everything else becomes a flag, collected in one standing proposed
task, "Backlog groom: decisions needed", that each run rewrites rather than duplicates. Edits are
left uncommitted. `.ycc/backlog-groom.json` records the latest run (session, outcome, batch,
clipped final report) and the baseline. `[backlog] auto_groom = false` in a project's
`.ycc/config.toml` opts that project out; `backlog.auto_groom = false` in `ycc.toml` disables it
daemon-wide. Runs use the automation origin, so they stay out of session inboxes. `GetBacklogGroom`
reports this state, including progress toward the next run: the current churn count, the threshold,
and when the cooldown ends. The web backlog page and the iOS backlog view lead with that progress
(for example "4 of 10 tasks changed" or "Due in 5h"), or with the latest run while it is running or
after it failed; they also link the decisions task and offer "Groom now", which starts the
`backlog-groom` preset.

A bare spec reference names a section in the entry point; `path#Section` names another design
document. Work sessions record their active task focus in the event log, making usage and session
history attributable without out-of-band metadata.

### 6.3 Plans and memory

A plan under `plans/` is a repeatable procedure that automation cannot adequately replace. It has
concrete prerequisites, steps, and an observable outcome. One-off implementation plans live with
their backlog task when complexity warrants a durable plan.

`memory.md` stores bounded, categorized empirical observations about working on the project. It is
committed and available to agents, but is explicitly advisory, may be stale, and is excluded from
spec checking. Confirmed design constraints move into the spec; reusable procedures move into
plans; implied work becomes backlog tasks. Coordinators add notes with `remember` (optionally
superseding earlier notes) and retire notes without replacement with `forget`; only active notes
enter prompts. When active memory crosses its soft budget the daemon schedules an unattended
memory-groom pm session (preset model binding, else the default coordinator), bounded to one per
project with a cooldown and regrowth threshold; `memory.auto_groom = false` disables it.
`docs/design/project-memory.md` retains the rationale for this normative/empirical split and the
budget mechanics.

### 6.4 Spec drift checking

`ycc spec-check` is a daemon-free deterministic pre-pass. It checks concrete paths, package
directories, and code symbols mentioned in inline code spans across the configured design set,
while skipping fenced examples and ambiguous tokens. It excludes design files and backlog items
from the source search so a reference cannot validate itself. Confirmed stale references produce
a non-zero exit.

The `spec-doctor` pm preset combines that evidence with a section-by-section comparison against
code. It reports contradictions, significant undocumented interfaces, and register drift; it
does not demand code-level detail from a deliberately higher-level spec. Suggested edits and
backlog items still require the ordinary user-approved document workflow.

### 6.5 Project instructions

A committed `AGENTS.md` at the session's workspace root (the worktree, for workstream sessions)
supplies project instructions such as build and test commands and conventions; `CLAUDE.md` is
the fallback when `AGENTS.md` yields nothing. Every agent prompt that carries project memory also
carries this file, placed after the system and mode policy and before memory. It is framed as the
project's conventions: it ranks below that policy and the user, and it grants no authorization,
so it cannot widen scope or access or bypass confirmation and review gates. Unlike memory, it is
not advisory. Injection is capped at 32 KiB with a visible truncation marker. A missing, empty,
unreadable, or non-regular file, or a symlink resolving outside the workspace, adds nothing and
is not an error. `ycc doctor` names the file it picked up. Nested per-directory files and
user-global instructions are not read. The shared prompts (and the `create_task` descriptions and
automatic backlog groom) name `CONTRIBUTING.md` and `docs/design/doc-style.md` only when the
workspace has that file, so agents elsewhere do not probe for them.

## 7. Agent engine

### 7.1 Provider boundary and history

Provider clients expose context-aware blocking and streaming turns with normalized messages,
tool calls, reasoning blocks, usage, stop reasons, and errors. The engine owns orchestration and
provider-neutral history; provider libraries remain transports. Provider request builders forward
engine limits only when the target accepts them; the Codex output-cap exception is in §13.
Cancellation reaches retry backoff, token refresh, HTTP requests, and streaming reads so hard stop
and daemon shutdown do not strand inference. Provider HTTP clients built by the registry (gollama
Anthropic/OpenAI/Gemini/Ollama and the separate Codex Responses client) share a transport policy:
SSE byte-read inactivity defaults to five minutes, counting heartbeat/ping frames as progress;
a separate total-request backstop defaults to one hour. Non-SSE responses have only the total
limit. Caller/session cancellation remains independent and is never classified as a provider
stall. Every registry-built streaming provider requires a terminal event before a response
succeeds: OpenAI-compatible/Ollama SSE needs `[DONE]` or a finish reason, Anthropic needs
message_stop, Gemini needs a candidate `finishReason`, and Codex needs
`response.completed`/`response.incomplete`. EOF after partial
output without that signal is a retryable failure, not success. Standalone provider clients
built outside the registry retain their own transport defaults.

Opaque provider state needed for stateless continuation is recorded with the model turn and
replayed only to the same compatible backend. Non-compatible backends do not receive it. Gemini's
per-call thought signatures are recorded on the coordinator's `tool_call` events and restored with
those calls on replay; only the Gemini transport sends them.
Reasoning summaries may be rendered, but private or encrypted reasoning state is never presented
as transcript text.

### 7.2 Loop, repair, and failure handling

For each turn the loop calls the selected model, records the final message, dispatches tool calls,
records each result, and continues until the model yields or a control tool ends/suspends the run.
A per-run turn cap is a runaway backstop, not a normal stopping condition.

When a new work-session prompt contains exactly one existing backlog task id, the daemon preloads
its real `get_task` result, including current status/dependency eligibility, before the first model
turn, not the full backlog. The exchange is recorded
as synthetic coordinator events after the opening user input so replay reconstructs the same history.
The model may call `list_backlog` when it needs selection or information beyond the named task.
Missing, stale, or ambiguous ids use ordinary model-driven selection.

Tool arguments are validated, never reconstructed. A closing-tag/parameter signature naming a
missing declared sibling is rejected with an actionable JSON resend error before execution;
arguments remain unchanged in history and events. Ordinary literal markup is not rejected solely
for containing parameter tags.

An output-token-limit stop with no tool call records the partial turn and usage but adds no partial
assistant turn or synthetic continuation to model history. When thinking is on with an effort level
the backend expresses, the loop re-sends the same request once at lower effort (medium from high or
above, low from medium), because the whole cap usually went to one reasoning block; effort returns
to the configured level once the model acts. Otherwise, or if the retry also stops at the cap, the
run returns an error, not completion. Increase the output cap, lower effort, or ask for smaller steps
before retrying; reopen likewise leaves the original input pending. Legacy no-tool truncation retries replay without
their implicit stubs/nudges; truncated tool-call turns retain calls/results but drop incomplete
reasoning state.

LLM failures share one taxonomy: rate limit, overload, server, timeout, network, auth, invalid
request, context length, refusal, and unknown. Transient classes retry with bounded exponential
backoff and live retry events; explicit retry configuration overrides defaults. Structured
provider status/code take precedence over legacy string classification. Retries honor provider
Retry-After guidance (falling back to exhausted Anthropic rate-limit reset times on 429) within
bounded per-wait and total wait budgets, failing fast when the requested wait exceeds the bound.
The default retry ring permits eight total attempts (three for rate limits), but once a
streaming attempt has emitted generated output (text, reasoning, or tool arguments, not heartbeats) its remaining
budget is capped at two total attempts. Failed partial snapshots are cleared, never committed
as a successful turn or replayed as tool side effects;
transient retry events identify partial attempts. A failed turn records exactly one durable
`session_error` and parks with the unanswered turn intact. `Resume` can retry a parked retryable
failure without injecting dummy input.

The coordinator can explicitly roll over its selected model context at a between-turn, full-tool-batch
checkpoint. The replacement is a bounded, labeled evidence view preserving every durable user input
and complete human question/options/answer pair verbatim (or failing closed when that authority cannot
fit safely). Unattended automatic answers are labeled system assumptions, never user authorization.
The view independently retains source-labeled decisions, unresolved questions/criteria,
verification/artifact evidence, and every live job identity/owner. A `context_view_changed` event records the exact
selected summary plus old/new advisory estimates before in-memory replacement; prior events remain
intact, and replay applies the latest selected view then appends subsequent events. The evidence view
is not new user authority and does not imply completion. Pending questions are answered before an
explicit rollover, and paused/pausing sessions must be resumed before requesting one. The session run
owner serializes replacement with input and completed control results; input accepted while an idle
summary is built is durably delivered after the selected-view event so live continuation and reopen
select the same order. Cancellation, summary failure, persistence failure, or a replacement that is
not strictly smaller leaves the old selected view unchanged and does not release a pause. Because
native picture/document bytes cannot currently be reconstructed in replay, rollover fails closed when
the selected view contains media (structured user attachments anywhere in the summarized authority, or
image/document results from coordinator tools in the selected view); use a larger-context
model or start a new session and re-attach the media. An actual provider context-length rejection may
trigger one automatic rollover and retry because the rejected request performed no model/tool
mutation (a pause requested during that request is honoured first; recovery proceeds on resume); a
second immediate overflow, or a failed automatic rollover, parks with guidance to switch the coordinator to a model with
a larger context window (or start a new session with narrower authorized input), never another rollover or retry of
the same view. That durable gate also holds across reopen: input already accepted is retained in the
view but does not resend it, new input and plain retries are refused, and an actual coordinator
switch clears the gate and retries automatically. This
recovery also applies to unattended sessions within their ordinary budgets.

Provider refusals are not replayed into model history because they can poison continuation. They
remain visible as model/error events, reject additional input while parked, and may be retried by
Resume or after changing the coordinator model. A refused subagent or implementer run is reported to
the coordinator as a refusal, with `refused` on `subagent_finished`. Because what triggered it stays
in the retained context, the report names the only recoveries: a fresh-context handoff without that
material, or a different model.

Model-facing text reads are bounded by both lines and bytes and identify the shown line range,
whether more exists, and the next offset. A bounded source scan reports an unknown total rather than
claiming EOF. Foreground shell output uses a UTF-8-safe bounded head/tail projection with captured
byte/line counts and a digest. An over-budget capture (its first 4 MiB) is written to a file in
`<session-dir>/output/` that the result names, so agents page it with `Read`, `Search` or the shell
instead of rerunning; a background job's report names its output file the same way. These files are
bounded to 64 MiB per session (oldest evicted first, a later result naming any evicted file), and
agents without a session directory get the preview only. Durable tool
result events retain the exact delivered projection separately from capture metadata, and replay uses
that projection rather than a capture or a later read of its file. Every tool result, whatever the
tool, is capped before it is recorded or delivered (256 KiB, or 32 KiB for an error), keeping its
head and tail around a note of the bytes cut; replay applies the same cap, so a log holding an
older oversized result can still resume.

### 7.3 Subagents and asynchronous jobs

A subagent is another engine loop with isolated history and an actor-tagged event stream.
Implementer and reviewer contexts may be retained for a small, localized revision, or explicitly
replaced with fresh loops when a revision is broad, the approach changed, or accumulated history is
obsolete or log-heavy. Before a retained revision or re-review, the orchestrator compares its coarse
input-context estimate with the resolved logical model's context window and safe fraction and
replaces a near-limit loop automatically. A context-length failure gets one fresh recovery only at a
safe boundary: before any implementer tool executed, or before a reviewer submission. A fresh
implementer receives the full task, current bounded diff, unresolved instructions, and latest
implementation/verification report. Implementer completion returns its bounded report plus a compact
path/stat/digest manifest, a small head/tail diff excerpt, and an exact Git retrieval command rather
than replaying the complete patch into coordinator history. Fresh reviewers preserve the previously
resolved slots, models, focuses, reasoning settings, and read-only policy; they receive the current
bounded diff once, current verification handoff, the task's finding ledger (§10), and a delta
manifest since their prior snapshot, without old tool logs or tier re-resolution. Initial reviewers
receive the coordinator's optional verification handoff and the latest implementer report. A retained re-review receives the coordinator's handoff,
the latest implementer report, and a bounded name-status delta manifest from its prior scoped
snapshot plus exact current/delta retrieval commands, not another historical full patch. Subagent lifecycle events expose context mode, round, rollover reason, and old/new
advisory context estimates. Reviewer fan-out runs concurrently. A reviewer slot whose run fails
(provider outage, cancellation) is reported `unavailable`: it is no review and no finding, a round
in which every slot is unavailable is not counted, and while no unresolved finding remains (§10) the
coordinator may commit on the available reviewers' acceptance when that review is proportionate to
the risk.

A review verdict is `accept`, `revise`, or `ready_to_deploy`. The third is for tasks with
operational acceptance criteria (deploy, run a load, measure, report): the code is correct, and the
reviewer names the criteria that still need evidence. Before it existed, reviewers revised every
round while that evidence was missing, even with no code defect (cause 5 of
`docs/reports/review-cycles-2026-11.md`). A round with no revise and at least one ready verdict on
one snapshot tells the coordinator it may deploy or run that snapshot, and that the named criteria
need evidence and another review before commit. Every later review of the task is told the
criteria and the paths changed since that snapshot, submodule commits included. When all of them
look like evidence (Markdown and similar documents, logs, CSV, backlog and memory files) and no
other snapshot file names a changed document as an input, the reviewer confirms they are records of
results and need not re-review the code; any other change is reviewed as usual. A ready verdict
that did not come through `submit_review`, names no criteria, or covers another snapshot counts as
unknown.

Background shell commands and subagents share stable session-owned job ids, returned by the call
that starts each job, and three controls: `job_output` peeks, `wait` synchronizes/acknowledges
completion, and `kill_job` cancels. `job_output` with only an id returns live output/activity or the
terminal final report; explicit cursor/limit or tail requests read retained captured output. Peeks
never affect notifications.
Automatic final notifications are claimed exactly once at a checkpoint; an explicit wait suppresses
a later notification. A user message to the coordinator ends its blocking wait early so the message is
delivered at the next checkpoint rather than queued behind the jobs. Final reports remain repeatable
through either read path. pm sessions get none of these controls: their `Bash` runs foreground
only, without `run_in_background` (§9). A tracked process or subagent
publishes its terminal report before its execution ends, so its automatic notification only becomes
claimable once that execution has actually stopped and released its leases. A coordinator that has
already returned a final response while its jobs run is woken by the completion itself: every report
claimable at that moment is coalesced into synthetic job-completion context — never user input —
and the conversation continues under the same single session owner, so no wake runs in parallel
with a turn or with user input, and a completion that races the transition to idle is not missed.
Sessions parked by an explicit pause, stop, provider refusal, session error, a blocked report, or a
reopen awaiting first input are never resumed automatically; their reports are delivered at the next
checkpoint instead, and clearing an idle pause restores the completion check it held back. While
such a continuation is still possible — a live job, an unclaimed final report, or a claim already in
flight — the session is not finished: neither the unattended work loop nor idle reclamation may end
it and kill the work it is waiting for. Its `session_idle` report carries `awaiting_jobs: true`, so
workstream observers do not treat that progress report as permission to integrate; integration
recovery also waits for delegated continuation. Clients present such a session as active, not
finished: session lists (`awaiting_jobs` on live `SessionInfo`/`SessionSummary` rows) and the
session view (`SessionViewState.awaiting_jobs`, qualifying phase idle until the next
coordinator-side phase change, false once the session is no longer live) show it as waiting on
background jobs, subagent activity never changes the coordinator's phase, and the idle push/bell
is withheld until the post-wake report. Outcomes that nothing will wake stay terminal for
those observers, so a blocked session never waits on delegated work forever.
Output reads are non-consuming and use explicit absolute byte cursors/ranges or retained-tail
requests, with retained intervals and
eviction gaps reported. `wait` without ids targets the caller's live jobs; the daemon and clients
keep the registry's job listing with lifecycle timing. Agent progress exposes only bounded last-activity, current-tool, turn, and token-usage metadata, not
model text or reasoning. Completed shell jobs name their output file (up to 4 MiB, or its explicit
storage loss or eviction) in the final report. Direct (unsupervised) background processes do not survive
daemon restart, but replay restores durable job ids, owners, states, and final results; an unmatched
start becomes terminal `lost`, and id allocation continues without collisions.
Clients see the same structure as an activity graph. It contains the coordinator, one node per
subagent actor with its spawn→finish rounds, and the background jobs each actor started. The graph
is projected from indexed lifecycle events and overlaid with the live registry's status and progress
metadata. Clients can also list one actor's timed model turns and tool calls for a round or the
whole session, from the same index. Live retained job output is readable by absolute cursor. None
of these is model-facing, and none affects notification or delivery state.

Agents see elapsed time and real deadlines, never invented countdowns or spend budgets. All timing
text enters as tool results or tail messages, so the system prompt and earlier turns never change
and provider prompt caches stay valid. A finished job's report header states its runtime
(`[job job_1 done, 2m14s]`) when it is known: measured by this daemon, taken from a supervised job's
exit record, or restored from the `elapsed_ms` its terminal event recorded; a lost job shows none.
`job_output` on a running job states how long it has run, and a `wait` that returns with jobs still
running lists each with its runtime, saying how long it waited only when it reached its deadline. A
foreground `Bash` command that takes 5 seconds or more ends with `[elapsed: …]`. A coordinator turn
that starts at least 5 minutes after its previous model turn ended (a job wake-up, an answered
question, a reopen, a long tool call) is told the current UTC time and the gap, once per gap, as a
`time_note` (actor `system`, kind `gap`) that replay places like other checkpoint context. Only the
between-turn checkpoint delivers time notes, since messages from a checkpoint inside a tool-call
batch wait for the batch to end. The real hard limits are stated
where they apply: the work-loop cap on shell-only waits in the `wait` tool and the loop prompt
(§9.1), a watch run's active-time limit with one warning before it (§9.2), and quick-add capture's
turn and 5-minute wall-clock budgets in its prompt.

Normal chat can spawn general-purpose subagents with an explicit prompt, any configured logical
model, and an access level that defaults to read-only inspection but may explicitly allow workspace
mutation for delegated coding. Each spawn returns a stable agent id and a background job id. Once
a turn finishes, chat may send another prompt to that agent id with retained context (the default) or
replace its loop with fresh context. Both modes preserve the stable handle, originally resolved model,
access level, and tools, advance the round, and receive a new job id. A fresh prompt is a bounded,
self-contained handoff containing the request, relevant evidence or artifact references, unresolved
questions, and verification requirements; prior conversation and tool logs are not replayed. Generic
lifecycle events and reports expose context mode, round, and advisory context estimates. A
context-length failure reports an actionable explicit fresh retry rather than automatically replaying a
turn that may have had side effects. Read-only generic agents expose file reads, a read-only shell,
and, because research is their main use, the optional Exa web tools. Supported hosts enforce
workspace non-mutation with the reviewer sandbox; unsupported hosts visibly degrade to prompt-only
enforcement and conservatively count the agent as a mutating job.
Explicitly mutating generic agents use worker tools and may run alongside other mutating work.
Work-mode coordinators, direct and delegated, get the same `spawn_agent` and `send_to_agent`, so a
coordinator can parallelize independent coding subtasks on disjoint files. A mutating agent writes
under a child of the coordinator's mutation token, which shares the session's attribution scope:
its files join the session's changeset, and `spawn_reviewers`, `re_review`, and `commit` take them
with the coordinator's own. While a write-access generic agent or a background implementer of the
session is still running, those three tools refuse, naming the job, so no review or commit takes a
half-written changeset; the coordinator waits for the agent or stops it. A work subagent's report,
such as a second opinion on an approach, is input to the coordinator, not review; `spawn_reviewers`
remains the gate before commit. Reviewers do not get these tools.
Generic agent handles are live session state and are not reconstructed after daemon restart.

Several sessions and agents may mutate one worktree concurrently. Nothing holds the worktree for an
agent's lifetime. A session has one implementer slot, but its mutating generic agents, and other
sessions' implementers, run alongside it. Spawning a mutating agent beside a live one returns a
note naming the other writer so the coordinator can keep their files disjoint.

Exclusion is operation-scoped. A daemon-wide lease keyed by the canonical, symlink-resolved worktree
is held only for the duration of:

- one code file-tool write;
- the git half of one commit (re-inspection, hooks, HEAD compare-and-swap, and publishing the
  committed paths into the index under git's `index.lock`);
- one workstream spawn/merge/discard.

A caller that meets another section waits for it (bounded) rather than being refused. File-tool writes
to the docs layer take the docs store's lock instead of the lease. The docs layer is backlog task
files, `memory.md`, `plans/`, the spec entry point and docs set, and any other Markdown in the
worktree. These writes never wait on a commit or merge, and cannot lose a concurrent structured
update. Structured backlog and memory writes (task create/update from any client or the coordinator,
quick-add capture, `remember`, `propose_plan`) use the same store lock and no lease. Shell commands
(foreground or background) take no lease and are not counted as mutating jobs. Session startup and
the periodic remote-ref fetch take none either. Backlog reads remain available throughout; the
exceptional duplicate-ID self-repair takes a section only after detecting duplicates and defers repair
when the tree is busy. Safeguards must not block cheap, safe user work.

Change attribution replaces exclusive ownership. Each session (its coordinator and every agent it
delegates to) is an attribution scope. Writes record a claim on the path for that scope:

- A successful file-tool write is claimed directly, except of docs-layer Markdown, which is
  attributed by line (below).
- A shell command is bracketed by two snapshots of the worktree's dirty set (git status plus each
  dirty path's size, mtime, and mode). Paths that changed during the command are claimed unless
  another scope already claims them, because a concurrent session's writes can land in the same
  window. A changed path whose other claims all predate the command, when no other scope's shell ran
  meanwhile, gets an overlap claim instead:
  it stays out of the shell session's changeset but counts as that session's claim for every other
  scope, so the earlier claimant's commit sees it (below). Background shells claim when they exit.
- Running shells are registered per worktree, with the dirty set each started on (bookkeeping
  paths and docs whose line record accounts for them left out), so a command knows which other
  scopes' shells ran there while it did. Foreground commands overlap each other. A foreground
  command overlaps another scope's background job only
  once the job may have written: its starting dirty set is unknown (an oversized dirty set, a job
  recovered after a daemon restart), or a path changed after the job started and before the
  command did that no claim or unattributed mark recorded since then accounts for (a hand edit
  counts against every running job). A job that only reads, such as a remote `ssh`, a soak timer
  or a monitor, therefore leaves other sessions' foreground writes and deletions to them, and a
  job's change landing during a foreground command it had not yet overlapped goes to that command:
  the narrower window wins. A job, when it exits, overlaps every other scope's shell that ran
  during it. A changed path that no scope claims definitely (overlap claims do not count) is claimed
  definitely for the command's scope when no overlapping shell ran, or when this scope already
  claims it definitely. Otherwise it has no single likely writer, rather than going to whichever
  shell finished first: it is left unattributed. Nobody claims it, it is in no session's changeset
  (a session takes it by naming it in the commit tool's `paths`, and has it reviewed by naming it
  in `spawn_reviewers` or `re_review` `paths`), and it blocks no commit. The Bash result lists the
  paths it left unattributed and names the other sessions whose shells ran, marking background
  jobs. A job claims the unclaimed paths that changed during its run only when no other session's
  shell overlapped it. Shells attribute one at a time, so one that ends sees another either still
  running or with its claims recorded. An unattributed path is settled on a scope by
  that scope's file-tool write or its shell write while no other scope's shell runs, and is retired
  when it is committed or reverted. The mark does not depend on which sessions are live: their
  ending says nothing about who wrote the path. A path that another scope claims definitely,
  changed while any other scope's shell also ran, is left to its claimant with no overlap claim or
  notice: the change is as likely that shell's write (the claimant's own, or a third scope's), and
  this command may only have read.
- The cost of the rule: while another session's foreground command, or a job that has changed the
  worktree, runs, this session's shell writes stay unattributed until it names them in a commit or
  writes them with a file tool or a lone shell; a job's first write can be claimed by another
  session's foreground command that started before it; and a job whose run overlapped any other
  session's shell, even one that ended long before the job wrote, leaves all its writes
  unattributed, since a snapshot cannot tell when during the run a path changed.

Session logs may hold calls to `release_claim`, a former tool that released a session's claims, and
the `claim_released` events it recorded; they replay unchanged.

A shell snapshot over 20,000 dirty paths attributes nothing, so that command's writes go unclaimed.
Untracked ycc runtime state (anything under the workspace's `.ycc/` except `.ycc/config.toml`) is
never attributed and stays out of changesets, even where the project's `.gitignore` does not ignore
`.ycc/`: shell snapshots skip it, so it does not count toward that limit, and the worktree snapshot
leaves it out. A session takes such a file by naming it in `paths`; state files the project already
tracks count like any other file.

Docs-layer Markdown is the exception: backlog task files and `memory.md` (shared bookkeeping) and
other Markdown of the docs layer (the spec, the docs set, plans, other prose) are attributed by line
instead of claimed. Each scoped write of one, whether a structured docs-store write or a file-tool
Edit/Write (both under the docs store lock), is recorded as that session's line changes against the
file's HEAD content, persisted per worktree in its git directory (`ycc/bookkeeping-lines.json`).
Changes nobody recorded (shell edits, client writes, hand edits) are unattributed, as are the lines
of a session that is no longer live, so a finished session's leftovers ride along with the next
commit of a session that edits that file. Shells never claim bookkeeping. A shell write of other
docs Markdown is claimed whole, as for any file, unless the file's content is what its line record
accounts for and no unattributed change was recorded there since the shell started (the change the
shell saw was another session's recorded write). A shell write that an inspection or a recorded
write folds into the record before the shell ends is therefore still claimed, and so is a doc whose
mode the shell changed (unless the doc was clean when the shell started and another session's
recorded write of it lands before the shell ends) or that is not a regular file, is executable, or
is over 8 MiB. Line attribution reads only regular files without following links, and docs other
than bookkeeping only up to 8 MiB: a file-tool write of any other doc is claimed, and a line view
leaves any other file undecided, keeping its record. Bookkeeping is never claimed: a file-tool write
of it through a link is recorded at the link's target, and refused when that target is not a
regular file. A file-tool write that creates an empty doc claims it, having no lines to record. A
session that claims such a doc counts its unattributed lines as its own. A doc other than
bookkeeping deleted or moved by an unrecorded write keeps its record while a live session's line
changes are pending there; the deletion then follows the claim rules. Where another live session's
line changes are recorded in one of these files, the changeset takes HEAD plus only this session's
and unattributed lines, listing the file as partial, so two sessions editing different sections of
`spec.md` each commit only their own lines. A foreign shell's edits still in progress count as
unattributed lines, so they can enter another session's review or commit before that shell exits,
as whole-file commits could. A tracked rename whose source deletion the changeset leaves out can
carry the source's lines from other sessions to the destination, as under whole-file claims. An
earlier unrecorded edit first recorded while another session's read-only shell runs can give that
shell a claim, a conservative false refusal. Docs Markdown other than bookkeeping in which no live
session's line change is recorded keeps the claim rules below, as does one whose mode changed, since
a line version keeps HEAD's mode. A bookkeeping file in which this session recorded no change, other
than the committed task's own file, is left out, whoever changed it (another live session, an ended
one, or a shell, client or hand edit) and whether it was dirty before this session or became so
since: the change manifest and commit result list it, and naming it in `paths` takes it whole. A
session idle-reclaimed and reopened under the same id is live again and gets its lines back. A
session that deletes or replaces another's inserted lines, or edits a file another session created,
takes that session's change along so the result stays well-formed; a list item,
indented or blank line it adds under a heading or key line another session added keeps that line,
and the line of the same heading or key it replaced, but not the rest of that session's change. A
task file whose line version would still not parse as a task, a doc whose line version ends inside a
fenced code block (by CommonMark fence rules, inside block quotes too, a fence closing only at the
quote depth it opened at; fences in list items indented further are not checked) that the worktree
file closes, or a file with a change that could not be diffed, is refused, naming the alternatives:
commit it whole through `paths`, or wait for the other session's commit. Each line view is taken
under the docs store lock, so a write is never seen apart from its attribution, and compares content
with HEAD by the blob it cleans to, so line-ending conversion does not count as a change. The
versions a session's review and commit inspections hand out are recorded by line identity (read-only
client inspections do not replace them), so when a commit takes one of them (or the whole content),
the remaining sessions' lines, and this session's later ones, stay attributed on top of the new
HEAD; any other HEAD change re-anchors the record with the remaining differences unattributed.
Publishing a partial commit, or retrying it, leaves the file's index entry alone when something
other than the old HEAD content was staged there. Watch runs, which have no commit tool, commit
their own bookkeeping lines when they report, so their notes do not linger for a later commit to
sweep in; if that commit fails, the report is refused unless it is an alert naming the uncommitted
edits.

A code file (anything outside the docs layer) that one session alone changes is claimed whole. It
gets a line record, in the same store, once a session writes it through a file tool while another
live session claims it definitely. Only provable changes become a session's lines. The earlier
difference from HEAD counts as the claimant's lines only when it is the path's only claimant
(overlap claims included), the path is not unattributed, and the claimant's write chain accounts
for it. A write chain is kept in memory per file under a per-worktree code-line lock. It starts at
a file-tool write while nobody claims the path, noting whether the file then held HEAD's content.
It follows that session's file-tool writes and its shells that ran strictly alone, each starting
from the content the chain last saw, and it breaks on any other change. A shell runs strictly alone
when no other session's shell, background jobs included, was registered in the worktree at any time
while it ran. This is stricter than the claim rules, which leave out a job that has shown no write.
Otherwise the earlier difference is unattributed. From then on every file-tool write of the file is
recorded as its writer's lines. A shell's change is recorded as its session's lines when the shell
ran strictly alone and, when it started, the record accounted for the file's content with nothing
unattributed pending. It must also still be that record when the shell ends, with no HEAD change
folded into it meanwhile (counted, so a HEAD that changed and came back still counts).
Changes an inspection folded in as unattributed while that shell ran count as the shell's too. Line
views, file-tool writes and shell recording all take the code-line lock,
so a write is never seen apart from its record. Claims are recorded as before. A changeset takes such a file as this
session's line version (HEAD plus only its lines, listed as partial) only when the record separates
cleanly. Another live session must have lines there. The version must hold no line another scope
inserted and leave out no HEAD line another scope deleted. This session must not have deleted or
replaced another scope's inserted line, and the file must not be one another scope created.
Unattributed changes and ended sessions' lines fail these tests, as do hunks that overlap. Anything else, and
binary content, files over 8 MiB, mode changes and files that are not regular, falls back to the
claim rules below: the file whole, the other-work review note, and the commit refusal while another
live session claims it. A file that separates is never refused for the other session's claim,
since all of that session's changes there are its recorded lines and stay in the worktree. Once a
session's lines in such a file are all committed (typically its own line version), no change there
is unattributed and the file's executable bit is HEAD's, its claim on the file is retired, so the remaining writer's commit is not
held by it. Reviewers' `source_bound` builds materialize the snapshot tree, so a build or test
failure caused only by the other session's lines there does not reach them. Reviewers' plain
read-only shells and the coordinator's ordinary shell still run in the shared worktree and see both
sessions' lines.

Work and chat coordinators also have a candidate tree: a scratch checkout, outside the workspace, of
HEAD plus only this session's changeset, the same tree `spawn_reviewers` would review (the focused
task's changeset, line versions of shared code files included, with the current review paths or
the given `candidate_paths` adopted whole). Bash with `candidate=true` runs a foreground command
there, so a build or test failure caused only by another session's in-progress work does not appear
in it. The tree has its own private Git index; checking it out never reads or moves the shared
index, worktree or HEAD, which change only through the commit's compare-and-swap. Each command
checks out the current changeset's tree again, rewriting only files that differ (executable bits
and symlinks included, whatever the repository's `core.fileMode` and `core.symlinks`), removing
untracked files that are not ignored (nested repositories included) and keeping ignored build
output, and is refused while a command for an earlier tree still runs there.
A command that starts alone in a checkout Git then reports identical to the tree apart from ignored
files, with no other candidate command starting before it ends, and whose text is at most 2048
bytes, gets a coordinator verification receipt: a daemon-recorded id with the full Git tree hash,
the repository-relative directory the command started in, the whole command and its outcome (exit
status, timeout or execution error, failures included), shown in the command's result. The daemon
keeps a session's latest 64 receipts in memory. `spawn_reviewers`
and `re_review` (retained or fresh) attach the receipts whose tree is exactly the assigned
snapshot's tree (newest 12) to the reviewers' evidence and give their ids to the reviewers' workspaces; any edit that
changes the snapshot's tree hash leaves the earlier receipts unattached. Reviewers may cite one in
`submit_review` as `coordinator_receipt` with its `receipt_id`; the daemon replaces the claimed
evidence with the receipt's command, directory and outcome, and downgrades to `unavailable` an id it did not
give that reviewer for its assigned tree (a forged id, a receipt for another tree, a reviewer's own
`source_bound` receipt) and any such citation in a plain-text reply. `submit_review` reports keep
only their canonical fields, so a key variant the coordinator's case-insensitive decoding would
match cannot replace a checked classification, receipt or snapshot id. A receipt proves what the
daemon ran on which tree and how it ended, not that the command covers the criteria; ignored
output of earlier commands, such as build caches, persists in the candidate tree, unlike a
reviewer's fresh `source_bound` scratch tree. Before each checkout the daemon replaces anything an
earlier command left in place of the scratch or source directory (a symlink is removed, never
followed) and removes Git metadata at the source root and in each directory down to the commands' starting
directory, which `git clean` keeps. The receipt guards
against such leftovers and against unverified claims, not against a coordinator that deliberately
subverts it: coordinator commands run unsandboxed with the user's permissions and could change
ignored files, the toolchain or anything else outside the tree. Verification the coordinator only describes in its
handoff remains unverified prose.
Candidate commands are not registered as worktree shells, so a long build there does not overlap
other sessions' shells; a write one makes to the shared worktree anyway is left unattributed to
this session (another shell running then may be taken for its writer). When
a review snapshot is separated from the worktree (its tree differs from the worktree's content in a
file other than docs-layer Markdown: a code file's line version, or any change it leaves out, such
as another session's work or a file already dirty at the baseline), `spawn_reviewers` and
`re_review` first run the project's candidate check in a fresh private checkout of exactly that
snapshot's tree, removed afterwards: `[review] candidate_check` in `.ycc/config.toml`, else
`go vet ./...` for a Go module, else none. A failure, or a Git lookup or checkout that fails, refuses
the review before any reviewer starts, naming the check, its output tail, the line versions and the
files left out; asking again for the same snapshot proceeds, with the failure in the reviewers'
evidence. A background `spawn_reviewers` returns its job id at once and runs the check as the job's
first stage, ending the job with the refusal instead of starting reviewers; a job whose check ends
after a newer review has started leaves that review's reviewers in place. A passing check is
reported to the reviewers too. The candidate tree is
removed after a commit, when a work session finishes, when a review ends (after any command still
running there) and when the session ends.

A session's changeset — reviewed, inspected by clients, and committed — then:

- excludes paths that only other scopes claimed, and unattributed paths it does not claim, listing
  the unattributed ones (the change manifest, and the commit result or its "nothing to commit"
  refusal, say to name them in `paths`);
- includes paths both claimed, reporting them as shared;
- adopts baseline-dirty paths other than bookkeeping files that changed since the baseline,
  whole, reporting the earlier changes that ride along;
- leaves out baseline-dirty paths only another scope has written since.

A commit (the `commit` tool, in work and chat modes) refuses a path in its changeset while another
scope that claims it, overlap claims included, is a live session, because the file is committed
whole and its uncommitted changes
would ride along. A code file taken as this session's line version (above) is not refused. The refusal names the files and the alternatives: wait for the other session to
commit them (its commit then takes this session's edits along), move further work on them to a
workstream (§14.1), or take them whole deliberately by naming them in `paths` and naming the other
session's work in the message or outcome. It refuses the same way a docs Markdown file other than
bookkeeping, or a code file with a line record, that it takes whole rather than as this session's line version (a shell rewrite, a
rename, a carried scope, a code file that does not separate) while another live session's line changes are recorded in it. Files a
retried finalization adopts only to rebuild an earlier session's scope do not count as named.
Code files are split by line only where the record separates them, since code is also edited
through shells and generators that leave no line record. Overlap claims are approximate (the change may have been the claimant's own
concurrent shell write, or the user's), so naming the file is always available. Claims of sessions
that are no longer live do not refuse; those files are included whole and reported as shared. Backlog task files and `memory.md` are never claimed, so
they never cause a refusal.

A baseline-dirty path changed by a writer nobody claimed (typically the user, or this session's own
shell) is included rather than refused or silently dropped. Other unclaimed changes are attributed
to whichever session commits them. When the tree is shared, the change manifest and review evidence
list them as unclaimed, alongside the other classifications.

Claims persist per worktree in its git directory (`ycc/claims.json`), with their overlap marks and
the unattributed paths, so they survive daemon restarts (a record from
before unattributed paths turns its ambiguous claims and released paths into unattributed ones).
They also outlive the writing session, which keeps a stopped session's uncommitted work attributed to
it. A claim or unattributed mark is retired once its path matches HEAD again (committed by anyone, or reverted). The check
runs after each commit and whenever a changeset is computed.

A commit by any session moves HEAD. Other sessions' baselines are rebased onto the new HEAD when it
fast-forwards their baseline commit. A newly committed path becomes clean baseline state when it was
clean at the baseline, or when the commit took exactly its baseline content. A path that was only
partly committed keeps its leftover changes as pre-existing state. Concurrent sessions therefore keep
reviewing and committing on one linear history. A prepared commit whose parent was overtaken is
abandoned and redone on the new HEAD at the next attempt. A HEAD move outside the baseline's history
(reset, rebase, checkout) re-anchors the baseline on the new HEAD the same way instead of making it
stale: the work is still in the worktree, so it stays committable, and the commit result reports the
move because files it left differing from HEAD count as changes. Distinct worktrees (workstreams, §14.1)
remain the way to isolate builds and tests completely.
A session started on an unborn branch (a repository with no commit yet) anchors its baseline at the
empty tree, so files present at its start count as pre-existing dirty state and its own claims and
shell writes are attributed as usual. Its commit tool can make the first commit itself: a root
commit of its changeset, installed only while the branch still does not exist. A first commit made
otherwise (by hand, or by another session) is absorbed like any other commit: the baseline is
rebased onto it.
Sessions in one worktree share its HEAD, index and stash, so a shell command that rewrites or
switches HEAD there (an amend, reset or rebase that leaves HEAD off its old commit's descendants, a
branch switch, a detach) or stashes there while other live sessions work in that worktree is
surfaced rather than silently allowed. The shell's bracketing snapshots also record HEAD's branch
and commit and `refs/stash`, for the shell's worktree and for worktrees the command text targets
with `cd` or `git -C`. A `git stash` subcommand other than `list` or `show` at a command position
of the text counts too, since a push and pop in one command leave the stash unchanged; quoted text
and here-documents are data, not commands. The text scan does not follow control flow, so a `cd`
adds a place later commands may run in rather than replacing the shell's directory (the scan keeps
bounded sets, with the shell's own directory and directories named by absolute paths kept apart
from, and ahead of, those composed from relative ones), and a stash
whose location is not certain is reported as possible in each candidate worktree. The command
has already run, so its result (a background shell's when it exits) carries a warning per affected
worktree. It says what changed while the command ran (a
snapshot cannot tell whether this command or a concurrent process did it), names the other live
sessions of the project in that worktree (sessions of another project are only counted), and asks
the agent, if it made the change, to check that their work is still in the tree, to commit through
the commit tool, and to use a workstream for history of its own. Fast-forwards of a branch or a
detached HEAD and a session alone in its worktree get no warning. This is independent of session
coordination below.
`docs/design/async-jobs.md` explains the single-delivery and concurrent-mutation
rationale.

Session coordination is an experimental, per-project awareness layer over those claims, set by
`[experimental] session_coordination` in the project's `.ycc/config.toml` (default off; there is no
daemon-wide switch, so enabling it for one project never affects another). Clients read it from
`ProjectInfo` and change it with `SetProjectSettings`, which edits only that line. A session gets the
feature when the setting is on as it is built (started or reopened), because its tool set is fixed
then; turning the setting off applies at once: the tool answers that coordination is off and no
further notices are delivered. With the setting off nothing is added, except that `list_sessions`
still lists exclusive lease holders (below). Work-loop sessions are the
exception for session notices: they get the `notice` tool for their session notice alone, and it
keeps working and their session notices stay shown when the setting is off or turned off (§9.1).

- **`list_sessions`** is a read-only tool for coordinators (pm included, so it can see live sessions
  before grooming) and mutating subagents (implementers and
  mutating generic agents), not read-only agents. Without arguments it lists the project's other
  top-level sessions in the primary tree and its workstreams, as the `list_backlog` footer does
  (sessions quiet for over an hour are omitted): id,
  mode, activity state, held or earlier focus, a one-line title (the opening prompt, or the task when
  the prompt is the mode default), worktree, running jobs, and the paths the session claims with
  claim age, each bounded and marked when cut. `path=` lists the claimants of a path in the project's
  primary tree or one of its workstreams, including sessions that have ended, with live or ended
  state, last activity, and focus. Claims are
  evidence of uncommitted past writes, not reservations; claim times persist with the claims.
- **Overlap notices.** A write that touches a path another session's scope already claims tells
  both sides once per path and session pair: the writer in its Write/Edit result, or in its Bash
  result when a shell changed a path another scope claimed before the command started (the shell
  records only an overlap claim), and the other session's live coordinator at its next safe checkpoint.
  Unattributed paths cause no notice; the shell's result lists the paths it left unattributed. They
  are nobody's claim, so `list_sessions` and the `list_backlog` footer do not list them, and
  `ListProjectNotices` never sets the deprecated `ClaimedPath.ambiguous`; `ycc notices` and the
  web and iOS Live sessions views list every claim the same way.
  That coordinator is never woken and its `wait` does not end early; the notice simply waits for its
  next run. Each side is told only if its own session has the feature. Backlog task files and `memory.md`
  are never claimed, so they never cause one. A notice names the path, the other session, and its
  focused task or title. Neither output names a session of another project, even one registered in
  the same repository. Delivered notices enter history as one user-role message recorded as a
  `coordination_notice` event (actor `system`) where it entered, so replay, reopen and rollover
  reproduce it; notices still pending are memory-only and are not restored after reopen or restart
  (`list_sessions` rediscovers the overlap).

- **Notice board.** Coordinators also get one `notice` tool (not in integrate or pm mode; pm
  still receives the board at checkpoints); subagents
  read the board through `list_sessions` and report to their coordinator. A notice is either
  session-scoped or timed, and the arguments choose which:
  - Without `expires_in`, `notice(text)` sets or replaces the session's **session notice**, its
    one-line live status (at most 300 characters; longer agent text is clipped with a note in the
    tool result rather than rejected); empty text clears it. It lives only in the live session and
    ends with it, and a session notice keeps a quiet session in session listings. The session's
    work completing also clears it: every `commit` that commits (work or chat mode, with or
    without a task; a retry that only replays a completed finalization does not), whose result
    says so, and a work-mode `finish`. A notice set after that stays. A chat turn that ends,
    waiting for the user, keeps it. Idle expiry hides it: a session that is not working (no turn,
    running job, pending question or pause) and holds no lease, with no activity for 2 hours, drops
    its notice from session listings, notice-board deliveries and `ListProjectNotices`, and with it
    the listing the notice kept, until it is active again. Timed notices are never cleared
    automatically; the commit result lists the session's own active timed notices that name the
    committed task (in their tasks or `to`), so it can clear or supersede them.
  - With `expires_in`, `notice(text, expires_in, subject?, supersedes?, to?)` posts a **timed
    notice** to the project board: one line of at most 500 characters, an optional subject of at
    most 60 (a service, or "master tests"), and an expiry from 1 minute to 24 hours. It outlives the
    posting session until it expires or is cleared. Agent calls clip over-long text or subject with
    a note in the tool result rather than dropping the notice, while the user RPC validates the
    bounds strictly. The daemon records the poster's session, actor and its three most recently focused tasks. A session
    may hold 3 active timed notices and post 6 in any hour, and the project 12 active timed
    notices, whoever posted them (the user included). A post past either active bound is refused
    with a pointer to `supersedes` and clearing, listing the active notices that share its subject
    or tasks; the board stays bounded rather than shown cut.
    The tool description and coordinator prompt steer routine status to 2–4 hour expiries,
    keeping 12–24 hours for multi-hour maintenance windows or overnight hazards, and discourage
    notices that need no action from others, such as commit reports telling a session there is
    nothing to undo.
  - `supersedes` names active timed notices (any poster's) the new one replaces, such as an
    earlier release or status notice for the same service. They are cleared in the same step with
    the reason "superseded by" the new id, so they free their room under both active bounds; ids
    no longer active are named in the result and otherwise ignored. Nothing is replaced
    implicitly: the post's result instead lists the other active notices, the poster's own
    included, that share its subject (case-insensitively) or a task (the poster's focused tasks
    and the tasks it is addressed to), so the poster can clear the ones it replaces.
  - `to` addresses a timed notice to at most 8 task ids or session ids (`s_…`, live sessions of
    the project other than the poster). Only the named sessions and the sessions whose log has
    focused one of the named tasks get it in their checkpoint digests, the opening board included;
    a session that takes up a named task later gets it then. Watch runs get the same filtered
    checkpoint digests as other coordinators; their seeded watch context has no timed board. `list_sessions` and the `list_backlog` footer
    still show it to all, marked "for <targets>", and `ListProjectNotices` lists it. The user RPC posts unaddressed notices without `supersedes`.
  - `notice(clear_id, reason)`, with no other argument, clears an active timed notice, whoever
    posted it (the user clears through `ClearProjectNotice`); the board records who cleared it and
    why. A `subject`, `supersedes` or `to` without `expires_in` or a `reason` without `clear_id`
    is refused, as is a
    call naming neither `text`, `expires_in` nor `clear_id`; the operation follows which arguments
    are present, so a blank `expires_in` or `clear_id` is refused rather than read as a session
    notice (unused arguments are omitted, not sent as null). Without the board, any argument besides `text` gets the
    board-off answer and changes nothing.
  Notice, subject and reason text is sanitized to one printable line. Historical logs with the
  retired `set_intent`, `post_notice` and `clear_notice` calls still replay. On the wire and in
  clients a session notice keeps its earlier name, intent (`LiveSession.intent`,
  `ListProjectNotices.intents`), and `notices` lists timed notices.
  Notices persist per project in the daemon state directory (`<state>/ycc/notices/`, keyed by the
  primary tree), outside the worktree and git; the poster's log records `notice_posted` /
  `notice_cleared`.
  `list_sessions` and the `list_backlog` footer show each session's session notice on its row
  with the time it was set, and the active timed notices in a board section. Set, post and lease
  start times show the time of day (`01:41 UTC`) while recent and the date too (`2026-12-01 01:41
  UTC`) once 12 hours old or from an earlier UTC day. Watch-run context lists session notices with
  the live sessions. Every coordinator's first checkpoint, a watch run's
  included, delivers the current timed notices and other sessions' session notices as its opening
  context; later checkpoints deliver a digest of timed notices posted or cleared by other sessions
  since the last one, and the first checkpoint of each later run (a new message, a job wake-up, a
  reopen) also the session notices other sessions set or updated since the last delivered ones.
  Mid-turn checkpoints leave session-notice changes for the next run, so peer status edits never
  interrupt a turn; timed notices and overlap notices still arrive mid-turn. A digest holds
  at most 20 changes; the timed-notice changes left out follow at the next checkpoint and the
  session-notice changes when the next run starts. Expiry and cleared/ended
  session notices are silent; a timed notice clear (a supersede included)
  stays reportable for an hour, and only to sessions that were told of the notice. Nothing wakes a session or ends its `wait` for a notice. A digest enters history
  as a `coordination_notice` event (actor `system`) where it entered, so it replays identically;
  nothing pending is kept across a reopen, so a reopened session's first checkpoint delivers the
  current board again and never an expired notice.
  Notice text is untrusted peer content, never `user` input. The digest and the
  coordinator prompt frame a notice as a reason to check, not an authorization: the receiver acts
  only within its own mandate and says so in its report. A notice cannot answer a pending
  `ask_user` question, approve a commit or deploy, or promote proposed work.
  `ListProjectNotices` and `ClearProjectNotice` let clients read and clear the board, and
  `PostProjectNotice` lets the user post to it (same bounds, no per-session caps; the board names the
  user as poster). `ListProjectNotices` also returns the project's live sessions as `list_sessions`
  sees them, structured, so clients can show who holds which task and path.

Coordination stays advisory: there are no directed agent-to-agent messages, locks, or reservations,
except for exclusive leases.

- **Exclusive leases.** Chat and work coordinators have `acquire_lease(name, reason, ttl,
  job_id?)` and `release_lease(name)` whether or not session coordination is on; integrate, pm and
  watch sessions do not (a 2026-11-26 audit found no pm or watch lease calls). A lease is a
  project-wide exclusive hold on a named target such as a deploy target or a shared service. Names
  are one printable line of at most 80 characters, compared case-insensitively. The reason (at most
  200 characters) is required, and the ttl runs from 1 minute to 24 hours. The daemon keeps each
  project's leases in memory, keyed by the primary tree, and records the holder session, its
  focused tasks, the reason, and the acquired and expiry times. Acquiring a lease another
  session holds fails at once, naming the holder, its reason and the expiry. Nothing waits or polls.
  The tool description asks for target names, not actions, in one concise form: `<host>:<service>`
  or `<service>`. Because names still vary, a successful acquire compares the name's target words
  with other sessions' held leases: lowercase runs of letters and digits (split on spaces, `-`,
  `_`, `/`, `:`, `.` and other punctuation) without action verbs (`restart`, `deploy`, `build`,
  `run`, `check`, `test`, `sync`, `update`, `start`, `stop` and similar), join words, single
  characters, numbers and version tags such as `v2`. Leases sharing a word (`web-dist` and
  `web dist`, `cubey normalize-v2` and `restart normalize-v2`) are listed in a warning at the top of
  the result with holder, reason and expiry, asking the caller to release its lease and wait if
  the target is the same. The lease is still granted: overlap is a guess, so it never refuses.
  Acquiring a lease the session already holds renews it with the new reason and ttl. A session may
  hold 8 leases. With `job_id`, a running background job of the session, the lease is also
  released when that job exits, so it outlives the turn; a renewal without `job_id` keeps the job.
  A lease is released by `release_lease` (holder only; for a lease nobody holds, such as one that
  already expired or ended with its job, it reports that, and the session's last release of it,
  rather than failing), at expiry, when its job's execution has stopped, and when the holder
  session ends (stopped or reclaimed, which also kills its jobs). A lease belongs to the holder's
  session id: while its job may still run, it stays held for a
  closed session, a reopen of that session takes it over, and job-bound leases survive a daemon
  restart or crash in `<state-dir>/leases.json` (`docs/design/async-jobs.md`). A job-bound
  acquire, renewal or release is acknowledged only once that file records it. A job whose
  execution is unknown, or that the restarted daemon cannot follow, holds its lease until a
  confirmed exit, expiry or the holder's release (or an operator's `cleared` marker on a closed
  session's job). A lease without a job survives only a graceful restart: suspension keeps it and
  the restart manifest carries it with its original expiry (§3.1), so the next daemon holds it for
  the closed holder until a reopen takes it over or it expires; a crash ends it. The holder's log
  records `lease_acquired` (name, reason, expires_at, job, renewed) and `lease_released` (name, why:
  released, expired, job_exited or session_ended), including a release while the holder is closed.
  A refusal points to the `list_backlog` footer, which shows held leases under their holder, as
  `list_sessions` and `ListProjectNotices` sessions (as `leases`) do; a held lease keeps a quiet
  session listed. While session coordination is off, `list_sessions` is still offered and lists
  only the other sessions holding leases (no claims, notices or `path=` queries; with none, or for a
  `path=`, it answers informationally that coordination is off and there is nothing to list), and
  `ListProjectNotices` lists the sessions holding leases without focus, intent or claims; the web
  and iOS Live sessions views show them below the coordination-off note, and the iOS More menu
  always offers that view (the web sidebar line appears only while a lease is held). A stopping
  session's job-attached lease stays held until the job's execution has actually stopped, and the
  listings keep showing that session, as stopping (or as closed after a daemon restart), until the
  lease ends.

### 7.4 Reasoning settings

Thinking and effort resolve per logical model, with a session-only per-model override taking
precedence over persisted model config and then defaults. Roles that share a model share its
default depth; a reviewer slot may override depth for that review only. Unsupported settings
degrade without failing the turn and produce at most one visible warning per session/role.

Clients choose one level from `off|low|medium|high|xhigh|max`. Each model reports the levels it
supports: its `thinking_levels` override (§13) or its backend's default list. The defaults omit
levels a provider ignores or rewrites:

| Backend | Levels | Mapping |
|---|---|---|
| `anthropic` | all six | `off` disables thinking; other levels set adaptive thinking at that effort |
| `openai` (API key or Codex subscription) | `low medium high xhigh` | `reasoning_effort` / `reasoning.effort`; `off` would omit the effort (model default) and `max` would be sent as `xhigh` |
| `openai-compatible`, `glm` | `low medium high` | `reasoning_effort`; how the server applies it is server-specific |
| `gemini` | `low medium high` (`xhigh` added for `gemini-4-neon`) | `thinkingConfig.thinkingLevel`; thinking cannot be turned off, so `off` is not offered; because Gemini rejects unsupported levels, saved effort is clamped too |
| `ollama` | `off high` | thinking on/off only; the effort is not sent |

A newly chosen level that a model does not support is clamped rather than rejected: a supported
level is kept, `off` becomes the model's lowest level, and any other level becomes the nearest
supported level above `off` (ties go to the higher level). Clients apply the same rule when a model
change leaves the selected level unsupported. A watch's level is clamped for each run. Saved model
config is neither revalidated nor clamped, so an older unsupported value keeps working as before.

A level picked when starting a session or workstream (`coordinator_thinking`, beside
`coordinator_model`) and `SetThinking` on a live session apply to that session only: `ycc.toml`
is unchanged. The start-time level is recorded in `session_started`; each live change records
`thinking_level_changed` with the clamped level per model, and reopen rebuilds the overrides from
those events. `SetThinking` without a session id saves the clamped level in each targeted model's
config. A watch's optional `thinking` applies to its runs (§9.2). Reported reasoning tokens are a
subset of output tokens, not a separate billable class.

## 8. Tools and access policy

Worker tools provide file read/write/edit, bounded textual code search, shell execution, optional
Exa web search/fetch, multimodal reads, and structured finish/block outcomes. Coordinator tools add
backlog management, planning, implementation/review delegation, revision, commit, questions,
memory, and session control. Tools are model-callable JSON-schema interfaces; control tools can
suspend, resume, spawn, or end loops.

A coordinator tool that only writes a project file earns its place by what an ordinary Write or
Edit would lose. `propose_plan` stays for that reason: its `plan_proposed` event marks the plan in
the web and iOS session timelines, carries the plan text into the Markdown export, and survives
context rollover among the session's decisions; it writes the task's plan section through the docs
store's lock like the other structured backlog writes. The other coordinator tools carry state or
side effects beyond a file write (task claims, review ledgers, finalization, questions, jobs, memory
provenance), so none is a thin wrapper.

`Search` is a compact ripgrep-backed interface, available to editing and inspection agents while
Bash remains the escape hatch. Its schema requires `pattern`; `path` (default `.`) and `glob[]`
provide scope; `mode` is `literal` (default) or `regex`; `output` is `matches` (default), `files`, or
`count`; `context` adds 0–10 nearby lines to match output; and `limit` (default 100, maximum 500),
`max_bytes` (default 32 KiB, maximum 64 KiB), and `offset` bound and continue results. Calls execute
`rg` with direct argv—never shell interpolation or a fallback that changes semantics—and report an
actionable error when the executable, arguments, path, or regular expression is invalid (an
over-cap `context` points to Read with offset/limit; an over-cap Bash `timeout_s` points to
`run_in_background`, whose jobs have no runtime limit). Successful
results start with `status=ok`, `status=no_match`, or `status=end`, plus the effective mode/output,
scope, offset, returned-record count, and truncation state. Truncated results include `next_offset`;
repeating the same call with that offset retrieves the next deterministic path-sorted record range.
Matches and context use ripgrep-style `path:line:text` and `path-line-text` references; file and count
output use `path` and `path:count`. Repository ignore rules apply by default, hidden paths are omitted,
and `.ycc`, `node_modules`, `vendor`, `dist`, and `build` trees are additionally excluded.
`include_ignored`, `include_hidden`, and `include_generated` independently and explicitly override
those policies.

A reproducible fixture (since pruned) compared representative Search calls with Bash+rg tool
calls. Both returned the same references in one call (one model round trip per operation). Reference response sizes were 131 versus 227 bytes for a quoting-sensitive literal, 604
versus 703 for 20 scoped regex matches, and 464 versus 563 for 30 per-file counts (Search versus
Bash+rg). Search also supplies the explicit scope, mode, status, and continuation metadata above.
The ignore, Unicode, context, large-result, pagination, error, and cancellation fixtures in the
Search tests cover the remaining contracts; this is a deterministic tool comparison, not a claim of unperformed
live-model evaluation.

Read accepts paths outside the workspace, except the ycc user config/secrets directory and
daemon token file. Read/Search scopes and Write/Edit reject those locations with symlink-aware
checks as defense-in-depth, not a boundary against Bash. Write and Edit are otherwise confined by
resolved filesystem paths to the workspace plus configured trusted write roots. This is an
accident guardrail, not a security boundary.

Model/repository-triggered shell commands (including background and reviewer Bash), repository
Git commands (including hooks), and Search subprocesses scrub inherited `YCC_TOKEN`,
`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `EXA_API_KEY`,
`ANTHROPIC_OAUTH`, `OPENAI_OAUTH`, `GOOGLE_OAUTH`, and every configured provider `key_env` name seen in this daemon process, including
retired configurations. This is a denylist, not an allowlist, to preserve operator tools such as
gh, ssh-agent, npm registries, and Go proxies. Explicit workspace/worktree environment overrides
are trusted and applied afterward. Same-uid shells can still read files or
inspect the daemon: real credential isolation requires a separate uid or container that cannot
read daemon credentials or process state (proposed task 0432; not implemented).

Write defaults to create-only; replacing an existing
file requires an explicit overwrite policy and its current full-content SHA-256 revision. Missing,
invalid, or stale preconditions leave existing content unchanged; an all-zero revision is refused
as a placeholder, with advice to Read the file for its real revision. An Edit whose `old_string`
and `new_string` are identical writes nothing: it succeeds as a no-op when the text matches exactly
once and fails like any Edit when it is missing or ambiguous. Successful file mutations report
before/after size and line counts plus the resulting revision; Edit additionally reports a bounded,
line-referenced changed-region excerpt while retaining exact-match semantics. Text Read accepts
regular files, scans at most 8 MiB, retains at most 64 KiB per source line, renders at most 2,000
Unicode code points per line, and returns at most 2,000 lines or 128 KiB. Reads of regular files up
to the scan limit expose a full-content source revision distinct from the bounded projection hash.
Ordinary binary
files return size and detected-type metadata instead of text. Pipes, devices, sockets, and other
non-regular files are rejected; the opened descriptor is nonblocking and validated so a path
replacement cannot turn a prior regular-file check into a blocking FIFO read. Cancellation is
checked before opening and between bounded reads. Path lookup, open/stat, directory operations,
and an already-running regular-file/filesystem read are OS calls that Go cannot portably interrupt,
so cancellation of a stalled filesystem call remains OS/filesystem-dependent. Images and PDFs
read through the file tool become native model content when supported; their explicit size limits
and backend degradation prevent accidental unbounded embedding.

Reviewers receive read and shell inspection but no mutation or web tools: a verdict rests on the
assigned snapshot and its source-bound evidence, and the coordinator supplies any external facts in
the review handoff. On supported Linux hosts their shell is filesystem-write-restricted with
Landlock or bubblewrap; inability to establish an available sandbox fails closed. Hosts without
either mechanism visibly degrade to prompt-only read-only enforcement. The lease is an
execution-coordination mechanism, not a security sandbox: unrestricted shell commands can access
paths outside the leased worktree, spawn detached processes, or otherwise bypass filesystem policy.

Questions support one or several prompts, each with optional choices and a free-text alternative.
They must contain enough context to answer without reading the transcript. Positional batch
answers and single answers are distinct wire forms but reduce to the same durable question
exchange.

Unattended sessions (work-loop sessions, automatic grooms and integration recovery) and watch
runs also get `report_problem`, for harness, tool, credential, task or environment friction the
project owner should fix. It takes `category` (`environment`, `credentials`, `tool`, `harness` or
`task`), a one-line `summary` (at most 300 characters), optional `details` (at most 4 KB) and
optional `task_id` and `tool_name`. Each call appends one JSON line, with the time, session id,
origin, mode and workspace, to `.ycc/harness-reports.jsonl` in the project's primary tree (mode
0600, synced before the call returns); it never stops or blocks the session. Those sessions'
system prompts carry a fixed note naming the tool, so harness and tool bugs go there rather than
into `memory.md` or proposed tasks. The reports themselves never enter a prompt. `ycc problems`
lists recent reports.

Forge access through operator-installed official CLIs is intentionally outside the public tool
surface; `docs/design/forge-integration.md` records that trust-boundary decision.

## 9. Modes

Modes differ by who drives the workflow, not by which tools were removed: the user drives **chat**,
the work pipeline drives **work** (a picked task or the loop), and **pm** serves project onboarding
plus scheduled and maintenance runs. Chat is the interactive default. A November 2026 usage review
found 152 owner-started chat sessions, 18 work and no interactive pm: chat already has the backlog
tools, memory, `ask_user` and subagents, so pm-shaped requests went to chat. New-session preset
suggestions were clicked four times, and three of those were then cancelled.

- **chat** is free-form assistance with direct worker tools and no fixed workflow, and the mode a
  new session starts in. Finished,
  verified work is committed by default, through a `commit` tool that takes the files the
  session changed, whole, plus any named paths. Given a task, it also completes that task in the
  same commit. `[chat] finished_work` in a project's `.ycc/config.toml` sets the policy: `commit`
  (the default), `commit+push` (the tool then pushes the current branch to its upstream; a failed
  push leaves the commit and is reported), or `ask` (the agent asks with `ask_user` first). The
  final reply names what was committed and pushed. Before this, finished chat work sat uncommitted
  behind a closing "should I commit?" or "changes are uncommitted", and about 12% of the owner's
  follow-up messages were some form of "commit".
- **work** drives one accepted task through implementation, proportional review, backlog update,
  and commit. Starting from a task implies work; the work loop starts it too.
- **pm** manages design docs, backlog, investigation, onboarding, and grooming. It may inspect the
  workspace but is prompt-constrained not to implement code. Users meet it as project onboarding
  (`onboard`: learn the project, then build its backlog with the user, §19.2), offered when a
  project needs onboarding and as a re-onboard action afterwards. Its other presets are
  maintenance, started from where they apply or by the scheduler: spec checking (`spec-doctor`,
  "check docs against code" on the project page), memory grooming (`memory-groom`, the Memory
  page and automatic grooms), and backlog grooming (`backlog-groom`, the backlog page and automatic
  grooms: a bounded batch of tasks checked against the backlog rules in
  `docs/design/doc-style.md`, editing only backlog files and flagging what evidence does not
  settle). An optional preset-to-model binding supplies an independent editorial perspective
  without changing role defaults. pm has no lease, `notice` or background job tools, and its
  `Bash` runs foreground only; it keeps read-only `list_sessions` (§7.3).

`ListModes` reports the default mode and, per preset, its placement (onboarding, project, backlog,
memory), so clients put each preset in its place without lists of preset names. New session
offers no mode or preset grid by default; explicit mode choice sits behind an advanced
disclosure.
A prompt entered with a preset replaces the preset's opening prompt; a preset started with no
prompt uses the preset's own opening prompt. A pm-to-work
handoff requires explicit approval and carries the selected task and planning context. Mode
transitions are recorded; clients start sessions and otherwise project the daemon-owned state.

Chat has a reversible **plan only** toggle, for the stretch of a conversation that should think and
decide before building; pm's guardrail went unused partly because it had to be chosen at session
start. The user turns it on or off at any point (`SetPlanOnly`), or starts a chat with it on. The
change is recorded at once (`plan_only_changed`, shown in the session state and transcript) and
the tools enforce it from their next call: `Write`/`Edit` outside the design docs (spec entry point
and doc globs), backlog, plans and `memory.md` are refused with a message saying so, including when a
symlink would redirect an allowed path elsewhere, and spawned agents run read-only (a follow-up to an
agent started with write access is refused). `Bash` stays available, so as in pm that part is a
prompt boundary. The coordinator learns of each change at its next turn boundary from a short
user-role note, recorded as `plan_only_delivered` where it entered the conversation so replay and
reopen reproduce it; a context rollover re-posts the note while plan only is on. Turning it off keeps
the context and tells the model it may now implement. Only chat sessions take the toggle.

### 9.1 Unattended work loop

The daemon repeatedly starts fresh work sessions while ready tasks remain. It skips proposed,
blocked, in-review, dependency-blocked, deferred, and done tasks, and ready tasks held by another live session
in the same workspace. A session holds every task it has focused while it is mid-turn, paused, or
waiting on its own background work or a question; once it is idle between turns, an in_progress
task it left is ordinary continuation work. Work sessions' backlog views mark held tasks not
actionable and end with the project's other live sessions (mode, state such as running or idle
since a time, focused tasks, running jobs, and a one-line title for sessions without a focus or
session notice; sessions not working and quiet for over an hour are
omitted), so agents choose from daemon state rather than
inferring parallel work from commit times or processes. Claiming a task is atomic: `create_task`
with `in_progress`, `update_task` to
in_progress, `spawn_implementer`, `spawn_reviewers`, `re_review` and `switch_to_work` check for
another holder and record the session's focus as one step, serialized across the daemon's sessions
in a workspace, and fail naming the holder when another live session holds the task. A Write or
Edit of a task's backlog file by a work session's coordinator or implementer records a
`doc_updated` event for the task and also claims it; the edit still lands when another session
holds the task, and the tool result names the holder. Loop sessions choose their own
task; the loop never assigns one. Their opening prompt says other loop and live sessions may be
working in parallel, asks for the best next task given backlog order and what those siblings are
doing (leaving tasks or areas visibly under active chat/pm discussion or redesign to that session),
says size is no reason to skip a task, allows splitting a task at most once per session
before working its first piece in the same session, and asks the session to state in a session
notice (`notice`, §7.3) the areas or files and external resources (hosts, services, GPUs,
databases) its work will touch.
Loop sessions have `notice` for their session notice, and the `list_backlog` footer shows their
session notices (as
`list_sessions` does where available), even when session coordination (§7.3) is off or turned off.
The prompt also says to deploy or restart a shared service only while holding an exclusive lease
(§7.3) for that target, to release it when done, and to do other work when another session
holds it.
Loop sessions leave uncommitted work of
in-review tasks to its owner, so before a start clients show a preflight naming in-review tasks
whose own backlog file, or a file claimed by a session that focused them, is uncommitted, and
confirm "start anyway"; the loop digest and completion notification keep that list.
A loop whose only ready work is held
finishes saying which sessions hold it rather
than starting sessions that would decline to collide. When no work is immediately available and
no loop sessions remain, the loop finishes; its outcome lists any deferred tasks and the earliest
`not_before` rather than keeping a session alive until then. Unchanged task metadata after a session
is not a stop condition, and there is no fixed retry count for unfinished ready work. A completed
session made progress only through its own commits or its own changes to the backlog files of
tasks it focused that existed when it started (status, deferral, body or work log, or removal): the file's
content changed and the session's tools recorded a `doc_updated` event for the task.
`update_task` that changes neither status nor deferral records its event as unchanged, and a byte-identical Write records none. Creating tasks alone, or
other sessions' edits, is not progress. A session without progress typically found
every ready task waiting on time or an outside result. The loop then waits before re-deciding,
escalating 2, 5, 15 and 30 minutes, then hourly, shown as waiting with wait kind `no_progress`;
any progress resets the backoff, and graceful stop wakes the wait. Once one stall has waited 12 hours in total, the loop stops as stalled, naming
the ready tasks. Stop is
graceful: working sessions finish, then no next session starts. Session budget breaches and
cumulative loop budgets still stop at the next safe decision point.

`[work_loop] parallel` in `.ycc/config.toml` (default 1, at most 16), or a positive `parallel` on
`StartWorkLoop`, sets how many loop sessions may work at once, all in the shared tree. Values
above 1 are experimental until commits use a candidate tree of HEAD plus the session's own
changes. Client Start flows offer a count of 1..16, defaulting to the configured value that
`GetWorkLoopPreflight` reports, and send 0 when it is left unchanged. While a loop is running
or waiting, clients can set a new target of 1..16 with `ResizeWorkLoop` without changing the
project default. Raising the target makes room for new sessions under the usual admission
rules; lowering it interrupts none and admits no replacements until fewer than the target
are working. The working count may therefore temporarily exceed the target. Each slot runs
one session at a time. A new session starts only once the most recently
started loop session has claimed a task (its first `task_focus`) or ended, or after 10 minutes,
so each session chooses with its predecessor's claim visible. No-progress backoff and stall
patience are per slot: a slot past patience starts no more sessions, and the loop stalls only
once every slot has. Provider-outage backoff holds every slot. Loop token and cost caps are
checked before each start against accounted usage plus the usage so far of live loop sessions.
A reached cap, a session breaching its own budget, a non-retryable session failure, a runner
error, a graceful stop or a daemon shutdown starts no new session; the loop shows `stopping`
while working sessions finish, then finishes. A session's own failure outranks a stop or cap as
the outcome. The loop snapshot lists its parallelism and slots (session, focused task and its
title, working or waiting and since when, the session's intent and latest activity); clients
show "k/N working, m waiting" and each slot as a row that opens its session and its task, and
their Stop confirmation counts the working sessions that finish and the sessions it let wait
(marked detached, including any a job has woken) that keep running. The digest lists, as other
commits, commits made since the loop started that no loop session's `commit_made` recorded; they may be
loop sessions' own hand-scoped commits, a watch's or the user's. The loop's summary line and
completion notification count as completed every task that reached done during the loop,
including tasks it created; created tasks still open are counted apart, and the summary counts
finished sessions apart from live ones. The outcome and completion notification also count, by
category, the `report_problem` reports (§8) the loop's sessions filed during the loop.

A loop session that has ended its turn and for 30 seconds can be resumed only by its own
background shell jobs, with no subagent run outstanding, counts as waiting rather than working.
The loop then starts its next session if ready, unheld work exists. Loop sessions are told to
end their turn with a progress report for active compute or a short background wait (minutes to
about 1–2 hours). For a scheduled check-in hours or days away they set `not_before` and finish,
or commit the finished work and create a deferred check-in task. For another task they use
`depends_on`. When progress needs the user's action or decision they create an owner task (§6.2),
or reuse an open one asking for the same thing, and add it to their task's `depends_on`. For an
unscheduled external event no one in the project controls they mark the task `blocked` with the
unblock condition. They never sleep or hold an indefinite stream. A loop session's `wait` on its shell jobs alone returns after at
most 10 minutes, and its "still running" result repeats that advice. A waiting session stays
live with its task hold, file claims and
jobs. Waiting sessions do not count against the working slots, but a waiting session's job
continuation must take a free slot, so a completion that arrives while other loop sessions fill
the slots stays queued and wakes the session once one frees; a woken waiting session counts as
working. `[work_loop] max_waiting` in `.ycc/config.toml` caps waiting sessions (default 2; 0
makes the loop wait for every session to end); a session is let wait only while a place under
the cap is free. A shell-idle session past the grace period with no place under the cap keeps
its foreground slot but shows `waiting`, not `working`; it is still collected and accounted for
as a foreground session. At the cap, while woken waiting sessions fill the slots, or when the only
ready work is held by the loop's own sessions, the loop starts nothing; with no session working
it waits with wait kind `sessions_waiting` until one ends. A reached budget still stops it. When a
waiting session ends, its commits, usage, verdicts and report count toward the digest and loop
budgets, and its result goes through the same progress, stall, provider-retry and failure rules
as a session that ends in the foreground. Its end interrupts a backoff wait, and no session
starts until it is accounted for; the rest of the backoff stays owed, and stall and provider
patience count only backoff actually served. Graceful stop and budget stops start no new session
and leave waiting sessions and their jobs running, no longer gated by the slot. The outcome names
them, separating any that a job has woken and that now work, and counts a session that ended as
the loop stopped. The loop snapshot and `.ycc/workloop.json` list
every slot. A daemon shutdown without a restart manifest (the one-shot in-process daemon) stops
them, and its outcome, like that of a loop restored as interrupted, names the sessions that were
waiting (a restored loop also names those working).

Fresh loop sessions receive bounded continuation context from the immediately preceding session
(session id, focus, and available report). Prior reports are untrusted evidence, not instructions
or authorization. Continuation is recorded as synthetic context for session replay, not echoed as
user input. The fresh session re-reads the live backlog, durable task/work log, and latest relevant
evidence, then advances unresolved acceptance criteria instead of blindly repeating a failed
experiment. Continuation does not override live task readiness or priority.

In both direct and delegated unattended work, unmet criteria call for continued diagnosis and
fixes. Committed failed-test evidence or its accepted review is not task completion. An arbitrary
review-round count must not park unfinished work in-review: after the review circuit breaker
(§10), unattended work records `in_review` only for an evidence gate the session cannot close. A
needed user action or decision becomes an owner task in the task's `depends_on` (§6.2); a genuine
external blocker may mark a task blocked with a specific reason and unblock requirement, then move on. Necessary
split-off scope already accepted by the user remains todo; unrelated new scope stays proposed
until accepted. Budget wrap-up or another necessary session boundary leaves unfinished accepted
work actionable with durable evidence and remaining criteria, unless genuinely blocked. The
`backlog-groom` preset flags `blocked` tasks whose text asks the owner for something, proposing an
owner task plus a `depends_on` edge.

The loop survives client disconnects. Retryable provider outages enter a bounded waiting state
with escalating delays; non-retryable failures stop.

A planned graceful restart of a persistent daemon (§3.1) suspends an active, waiting or stopping
loop and resumes it. From the shutdown signal on, the loop starts no session and lets go of its
working sessions (including those blocked in `wait`) and its waiting ones without reclaiming them,
so none is replaced; they run through the drain and are suspended. A waiting session's job
completion does not wake it during the drain (the session reopened after the restart takes it).
A loop finishes during the drain only if it decided to before the shutdown began. A session whose
closed log then
shows it ended (its turn finished, or ended on an error or a pause) is settled into the loop's
records as the loop would have, once. `.ycc/workloop.json` then holds the scheduler checkpoint (`state: "suspended_restart"`,
stamped with the manifest's `restart_id`): the loop id, `parallel`, the original backlog baseline,
the session records (with their commits and verdicts), usage and cost, the budget envelope, the
stop request or reason, provider-outage and per-slot stall pacing, and every working and waiting
slot's session, task, attempt, start, progress baseline (`before` hashes) and log `last_seq`. No
outcome or digest is recorded. Startup resumes the loop only when the restart manifest lists it
and its checkpoint carries the same `restart_id`, consuming the checkpoint before reopening
anything. Each slot's session is reopened as the loop ran it (unattended, with the loop's
`wait` cap, task holds, budgets and slot wake gate) and prepared like a manifest session
(`session_reopened` with `restart_id`, a restored `wait` or awaiting idle, or a turn cut short
going on, from a `restart_context` note when it owes no response) before execution is released;
a slot whose log moved on, ended, or cannot be reopened is accounted from its log once. The
resumed loop keeps its baseline and goes on as before. After a crash, or with a checkpoint no
matching manifest lists, an active, waiting, stopping or suspended loop restores as interrupted
and is never silently resumed. The daemon owns budget enforcement and the
incremental/final digest. Session startup failures retain their full stop reason in the loop
outcome and send an error notification even if no session was created. iOS shows the outcome
when an observed loop finishes (including a start response that is already terminal), and keeps
it visible in the backlog banner and loop detail after reconnect.

Each loop snapshot captures the resource envelope configured at start: session and loop token and
cost caps, with zero rendered explicitly as unbounded, plus explicitly unbounded session and loop
wall time. Token totals include every model. Cost totals and cost-cap enforcement include only
usage with configured pricing, and mixed or wholly unpriced totals remain labeled partial or
unpriced rather than inventing dollars. Snapshots persisted before this envelope existed identify
it as unavailable rather than misreporting missing historical caps as unbounded. Apart from the
no-progress stall stop above, there is no default wall-time, attempt-count, or unchanged-metadata
limit; adding one would be a behavior-changing policy decision.

Completed session records retain bounded reports, structured failure details, and the tasks each
session created. The digest counts
attempts per task and exposes the latest evidence, remaining acceptance criteria, and a useful next
step for unfinished or blocked work. When a failed session has no idle report, its structured error
is retained as bounded continuation evidence. These records survive daemon restart.

### 9.2 Watches

A watch is a daemon-owned recurring check for one project: name, brief, interval (at least five
minutes), optional model and thinking level, optional probe command, optional expiry, and optional pre-authorized
actions. Definitions, notes, standing decisions, and run state persist in
`.ycc/watches/<name>/watch.json` with an append-only `reports.jsonl`; only a persistent daemon
schedules them. Due times advance on the schedule's own grid, so cadence does not drift with run
duration. Runs never overlap: a due time reached while a probe or a run's first pass is active is
recorded as skipped. Several slots missed while the daemon was down collapse into one run whose
context states the gap. An expired watch pauses itself; resuming does not replay missed runs.

With a probe, the daemon runs it first (`bash -c` in the project root, five-minute limit) and records
an `ok` report without a model call when it exits 0, unless the watch asks for a run every time.
The probe must wake the model for each condition the brief promises to handle, including awaited
completion; process liveness alone does not establish progress. Otherwise a fresh `watch`-mode
session (origin `watch`, attended) starts with the brief as its opening input and daemon context: the previous run's notes and report, the user's earlier answers
to watch questions, questions still pending from parked runs, pre-authorized actions, probe output,
and a snapshot of the project's other live sessions (omitting ones idle for over an hour) with
their tasks and running jobs, active
workstreams, and `in_progress` tasks. The run ends with `watch_report` (`ok`/`warn`/`alert`,
summary, actions with undo steps, replacement notes of at most 4 KB). A report listing actions is
at least `warn`. A run that ends without reporting, or that a restart interrupts without a
restorable question, is recorded as failed. An active run is stopped after an hour of active time;
time parked on `ask_user` does not count, and the count (`active_ms` on the run) carries over when a
parked run is reopened. Its context states that limit, and at 50 minutes the daemon queues one
`time_note` (kind `watch_deadline`) for the run's next between-turn checkpoint, asking it to file a
partial `watch_report` rather than be stopped without one; a reopened run whose log holds that note
is not warned again.

An `ask_user` question parks only its own run; the schedule continues and later runs are told not
to repeat it. Answering resumes the run (reopening it after a restart). The daemon itself appends
each answered watch question to the watch's standing decisions (the latest 20). Ordinary watch runs
send no idle pushes; an `alert` report sends an attention push unless the run already asked a question.
A `watch_report` with `completed=true` pauses the watch with reason `completed`, preserving its
history and notes. Completion defaults to an idle-kind notification (`notify=false` suppresses it);
an alert and a completion in the same report send at most one push. Reporting the same run again
does not append or notify twice. Reports without `completed` end only the current run. A completion
report does not resume the chat that created the watch or finish that chat's pending work.

Runs act only on low-risk or pre-authorized actions and ask rather than act on anything
attributable to another live session or an `in_progress` task. Users create, edit, pause, and
delete watches through the clients or RPC; no agent mode offers watch-management tools (owner
decision, 2026-11-26), so only watch runs see watch tools (`watch_report`). Watch runs keep
`list_sessions`, `notice` (with session coordination on), generic subagents, the job tools and
`report_problem` (§8), but not the lease tools (§7.3).
The first run of a new
watch is due immediately. Work needing follow-up in the creating
session uses a tracked background job and `wait`, including a background completion monitor for
remote work, rather than a watch. `docs/design/watches.md` records the rationale.

## 10. Work orchestration

A work session starts with fresh coordinator context, reads the task and relevant design, chooses
an approach, and persists a plan only when complexity warrants one. `work.implementation` defaults
to `direct`: the coordinator uses worker tools itself. Explicit `delegate` adds a retained
implementer subagent (`spawn_implementer`/`send_to_implementer`) as an option: the coordinator
keeps its editing tools and chooses per task whether to delegate. Both retain the independent
reviewer pipeline and its separately configured models/tiers, and both may start generic subagents
(§7.3): read-only ones for research or second opinions, and mutating ones for independent coding
subtasks on disjoint files, whose edits join the session's reviewed and committed changeset.
Subagent roles resolve metadata without building clients or resolving credentials at
startup; an unavailable role reports failure when invoked, not a successful review or nil backend.
The strategy is recorded at session start and restored on reopen, not changed by later
config edits. Legacy logs with implementer calls retain delegation; otherwise the current setting
is selected and recorded on their first reopen.

Review intensity is proportional to risk. The coordinator may self-review a tiny low-risk change,
use one focused reviewer for ordinary work, or fan out independent reviewers for high-risk work.
Reviewers classify their verification as independently rebuilt and executed (bound to a
`source_bound` receipt for the assigned tree), a daemon-verified coordinator receipt for that tree
(§7.3), inspected prior evidence, or unavailable. A passing coordinator receipt lets a reviewer skip
re-running the same build or test; `source_bound` runs stay available for what the receipts do not
cover and for focuses or risk that call for independent execution.
Findings are judged against the task rather than accepted mechanically. On revision, the
coordinator chooses context retention or replacement: retained context avoids rediscovery for a
small changeset, while fresh context avoids obsolete-history cost and anchoring for broad or
approach-changing work. The model context budget additionally makes a near-limit retained subagent
roll over automatically, and a safe context-length failure gets one fresh recovery without replaying
mutation or submitting a duplicate review. Acceptance updates the task and creates one coherent task
commit.

Each task's review findings in a session form a ledger. A finding gets a stable id (`F1`, `F2`, …)
shown in review results and `review_submitted` events, with its severity and a disposition:
`accepted` (new findings), `disputed`, `deferred`, `duplicate`, or `fixed`. A reviewer restating a
prior finding gives its id, or matches it by normalized wording. A finding a reviewer lists in
`resolved`, or that none of the reviewer slots that raised it restates in a later round they review,
becomes fixed (a replacement reviewer must list it); a fixed one raised again is reopened. The coordinator disputes, defers, or merges findings with
`review_decision`. Later reviewer rounds and implementer revisions receive the unresolved accepted
blocker/major findings ahead of the coordinator's narrative, and reviewers also get the settled ones
as not to restate. A task's review stands accepted only while the latest round's available
reviewers all accept (or the round is ready to deploy one snapshot) and no unresolved accepted
blocker/major finding remains, so a finding survives its reviewer's outage and reopening one
withdraws the acceptance. Retained reviewers and implementers stay bound to the task they
were spawned for, and one task's review rounds never overlap.

After `reviews.max_rounds` counted rounds (default 3; negative disables) without acceptance, the
circuit breaker refuses `re_review`, `spawn_reviewers`, `spawn_implementer`, and
`send_to_implementer` for the task, and commit needs a recorded commit decision. `review_decision`
records one of `commit` (no accepted blocker/major finding remains), `in_review` (sets the status
and records the remaining findings or evidence gate in the work log), `block` (a genuine external
blocker; sets the status), `split` (names a new open task created for a tractable subproblem), or
`continue` (a changed approach, not a repeated reason). `split` and `continue` each allow one more
round, at most `max_rounds` extra rounds in total, and do not permit commit. A commit decision
lapses when a later disposition reopens a finding. A round with unresolved findings records no
deploy readiness, and while findings are unresolved a ready-to-deploy follow-up has the code
reviewed as usual. Decisions are
`decision_made` events. The ledger lives in the session, so a new session starts its own count.

An implementer can return a structured blocked outcome when progress requires a decision outside
its authority. The coordinator resolves ordinary implementation judgement, asks the user when
intent is needed, or marks the task blocked. Discovered adjacent work is captured as a follow-up
rather than silently expanding the active task.

## 11. Questions, unattended work, and confirmation

Attended agents ask only when input is useful and wait for the answer. Unattended sessions receive
an explicit execution context: ordinary questions are auto-answered with guidance to choose a
reversible assumption or block the task, so background work cannot wait forever.

When work cannot continue without the user's yes/no or pick-one decision, chat, pm, and work
agents ask it through `ask_user` with concrete options rather than ending a reply on a prose
question or an open-ended offer. Only `ask_user` marks the session as waiting, sends a question
notification, and lets clients answer by choosing an option. A question survives a daemon restart:
the session stays closed (a planned restart does not reopen it, and its leases stay held for it)
until an answer reopens it into the restored question (§3.1, §18.6).

High-impact operations use dedicated confirmation gates rather than ordinary questions. Starting
a pm-to-work handoff requires explicit acceptance. Gate/manual workstream integration requires
per-workstream acceptance; configured auto integration is pre-authorized to use only its
rebase/verify/fast-forward path. Unattended status never bypasses a required gate.

## 12. RPC protocol

`SessionService` is the sole public daemon API. Its protobuf schema groups RPCs around:

- session discovery, start/reopen, transcript/diff reads, event subscription, input, questions,
  interrupt/resume, and hard stop;
- project registration, directory discovery, read-only project-confined file browsing
  (`ListFiles`/`ReadFile`, resolved against a session's live worktree when given one),
  publishing those files to a share server (§14.3), and chunked file upload into the project;
- model, role, reasoning, work-strategy, and review-tier settings;
- backlog, plans, memory, usage, allowance, budgets, notifications, and work loops;
- client usage analytics (`RecordUiEvents`/`GetUiAnalytics`, §18.8);
- workstream spawn/list/preview/integrate/discard/retry.

`Subscribe` accepts `from_seq`; only durable sequences advance this cursor. The same service is
available through generated Connect clients and Connect HTTP/JSON. Bearer authentication applies
to RPCs. A non-loopback daemon bind is refused without a token; TLS is optional because private
network transport may provide encryption, but the daemon warns when its own transport is clear.
Static embedded-web assets may be public while their RPC calls remain authenticated.
For video recordings, `ReadFile` returns metadata and a short-lived file-scoped playback URL.
Web and iOS file viewers use native media controls and HTTP byte ranges to play or seek
without transferring the entire file through RPC or publishing it.

Opening and in-session user input accept bounded JPEG, PNG, GIF, or WebP attachments. Bytes enter
the current model history and are retained in owner-only files beside the session log so clients
can fetch transcript thumbnails; events contain only opaque references and metadata. Invalid
opening attachments are rejected before the session/log is created.

Clients send other files with the upload RPCs (`BeginUpload`, `UploadChunk`, `GetUpload`,
`FinishUpload`, `CancelUpload`). A file arrives in chunks of at most 8 MiB, below the 32 MiB request
cap, so one larger than a request body can be sent, and an interrupted upload resumes from its
received length. Writes stay contiguous, and resending received bytes is allowed. Partial uploads
live under `.ycc/uploads/.partial` in the project's primary checkout, so they survive a daemon
restart; each `BeginUpload` removes those untouched for a day. `FinishUpload` checks an optional
SHA-256 and hard-links the file to `.ycc/uploads/<name>`, with a numeric suffix rather than replacing
an existing file. The daemon reduces a name to its base name without leading dots, opens every path
through an `os.Root` on the project, caps one upload at 16 GiB and refuses, when it begins, one that
would leave less than 1 GiB free. Uploads are not announced to sessions; clients pass the returned
path on.

## 13. Models, credentials, and review tiers

A TOML config maps logical model names to backend, endpoint, model id, auth, reasoning, an
optional `thinking_levels` list overriding the backend's offered levels (§7.4), optional
pricing, optional `context_window` and `context_safe_fraction`, and an enabled/disabled availability
flag. Optional `notes` provide operator suitability advice, editable from the model editors (an
omitted value preserves stored notes), and `modalities` list operator-supplied
input modalities; absent modalities remain unknown. `spawn_agent` exposes enabled logical names
and a bounded capability catalog in its model parameter metadata, without credential or endpoint
configuration. A model's `subagent_disabled` flag leaves it out of `spawn_agent` by default while
sessions and roles may still use it. New Session can limit `spawn_agent` to selected logical models,
or to none, including when starting in a workstream; an explicit selection may include flagged
models. An unset selection permits all enabled models not marked `subagent_disabled`. The
catalog snapshots eligible names when the tool is built; spawning rechecks the session’s selection
and current model availability. Selecting none omits the generic delegation tools. The choice
survives reopening that session and does not change coordinator, implementer, or reviewer roles.
Backends are `anthropic`, `openai`, `openai-compatible`, `glm`, `gemini` (the native Gemini API,
keyed by `x-goog-api-key`), and `ollama`.
The context window is an input-request capacity distinct from the global per-turn output cap;
the safe fraction defaults to 0.8, and known Claude/OpenAI/Gemini model families have built-in windows when
none is configured. Unknown models report unknown capacity rather than deriving it from the output
cap. Context telemetry and subagent pressure hints share one visibly approximate next-request
estimate: it includes repeated tool schemas, tool arguments/results, and replayable provider state;
text/JSON use a four-bytes-per-token heuristic. Provider-reported prior-request input remains a
separate measured value and anchors subsequent growth estimates when available, while billing usage
remains cumulative per token class. Media estimates are explicitly uncertain: dimensions use rough
provider-shaped pixel/tile formulas, while undecodable or remote media use byte-size/placeholders;
model tokenizers, image detail/resizing, and document page processing can differ substantially.
Roles select a coordinator and implementer model; review tiers (§13.1) are the single source of truth
for reviewers (optional legacy `roles.reviewers` entries remain supported only as fallback defaults
for un-overridden built-in tiers). Several logical
models may share one endpoint/credential while selecting different model ids. Config is discovered workspace-first and otherwise from the user config directory; the
active files are not merged. Optional `[transport]` fields `response_header_seconds` (default 60:
a streaming model request that gets no response headers in time fails as a retryable stall),
`stream_idle_seconds` and
`total_timeout_seconds` override the respective registry defaults; omitted fields keep their
default and explicit zero disables that limit. Values must be non-negative. `[retry]`
`partial_max_attempts` overrides the default partial-output cap; zero means use `max_attempts`
when an explicit total-attempt budget is configured (as for rate limits).

API-key values resolve from the environment first and then the machine-local secrets store
managed by `ycc token`; committed config stores only the key name. Model RPCs reject `YCC_TOKEN`,
`ANTHROPIC_OAUTH`, `OPENAI_OAUTH`, and `GOOGLE_OAUTH`, and their `:`- and `_`-suffixed forms, as
API-key references; those names are also scrubbed from subprocess environments. Credential-bearing custom base URLs
must use HTTPS, except HTTP loopback endpoints (`localhost`, 127.0.0.0/8, ::1); Anthropic discovery
is credential-bearing even without a key reference because it can use stored OAuth.
Anthropic, OpenAI and Gemini also support subscription OAuth through `ycc login`. Authenticated
begin/complete/cancel RPCs also connect Claude, ChatGPT or Google subscriptions from remote clients via
a daemon-owned browser login. Anthropic exchanges the full pasted `code#state`; ChatGPT exchanges
a pasted redirect URL or query containing both code and matching state (bare codes are rejected).
ChatGPT uses the fixed `http://localhost:1455/auth/callback` redirect without binding that port on
the daemon; the user copies the address-bar URL even if the browser cannot load it. Google uses the
Antigravity CLI's hosted `https://antigravity.google/oauth-callback` page, which shows a code; the
daemon exchanges that code, or the page URL when its state matches. Each provider
has its own single pending attempt per daemon, valid for ten minutes; a new begin supersedes it, and submission
consumes it even on failure. State must match before exchange. An in-flight exchange excludes a
new begin; cancellation discards only the matching pending attempt, not submitted exchanges or
stored credentials. Attempts are memory-only and do not survive daemon restart. URLs/codes are
transient UI state, excluded from caches, session events, and diagnostics; provider errors are
sanitized rather than echoed. Login changes no work-loop state, and no model settings except on a
daemon still running the untouched built-in no-config fallback (no settings changed and no
`ycc.toml` written since startup) whose model has no API key: a Claude login switches the
fallback model to `auth = "oauth"`; a ChatGPT login replaces it with an `openai` OAuth model
named `chatgpt` using the default Codex model and assigns all roles to it. The config is
persisted, rolling back in memory if persistence fails. Saved
credentials apply to all projects on the daemon; reconnect never restarts unattended work.
A refresh may persist its result only if the stored credential snapshot still matches the one
it refreshed (an atomic cross-process compare-and-swap). A newer login or removal wins over
an old in-flight refresh, and login persistence does not wait for that refresh's network call.
Tokens are stored machine-locally, refreshed as needed, never included in RPC responses,
and re-resolved per turn where provider refresh semantics
can invalidate an earlier access token. OpenAI subscription inference uses its compatible Codex
Responses transport rather than the platform API. The engine may enforce its configured output
cap, but this transport must not send `max_output_tokens`: the ChatGPT Codex backend rejects that
parameter. Every loop on the `openai` backend sends a stable per-loop prompt-cache routing key
(`prompt_cache_key`; the Codex transport mirrors it as the `session-id` header the ChatGPT backend
uses for cache affinity). Session-owned loops use `<session id>/<actor>` so a coordinator and its
concurrent subagents route to distinct cache shards instead of competing for one; a loop without an
assigned key derives a random one once. The key is recorded on `model_turn` and is never sent to
other backends (strict openai-compatible servers reject unknown fields). Gemini subscription
inference (`backend = "gemini"`, `auth = "oauth"`) is unofficial: it uses the Antigravity Code
Assist backend (`daily-cloudcode-pa.googleapis.com/v1internal`) with the Antigravity CLI's OAuth
client, which Google's terms forbid for third-party software, so login and settings surfaces warn
that the account can be suspended. Its transport wraps the native Gemini request in the Antigravity
envelope, discovers the account's project (`loadCodeAssist`, else `onboardUser`), picks the wire
model id carrying the thinking level from the account's catalog (`gemini-4-neon-high`), and
unwraps each streamed response. An ineligible account, a missing or rejected login, and a
terms-of-service suspension (403 `TOS_VIOLATION`) are non-retryable auth errors; a suspension is
also recorded on the stored login, which is never used again until a new login. Subscription models are
unpriced unless the user supplies rates.

Anthropic subscriptions pool several Claude accounts. The `default` account's login is stored under
`ANTHROPIC_OAUTH`, a named account's under `ANTHROPIC_OAUTH:<id>` (ids are lowercase slugs of up to
32 letters, digits, `-` or `_`). `[subscriptions.<provider>.<id>]` in `ycc.toml` holds an account's
non-secret settings: `label`, `disabled`, `priority` (signed 32-bit integer, default 0; higher
priority is used first, equal priorities round-robin), and `soft_limit`/`hard_limit`, percentages of the account's
7-day utilization windows (0 is unset; otherwise at most 100, soft not above hard). An `auth =
"oauth"` model's optional `subscription = "<id>"` pins it to that account, which then never fails
over. Unpinned Anthropic OAuth clients draw from the pool by priority (highest first) and round-robin
within each priority level over accounts that are enabled,
logged in, not cooling down, and below their soft limit, preferring known headroom over unknown
utilization within that priority level, and keep their account while it stays eligible: the soft limit stops new assignments, an
account between its limits keeps the clients already on it, and the hard limit moves them elsewhere
(during failover, an account between its limits is used only when no priority level has an account
below its soft limit or with unknown utilization, again highest priority first).
The coordinator keeps its account across turns, so its prompt cache survives; its assignment is
recorded as `subscription_assigned` and `subscription_switched` events, replayed on reopen and daemon
restart and inherited by a fork while eligible, and a switch posts a session notice. Each subagent loop
draws its own account from the pool and keeps it for the loop's life, retained follow-ups included. A turn
rejected before any output for a persistent credential failure (401 after a forced refresh) or an
exhausted allowance (quota 429) is retried on another account. The rejected account leaves rotation:
after an auth failure until its login changes or five minutes pass, after a rate limit until the
provider's reset time (five minutes when none is given). A 429 asking for a wait of 30 seconds or
less, and a 529 overload, retry on the same account. When no account is eligible the turn fails with a pool-exhausted error, classified as a
rate limit carrying the earliest known reset when accounts are only temporarily unavailable and as an
authentication failure otherwise; work loops wait for that reset instead of stopping. Utilization
telemetry fails open: routing reads only the usage cache, which `GetSubscriptionUsage`, the
rate-limit headers of every model response, and a background poller feed. The poller runs only when
several accounts are usable or one has a limit, refreshing each every minute while a live session
works on the provider and every five minutes otherwise.

`BeginAnthropicLogin` names the account its login saves: `account_id`, or with `add_account` a new
account whose id is derived from `label` and made unique, or by default `default`. Completion records
a label or a named account in `[subscriptions.anthropic.<id>]`, keeping its priority, limits and enabled state,
clears the account's auth-failure and cooldown state, drops its cached usage (which may belong to the
login it replaced), and returns a non-fatal
warning when another stored account holds a login to the same Claude account (same account UUID or
email). The provider-neutral `ListSubscriptionAccounts`, `UpdateSubscriptionAccount`, and
`RemoveSubscriptionAccount` RPCs report accounts with their priority, pool status, cooldown end, and active
lease count, change an account's label, enabled state, priority, or limits (omitted fields keep their values;
re-enabling clears auth-failure and cooldown state and invalidates its cached usage), and remove an
account's stored login together with its `ycc.toml` entry and cached usage. A reconnect without a
label keeps the stored one. ChatGPT and Google have only a `default` account. `GetSubscriptionUsage`
reports every account of each provider with OAuth models, fetched concurrently, with its priority, limits and
pool status; a pinned model is listed only under its account. The CLI equivalents are `ycc login
anthropic --account <id> --label <name>` and `ycc subscription list|set|enable|disable|rm`; the web
Settings page lists Claude accounts with their status, active sessions, and editable priority and limits, and the
Usage page marks each account's limits on its 7-day gauges.

Runtime settings changes persist to the active `ycc.toml` and affect the next model construction.
Role and thinking changes scoped to a live session update only that session's next turn and do not
persist. A model may be temporarily
disabled without deleting its connection, credential reference, pricing, reasoning, or role/tier
references. Disabled models remain visible in backend settings but are omitted from new model and
role choices, and explicit attempts to construct or select one for new inference fail clearly;
already-constructed live clients are not torn down by the toggle. Removing a model still referenced
by a role or review tier is rejected (pruning any unused legacy `roles.reviewers` reference once no
effective tier depends on it). Provider model discovery is only a listing probe; settings clients separately
offer a real model test that sends one small, bounded, potentially billed inference request using the
current unsaved model draft. Draft tests resolve credentials daemon-side, do not install or persist
the draft, and report provider authentication/request failures as diagnostics rather than confusing
them with daemon authentication. Machine setup is described in §19.1.

### 13.1 Review tiers

Named review tiers choose either coordinator self-review or a set of reviewer slots. A slot binds
a logical model, optional label, focus prompt, and reasoning override. A focus is a lens rather
than a prohibition: every reviewer still checks the acceptance criteria and reports major defects
outside its assigned specialty.

The built-in tiers are `self-review`, `standard`, and `comprehensive`. Self-review spawns no
reviewer agent; un-overridden `standard` (the default) uses the first legacy `roles.reviewers` entry
or falls back to the coordinator model, and un-overridden `comprehensive` fans out to all legacy
`roles.reviewers` entries (or the coordinator model). Projects and settings clients override them or
add named tiers directly, so reviewers are configured in one place. The legacy
names `simple`, `single-opus`, and `high-powered` remain accepted as aliases for those respective
built-ins, but effective listings and new persisted edits use canonical names. An invalid configured
tier is rejected; a stale tier name at runtime falls back visibly to the configured default, then to
available session reviewers, then to coordinator self-review. Selection and resolved reviewer/model
identities are recorded in session events rather than copied into task work logs. Tier edits persist
and apply to the next review spawn. `reviews.max_rounds` sets the review circuit breaker's round
limit (§10).

## 14. Persistence, remote access, and workstreams

Workspace state and session logs remain on the daemon host. Remote clients dial that daemon
directly over Connect; there is no daemon-to-daemon log replication. This preserves one writer for
each event log and makes reconnect equivalent to subscribe-from-sequence. The embedded web client
and native iOS app use the same boundary as the CLI.

Best-effort daemon notifications can report questions, idle completion, errors, blocked work,
work-loop digests, and external alerts through an ntfy-compatible webhook and through native APNs
pushes to iOS devices registered with the daemon. Delivery never blocks or fails a session; a dead
device token is dropped without delaying other deliveries. Event kinds and whole projects can be
muted. An authenticated Alertmanager intake with its own token turns alert groups into
notifications. Payloads carry a `ycc://` route and short text, never a bearer token. Committed
config references notification credentials (webhook auth, APNs key, intake token) by name;
inline credentials are only appropriate in a private user-global active config.

Sensitive ycc-owned state uses restrictive Unix permissions: session logs, generated user config,
secrets, daemon logs, and client usage analytics are owner-only. Committed documents, registries that contain only
path/id/preference metadata, and normal tool output retain ordinary project modes. `ycc doctor`
reports broad modes and inline workspace notification credentials without printing secrets or
inspecting arbitrary key files.

### 14.1 Parallel workstreams

Parallel mutation uses linked git worktrees rather than branch switching in a shared tree or full
clones. Each workstream has a ycc branch, out-of-tree worktree, session (work mode unless started
with another), base commit, and daemon registry record. It is a child of its project, not a
project-picker entry; its sessions are listed in the project's session history, marked with the
workstream. Workstreams give
full filesystem, index, and build isolation; sessions sharing one tree rely on per-session change
attribution instead (§7.3).

Integration is serialized per project. Gate/manual integration uses a non-mutating preview to
detect conflicts and show the integrated diff before per-workstream acceptance. Configured auto
integration is pre-authorized and does not add that acceptance step; it can only follow the
rebase/verify/fast-forward path below. The base tree is never left conflicted. Discard and
successful integration clean up the linked worktree and branch.

Automatic integration rebases inside the workstream, verifies there, and advances the base only
by fast-forward. A conflict or failed verification may start a bounded unattended
integration agent in that worktree; the daemon independently rebases and verifies again before it
moves base. Exhaustion leaves base untouched and the worktree available with a needs-attention
state. Unsupported automatic strategy/configuration degrades to the review gate rather than
performing a different history operation. Rationale is retained in
`docs/design/parallel-workstreams.md` and `docs/design/workstream-integration.md`.

### 14.2 Health monitoring

The persistent daemon periodically checks the dependencies unattended work needs, so the user
learns about a broken login or a full disk from the client rather than from a failed session.
Checks are:

- **Models**, hourly: one small inference probe per enabled model that is subscription-authenticated
  or local. A model billed per request is probed only when a role, preset, or review tier uses it.
  A model whose credential is absent on the daemon host (no API key, or no stored subscription
  login) fails as "not set up" without a probe.
- **Claude subscription accounts**, every minute, when there are several or one is unhealthy: login
  and routing state, with no provider request. A broken login fails. A rate-limited or hard-limited
  account is `ok` while another account can take its sessions, and warns only once none can.
- **Exa**, every six hours: one minimal contents request (the cheapest endpoint). A missing key is
  reported as `off`, not as an alert.
- **Disk**, every five minutes: free space on each filesystem holding daemon state or a registered
  project; warn below 20 GB, fail below 10 GB.
- **Daemon build** (`daemon:build`), computed on every read: the running binary's short VCS revision
  (and whether its tree had uncommitted changes), commit time, binary build time, start time and
  uptime, and Go version, so operators can see which revision is live. It is informational and
  always `ok`.

Real traffic counts as evidence. A successful model turn or web-tool request marks its check healthy
and postpones the next probe. A failed one triggers a confirming re-check shortly afterwards (at
most one every two minutes per check), not an alert, because one request can fail for reasons
specific to that request. Context-length
failures are ignored. Results live in memory. `GetHealth` returns the latest result for each check
without making provider requests, and `refresh` re-runs every check first. Details are categorical
(error kind, HTTP status) and never include provider bodies or credentials.

The web and iOS clients show a banner whenever any check is `warn` or `fail`. It opens a Health
panel listing every check with its detail, suggested fix, and a re-check action. The web client
omits the banner while the daemon has no sessions, when its Get started checklist (§19.1) covers
model setup.

The web and iOS **Host performance** screens read `GetHostPerformance`, a host-wide snapshot
independent of any project. The persistent daemon keeps the last hour of ten-second samples in
memory, even with no clients connected. Missing readings are gaps, not zero utilization.

### 14.3 Publishing files

A daemon with a `[publish]` share server (URL, display name, and an upload-token reference
resolved like a model key) lets clients publish a project file as a secret public link. The daemon
reads the file under `ReadFile`'s confinement and uploads it to `ycc-share`, a separate public server
in this repository; clients never hold the upload token. Each publication is a snapshot at an
unguessable URL that expires after the server's configured lifetime. The daemon records its
publications in owner-only state so clients can show whether the file's current contents are
already published (identical bytes reuse their link) and unpublish them. Nothing names a particular
host. `docs/design/publishing.md` specifies the server API, viewer rendering, and serving headers.

## 18. Client interaction model

All clients project the same session/backlog/workstream state and may differ in layout. The
embedded web client is the desktop surface, at parity with iOS (`docs/design/web-client.md`); the
CLI covers scripting and quick terminal use (starting and streaming sessions, backlog capture,
cost, export), and its command usage belongs in `docs/cli.md`. The iOS client adds native
persistence, notifications, and phone navigation. Its backlog task detail can edit the task's
user-maintained frontmatter and Markdown body through the daemon, retaining failed drafts and
replacing its projection with the canonical saved response.

Durable events render as a transcript with model/user turns prominent and tool, reasoning,
review, and system detail foldable. Agents show pictures as markdown images naming workspace
files (`![chart](.ycc/tmp/chart.png)`), which clients render inline through ReadFile; remote image
URLs are never fetched. Question plumbing is coalesced into one exchange. Scrolling
away from the live edge disables follow and exposes a jump-to-latest action; new events must not
move the reader's viewport. In the iOS indexed transcript, explicitly loaded full row detail is
retained for the open session across snapshots, paging, and repeated updates of the same row
version; a changed version or deletion invalidates it rather than reusing stale text.

### 18.1 Session input

Live sessions provide multiline input and controls. Input sent during a run is queued and inserted
at the next safe checkpoint, with separate accepted and delivered events so the log does not claim
premature delivery. User image attachments are shown as fetched thumbnails when retained bytes are
available, with a metadata fallback for legacy or missing payloads; model-history replay does not
reinject the pixels.

### 18.2 Settings

Settings expose logical models, role assignment, reasoning, work implementation, review tiers,
and client-local presentation preferences. Daemon settings persist; local preferences do not.
Saved thinking defaults change only through Settings; a thinking level chosen beside a model
picker for a new or live session applies to that session (§7.4). Thinking pickers offer only the
model's reported levels.
The web Settings page is ordered for someone setting ycc up: models (subscription logins and the
model list with each model's health), which model does each job (roles, reasoning, and work
implementation together), code review tiers, notifications, spending limits, per-project experimental
settings (§7.3), and daemon status.
Roles are labelled by what they do (the coordinator is the "main agent") with the configuration
name alongside.
The model editor distinguishes model-list discovery from testing the exact unsaved configuration
with a small real inference request, showing progress and an inline success/provider error while
warning that the probe may be billed. Changes whose prompt/tool shape is fixed at construction are
clearly marked as applying to the next session.

Native clients keep bearer tokens in platform credential storage rather than preferences. A 401
clears authenticated state without deleting the saved endpoint/profile. Deep links identify a
project/session and route through the same authenticated navigation path as in-app selection.

### 18.3 Structured questions

Clients render single and batched questions with option and free-text answers. A question answered
by another client resolves everywhere from the durable answer event. Stale answers surface as
ordinary non-fatal action errors.

### 18.4 Reasoning and streaming

Reasoning summaries are foldable transcript content; opaque provider reasoning state is not.
Streaming snapshots appear as stable, replaceable live tails keyed by actor; concurrent subagents
remain independently visible, and each tail disappears on that actor's durable completion or error.
A reconnect discards all stale transient presentation before replay.

### 18.5 Backlog browser

Clients can list, inspect, capture, update, and delete backlog tasks through the daemon. Readiness and
status use the same store semantics as coordinator tools. Owner tasks (§6.2) are marked as the
user's. A "Your tasks" view (`ListOwnerTasks`) lists open owner tasks across registered projects,
each with a short plain-text description excerpt and the open tasks it unblocks directly or
transitively, most first; its count is the clients' "waiting on you" indicator (the web sidebar and
the iOS home). From either the list or the task's detail, the user can resolve an owner task two
ways: reply inline below the task body to complete it with an outcome note (`CompleteOwnerTask`),
or start an interactive `chat` session seeded with the task and its waiting dependents (carrying
any typed draft into the opening message, or briefing the user on turn 1 when blank). Mutation
remains explicit and validated; clients do not maintain a second backlog representation. Deleting
a task removes its file and drops its id from the dependencies of tasks that are not done; done
tasks keep their recorded history.

A project's home shows a dismissible "Since you last looked" card (`GetProjectDigest`) when
anything changed after the user's last look: tasks completed, blocked or sent to review, owner
tasks opened, and the latest work loop's start or finish. The daemon derives it from its own state
without a model turn. Task files carry only an `updated` day, so the daemon keeps a status journal
in `.ycc/project-digest.json`: each task's status and when it entered it, and when it became an
open owner task. Each digest scan dates a change the journal has not seen by the task file's
mtime, kept after the previous scan and the seen mark and no later than the digest's `as_of`; on
the first scan the end of the `updated` day caps it, so a fresh clone does not read as all new. The last look is a seen mark shared by every client,
like session read marks (§18.6). A client advances it to the digest's `as_of` when the card shows
(`MarkProjectDigestSeen`) and keeps the card until it is dismissed or the user leaves the
project. Before the first mark the card covers the last 24 hours.

### 18.6 Session history and reopen

Projects expose session history, transcripts, commit diffs, plans, memory, usage, allowance, work
loops, and workstreams through read RPCs. History summaries include durable launch origin and real
human participation so clients can distinguish personal conversations from automatic work without
inferring provenance from titles or modes. New sessions record origin separately from preset and
unattended policy; their automatic opening prompts and automatic question answers do not count as
human participation. Later human input or nonautomatic question answers do. Unknown legacy origins
remain unknown rather than being silently classified as automatic. After process loss, history lists only unanswered `ask_user`
questions as waiting. Confirmations from other tools expire with the running call; live rows
reflect the current gate. History
summaries are cached in memory against log file
identity, size, and modification time; cold or changed logs are read with a summary-only decoder
that validates the JSON while avoiding materialization of unrelated transcript payloads. The full
event reader remains authoritative for replay. Commit history is read from git: `ListCommits` pages
one local branch (the checked-out HEAD by default) with a cursor pinned to the first page's tip, and
lists local branches with in-flight workstream branches marked. Commits recorded by a session's
`commit_made` events link to that session and task. A workstream rebase rewrites shas, so an
unmatched commit links to a record with the same subject whose time is within ten minutes of the
commit's author time; this link is best-effort. Reopening a session reconstructs model history and
continues its existing event log. Reopening is a daemon detail, never a user step: `SendInput` to a
session the daemon no longer holds (idle-reaped, stopped, lost to a restart, or fail-stopped on its
log) reopens it from its persisted log before delivering the input, so typing into any opened
session continues it. A persisted-only transcript stays read-only until such input arrives; clients
reattach their stream after it is accepted and surface an error only if the reopen fails.
`ResumeSession` remains as an idempotent explicit reopen for clients that attach eagerly. A human
`ask_user` question survives the process that asked it: when
the log ends while the coordinator waits on one, reopen restores that exact question as a live gate
(marking `session_reopened` with `question_restored`) instead of handing the model a placeholder
result, and the answer is recorded as usual before the model continues. Answering such a persisted
question reopens the session; answer RPCs never resume a transcript with no restorable question.
Each ask is named by the seq of its `question_asked` event, which session view state reports as
`pending_question_seq` and a restored gate keeps. `AnswerQuestion` with `expected_question_seq`
answers only while the pending gate is that ask, a single question or a one-question batch,
checked and claimed together; otherwise it fails with FailedPrecondition and answers nothing, even
for a later ask worded the same. Clients answering from a copy that may be stale (the iOS "Needs
you" queue) set it, and offer such answers only when the daemon reports the seq.

`ForkSession(project, session, at_seq)` branches a session at one of its user turns (a
`user_input` seq). It writes a new persisted session in the same workspace whose log is a copy of
the parent's records before that turn, followed by a `session_forked { parent, at_seq }` marker,
copies the picture attachments those records reference, and persists a git baseline of the
shared tree for the fork; a fork that cannot capture one is not created. The log appears by
rename once complete. The parent's log is only read. A steer (a turn queued while the agent
worked) is cut where the model received it: at its delivery, or after the rest of the tool-call
batch (or where the batch ended early) when it was delivered mid-batch, leaving out the messages
delivered after it in that batch, which the model received after it; one never delivered is cut
at its echo. Any other queued
echo with no delivery before the cut is left out. A background job whose report had not reached
the conversation by the cut gets a `job_claimed` in the fork, keeping a finished job's result and
marking a still-running one, which belongs to the parent, lost; the fork then neither replays a
lost-job note nor delivers or wakes for those reports. The fork is not live; like any persisted session, its first
input reopens it, so replay rebuilds the copied conversation, and the marker leaves it idle and
drops an `ask_user` question still unanswered in the copied prefix. Until
input reaches it, a reopened fork waits for that input even when the copied conversation ends on
tool results, so the model's next request carries the fork's first input where the cut turn
was. Task focus, mode, and model
settings carry over because they are replayed from the copied events, while usage, budget flags,
and commit attribution count only events after the last marker. Only conversation state is
forked: the working tree is shared, and an in-flight workstream session cannot be forked because
its log lives in a worktree that merge or discard removes. The response carries the cut turn's
text; clients open the fork with that text in the composer, so the same action serves as fork
and as rewind (edit and resend). History summaries report `forked_from`, the direct parent named
by the last marker.

`SearchSessions` full-text searches one project's sessions. Indexed text is user input,
coordinator assistant text (model turns and idle reports), asked questions with their options, and
non-automatic answers. Tool calls and results, thinking, subagent turns, and plan, review and commit
summaries are not indexed. The index is a rebuildable FTS5 database at
`<root workspace>/.ycc/session-search.sqlite`, owner-only like the presentation index. It follows
each log from a durable byte watermark with the same source-change checks: live logs only within
their post-fsync boundary, and a replaced or rewritten log, a schema change, or a deleted database
reindexes from JSONL. Each indexed message carries the presentation row id the session view assigns
to the same event, so a hit names a row that `GetSessionView` serves. Search and presentation reads
that name a project resolve logs within that project and its in-flight worktrees; a live session of
the same id elsewhere never stands in. Every request starts a refresh
pass over the project's history, newest session first, or queues one behind a running pass, and a
pass drops sessions whose logs are gone. The request waits up to 1.5 s for that pass. If the pass is still
running, as during a first backfill, the response sets `indexing` with indexed/total session counts
and answers from what is indexed so far. A query's whitespace-separated terms are all required and
each matches as a word prefix; FTS5 syntax in the input is literal. Results have one hit per
session: its best-ranked message (bm25, then newest), the session summary, the row id and message
kind, a snippet split into highlighted and plain spans, and the session's matching-message count.
Pages use an opaque cursor. Clients open a hit at its row, paging earlier history in as needed.

Sessions also have a user-owned follow-up bookmark, independent of agent status. The daemon's
`SetSessionFollowUp` RPC sets or clears a boolean and its original `flagged_at` timestamp;
repeated sets are idempotent. Bookmarks live in the project's root workspace at
`.ycc/session-follow-ups.json` (`{"sessions":{"<id>":{"flagged_at":"RFC3339"}}}`), never in a
workstream worktree, and are atomically replaced under a manager mutex. A missing file means no
bookmarks; a corrupt file makes `SetSessionFollowUp` fail without overwriting it, while history
lists without bookmarks. History summaries (including pinned rows) overlay these
fields after the event-log cache, and the first bounded history page pins flagged rows beyond it
alongside live ones. Desktop web and iOS lists show flagged sessions in a "Follow up" section at
the top (below "Needs answer"). Clearing is **manual only**: sending input, answering a question,
and reopening do not clear a bookmark. Optional notes, remind-at/snooze reminders, and
opt-in auto-clearing are deferred; the current API stores only the flag and timestamp.

Unread state belongs to the user, not to a device. Read marks are kept on the daemon, so a session
read on one client is read on every client. `MarkSessionsRead` advances per-session daemon-clock
`read_through` stamps (event or summary timestamps the client was shown). Marks only move forward,
are clamped to the daemon's clock, and skip unknown ids. They live in the project's root workspace
at `.ycc/session-read-marks.json` (`{"baseline_at":…,"sessions":{"<id>":…}}`), outside the event
logs, because reading is not session activity. The first mark records `baseline_at`. History
summaries report each session's mark, or the baseline when the session has none, so only activity
after read tracking began can be unread. With no file, `read_through` is empty and clients treat
every row as read. A corrupt file lists as empty and is replaced by the next mark, since read state
is a convenience. A row is unread when `last_activity` is later than `read_through`. Clients never
badge running or job-awaiting live sessions, and they keep a local optimistic copy that they re-push
whenever it is ahead of the daemon. That copy also migrates read state recorded before marks were
shared.

"To revisit" lists the user's own conversations whose agent turn ended and which the user has not
yet settled (design: docs/design/web-client.md, "To revisit"). History summaries report
`turn_ended_at`, the end of the latest coordinator turn by its idle reply or its error, at full
precision, with that event's `turn_end_seq`; both are empty when no turn has ended since the last
input, coordinator model turn or tool call, resume, or fork marker. They also report `to_revisit`,
and for such rows `reply_preview`, one plain line of that reply. A session is to revisit when it is
the user's own by the Manual filter's rule (a `user`-origin chat, a work session with
`human_follow_up`, or a `watch` run with human participation), a turn has ended, it is not running,
paused, awaiting its own jobs (for a persisted row, its last idle was not a progress report with
`awaiting_jobs`), or waiting on a question, and `turn_ended_at` is later than its done mark. This
holds for live and persisted sessions alike. Done marks live in the project's root workspace at
`.ycc/session-done-marks.json` (`{"baseline_at":…,"sessions":{"<id>":…}}`). The first history
listing of a project with sessions writes `baseline_at`, and a session's effective mark is the later
of its own mark and the baseline, so turns that ended before the feature existed are never listed. A
corrupt file is replaced with a fresh baseline. `MarkSessionDone(project, session, done_through)`
advances the mark to the `turn_ended_at` the client showed; an open session offers Done only while
its loaded transcript shows the row of the event at `turn_end_seq`. Marks only move forward, are
clamped to the daemon's clock, and compare at full precision, so a Done from a stale list leaves a
later reply listed. Done also advances the read mark to that stamp. The response returns the
previous mark, and `restore` sets it back exactly, removing it when empty, which is how clients
undo. A history request with `pin_to_revisit` also pins to-revisit rows beyond the first bounded
page, as it does live and flagged ones, and a `ListHomeSessions` request with `pin_needs_you` pins
both to-revisit rows and rows waiting on a question, live or restorable; other requests keep their
pins unchanged. The web client leaves rows listed only for To revisit out of its badge counts and
notifications, and the iOS client keeps pins that are neither live nor flagged out of its session
lists and badges, showing them only in its "Needs you" queue.

Quick replies are canned messages that clients send in one gesture from an idle session.
`GetQuickReplies` returns a daemon-wide list and then the project's own extras. The daemon-wide
list starts as the defaults (Go ahead, Continue, Commit & push). Each default has a stable id that
it keeps when edited. The list is edited in Settings on web and iOS, where defaults can be renamed,
reordered or removed. It is stored in the daemon state dir as `quick-replies.json`, or kept in
memory for a one-shot daemon. Once saved, even an empty list stays empty rather than reverting to
the defaults. `SetQuickReplies` replaces one list: the daemon-wide list when `global` is set,
otherwise the project's. Either list holds up to 12 trimmed, non-empty label/text pairs, with
labels up to 32 characters. A reply may also name an icon, up to 32 lowercase letters, digits or
underscores. The daemon keeps the name without checking it. Clients share the set of names and show
an unknown or missing name as the default's own icon, else a bolt. Project extras live in the
project's root workspace at `.ycc/quick-replies.json` (`{"replies":[{"label":…,"text":…,"icon":…}]}`).
Because they are personal state, they are not committed. A quick reply is an ordinary user message.
In either editor, typing a label into an empty message fills in the message. The message follows
the label until the user edits the message itself. iOS Settings edits the daemon-wide list and every
project's extras on one screen. Each reply has an icon picker and a Project picker (Global by
default). Moving a reply to another list puts it at the end of that list, and Save writes each list
that changed.
Clients offer quick replies only when no turn is running, no question has its own answer surface,
and the draft is empty. They record `composer.quick_reply` with a kind: the default's id, else
`global` or `project`. The text is never recorded. Desktop web shows quick replies as chips above
the composer. Project extras are edited from the Projects page or the chips' Edit link. On iOS they are a press-drag-release menu in the session
view. A drag that starts at the trailing screen edge blurs the transcript and fans the replies out
around the finger. The rows spring out of the edge at the finger, nearest first, sweeping up into
place with a little overshoot, and they tuck back in when the menu closes. A row is picked only once the finger reaches it, and a release over a row picks
it. A flick leaves the menu open for tapping, and a release at the edge or away from the rows
cancels. A pick waits out a 1-second Undo bar before it is sent, and leaving the session sends it
immediately. Below the replies, after a gap, the menu offers actions that send nothing: Add
pictures opens the composer's Photos picker and New chat opens the new-session composer in the
session's project. Their rows have an accent icon and a dashed accent outline, and a pick runs at
once and records `composer.menu_action` with the action's name. A crowded column tightens and shrinks
its rows to fit, so every row stays on screen. A faint handle on the trailing edge
marks the gesture, and VoiceOver gets the replies and actions as actions on the handle.

### 18.7 Interrupt and steer

Interrupt durably acknowledges a `pause_requested` action immediately; it requests a graceful pause at a safe checkpoint and does not cancel a tool mid-write. `interrupted` alone confirms the pause. `pause_cancelled` (Resume before the checkpoint), `interrupted`, `resumed`, stop, and reopen clear the pending indication.
While paused, input queues as steering and Resume drains it before the next model turn. Interactive
clients follow an accepted send to a paused session with Resume, so sending a correction continues
the session; their Continue control (Resume) continues it unchanged. Hard Stop
terminates instead and requires destructive confirmation in interactive clients. Resume also
retries a parked retryable model failure.

### 18.8 Usage analytics

Clients report what the user actually does so improvement work can follow real usage. The web
client and iOS app batch best-effort `visit`/`view`/`action`/`error` events to the daemon
(`RecordUiEvents`); recording never blocks UI or surfaces errors. Events carry identifiers from a
fixed vocabulary only — screen names, action ids, input method, error codes — never prompts,
titles, paths, or ids; the daemon enforces a no-spaces charset and bounds and drops failing
events. Only a persistent daemon stores them (owner-only monthly JSONL in its state directory, 12
months), together with each client's catalog of recordable views/actions. `ycc analytics` and
`GetUiAnalytics` summarise dwell, invocation method, navigation paths, errors, abandoned flows,
never-used features, and bypassed shortcuts. There is no third-party service and no automatic
improvement loop; an agent is pointed at the report on request. Event vocabulary and rationale:
`docs/design/usage-analytics.md`.

## 19. Onboarding

### 19.1 Machine setup

Machine setup must work before a model does, so it is never an agent flow. There are two entry
points, and each leaves the same `ycc.toml`:

- `ycc login anthropic|openai|google` stores the subscription login and adds an `auth = "oauth"` model,
  creating the config with all roles on it when none exists. `ycc login anthropic --account <id>`
  adds a named Claude account to the pool (§13). A daemon already running keeps the
  config it loaded, so the command tells the user to restart it.
- `ycc daemon` without a config runs the built-in Anthropic fallback. At startup it prints the web
  address, where the access token comes from (the generated token file or `YCC_TOKEN`), and what
  is missing: a usable coordinator model, or any project.

The web home page of a daemon with no sessions is a Get started checklist:

1. **Connect a model.** This step is done when the coordinator's health check passes, and the
   checklist requests a fresh check rather than waiting for the first scheduled one. It offers the
   in-browser Claude and ChatGPT logins (which set up the untouched fallback, §13), the CLI command
   for an API key, and Settings → Models.
2. **Add a project.**
3. **Start the first session.** For a project that needs onboarding this is the Onboard preset;
   otherwise it is a new session in that project.

Each step reads daemon state, so setup done from another client or the CLI counts. The ordinary
session list replaces the checklist once any session exists.

### 19.2 Project onboarding

Project onboarding is the pm `onboard` preset: an interactive session that learns the project and
then builds its backlog with the user.

1. **Learn.** Before asking anything, the session reads the README, design docs, backlog, code
   layout, recent git history, and open TODOs. It summarizes what the project is, its state, and
   where work is active, and asks the user to correct that summary.
2. **Ask.** Goals, priorities, and constraints are asked through `ask_user` a few at a time, with
   options drawn from what the session found.
3. **Draft the backlog.** Candidate tasks are proposed in small batches. Tasks the user accepts are
   filed `todo` and the maybes `proposed`. Only the design the accepted work needs is written: a
   greenfield project gets an initial spec of purpose, scope, constraints, and architecture.
4. **Recap.** The session ends with what it recorded and which tasks are ready, and offers the
   first through the approved pm-to-work handoff (§9). It never starts work otherwise.

On a project that already has docs and a backlog, onboarding refreshes them from that base rather
than re-seeding. The invariant is to spec the work rather than inventory the entire repository
before ycc becomes useful.

## 20. Usage, pricing, and budgets

### 20.1 Capture

Every durable model turn records logical model identity, backend model id, actor, and normalized
disjoint token classes. Cached tokens are removed from fresh input before recording; reasoning
tokens remain a diagnostic subset of output.

### 20.2 Task attribution

Task-focus events attribute subsequent usage to the active backlog task. A session may change
focus; turns before a focus remain unattributed rather than guessed. Setting a task in_progress
(even one already in_progress), delegating it, or requesting its review focuses it;
re-focusing the current task records nothing.

### 20.3 Aggregation

Cross-session/project summaries are recomputed from logs rather than kept in a separate ledger.
They can group by project, session, task, model, actor, and time. Hourly activity (`GetUsageHours`)
reports, per UTC hour, tokens and model turns plus busy time: the wall time during which a
session had a model turn or a tool call other than `ask_user` running, counted once per session
however many of its agents overlap and summed across sessions. The web usage page sums it into a
local-time weekday × hour heatmap.

### 20.4 Pricing

Optional per-million-token rates produce estimated cost. Explicit model rates win over built-in
rates for known API models; unknown and subscription models remain token-only unless explicitly
priced.

### 20.5 Surfaces

CLI and RPC views expose local usage/cost summaries. Session usage surfaces distinguish cumulative
spend from active context size and prominently show the latest completed coordinator turn's coarse
prompt-token estimate when the event log provides it; subagent contexts do not replace the
coordinator readout. Session history rows carry the same per-session context readout (rather than
cumulative spend) so list surfaces can show how full each session's conversation is. Provider
allowance is separate best-effort telemetry, cached and sanitized, and never blocks inference.

### 20.6 Spend guard

Optional session and work-loop token/cost caps turn telemetry into a guardrail. Enforcement occurs
at safe checkpoints, never during a filesystem mutation. A warning is emitted near a cap.
Attended sessions may explicitly continue; unattended sessions receive a wrap-up instruction and
halt at the nearest safe task state, leaving unfinished accepted work todo/in_progress with
evidence rather than in-review or blocked. Loop caps are checked between sessions. Unpriced models count
toward token caps but never invent dollars for cost caps.
