# ycc CLI reference

`ycc` is a single binary that is CLI client and daemon in one. The command tree
is built with [urfave/cli], so everything is discoverable from the binary itself:

```sh
ycc --help              # top-level: global options + command list
ycc <command> --help    # any command's options and arguments
```

This document mirrors that built-in help as a single reference.

```
ycc [global options] [command [command options]] [arguments]
```

With **no command**, `ycc` prints its help. The interactive clients are the web app
(`ycc daemon --web`) and the iOS app.

## Global options

These precede the subcommand (e.g. `ycc --addr URL list`).

| Flag | Description |
|------|-------------|
| `--addr URL` | remote/explicit daemon URL to attach to |
| `--token T` | bearer token for daemon access; prefer `YCC_TOKEN` to keep secrets out of process listings. Without `--addr`, local clients also try the private local token file (see [Connection & auth](remote-api.md#connection--auth)) |
| `--workspace DIR` | workspace for new sessions (default: current directory) |
| `--config FILE` | TOML model config for the local daemon |
| `--help, -h` | show help |

Without `--addr`, a command attaches to a persistent local daemon if one is
running, otherwise it runs a one-shot daemon in-process that ends with the
command. Run [`ycc daemon`](#ycc-daemon--run-the-persistent-daemon) for
persistence.

## Commands

### `ycc start [task]` — start a session and stream it

Starts a session and streams its event log to stdout. Lines you type on stdin are
sent to the agent as input (use this to prod/steer it). The `task` is an optional
leading positional — omit it in `work` mode to let the coordinator pick the next
task from the backlog.

| Flag | Description |
|------|-------------|
| `--workspace DIR` | workspace dir (default: `--workspace` or current directory) |
| `--project NAME` | registered project name (overrides `--workspace`) |
| `--mode MODE` | session mode: `chat`, `work`, or `pm` (default: `work`) |

```sh
ycc start "add a hello.txt"
ycc start --mode pm
ycc start                       # work mode: coordinator picks a backlog task
```

### `ycc attach <session-id>` — re-attach to a session

Re-attaches to a running (or finished) session and streams its log; stdin lines
are forwarded as input, like `start`.

| Flag | Description |
|------|-------------|
| `--from N` | replay events with seq greater than `N` (default: `0`, i.e. the whole log) |

```sh
ycc attach s_abc123            # replay everything, then live-stream
ycc attach s_abc123 --from 42  # only events after seq 42
```

### `ycc list` — list sessions

Prints one line per session: `id  mode  status  workspace`.

### `ycc modes` — list session modes

Lists the selectable session modes:

| Mode | Description |
|------|-------------|
| `chat` | Open-ended conversation and coding — no fixed workflow. |
| `work` | Pick a backlog task, implement it, review it across models, and commit. |
| `pm` | Plan and intake — spec authoring, backlog grooming, new features, and bug reports. No implementation. |

### `ycc stop <session-id>` — stop a session

Stops a running session.

### `ycc project <add|list|remove>` — manage the project registry

Manage the daemon's project registry (a persistent/remote daemon serves many
projects). `ycc project` with no subcommand lists. Alias: `ycc projects`.

| Subcommand | Description |
|------------|-------------|
| `add <path> [--name NAME]` | register a project directory (default name: directory basename) |
| `list` | list registered projects |
| `remove <name>` (alias `rm`) | remove a registered project |

```sh
ycc project add ~/code/myapp --name myapp
ycc project list
ycc project remove myapp
```

### `ycc ws <list|path>` — reach workstream worktrees

List workstreams or print the filesystem path of one worktree. `ycc ws` with no
subcommand behaves like `ycc ws list`. Aliases: `ycc workstream`, `ycc
workstreams`.

| Subcommand | Description |
|------------|-------------|
| `list [--project NAME]` | list id, task, branch, commit count, status, and session id; optionally restrict results to a registered project |
| `path <id>` | print only the absolute worktree path, suitable for command substitution |

`path` accepts a full id or any unambiguous prefix. The `ws_` namespace is
optional, so `3f9a` can resolve `ws_3f9abc01`. Unknown and ambiguous prefixes
produce an error; ambiguous errors name the matching ids.

```sh
ycc ws list
ycc ws list --project myapp
cd $(ycc ws path 3f9a)
ycc --addr https://host:8787 ws list --project myapp
```

Both subcommands use the daemon's `ListWorkstreams` RPC, including when a remote
daemon is selected with `--addr`.

### `ycc cost` — usage & cost breakdown

Renders the usage/cost table from the daemon. By default it groups by backlog
task.

| Flag | Description |
|------|-------------|
| `--project NAME` | registered project name (required when multiple projects exist) |
| `--by LIST` | group by, comma-separated: `task`, `model`, `session`, `agent`, `day` (default: `task`) |
| `--task ID` | restrict usage to one backlog task id |
| `--since YYYY-MM-DD` | include usage on/after this day |
| `--until YYYY-MM-DD` | include usage on/before this day |

```sh
ycc cost
ycc cost --task 0093 --by agent
ycc cost --by model,day --since 2026-06-01 --until 2026-06-30
```

Columns: the group-by dimension(s), then `Input`, `Output`, `Cache`, `Total`
(tokens) and `Cost`. A `*` marks partial pricing (some models unpriced); `—`
marks fully unpriced rows.

### `ycc analytics` — client usage report

Summarises the usage events the web and iOS clients report to the daemon
(`docs/design/usage-analytics.md`): screens with visit counts and dwell time,
actions with how they were invoked (shortcut/palette/click/…) and on which
screen, navigation paths, user-visible errors by code, abandoned flows, catalog
entries never used, and actions with a shortcut that is mostly bypassed. Uses
`--addr` or a reachable persistent local daemon, otherwise reads the local
store directly; the header names the raw JSONL directory for deeper digging.

| Flag | Description |
|------|-------------|
| `--days N` | trailing window (default 30) |
| `--client NAME` | only `web` or `ios` |
| `--top N` | max rows per section (default 25, 0 = all) |
| `--json` | print the raw `GetUiAnalytics` response |

#### Daily counts for a UI action

To count iOS **Done** actions by day (queue and session combined), run this on
the daemon host. For the web equivalent use `web` and `sessions.done`; find
other IDs under **Actions** in `ycc analytics --top 0`.

```sh
dir=$(ycc analytics --days 1 --json | jq -er '.storageDir')
jq -Rr --arg client ios --arg action needs_you.done '
  fromjson? | select(.client == $client and .kind == "action" and .name == $action)
  | .t / 1000 | strftime("%Y-%m-%d")
' "$dir"/events-*.jsonl | sort | uniq -c
```

This prints a count and UTC date for each day with a match in the retained
monthly files (up to 12 months), not just the CLI's trailing window. Counts are
recorded actions, not unique sessions or necessarily successful operations.
Missing events can also mean an older client or a dropped batch.

### `ycc problems` — harness problem reports

Lists the reports that unattended sessions (work loop, automatic grooms) and
watch runs filed with `report_problem` (spec §8): harness, tool, credential,
task, or environment friction, newest first. Reads
`<workspace>/.ycc/harness-reports.jsonl` directly; no daemon is needed.

| Flag | Description |
|------|-------------|
| `--days N` | trailing window (default 14, 0 = all) |
| `--category NAME` | only `environment`, `credentials`, `tool`, `harness` or `task` |
| `--limit N` | max reports shown (default 50, 0 = all) |
| `--json` | print the reports as JSON lines |

### `ycc task <add|list|show|compact>` — capture & browse the backlog from the shell

Jot, list, and read backlog tasks without opening a client — from a terminal, a
git hook, or another tool. Like `spec-check`, it **works with no daemon**: it
uses a running daemon when one is reachable (or `--addr`), otherwise it operates
directly on `<workspace>/backlog` via the same store the daemon uses.

Daemon resolution per invocation: explicit `--addr` daemon if given → an
already-running local daemon if reachable → direct `docs.Store` on the workspace.
`--project NAME` targets a registered project and therefore **requires a daemon**
(direct-store mode errors if `--project` is set).

`ycc task add "title"` — create a task (prints the assigned id):

| Flag | Description |
|------|-------------|
| `--priority N`, `-p` | priority `1..5` (default `3`) |
| `--desc TEXT`, `-d` | long description; use `--desc -` to read the whole description from stdin |
| `--depends a,b` | comma-separated dependency ids, e.g. `0007,0008` |
| `--spec-ref R` | spec reference (repeatable) |
| `--project NAME` | registered project (requires a daemon) |

The description is wrapped in the canonical `## Description` / `## Acceptance
criteria` / `## Work log` scaffold (headers you already provide are not
duplicated).

`ycc task list` — one row per task (`id [status] pN  title  (deps: …)` with a
`[READY]` / `[blocked by …]` mark for open todo/blocked tasks, or `[your task]` for an open owner task) plus a trailing
ready-to-start summary. Completed (done) tasks are hidden unless `--all`/`-a`.
Through a daemon whose project has session coordination on, a task that a live
session is still working on also gets a `[held by <session>]` mark.

`ycc task show <id>` — print the task's fields (id, title, status, priority,
deps, spec refs, created/updated, readiness) followed by its markdown body.

`ycc task compact` is the conservative, daemon-free migration for legacy completed
tasks. It reports only done tasks from which non-empty intent, acceptance criteria,
a complete final implementer/revision outcome, and a complete concise commit subject
can all be extracted; truncated, superseded, or ambiguous files are left unchanged.
The default is a dry run. Pass `--write` to apply and repeat
`--exclude ID` to protect selected files. The migration is idempotent, and git is
the rollback/source for removed execution detail.

The initial in-repo curation compacted only tasks 0002–0006 and 0009. Their complete
`implemented:`/`DONE:`/`done:` records were checked against commits `7365ee4`,
`ad1ee9e`, and `c043d0c`; each compact entry retains the verified short SHA and
subject. Ambiguous or generated-truncated histories—including 0042—were left intact.

```sh
ycc task add "Fix the flaky test" -p 2 --depends 0007
git log -1 --format=%B | ycc task add "Follow-up from last commit" --desc -
ycc task list
ycc task list --all
ycc task show 0007
ycc task compact                 # dry run
ycc task compact --write         # migrate eligible legacy done tasks
```

### `ycc notices [list|post|clear]` — live sessions and the project notice board

Experimental session coordination (spec §7.3). `ycc notices` (or `ycc notices list`) prints the
project's live sessions (state, held or earlier-focus tasks, worktree, running jobs, intent, title,
claimed paths) and its active notices (subject, text, poster, expiry). Both are empty while the
project's session coordination setting is off. `ycc notices post "text" --expires 2h [--subject S]`
posts a notice as the user (expiry 1m to 24h); `ycc notices clear <id> [--reason R]` clears one.
Every form takes `--project NAME` and needs a daemon, so live sessions show only through a running
one.

```sh
ycc notices --project ycc
ycc notices post "Deploying to staging; avoid restarts" -e 90m -s staging
ycc notices clear n3 -r "deploy finished"
```

### `ycc spec-check` — deterministic spec/code drift check

Deterministically checks the project's design docs for **stale references**: it
resolves the docs set (the spec entry point plus any configured `doc_globs`),
extracts the file paths, package directories, and code symbols the docs mention in
inline code spans, and reports any that no longer exist in the repository. Ambiguous
spans are skipped, so it holds a **zero-false-positive** discipline.

This is the deterministic pre-pass of the spec-doctor flow (spec §6.4), exposed as a
plain subcommand: it runs **locally against the workspace and needs no daemon**. It
uses the global `--workspace DIR` flag (default: current directory).

```sh
ycc spec-check                 # check the current workspace
ycc --workspace ../proj spec-check
```

**Exit codes** make it usable as a pre-commit / CI gate:

- `0` — every reference resolves, **or** there are no design docs to check.
- `1` — one or more stale references were found (the markdown report names them).

The markdown stale-reference report is printed to stdout. The spec-doctor `pm`
preset runs this command via `Bash` as phase 1 (falling back to
`go run ./cmd/ycc spec-check` in a dev workspace where the binary isn't on `PATH`).

### `ycc doctor` — environment/config health check

One-shot health check for the whole ycc stack. It prints one `✓`/`⚠`/`✗` line per
check, and every `✗`/`⚠` is followed by an indented `↳` one-line remedy. Like
`spec-check` it runs **locally against the workspace and needs no daemon** (the
daemon check is a best-effort probe). It's the natural thing to run in a bug report.

Checks, in order:

- **config file** — discovered `ycc.toml` (explicit `--config`, else workspace then
  user config dir); a malformed/invalid config is a hard failure.
- **model keys** — each configured model's `key_env` resolved from the environment
  or the machine-local secrets store (or `MISSING`). With no config file the built-in
  Anthropic fallback (`ANTHROPIC_API_KEY`) is checked. Secret values are never printed.
- **daemon** — whether a persistent daemon is reachable (`--addr` with `YCC_TOKEN`,
  or the local loopback); degrades to a warning otherwise.
- **sandbox** — reviewer bash confinement mechanism (Landlock / bwrap / none).
- **git** — repo present and working tree clean/dirty, or not a repo. Read-only: it
  never runs `git init`.
- **docs** — spec entry point and backlog directory (with task count).
- **web tools** — `EXA_API_KEY` presence (`web_search` / `fetch_page` disable without it).

```sh
ycc doctor                     # check the current workspace
ycc --workspace ../proj doctor
ycc doctor --git-snapshots     # dry-run retained snapshot cleanup
ycc doctor --prune-git-snapshots
```

Git snapshot cleanup uses session evidence lifetime, not coordinator completion: a
baseline remains pinned while its session directory can be reopened, and changesets
remain pinned while named by retained session review events or task-finalization
recovery. Persisted ownership makes nested ycc workspaces discoverable, and all
workspaces in linked Git worktrees are considered. Cleanup is serialized with snapshot
writers, validates all evidence before changing refs or records, and fails without
mutation when retained evidence is unreadable or malformed. Legacy records or refs
that predate ownership metadata are retained rather than guessed at. Destructive
cleanup is unavailable on platforms without the required advisory file locking; the
dry-run audit and normal snapshot writers remain available.

**Exit codes** make it scriptable:

- `0` — no hard failures (warnings are allowed).
- `1` — a **hard failure**: an unresolvable model key or a malformed config.

### `ycc export <session-id>` — export a transcript to markdown

Renders a session's transcript to shareable markdown: model turns, collapsed
tool-call summaries, folded `ask_user` Q&A, review verdicts, commits, the final
report, and a usage/cost footer. It serves live and persisted sessions
identically. Writes to stdout by default (or a file with `--out`).

| Flag | Description |
|------|-------------|
| `--out FILE` | write markdown to `FILE` (default: stdout) |
| `--full` | include tool-call argument/result payloads (not just summaries) |
| `--project NAME` | registered project name (required when multiple projects exist) |

```sh
ycc export s_abc123                       # print markdown to stdout
ycc export s_abc123 --out session.md      # write to a file
ycc export s_abc123 --full                # include full tool payloads
```

### `ycc token <set|list|rm>` — machine-local secrets store

Manages the machine-local secrets store. This is a purely local operation that
does **not** talk to the daemon. Keys are resolved from the environment first,
then this store, so saving a key here avoids exporting it every session. The token
value is read from **stdin** (never from argv), so it never lands in shell history.

| Subcommand | Description |
|------------|-------------|
| `set <KEY_ENV>` | store a token (prompts, or reads a piped value) |
| `list` | list stored token key names |
| `rm <KEY_ENV>` (alias `remove`) | remove a stored token |

```sh
ycc token set ANTHROPIC_API_KEY        # paste at the prompt
printf '%s' "$KEY" | ycc token set EXA_API_KEY
ycc token list
ycc token rm EXA_API_KEY
```

### `ycc daemon` — run the persistent daemon

Runs the explicit, persistent, foreground service. It serves until `SIGINT` or
`SIGTERM` and does not dial a client of its own. Only one daemon may use a state
directory (`daemon.lock`). A signal shuts it down gracefully: new RPCs are
refused, active turns get `--shutdown-drain` to reach a clean boundary, and
sessions are suspended so they reopen where they stopped. A second signal ends
the drain, and one more exits at once.

| Flag | Default | Description |
|------|---------|-------------|
| `--addr ADDR` | `127.0.0.1:8787` | address to listen on |
| `--workspace DIR` | `.` | startup project directory, registered by basename; the default `.` is registered only when it is a git repository other than your home directory |
| `--config FILE` | | TOML config file (models + roles) |
| `--model ID` | `claude-opus-5-5` | fallback model id (when no `--config`) |
| `--base-url URL` | `https://api.anthropic.com` | fallback API base URL (when no `--config`) |
| `--key-env VAR` | `ANTHROPIC_API_KEY` | fallback API key env var (when no `--config`) |
| `--max-tokens N` | `64000` | fallback max tokens per turn (when no `--config`) |
| `--token T` | `$YCC_TOKEN` | bearer token clients must present; prefer `YCC_TOKEN` to keep secrets out of process listings. If unset on loopback, create/reuse the 0600 local token file described in [Connection & auth](remote-api.md#connection--auth); non-loopback requires an explicit token |
| `--tls-cert FILE` | | TLS certificate file (enables HTTPS) |
| `--tls-key FILE` | | TLS key file |
| `--shutdown-drain D` | `30s` | on `SIGINT`/`SIGTERM`, how long active model turns, foreground tools, and subagents may run to a clean boundary; `0` skips the wait |
| `--web` | off | serve the embedded desktop web client at `/` (client-side routes such as `/p/<project>/s/<session>` fall back to the app); requires a token (the auto-generated local token qualifies). Static assets are unauthenticated; RPCs require the token, which the page asks for |

```sh
ycc daemon
YCC_TOKEN=… ycc daemon --addr 0.0.0.0:8787 --tls-cert c.pem --tls-key k.pem
```

Use the `--token` flag only for compatibility with existing invocations; passing a
secret through it exposes the value in process listings.

### `ycc completion <shell>` — shell completion scripts

Emits a shell completion script for `bash`, `zsh`, `fish`, or `pwsh`
(Powershell). Source the output to enable `<tab>` completion of commands, flags,
and — best-effort, when a daemon is reachable — live values:

- `ycc attach`/`ycc stop`/`ycc export` complete against live **session ids**
  (via `ListSessions`).
- `--project` completes registered **project names** (via `ListProjects`), on
  `start`, `cost`, `export`, and `task add|list|show`.

Value completion is strictly best-effort: it uses an explicit `--addr` daemon or
an already-running local daemon and **never starts one**, so completion stays
fast and silent when no daemon is around.

```sh
source <(ycc completion bash)                          # ~/.bashrc
source <(ycc completion zsh)                            # ~/.zshrc
ycc completion fish > ~/.config/fish/completions/ycc.fish
```

[urfave/cli]: https://github.com/urfave/cli
