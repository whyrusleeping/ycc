# Remote Connect HTTP/JSON API (phone & web clients)

This document describes how to talk to a **ycc workspace daemon** from a phone, a
web app, or `curl` over a private network. It is the phone-facing surface referred
to in spec §14: there is **no separate REST/SSE facade** — the daemon serves plain
HTTP/JSON directly from the same [Connect](https://connectrpc.com) handlers the CLI
uses, so this HTTP/JSON surface *is* the phone API.

Official Connect client libraries handle the wire protocol (framing, auth headers,
streaming) natively:

- **iOS / macOS** — [connect-swift](https://github.com/connectrpc/connect-swift)
- **Android** — [connect-kotlin](https://github.com/connectrpc/connect-kotlin)
- **Web** — [connect-es](https://github.com/connectrpc/connect-es); the embedded desktop
  web client (`clients/web`, served by `ycc daemon --web`) uses a connect-es client generated
  by `buf.gen.web.yaml` and the indexed `GetSessionView*`/`SubscribeSessionView` APIs

Point any of them at the `SessionService` definition in
[`proto/ycc/v1/ycc.proto`](../proto/ycc/v1/ycc.proto) and add a bearer-token
interceptor (see [Connection & auth](#connection--auth)). `curl` works too — unary
calls are trivial, and server-streaming works with a hand-built request envelope
(shown below).

The examples below are copy-paste-verified against a running daemon (see
[Verification](#verification)).

---

## Connection & auth

### Base URL

Every RPC is an HTTP `POST` to:

```
<base-url>/ycc.v1.SessionService/<Method>
```

where `<base-url>` is `http://<host>:<port>` (h2c / cleartext) or
`https://<host>:<port>` (TLS). For a tailnet deployment the host is the workspace
machine's tailnet IP, e.g. `http://100.64.0.1:8787`.

### Bearer token

Every CLI daemon requires a token, including loopback listeners. If `YCC_TOKEN`
(or `--token`) is unset, `ycc daemon` on loopback creates or
reuses `$XDG_STATE_HOME/ycc/daemon-token` (default
`~/.local/state/ycc/daemon-token`), stored with mode **0600**. Local clients,
including `ycc doctor` and shell completion, read this file automatically when no
explicit `--addr` is set. An in-process one-shot daemon instead uses a random
per-process token passed only to its client; it does not write a token file.

`--web` requires a token, including when accessed through a tunnel whose upstream
connection is loopback. The auto-generated local token qualifies; supply it to the
web client's connection screen. Non-loopback binds still require an explicitly
configured token. Only library callers can run tokenless daemons; those reject
requests whose `Host` is not `localhost` or a loopback IP literal with HTTP 403,
before reading the body, to prevent DNS rebinding.

Send the token on **every** RPC request (unary and streaming):

```
Authorization: Bearer <token>
```

Bearer auth is checked before reading or decompressing request bodies. An
unauthenticated or wrong-token unary request is rejected with **HTTP 401** and a
Connect error JSON body (streaming/gRPC requests use their protocol's error framing):

```json
{"code":"unauthenticated","message":"invalid or missing bearer token"}
```

RPC request messages are limited to **32 MiB**, including after decompression;
larger messages receive `resource_exhausted`. This accommodates four 5 MiB images
base64-encoded in JSON plus message metadata.

### Subscription login from a remote client

The iOS app exposes this under **Settings → Provider accounts → Connect / reconnect
Anthropic**, and from a stopped work loop whose failure mentions Anthropic. It opens
the provider's browser page; the user returns and pastes the full `code#state` into a
dedicated secure field, **not chat**. Anthropic's registered callback is a provider
code-display page, so this flow does not require an inbound connection to the daemon
or an app URL callback.

ChatGPT (Plus/Pro) login uses the same daemon-owned browser-and-paste lifecycle.
The authorization redirect is fixed at `http://localhost:1455/auth/callback`; the
daemon **does not bind port 1455**. Even if that page fails to load, the user copies
the full address-bar URL and pastes it into the client's dedicated login field,
never chat. Completion accepts that URL or its query, but requires both `code` and
matching `state`; a bare code is rejected.

All six unary RPCs use the daemon bearer token:

| Method | Request | Response |
|---|---|---|
| `BeginAnthropicLogin` | optional `accountId`, `label`, `addAccount` | `attemptId`, `authorizationUrl`, `expiresAtUnix` |
| `CompleteAnthropicLogin` | `attemptId`, `code` (full `code#state`) | `accountId`, `label`, `email`, `warning` after credentials are saved |
| `CancelAnthropicLogin` | `attemptId` | `{}` |
| `BeginOpenAILogin` | `{}` | `attemptId`, `authorizationUrl`, `expiresAtUnix` |
| `CompleteOpenAILogin` | `attemptId`, `callback` (redirect URL or query with code and state) | `{}` after credentials are saved |
| `CancelOpenAILogin` | `attemptId` | `{}` |

Only one pending attempt **per provider** is retained per daemon. It expires after ten minutes and
is invalidated by a new begin or daemon restart. Completion consumes a matching
attempt **before** validating/exchanging the code, and validates the echoed state.
It bounds provider exchange to 30 seconds and reports sanitized errors. A failed or
ambiguous completion must not be automatically replayed: start a fresh login with a
new code. A new begin is rejected while an exchange/store is in flight. Cancel is
idempotent and only discards a matching pending attempt; it neither undoes a submitted
exchange nor deletes saved credentials. A stale screen cannot cancel a newer attempt.

Treat authorization URLs and pasted codes as sensitive, transient data: do not log or
cache request/response bodies (including in reverse proxies or tunnel inspectors).
Use HTTPS or an encrypted private network. The daemon does not record login payloads
in sessions or latency diagnostics, and access/refresh tokens never appear in RPC
responses. Credentials are stored in the daemon's private machine-local secrets store
and apply to **all projects** using that provider's OAuth. Existing OAuth models pick up
the new credentials without a daemon restart. Login leaves chosen model configuration
and role assignments alone. The only exception is an untouched built-in no-config
fallback with no resolvable API key (no settings edits, no config written since startup):
Claude login switches it to OAuth; ChatGPT login replaces the fallback `claude` entry
with an `openai` OAuth model named `chatgpt`, using the default Codex model, and points
all roles at it. Adoption is persisted, rolling back in memory on persistence failure.
Login never changes loop state; the user explicitly restarts work when ready.

A Claude login targets one account of the daemon's subscription pool: an empty
request replaces the `default` account, `accountId` names (or reconnects) a named
account, and `addAccount` creates a new one whose id is derived from `label`. A
non-default account or a label is recorded under `[subscriptions.anthropic.<id>]`,
keeping existing limits. `warning` reports, without failing, that another stored
account is logged into the same Claude account.

`ListSubscriptionAccounts` (`provider`, empty for all), `UpdateSubscriptionAccount`
(`provider`, `id`, and any of `label`, `disabled`, `priority`, `softLimit`, `hardLimit`;
omitted fields keep their values, a limit of 0 clears it, and `priority` is a signed 32-bit
integer where higher values are used first and equal values round-robin, default 0) and
`RemoveSubscriptionAccount`
(`provider`, `id`; deletes the stored login and the `ycc.toml` entry) manage accounts.
Accounts carry only non-secret metadata plus `priority`, `poolStatus`, `cooldownUntilUnix`
and `activeLeases`. `GetSubscriptionUsage` returns one entry per account, with the same
priority, limits and pool status.

### Latency diagnostics

`GET /debug/latency` requires the same bearer token as RPCs (HTTP 401 otherwise).
Library-only tokenless daemons apply the same loopback Host check here. The response
contains the most recent 512 RPC timings and per-procedure unary/stream
aggregates (count, p50/p95/max, errors). Unary replies include
`Server-Timing: app;dur=<milliseconds>` for daemon handler time. Send an optional
`Ycc-Request-Id` header (up to 64 ASCII letters, digits, dots, underscores or
hyphens) to correlate the echoed unary header with a diagnostics entry. Streams
record lifetime, time to first sent message and message count **separately**
from unary request latency. Requests denied by auth are not recorded. This
in-memory ring contains no payloads, credentials or arbitrary headers and
resets when the daemon restarts.

### Starting the daemon for remote access

Run the persistent daemon on the workspace machine, bound to a reachable address,
with a token supplied through `YCC_TOKEN`. Keep the secret out of command-line
arguments, which are exposed in process listings:

```sh
YCC_TOKEN=$(head -c 32 /dev/urandom | base64)         # generate once
YCC_TOKEN="$YCC_TOKEN" ycc daemon --addr 100.64.0.1:8787
```

`ycc daemon` flags relevant to remote access:

| flag | meaning |
|------|---------|
| `--addr <ip:port>` | listen address (default `127.0.0.1:8787`). A non-loopback bind **requires** a token. |
| `--token <t>` | bearer token clients must present. Prefer `YCC_TOKEN` to keep secrets out of process listings. If unset on loopback, use the private local token file described above. |
| `--web` | serve the embedded web client at `/`; requires a token (the auto-generated local token qualifies). Static assets are unauthenticated; RPCs require the token. |
| `--tls-cert <file>` / `--tls-key <file>` | enable HTTPS. Optional on a private tailnet. |
| `--workspace <dir>` | startup project directory, registered by basename. |

### Deployment model (decided)

Remote observation and prodding happen by dialing the workspace daemon's Connect
endpoint **directly** — there is no daemon-to-daemon log replication (spec §14).
`Subscribe(from_seq)` already *is* "ship events after seq N", and the single-writer
invariant holds trivially: remote clients only issue RPCs, which the one workspace
daemon serializes.

The intended deployment is a **private network (Tailscale / VPN) plus a bearer
token**. TLS is *optional* because the tailnet already encrypts transport. Two
guardrails enforce this:

- The daemon **refuses to start** when binding a non-loopback address without a
  token:

  ```
  refusing to bind non-loopback address 100.64.0.1:8787 without a token
  ```

- Bound non-loopback **without** TLS, it logs a cleartext warning and continues:

  ```
  warning: binding non-loopback address 100.64.0.1:8787 without TLS; traffic is cleartext
  ```

### h2c vs TLS

An `http://` daemon speaks HTTP/2 cleartext (**h2c**), but the handler also accepts
plain **HTTP/1.1** — both unary and streaming responses work over HTTP/1.1, which is
what makes `curl` (and any HTTP client) usable without HTTP/2 negotiation. Configure
`--tls-cert`/`--tls-key` and use `https://` when you want transport encryption
outside a trusted tailnet. Cleartext HTTP/2 uses prior knowledge; HTTP/1.1
`Upgrade: h2c` negotiation is not supported.

---

## Protocol primer

### Unary RPCs

`Content-Type: application/json`, a [protojson](https://protobuf.dev/programming-guides/json/)
request body, a protojson response body:

```
curl -sS \
  -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' \
  -d '<json request>' \
  <base>/ycc.v1.SessionService/<Method>
```

### Server-streaming RPCs (`Subscribe`, `CaptureBacklogItem`)

`Content-Type: application/connect+json`. The Connect streaming protocol frames
every message in a **5-byte envelope**:

```
+--------+------------------+------------------------+
| 1 byte | 4 bytes          | N bytes                |
| flag   | big-endian u32 N | JSON payload (N bytes)  |
+--------+------------------+------------------------+
```

- **Request:** a single enveloped frame (flag `0x00`) carrying the request message
  JSON.
- **Response:** a sequence of frames —
  - **data frames** (flag `0x00`) each carry one `Event` message JSON;
  - a final **end-of-stream frame** (flag `0x02`) whose payload is the trailer JSON:
    `{}` on a clean close, or `{"error":{...}}` on error.

A raw `xxd` of a `Subscribe` response looks like this (data frame, then the
end-of-stream frame at the tail):

```
00000000: 0000 0000 7f7b 2273 6571 223a 2231 222c  .....{"seq":"1",
          ^flag ^--len--^  {"seq":"1", ...  Event JSON payload
...
00001930: ...  session_stop
00001940: 7065 6422 7d02 0000 0002 7b7d            ped"}.....{}
                    ^flag 0x02  ^--len 2--^ {}   end-of-stream, clean close
```

The official client libs decode this framing for you — you just receive a stream of
`Event` objects. `curl` can drive it with a hand-built request envelope (see the
[Subscribe example](#subscribe)).

### protojson conventions clients must know

- **Field names are lowerCamelCase** in responses (`sessionId`, `dataJson`,
  `fromSeq`). Requests accept **both** lowerCamelCase and the proto snake_case
  (`session_id`), so either works when you build a request by hand.
- **`int64` fields are JSON strings**, not numbers: `"seq":"128"`, `"turns":"1"`.
- **Zero-valued and empty fields are omitted.** An empty list RPC returns `{}` (e.g.
  `ListProjects` with no projects), and an ordinary `false` bool / `0` int simply
  isn't present. An explicitly present `optional` scalar may still be emitted at
  its zero value (for example, `"needsOnboarding":false`).
- **`Event.dataJson` is an embedded JSON *string***, not a nested object — the
  per-type payload is carried as a string so the heterogeneous data needs no proto
  schema. Clients parse it a *second* time:
  `"dataJson":"{\"text\":\"add a hello.txt file\"}"`.

### Connect error model

Errors are an HTTP 4xx/5xx status plus a JSON body `{"code":"...","message":"..."}`.
Codes seen in practice on this surface:

| code | HTTP | when |
|------|------|------|
| `unauthenticated` | 401 | missing/wrong bearer token |
| `not_found` | 404 | unknown session id / unknown task id |
| `failed_precondition` | 400 | e.g. `AnswerQuestion` with no pending question |
| `invalid_argument` | 400 | malformed request (e.g. a bad stream envelope) |

---

## Endpoint catalog

Phone-relevant RPCs. Field shapes are authoritative in
[`proto/ycc/v1/ycc.proto`](../proto/ycc/v1/ycc.proto). Set `$B` to your base URL and
`$T` to your token for the examples:

```
B=http://100.64.0.1:8787
T=$YCC_TOKEN
AUTH="Authorization: Bearer $T"
JSON="Content-Type: application/json"
```

| Method | Purpose |
|--------|---------|
| [`ListProjects`](#listprojects) | list registered projects (multi-project daemon) |
| [`AddProject`](#addproject--listdir) / [`ListDir`](#addproject--listdir) | register a workspace / browse daemon-host directories |
| [`RemoveProject` / `RenameProject`](#addproject--listdir) | deregister / rename a registered project |
| [`SetProjectSettings`](#setprojectsettings) | change per-project settings in the project's `.ycc/config.toml` |
| [`ListProjectNotices` / `PostProjectNotice` / `ClearProjectNotice`](#listprojectnotices--postprojectnotice--clearprojectnotice) | read, post to and clear the experimental project notice board; list the project's live sessions |
| [`ListFiles` / `ReadFile`](#listfiles--readfile) | read-only, project-confined file browsing |
| [`GetPublications` / `PublishFile` / `UnpublishFile`](#getpublications--publishfile--unpublishfile) | share a project file as a secret public link |
| [`BeginUpload` / `UploadChunk` / `GetUpload` / `FinishUpload` / `CancelUpload`](#beginupload--uploadchunk--getupload--finishupload--cancelupload) | send a file into the project's `.ycc/uploads` in resumable chunks |
| [`DiscoverModels` / `TestModel`](#discovermodels--testmodel) | list provider models / run a small inference probe against an unsaved draft |
| [`ListSessions`](#listsessions) | live sessions (optionally filtered by project) |
| [`ListSessionHistory`](#listsessionhistory) | live + persisted sessions, most-recent first |
| [`ListHomeSessions`](#listhomesessions) | projects plus every project's first history page and loop membership, in one request |
| [`SetSessionFollowUp`](#setsessionfollowup) | set or clear a user-owned session bookmark |
| [`MarkSessionsRead`](#marksessionsread) | advance the user's shared per-session read marks |
| [`GetSessionTranscript`](#getsessiontranscript) | full event log for one session |
| [`GetSessionView`](#indexed-session-view) / `GetSessionViewPage` / `GetSessionViewDetail` | bounded indexed presentation pages and detail |
| [`SubscribeSessionView`](#indexed-session-view) | sequence-safe presentation row/state updates |
| [`GetSessionActivity` / `GetJobOutput` / `GetActivitySteps`](#session-activity) | agent/subagent/job graph with live progress / a live job's output / one actor's timed turns and tool calls |
| [`GetSessionAttachment`](#getsessionattachment) | fetch a retained user-picture payload |
| [`ListModes`](#listmodes) | session modes, the default one, and where each preset is offered |
| [`StartSession`](#startsession) | start a new session |
| [`Subscribe`](#subscribe) | stream a session's events (replay + live) |
| [`SendInput`](#sendinput) | prod a session with a user message |
| [`AnswerQuestion`](#answerquestion--answerquestions) / [`AnswerQuestions`](#answerquestion--answerquestions) | answer an `ask_user` gate |
| [`Interrupt`](#interrupt--resume) / [`Resume`](#interrupt--resume) | graceful pause-to-steer / continue |
| [`SetPlanOnly`](#setplanonly) | toggle a chat session's plan-only guardrail |
| [`StopSession`](#stopsession) | hard-terminate a session |
| [`ResumeSession`](#resumesession) | re-open a persisted session on its existing log |
| [`ListBacklog`](#listbacklog) / [`GetTask`](#gettask) | browse the durable backlog |
| [`GetBacklogGroom`](#getbackloggroom) | automatic backlog grooming: enabled, running groom, latest run |
| [`GetProjectDigest` / `MarkProjectDigestSeen`](#getprojectdigest--markprojectdigestseen) | what changed in a project since the user last looked / advance that shared mark |
| [`GetMemory`](#getmemory) | read the project's agent memory (memory.md) |
| [`GetUsage`](#getusage) | priced token-usage breakdown |
| [`GetBudget`](#getbudget) | configured spend-guard caps |
| [`Notify`](#notify) | route a push notification through the daemon-side notifier |
| [`RegisterPushDevice` / `ListPushDevices` / `RemovePushDevice`](#registerpushdevice--listpushdevices--removepushdevice) | native iOS (APNs) push devices |
| [`GetHealth`](#gethealth) | latest dependency health checks (models, Exa, disk) |
| [`RecordUiEvents` / `GetUiAnalytics`](#recorduievents--getuianalytics) | report client usage analytics / read the summary |
| [`StartWorkLoop` / `ResizeWorkLoop` / `StopWorkLoop` / `GetWorkLoop`](#startworkloop--resizeworkloop--stopworkloop--getworkloop) | daemon-side unattended work loop: start / resize / graceful stop / observe (plus `GetWorkLoopPreflight`) |

### ListProjects

List the daemon's registered projects (name → workspace path). Empty request. Projects are ordered
approximately most-recently-used first — by the newest session event log in the workspace (rescanned
at most every few minutes), bumped immediately when a user starts a session, sends input, or answers
a question there — with ties (including never-used projects) by name. Clients should present them in
the returned order. Each project also
reports `needsOnboarding`: `true` when its configured spec entry point has no substantive content
and its backlog has no tasks, otherwise an explicitly present `false`. Clients can use this to show
the onboarding preset only where it is relevant. `sessionCoordination` reports the project's
experimental session-coordination setting (spec §7.3; omitted when off).

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' \
  $B/ycc.v1.SessionService/ListProjects
```

```json
{}
```

(Empty when no projects are registered — the omitted `projects` field is an empty
list.) With projects registered:

```json
{"projects":[{"name":"ycc","path":"/home/me/code/ycc","needsOnboarding":false}]}
```

### AddProject / ListDir

`AddProject` registers a workspace path as a named project (`name` optional —
derived from the directory basename when empty). `ListDir` supports the
client-side add-project picker: it lists the **subdirectories** of a
daemon-host path (directories only, never files or file contents; hidden dirs
omitted — file browsing *inside a project* is the separate, confined
[`ListFiles` / `ReadFile`](#listfiles--readfile)), each annotated with `isGitRepo` (contains a `.git` entry) and
`isRegistered` (already a registered project). An empty `path` resolves to the
daemon user's home directory; `parent` supports "up" navigation (empty at the
filesystem root). Paths must be absolute (`invalid_argument` otherwise;
`not_found` for missing paths).

Trust note: the bearer token already permits `StartSession` in an arbitrary
workspace path, so directory-name listing does not expand the trust surface.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"path":"/home/me/code","suggest":true}' \
  $B/ycc.v1.SessionService/ListDir
```

```json
{"path":"/home/me/code","parent":"/home/me",
 "entries":[{"name":"ycc","isGitRepo":true,"isRegistered":true},{"name":"scratch"}],
 "suggestions":["/home/me/code/otherrepo"]}
```

`suggest: true` additionally returns likely projects: unregistered git repos
that are siblings of already-registered projects, most recent git activity
first, at most 8. It also returns `defaultParent`, where a new project most
likely belongs: the directory holding the most registered projects, else home.

`AddProject` without other fields requires `path` to be an existing directory
(`not_found` otherwise). `create: true` instead makes it a new git repository
(missing parents created, `git init` run); `cloneUrl` clones into it first,
accepting `owner/repo` (GitHub), https/ssh/git URLs (a GitHub page URL is
reduced to its repository), and `git@host:owner/repo` remotes. GitHub repos use
an authenticated `gh` on the daemon host when available, else git with the
daemon user's credentials; prompts are disabled and the call blocks until the
clone finishes (up to 15 minutes). For both, `path` must be absolute and
missing or empty (`already_exists` otherwise); a bad repository is
`invalid_argument`, and a failed clone is `failed_precondition` with git's
error, credentials stripped.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"path":"/home/me/code/otherrepo"}' \
  $B/ycc.v1.SessionService/AddProject
```

```json
{"project":{"name":"otherrepo","path":"/home/me/code/otherrepo"}}
```

`RemoveProject` (`{"name": …}`) deregisters a project — registry entry only,
no files touched. `RenameProject` (`{"name": …, "newName": …}`) renames one in
place: the workspace path is unchanged (live sessions and work loops are keyed
by path and follow automatically) and workstream registry entries are relabeled.
Unknown name → `not_found`; collision with another project → `already_exists`.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"name":"otherrepo","newName":"webapp"}' \
  $B/ycc.v1.SessionService/RenameProject
```

### SetProjectSettings

Changes per-project settings stored in the project's `.ycc/config.toml`; fields left unset are
unchanged, and the rest of the file is kept. The response is the updated `ProjectInfo`. Today the
only setting is the experimental `sessionCoordination` (spec §7.3): turning it on applies to sessions
started or reopened afterwards, turning it off applies at once. Missing `project` →
`invalid_argument`; unknown project → `not_found`.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"ycc","sessionCoordination":true}' \
  $B/ycc.v1.SessionService/SetProjectSettings
```

### ListProjectNotices / PostProjectNotice / ClearProjectNotice

Read, post to and clear a project's experimental notice board (spec §7.3). `ListProjectNotices` returns the
active `notices` (oldest first: `id`, `text`, `subject`, poster `sessionId` and `actor`, `taskIds`,
RFC 3339 `postedAt` / `expiresAt`), the `intents` of live sessions (`sessionId`, `text`,
`setAt`), and the live `sessions` as `list_sessions` lists them, ordered by id (`sessionId`, `mode`,
`activity` = `question` | `jobs` | `running` | `paused` | `idle` | `error` | `stopped`,
`lastActivity`, `focusTasks`, `held` (still working on them; otherwise earlier focus), `title`,
`worktree` when outside the primary tree, `intent` / `intentSetAt`, `claims` (`path`, `since`;
newest first), `runningJobs` and `leases`: held exclusive leases by name, each with `name`,
`reason`, RFC 3339 `acquiredAt` / `expiresAt` and `jobId` when it ends with a background job). While the project's `sessionCoordination` is off,
`notices` and `intents` are empty and `sessions` lists only the sessions holding leases, without
focus tasks, intent or claims. Notice and intent text is untrusted peer content. `PostProjectNotice` posts as the user
(`text`, optional `subject`, `expiresInSeconds` 60–86400) and returns the `notice`; a user notice has
an empty `sessionId` and `actor` `user`, and the per-session caps do not apply. Invalid text,
subject or expiry → `invalid_argument`. `ClearProjectNotice` clears an active notice as the user,
with an optional `reason`. Unknown project, or a notice that is not active → `not_found`; missing
`id` → `invalid_argument`; coordination off → `failed_precondition` (post and clear).

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"ycc"}' \
  $B/ycc.v1.SessionService/ListProjectNotices
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"ycc","text":"Deploying to staging","subject":"staging","expiresInSeconds":3600}' \
  $B/ycc.v1.SessionService/PostProjectNotice
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"ycc","id":"n3","reason":"tests are green"}' \
  $B/ycc.v1.SessionService/ClearProjectNotice
```

### ListFiles / ReadFile

Read-only browsing of a project's files, e.g. to follow file references in
agent output. Both take `project` (empty allowed when exactly one project is
registered), an optional `sessionId`, and a **root-relative** `path`
(`"/"`-separated; empty = the root). The root is the registered project path,
or — with `sessionId` — that session's workspace, so links from a workstream
session open the worktree's copy (including files not yet on the base branch).
When that worktree has since been reclaimed (merged/discarded), the project
root is used and the response sets `rootFallback: true`. Every response echoes
the absolute `root` it resolved against.

Confinement: absolute paths and `..` escapes → `invalid_argument`; symlinks
resolving outside the root and anything inside `.git/` → permission_denied;
missing → `not_found`; `ListFiles` on a file or `ReadFile` on a directory or
special file → `invalid_argument`. Listings omit dotfiles and dot-directories
unless `ListFiles` sets `includeHidden` (`.git` is never listed); an explicitly
requested dotfile path (e.g. `.github/workflows/ci.yml`) can still
be read. There are no write RPCs. Line suffixes agents put on references
(`:42`, `#L42`) are for the client to strip before calling.

`ListFiles` returns directories first, then names case-insensitively, each with
`isDir` (symlinks followed), `size`, `mtime`, `isSymlink`, and `ignored`
(matched by `.gitignore`; tracked files never are). Capped at 5000 entries
(`truncated`).

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"ycc","path":"internal/projectfs"}' \
  $B/ycc.v1.SessionService/ListFiles
```

```json
{"root":"/home/me/code/ycc","path":"internal/projectfs",
 "entries":[{"name":"projectfs.go","size":"10511","mtime":"2026-09-24T22:50:01.000Z"}]}
```

`ReadFile` returns `data` (base64 in JSON), the full on-disk `size`,
`mediaType`, `isBinary`, `truncated`, and `mtime`. `maxBytes` defaults to
1 MiB and is clamped to 8 MiB. Text over the cap returns a prefix cut at a
line boundary with `truncated: true`. Images (PNG/JPEG/GIF/WebP/BMP/ICO
sniffed from content; AVIF/HEIC/HEIF/TIFF by extension) and PDFs return their
bytes when within the cap; over-cap ones and other binaries return metadata
only. SVG is text. For a recognized video, `data` stays empty and `videoUrl` is an
opaque daemon-relative URL for playback. Resolve it against the daemon origin;
GET and HEAD support byte ranges. The URL itself is a credential for that file,
not a publication: do not log or share it. Read the file again for a fresh URL
after two hours, a daemon restart, or a file/worktree change.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"ycc","path":"spec.md"}' \
  $B/ycc.v1.SessionService/ReadFile
```

```json
{"root":"/home/me/code/ycc","path":"spec.md","data":"IyB5Y2MK…","size":"48213",
 "mediaType":"text/plain; charset=utf-8","mtime":"2026-09-24T20:11:09.000Z"}
```

Trust note: the bearer token already permits `StartSession`, i.e. arbitrary
shell in any workspace, so project-confined reads do not expand the trust
surface; the confinement keeps the API's intent legible and prevents accidental
reach outside a project rather than acting as a security boundary against a
token holder.

### GetPublications / PublishFile / UnpublishFile

Publishing uploads a project file to the share server configured in the daemon's
`[publish]` table and returns a secret public link (design:
[`docs/design/publishing.md`](design/publishing.md)). `GetPublications` and
`PublishFile` take `project`, optional `sessionId`, and `path`, resolved and
confined exactly like `ReadFile`.

`GetPublications` returns `target` (`{name, url}`; absent when publishing is not
configured, so clients hide the action) and the unexpired `publications` of that
path, newest first. Each has `id`, `url`, `path`, `sha256`, `size`,
`publishedAt`, `expiresAt` (empty for no expiry), and `current` (its bytes match
the file now). An empty `path` lists the whole project's publications without
`current`.

`PublishFile` reads the whole file (at most 64 MiB) and uploads it, unless an
unexpired publication of identical bytes exists, which is returned with
`reused: true`. Unconfigured publishing, a missing or rejected token, and an
oversized file are `failed_precondition`; an unreachable server is
`unavailable`. `UnpublishFile` takes `project` and the publication `id`, deletes
it on the server, and forgets it; an unknown id is `not_found`.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"ycc","path":"docs/report.md"}' \
  $B/ycc.v1.SessionService/PublishFile
```

```json
{"publication":{"id":"q3V0c2lkZS1zZWNyZXQx","url":"https://paste.example.com/q3V0c2lkZS1zZWNyZXQx/report.md",
 "path":"docs/report.md","sha256":"9f2c…","size":"1834","publishedAt":"2026-11-18T20:40:00Z",
 "expiresAt":"2026-12-18T20:40:00Z","current":true}}
```

### BeginUpload / UploadChunk / GetUpload / FinishUpload / CancelUpload

These RPCs send a client file into the project's primary checkout at `.ycc/uploads/<name>`, where
agents can read it. Every request takes `project` (empty when exactly one is registered);
an unknown project is `invalid_argument`.

- `BeginUpload` takes `fileName`, the total `size`, and an optional hex `sha256`, and returns
  `uploadId` and `maxChunkBytes` (8 MiB). Only the name's base name is kept, without leading dots
  or control characters. A size over 16 GiB or a bad name is `invalid_argument`. If the upload would
  leave less than 1 GiB free when it begins, the call fails with `resource_exhausted`, as does any
  later write that runs out of space.
- `UploadChunk` takes `uploadId`, `offset`, and `data`, and returns `received`, the length of the
  contiguous prefix stored so far. `offset` may be at most `received`, and rewriting received bytes
  is allowed, so a retried chunk is harmless. An offset past `received` is `failed_precondition`.
  Data past the declared size is `invalid_argument`.
- `GetUpload` returns `fileName`, `size`, and `received`; a client resumes after a dropped
  connection or a daemon restart by sending from `received`.
- `FinishUpload` requires every byte (`failed_precondition` otherwise) and returns the
  project-relative `path`, `size`, and `sha256`. If the name is taken, the file gets `-2`, `-3`, …
  before its extension; an existing file is never replaced. A `sha256` mismatch is `data_loss` and
  discards the upload.
- `CancelUpload` discards an upload. An unknown or finished `uploadId` is `not_found`
  everywhere. Each `BeginUpload` first removes the project's partial uploads that have gone
  untouched for a day.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"robots","fileName":"scans.zip","size":"5"}' \
  $B/ycc.v1.SessionService/BeginUpload
# {"uploadId":"9f0c…","maxChunkBytes":"8388608"}
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"robots","uploadId":"9f0c…","offset":"0","data":"aGVsbG8="}' \
  $B/ycc.v1.SessionService/UploadChunk
# {"received":"5"}
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"robots","uploadId":"9f0c…"}' \
  $B/ycc.v1.SessionService/FinishUpload
# {"path":".ycc/uploads/scans.zip","size":"5","sha256":"2cf24dba…"}
```

### DiscoverModels / TestModel

`DiscoverModels` probes a provider's model-list endpoint using a daemon-resolved `keyEnv`. It may
return curated fallbacks, so `fromNetwork: true` means listing worked but still does **not** prove
that the selected model can generate with ycc's request shape.

`TestModel` accepts a complete, potentially unsaved `ModelConfig` and sends one small real inference
request using its backend, base URL, model id, auth, credential reference, and reasoning controls.
The daemon never installs or persists the draft, and no secret value crosses the wire. This request
may be billed by the provider and is bounded to 30 seconds and a small output allowance.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{
  "model": {
    "name": "fireworks-glm",
    "backend": "openai",
    "baseUrl": "https://api.fireworks.ai/inference/v1",
    "model": "accounts/fireworks/models/glm-5p3",
    "keyEnv": "FIREWORKS_API_KEY",
    "auth": "api-key",
    "thinking": "adaptive",
    "effort": "high"
  }
}' $B/ycc.v1.SessionService/TestModel
```

A successful probe returns:

```json
{"success":true,"message":"Model responded successfully.","durationMs":"842"}
```

Provider failures are successful RPC responses with `success` false (therefore usually omitted by
protojson), a sanitized message, normalized `errorKind`, and the provider HTTP `status` when known:

```json
{"message":"The provider rejected the model request. Check the backend, base URL, model id, and reasoning settings.","durationMs":"127","errorKind":"invalid_request","status":404}
```

Keeping provider failures in response data prevents a provider 401 from being mistaken for failed
daemon bearer authentication. Invalid drafts remain `invalid_argument`; caller cancellation remains
a Connect cancellation/deadline error.

### ListSessions

Live sessions only. Optional `project` filters to one project's workspace.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' \
  $B/ycc.v1.SessionService/ListSessions
```

```json
{"sessions":[{"sessionId":"s_doc","mode":"work","status":"running","workspace":"/home/me/work"}]}
```

`status` is `running` | `idle` | `error`. `awaitingJobs: true` marks an idle
session whose delegated work (a subagent or background job) will still resume
it — present it as active, not finished. `ListSessionHistory` live rows and
`GetSessionView`'s `state` carry the same `awaitingJobs` flag.

### ListSessionHistory

Both live sessions and persisted on-disk logs, most-recent first — the session
browser's list. Pass a registered `project`; omission is accepted only when the
daemon has exactly one project.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"work"}' \
  $B/ycc.v1.SessionService/ListSessionHistory
```

```json
{"sessions":[{
  "sessionId":"s_doc","mode":"work","status":"running",
  "workspace":"/home/me/work","title":"add a hello.txt file",
  "startedAt":"2026-07-04T10:00:00.000Z","lastActivity":"2026-07-04T17:10:32.643Z",
  "turns":"1","live":true
}]}
```

Notes: `title` is derived from the first user prompt; `turns`/`toolCalls` are int64
(JSON strings); `live` is true for in-memory sessions; `waitingInput` is present
(`true`) only when a live session is blocked on an unanswered `ask_user` question.
`modelUsage`/`totalTokens` summarize cumulative token spend across all actors, while
`contextTokens` is the coarse prompt-size estimate from the newest completed
coordinator model turn (how full the session's active context is; subagent turns are
ignored, and it is omitted/zero for logs without the telemetry).
`followUp` is the user's bookmark, separate from agent status; `followUpAt` is its
original RFC3339 timestamp, empty when unflagged. Both are populated on `sessions`
and `pinned` rows. These fields do not change the RPC's recency ordering; clients
show flagged rows in a "Follow up" section at the top.
`readThrough` is the user's shared read mark (see
[`MarkSessionsRead`](#marksessionsread)). A session without its own mark reports the
project's read baseline, and the field is empty when the project has no read state yet. A row
is unread when `lastActivity` is later than `readThrough`.
Omitted fields (`toolCalls`, `focusTasks`, `waitingInput` here) are zero/empty.

For a bounded feed, send `{"project":"work","limit":50}` and then pass the
returned `nextCursor` as `cursor` on subsequent requests. Positive limits are
clamped to 500; zero (the default) preserves the full, unbounded legacy list.
Rows sort by the serialized millisecond-precision `lastActivity` descending,
`startedAt` descending, then `sessionId` ascending; sub-millisecond differences
are ties. `nextCursor` is empty when there are no older rows. It is an opaque
keyset: pages resume strictly after the last returned row, so new sessions do
not duplicate rows mid-walk; if a row's activity moves ahead of the cursor,
refresh the first page to pick it up. Malformed cursors return `invalid_argument`.
The first bounded page also returns `pinned`: every live or follow-up-flagged row
not in `sessions`, including waiting questions and active-task sessions beyond the
page. Subsequent
pages do not repeat pinned rows; merge by `sessionId`, preferring the latest
copy, and retain pinned rows outside the recency frontier.

### ListHomeSessions

One round trip for a cross-project home list, replacing `ListProjects` plus a
`ListSessionHistory` and `GetWorkLoop` per project. `limit` is the first-page size
per project (zero means 50, capped at 500).

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' \
  $B/ycc.v1.SessionService/ListHomeSessions
```

```json
{"projects":[{"name":"work","path":"/home/me/work","needsOnboarding":false}],
 "pages":[{"project":"work","sessions":[{"sessionId":"s_doc","mode":"work","status":"running"}],
   "nextCursor":"WyIyMDI2…","loopSessionIds":["s_doc"]}]}
```

`projects` is exactly what `ListProjects` returns. `pages` holds one entry per distinct
workspace in `projects` order. If several names are registered for one workspace, the first
name gets the page. Each page carries the same `sessions`, `pinned` and `nextCursor` as a
first bounded `ListSessionHistory` page for that project. Continue a page with
`ListSessionHistory` using its `project` and `cursor`. `loopSessionIds` lists the sessions
owned by the project's work loop: its recorded sessions plus the current one. If one
project's history cannot be listed, its page carries only `project` and `error`, and the
other pages are unaffected. With no projects registered both lists are empty.

### SetSessionFollowUp

Set or clear a bookmark on a live or persisted session. Requires `sessionId` and
its registered `project` (omission is allowed only on a single-project daemon).
Repeated `followUp: true` preserves the original timestamp. Clearing is manual
only: sending input or answering a question never clears the bookmark. No note
or remind-at is supported yet; those and optional auto-clearing are deferred.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"project":"work","sessionId":"s_doc","followUp":true}' \
  $B/ycc.v1.SessionService/SetSessionFollowUp
```

```json
{"followUp":true,"followUpAt":"2026-07-04T17:10:32.643Z"}
```

Use `followUp: false` to clear; the response's flag and timestamp are false/empty
(and may be omitted in JSON). Unknown project returns `invalid_argument`; unknown
session or invalid session id returns `not_found`. Storage errors, including a
corrupt bookmark file, return `internal` without overwriting the file. See
[session history in the spec](../spec.md#186-session-history-and-reopen) for storage
and lifecycle semantics.

### MarkSessionsRead

Record that the user has seen sessions through the given daemon timestamps. Pass an
event `ts` or a summary's `lastActivity`, never the client's clock. Marks are shared
by all clients and are per project (the project may be omitted only on a
single-project daemon). A mark only moves forward: an older stamp is a no-op. Stamps
later than the daemon's clock are clamped to it. Unknown or invalid session ids are
skipped, so a stale row cannot fail a batch. The response lists the resulting mark
for each accepted session.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"project":"work","marks":[{"sessionId":"s_doc","readThrough":"2026-07-04T17:10:32.643Z"}]}' \
  $B/ycc.v1.SessionService/MarkSessionsRead
```

```json
{"marks":[{"sessionId":"s_doc","readThrough":"2026-07-04T17:10:32.643Z"}]}
```

An unparseable `readThrough` or an unknown project returns `invalid_argument`.

### GetSessionTranscript

The full event log for a session — live or persisted — for a read-only replayed
transcript. Requires `sessionId` and its registered `project` (the project may be
omitted only on a single-project daemon).

Presentation-only clients may set `omitProviderState: true` to omit
`model_turn.data.thinking_blocks`: opaque provider replay blocks not needed for display.
All events, sequence numbers, visible `thinking` events, text, tools, and usage remain intact.
Omitting the flag (or setting it false) preserves the full event data contract. Filtering affects
only this response, never the source log, in-memory history, or subsequent subscriptions.
Older daemons ignore the option and return the full transcript.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"work","sessionId":"s_doc"}' \
  $B/ycc.v1.SessionService/GetSessionTranscript
```

```json
{"events":[
  {"seq":"1","ts":"2026-07-04T10:00:00.000Z","actor":"user","type":"user_input","dataJson":"{\"text\":\"add a hello.txt file\"}"},
  {"seq":"2","ts":"2026-07-04T10:00:01.000Z","actor":"coordinator","type":"session_started","dataJson":"{\"mode\":\"work\",\"workspace\":\"/home/me/work\"}"},
  {"seq":"3","ts":"2026-07-04T10:00:02.000Z","actor":"coordinator","type":"model_turn","dataJson":"{\"text\":\"On it — creating hello.txt now.\"}"},
  {"seq":"4","ts":"2026-07-04T17:10:32.643Z","actor":"coordinator","type":"session_reopened"}
]}
```

See [Event model](#event-model) for the `Event` shape and `dataJson` parsing.

### Indexed session view

Presentation clients should use `GetSessionView`, not the full transcript. It returns current
session chrome/question state, the newest stable rows, an `indexedThroughSeq`, and an opaque
`earlierCursor`. `maxRows` and `maxBytes` are both enforced (and clamped by the daemon); `maxBytes`
budgets the complete encoded response, including state/envelope, with a 32 KiB safe minimum and a
384 KiB default. Pass the cursor to `GetSessionViewPage` until the
returned cursor is empty. Row positions are immutable, so concurrent appends cannot duplicate or
skip earlier pages.

Each `SessionPresentationRow.events` bundle is independently reducible: it contains the creation
event and any later event that edits that row (tool result, queued-message delivery, or question
answer). A page may abbreviate large fields and set `hasDetail`; fetch that row from
`GetSessionViewDetail` when opened. The detail bundle is complete. Pathologically large pending
question state is also prefix-bounded and marked `pendingQuestionsTruncated`; fetch the pending row's
detail before presenting the complete batch of answer controls.

For a live session, call `SubscribeSessionView` with the snapshot's `indexedThroughSeq`. Durable
updates carry a new state watermark plus coalesced row upserts/tombstones for every mutation through
that watermark, including changes to loaded or unloaded old rows. Page/detail rows carry their own
`updatedSeq`, so clients reject responses that raced a newer live version. Transient `turn_delta`
remains an `Event` in `transientEvent`. On reconnect,
repeat the snapshot/subscription handoff; the durable log subscription replays sequences after the
snapshot, so there is no replay/live gap. Live indexing is capped by the log's post-fsync
sequence/byte boundary and never consumes an unterminated tail. The SQLite index is versioned and
rebuildable from JSONL; legacy transcript/export/model-replay APIs are unchanged.

The daemon rebuilds a session's index from scratch when its log was replaced, truncated or
rewritten. Rebuilt rows carry no tombstones for what a client already shows, so pass the snapshot's
`state.indexGeneration` as `SubscribeSessionView.indexGeneration`. If the index has been rebuilt
since that snapshot, or is rebuilt while the stream is open, the daemon sends one update with
`indexRebuilt` set and ends the stream. The client then discards its rows, installs a fresh
`GetSessionView` snapshot and subscribes again from it. A subscription that omits
`indexGeneration` is never reset.

### Session activity

`GetSessionActivity` returns the session's agent graph as a flat `nodes` list. The coordinator
root comes first, then the other nodes in start order, linked by `parentId`. There are three kinds
of node:

- The coordinator root.
- One node per subagent actor (`agent:<id>`, `implementer`, `reviewer:<model>`). Each spawn→finish
  round is one entry in `spans`.
- One node per background non-agent job (`kind` `bash`), under the actor that started it.

An agent's own background job is shown through that agent's rounds rather than as a separate node.

A node's `actor` names the events in the session view that belong to it, so a client can filter
the transcript to one agent. Statuses are `running`, `done`, `failed`, `blocked`, `killed`, or
`lost`; the root reports the session phase, and its `lastActivityAt` is the session's last event.

An agent node also carries progress metadata for its latest round, derived from its indexed
turn and tool events: `currentTool` (only while running), `turns`, `totalTokens`, and
`lastActivityAt`. This is never model text, and it works for both foreground and background
rounds. Every actor node, the root included, also carries `overallTokens` (all of its rounds; the
root's covers the coordinator over the whole session) and `contextTokens` (the newest model turn's
context estimate in the latest round, 0 when unknown). While the session is live (`live: true`), open work is checked against the job registry.
Work that was in flight when the session stopped, or before a reopen, reports `lost`, finished at
the session's last event (or the reopen).
Clients poll this RPC while an activity view is open. Polling is cheap because the daemon builds
the graph from compact lifecycle rows in the session-view index.

`GetActivitySteps` answers what took the time for one `actor` (an agent node's actor, or
`coordinator`) between optional inclusive RFC 3339 `since`/`until` bounds — pass a span's
`startedAt`/`finishedAt` for one round. `steps` are chronological model turns and tool calls with
`startedAt`, `finishedAt`, `durationMs`, `status` (`running`, `ok`, `error`, or `lost` for a call
left unanswered when its range closed or its session stopped), a bounded one-line `summary` (the
tool's main argument, or a turn's outcome), the model turn's `outputTokens`, and the session-view
`rowId` that `GetSessionViewDetail` expands. Only the newest `limit` steps are returned (500
default, 2000 maximum; `omittedEarlier` counts the rest), while `totals` sums every step in the
range per kind and name, longest first. Timing comes from the same index, never from rescanning
the log.

`GetJobOutput` reads a job's retained output (`outputAvailable` nodes) by absolute byte `offset`
and `limit` (64 KiB default, 256 KiB maximum), or the newest `tailLines`. `data` is raw bytes
(base64 in JSON) for `[start, end)`. Advance `offset` to `end` to follow a running job. A
`retainedStart` above your cursor means older bytes were dropped from the bounded buffer. Output
lives only in the running daemon's session. Otherwise the response has `available: false` and an
`unavailableReason`, and the client should show the node's bounded `result` instead.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"work","sessionId":"s_doc"}' \
  $B/ycc.v1.SessionService/GetSessionActivity
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"work","sessionId":"s_doc","jobId":"job_3","tailLines":50}' \
  $B/ycc.v1.SessionService/GetJobOutput
```

### GetSessionAttachment

Fetch one user picture referenced by `user_input.dataJson.images[].attachment_id`.
The authenticated response contains base64 JSON `data` and `mediaType`. Payloads are
bounded, session-scoped, retained beside `events.jsonl`, and removed with that session's
retention directory; legacy events without an id have no retrievable payload.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"project":"work","sessionId":"s_doc","attachmentId":"a_…"}' \
  $B/ycc.v1.SessionService/GetSessionAttachment
```

### ListModes

Empty request. Returns the session `modes` (name, title, description), the
`defaultMode` a new session starts in (`chat`), and the `presets`: pm entry points
that start a session with a tailored opening prompt. Each preset's `placement` says
where a client offers it, so clients need no list of preset names:

| `placement` | Offered |
|-------------|---------|
| `onboarding` | on new session only for a project whose `needsOnboarding` is true ([`ListProjects`](#listprojects)); as a re-onboard action on the project and backlog pages |
| `project` | as a contextual action on the project page (`spec-doctor`, "Check docs against code") |
| `backlog` | on the backlog page (`backlog-groom`) |
| `memory` | on the memory page (`memory-groom`) |

Clients ignore placements they don't know. Starting from a backlog task uses
`mode: "work"` regardless of the default. Start a preset with
[`StartSession`](#startsession) by its `mode` and `preset` name; with no `prompt`
the daemon supplies the preset's opening prompt.

### StartSession

Start a new session with a registered `project` name, `mode`, and an initial
`prompt`. A raw `workspace` is accepted for client-driven auto-registration; an
omitted project/workspace is accepted only when exactly one project exists.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"project":"work","mode":"work","prompt":"summarize the README"}' \
  $B/ycc.v1.SessionService/StartSession
```

```json
{"sessionId":"s_65d79bf4919dd36c"}
```

`coordinatorModel` optionally names a logical model (from
[`ListModels`](#listmodels)) for the session's **coordinator**, overriding the
configured default **for this session only** — the persisted role assignments in
`ycc.toml` and the implementer/reviewer roles are untouched (use
[`SetRoleConfig`](#setroleconfig) to change the defaults). An unconfigured name is
`invalid_argument`, and no session is created. The choice is recorded in the
session's `session_started` event, so a later `ResumeSession` replays the session
on the same model (falling back to the default if that model has since been
removed).

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"project":"work","mode":"chat","prompt":"explain the retry policy","coordinatorModel":"gpt"}' \
  $B/ycc.v1.SessionService/StartSession
```

`coordinatorThinking` optionally sets the coordinator model's thinking level
(`off|low|medium|high|xhigh|max`) for this session only; `ycc.toml` is unchanged.
A level the model does not list in [`ListModels`](#listmodels) `thinkingLevels` is
clamped to the nearest supported one (spec §7.4), an unknown level is
`invalid_argument`, and the choice survives `ResumeSession`. `SpawnWorkstream`
accepts the same `coordinatorModel` and `coordinatorThinking` fields.

`planOnly: true` starts a `chat` session with its plan-only guardrail on (see
[`SetPlanOnly`](#setplanonly)); any other mode is `invalid_argument`.

`images` attaches up to four pictures to the **opening prompt**, with exactly the
same rules and validation as [`SendInput`](#sendinput) (`data` is standard base64
in JSON, ≤5 MiB each, JPEG/PNG/GIF/WebP with the bytes verified against
`mediaType`). They are validated *before* anything is created, so a bad picture is
`invalid_argument` with no stray session or log. The seed message the agent sees on
its very first turn is multimodal; the `user_input` event records filename/media-type
metadata plus an opaque attachment id. Clients can use that id to fetch a retained
transcript thumbnail, while model-history replay keeps a textual attachment note rather
than reinjecting the pixels.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"project":"work","mode":"chat","prompt":"what is wrong here?",
       "images":[{"data":"'"$(base64 -w0 shot.png)"'","mediaType":"image/png","filename":"shot.png"}]}' \
  $B/ycc.v1.SessionService/StartSession
```

Then `Subscribe` to the returned `sessionId` to follow it.

### Subscribe

Server-streaming. Stream a session's events: the server **replays persisted events
with `seq > fromSeq`**, then tails live events. This is the core of "the UI is a
projection of the log".

**`from_seq` resume semantics.** A fresh subscriber uses `fromSeq: 0` to replay the
whole log then follow live. A reconnecting client passes the **last seq it saw** so
only newer events replay — no gap, no duplication. Because transient events carry
`seq: 0` (see below), they **never advance the resume cursor**: always resume from
the last *persisted* seq you observed.

Unary clients would just call it; over `curl` you build the request envelope by
hand. This needs a shell whose `printf` understands `\xNN` (bash/zsh — **not** dash),
because the 5-byte header is raw bytes:

```bash
SID=s_doc
MSG="{\"sessionId\":\"$SID\",\"fromSeq\":0}"
LEN=$(printf '%s' "$MSG" | wc -c)
# 5-byte header: flag 0x00 + big-endian uint32 length, then the JSON message.
{ printf '\x00'; printf "$(printf '%08x' "$LEN" | sed 's/../\\x&/g')"; printf '%s' "$MSG"; } \
  | curl -sS --http2-prior-knowledge \
      -H "Authorization: Bearer $T" \
      -H 'Content-Type: application/connect+json' \
      --data-binary @- \
      "$B/ycc.v1.SessionService/Subscribe" | xxd
```

Each response **data frame** (flag `0x00`) carries one `Event`:

```json
{"seq":"1","ts":"2026-07-04T10:00:00.000Z","actor":"user","type":"user_input","dataJson":"{\"text\":\"add a hello.txt file\"}"}
```

The stream ends with an **end-of-stream frame** (flag `0x02`) whose payload is the
trailer JSON — `{}` on a clean close. See the [protocol primer](#server-streaming-rpcs-subscribe-capturebacklogitem)
for the byte layout.

**Clients must tolerate seq-less transient events** interleaved in the live tail
(e.g. `turn_delta` with `transient:true`, `seq:0`) — see [Event model](#event-model).

### SendInput

Prod a running or idle session with a user message (queued and delivered at the next
safe checkpoint under steer-by-default). `images` may carry up to four inline pictures
(`data` is standard base64 in JSON), each at most 5 MiB before base64 expansion. Supported
media types are JPEG, PNG, GIF, and WebP; the daemon verifies the bytes match `mediaType`.
Pictures wider or taller than 2000 pixels are downscaled to fit before they reach the model
(JPEG stays JPEG; other formats are re-encoded as PNG), so the retained attachment and its
`media_type` reflect the fitted picture, not the upload.
Picture bytes are passed to the model but are not written to the event log — `user_input`
retains filename/media-type metadata and an opaque id for authenticated retrieval from the
session's separate attachment store. Pictures cannot answer an open `ask_user` gate.

A session the daemon no longer holds (idle-reaped, stopped, or lost to a daemon restart) is
reopened from its persisted log before the input is delivered, exactly as
[`ResumeSession`](#resumesession) would, so a client never needs a separate resume step: send,
then resubscribe from its cursor. A session with no persisted log is `not_found`.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"sessionId":"s_doc","text":"keep going"}' \
  $B/ycc.v1.SessionService/SendInput
```

```json
{}
```

### AnswerQuestion / AnswerQuestions

Answer an open `ask_user` gate. `AnswerQuestion` answers a single question:
`optionIndex >= 0` selects a suggested option (0-based); `optionIndex: -1` takes
`text` as a free-text answer.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"sessionId":"s_doc","optionIndex":0,"text":""}' \
  $B/ycc.v1.SessionService/AnswerQuestion
```

`AnswerQuestions` answers a **batch** posed in one `ask_user` call; `answers` is
positional (`answers[i]` answers the i-th question):

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"sessionId":"s_doc","answers":[{"optionIndex":1,"text":""},{"optionIndex":-1,"text":"use TOML"}]}' \
  $B/ycc.v1.SessionService/AnswerQuestions
```

Both return `{}` on success. If the one-element batch form is answered through
`AnswerQuestion`, the option/text answers that single question; if a larger batch
is answered that way, it answers the first question. A session that is not live
(e.g. the daemon restarted while it waited in `ask_user`) is reopened when its log
still ends on that unanswered question, which the reopened session restores, so
the answer is delivered. Error cases (verified):

- No question open (live, or restorable from a persisted log) →
  `{"code":"failed_precondition","message":"session s_doc has no pending question"}`
- Unknown session →
  `{"code":"not_found","message":"no such session"}`

### Interrupt / Resume

`Interrupt` gracefully **pauses** a running session at its next safe checkpoint
(without aborting an in-flight tool) so you can steer it with `SendInput`; `Resume`
continues the same loop. Distinct from the hard `StopSession`.

`Resume` also doubles as **retry-after-error**: when a session has parked in the
error state (an LLM API failure that exhausted the daemon's automatic retries, so
the last turn owes a response), `Resume` re-runs that failed turn on the existing
history with **no injected user message** — so a client can offer a plain "Retry"
button instead of making the user send a throwaway message. The `session_error`
event carries a `retryable` flag (see [Event model](#event-model)) so clients can
show the affordance only when a retry can help (transient rate-limit/server/network
failures) and hide it for terminal ones (auth or invalid request).

Set `rollover: true` on `Resume` to ask the session's run owner to select a durable
compact coordinator context at the next safe full-tool-batch checkpoint (including
while currently idle/errored). The transcript is not deleted. Pending questions must
be answered first, and a paused/pausing session must be resumed first. Durable user
input and complete human question/options/answer pairs remain verbatim or rollover
fails closed; unattended automatic answers remain labeled system assumptions. Evidence
and live-job ownership remain source-labeled. Rollover also fails closed when native
picture/document input is still in the selected view because replay cannot restore its
bytes; choose a larger-context model or start a new session and re-attach the media.
The daemon also performs one bounded automatic rollover after an actual context-length rejection. If that
compact request also overflows, `session_error.action` is `switch_model`: clients must
not advertise another rollover of the same view and should direct the user to a
coordinator model with a larger context window (or a new session with narrower authorized input).
While that gate holds (including after reopen), `SendInput` and a plain `Resume` are refused;
changing the coordinator via `SetRoleConfig` clears it and retries the pending turn automatically.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"sessionId":"s_doc"}' \
  $B/ycc.v1.SessionService/Interrupt
curl -sS -H "$AUTH" -H "$JSON" -d '{"sessionId":"s_doc"}' \
  $B/ycc.v1.SessionService/Resume
curl -sS -H "$AUTH" -H "$JSON" -d '{"sessionId":"s_doc","rollover":true}' \
  $B/ycc.v1.SessionService/Resume
```

Both return `{}`.

### SetPlanOnly

Turn a live `chat` session's reversible **plan-only** guardrail on or off. It is recorded at once
as a `plan_only_changed` event (`{plan_only}`) and shown as `SessionViewState.planOnly`, and the
session's tools enforce it from their next call: `Write`/`Edit` outside the design docs (spec entry
point and `doc_globs`), backlog, plans and `memory.md` are refused, and spawned agents run
read-only. `Bash` is not gated. The model is told at its next turn boundary by a user-role note,
recorded as `plan_only_delivered` (`{plan_only, text}`) so replay places it exactly; a toggle undone
before then tells it nothing. Setting the current value is a no-op. A session that is not live is
`not_found` (reopen it first); a non-chat session is `failed_precondition`.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"sessionId":"s_doc","planOnly":true}' \
  $B/ycc.v1.SessionService/SetPlanOnly
```

Returns `{}`.

### StopSession

**Hard-terminate** a session: cancel its agent loop, close its event log, and remove
it from the daemon. There is no resume from `Interrupt`'s graceful pause — but the
durable log survives, so a later [`SendInput`](#sendinput) (or
[`ResumeSession`](#resumesession)) continues it.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"sessionId":"s_doc"}' \
  $B/ycc.v1.SessionService/StopSession
```

```json
{}
```

### ResumeSession

Re-open a **persisted** (finished/idle/stopped) session on its **existing** event
log — "resume = replay": the coordinator is re-instantiated with history
reconstructed from the log, and new activity appends to the same continuous
`events.jsonl`. Idempotent if already live. Optional: `SendInput` reopens implicitly, so
clients only need this to attach to a persisted session before the user types.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"sessionId":"s_doc"}' \
  $B/ycc.v1.SessionService/ResumeSession
```

```json
{"sessionId":"s_doc","mode":"work","status":"running","workspace":"/home/me/work"}
```

### ListBacklog

Read-only list of the durable backlog tasks. Optional `project`.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' \
  $B/ycc.v1.SessionService/ListBacklog
```

```json
{"tasks":[
  {"id":"0130","title":"Document the remote Connect HTTP/JSON API","status":"in_progress","priority":3,"ready":true},
  {"id":"0131","title":"Follow-up work","status":"todo","priority":3,"dependsOn":["0130"],"blockedBy":["0130"]}
]}
```

(`{}` when the workspace has no backlog.) `ready` is true when no dependency is
blocking; `blockedBy` lists not-yet-done dependency ids.

### GetTask

Full detail for one backlog task, including its markdown `body` and file `path`.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"id":"0130"}' \
  $B/ycc.v1.SessionService/GetTask
```

```json
{"task":{
  "id":"0130","title":"Document the remote Connect HTTP/JSON API",
  "status":"in_progress","priority":3,
  "specRefs":["14"],"created":"2026-07-01","updated":"2026-07-04",
  "body":"## Description\n...markdown...","ready":true,
  "path":"/home/me/code/ycc/backlog/0130-remote-api.md"
}}
```

Unknown id → `{"code":"not_found","message":"no task with id \"9999\""}`.

### GetBacklogGroom

The project's daemon-scheduled backlog grooming (spec §6.2). Read-only. Reports
whether it is on (`autoGroom`: `backlog.auto_groom` in `ycc.toml` and
`[backlog] auto_groom` in the project's `.ycc/config.toml`), the live automatic
groom session (`groomSessionId`, empty when none), the latest automatic groom
(`lastGroom`: `sessionId`, `startedUnix`, `finishedUnix` (0 while running),
`outcome`, `changed` (the churn that triggered it), `batch` (changed task ids it
reviewed first), `deferred`, and `report`, the run's clipped final report), and
`decisionsTaskId`, the standing proposed task "Backlog groom: decisions needed"
that collects the grooms' flags (empty when there is none). Progress toward the
next automatic groom: `pendingChanged`, the tasks created or changed since the
last finished groom (absent until the daemon's first check has recorded a
baseline), `churnThreshold`, the count that triggers one, and
`nextEligibleUnix`, when the 24-hour cooldown from the last start ends (0 when
none applies). A groom starts at the next session start once both hold. To
groom on demand, call `StartSession` with `mode: "pm"`, `preset: "backlog-groom"`
and no prompt.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' \
  $B/ycc.v1.SessionService/GetBacklogGroom
```

```json
{"autoGroom":true,
 "lastGroom":{"sessionId":"s_1a2b3c4d5e6f7a8b","startedUnix":"1790000000","finishedUnix":"1790000420",
  "outcome":"finished","changed":12,"batch":["0412","0415"],"report":"...Flagged for the user: 1 (task 0533)"},
 "decisionsTaskId":"0533",
 "pendingChanged":4,"churnThreshold":10,"nextEligibleUnix":"1790086400"}
```

### GetProjectDigest / MarkProjectDigestSeen

The project home's "Since you last looked" card (spec §18.5). `GetProjectDigest` lists tasks that
completed (`completed`), became blocked (`blocked`) or went into review (`inReview`) after the
baseline `since`, newest first, every open owner task (`ownerTasks`; there `changedAt` is when the
task became an open owner task, and one after `since` marks a new one), and the latest work loop
(`loop`) while it is active or if it started or finished after `since`. `changedAt` is when the
task entered its status, estimated by the daemon from the task file's mtime; a digest covers
changes up to its `asOf`, and later ones wait for the next. `changed` is false when none of that is
new, and clients then hide the card. An
empty request `since` uses the project's seen mark (`seenThrough`), or the last 24 hours before the
first mark; a client keeping a card on screen passes that card's `since` to refresh it.
`MarkProjectDigestSeen` advances the seen mark, shared by every client, normally to the digest's
`asOf`. Marks only move forward and are clamped to the daemon's clock.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"jam"}' \
  $B/ycc.v1.SessionService/GetProjectDigest
```

```json
{"since":"2026-12-09T07:10:29.313Z","asOf":"2026-12-10T07:10:29.313Z","changed":true,
 "completed":[{"id":"0003","title":"Nightly report email","status":"done","changedAt":"2026-12-10T07:10:29.163Z"}],
 "blocked":[{"id":"0004","title":"Migrate the scraper","status":"blocked","changedAt":"2026-12-10T07:10:29.191Z"}],
 "ownerTasks":[{"id":"0006","title":"Buy datacenter egress","status":"todo","changedAt":"2026-12-10T07:10:29.235Z","owner":true}],
 "loop":{"state":"finished","outcome":"no ready tasks","startedAt":"2026-12-10T05:00:00Z","finishedAt":"2026-12-10T06:40:00Z","sessionsRun":3,"completed":2}}
```

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"jam","seenThrough":"2026-12-10T07:10:29.313Z"}' \
  $B/ycc.v1.SessionService/MarkProjectDigestSeen
# {"seenThrough":"2026-12-10T07:10:29.313Z"}
```

### GetMemory

The project's agent memory — memory.md at the workspace root (spec §6.3), the
advisory operational notes agents record across sessions via the `remember`
tool. Read-only; a missing file returns empty `content` (not an error).

Alongside the raw markdown it reports the prompt cost of the active notes:
`activeBytes`/`activeNotes` against `softBudget`/`hardBudget`, whether daemon
auto-grooming is on (`autoGroom`), the live automatic groom session
(`groomSessionId`, empty when none), and the latest automatic groom
(`lastGroom`: `sessionId`, `startedUnix`, `finishedUnix` (0 while running),
`activeBefore`, `activeAfter`, `outcome`). To groom on demand, call
`StartSession` with `mode: "pm"`, `preset: "memory-groom"` and no prompt — the
daemon supplies the preset's opening prompt.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' \
  $B/ycc.v1.SessionService/GetMemory
```

```json
{"content":"# Project memory\n\n## Lessons learned\n- 2026-07-01: ...","path":"/home/me/code/ycc/memory.md",
 "activeBytes":20480,"activeNotes":120,"softBudget":16384,"hardBudget":32768,"autoGroom":true,
 "groomSessionId":"s_1a2b3c4d5e6f7a8b",
 "lastGroom":{"sessionId":"s_1a2b3c4d5e6f7a8b","startedUnix":"1790000000","activeBefore":5120}}
```

### GetUsage

Priced token-usage breakdown, grouped and filtered. `groupBy` is any of
`task` | `model` | `session` | `agent` | `day` (default `task`); `since`/`until` are
`YYYY-MM-DD` inclusive. Optional `task` restricts entries to one exact backlog task
id before grouping; an empty value applies no task filter.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"groupBy":["task"]}' \
  $B/ycc.v1.SessionService/GetUsage
```

```json
{"rows":[{"priceStatus":"unpriced"}],"total":{"priceStatus":"unpriced"},"workspace":"/home/me/work"}
```

With real usage, each row carries int64 token counts (as JSON strings) and a `cost`
double; `priceStatus` is `priced` | `unpriced` | `partial`:

```json
{"rows":[
  {"task":"0130","model":"claude","input":"12000","output":"3400","total":"15400","cost":0.081,"priceStatus":"priced"}
],"total":{"input":"12000","output":"3400","total":"15400","cost":0.081,"priceStatus":"priced"},
 "workspace":"/home/me/work"}
```

### GetBudget

Return the configured spend-guard caps (spec §20.6). Session caps are enforced
daemon-side at safe checkpoints; the loop caps let a client that drives a work loop
itself enforce the per-loop-run cap. Every field is `0` when unset (unlimited);
`sessionCost`/`loopCost` are US dollars, `sessionTokens`/`loopTokens` count total
tokens. Empty request.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' \
  $B/ycc.v1.SessionService/GetBudget
```

```json
{"sessionCost":5,"sessionTokens":"2000000","loopCost":20,"loopTokens":"8000000"}
```

An unconfigured `[budget]` returns `{}` (all fields zero / unlimited).

---

### Notify

Route a client-originated push notification through the daemon-side notifier
(spec §14): the webhook and APNs devices, whichever are configured. Daemon-owned
work loops emit their completion **digest** automatically; this RPC remains
available for other client-originated notifications through the same best-effort
channel used for `question`/`idle`/`error`/`blocked` events. `kind` must be one of
`question`, `idle`, `error`, `digest`, `blocked`, `attention`, `merged`, `alert`;
`line` is a short human summary; `project` and `sessionId` are context.
`delivered` is `false` when the daemon has no notifier configured, that kind is
muted via `notify.events`, or the project is listed in `notify.mute_projects`.
Delivery is async and never blocks.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"kind":"digest","line":"work loop finished: 3 completed, 1 blocked","project":"myrepo"}' \
  $B/ycc.v1.SessionService/Notify
```

```json
{"delivered":true}
```

An unknown `kind` is `invalid_argument`.

### RegisterPushDevice / ListPushDevices / RemovePushDevice

The iOS app registers its APNs device token with every daemon it connects to.
`id` is the app install's stable id (a known id gets the new token; a token
already held by another id moves to it), `token` the hex device token,
`environment` `production` or `development` (sandbox: Xcode-signed builds),
`name` the device name, and `server` the app's name for this daemon, which
pushed links carry as `?server=` so a tap opens that connection. A malformed
token or environment is `invalid_argument`; a daemon without a device registry
is `failed_precondition`. Tokens are stored owner-only in the state directory
(`push-devices.json`) and never returned. APNs answering 410 `Unregistered`,
`BadDeviceToken` or `DeviceTokenNotForTopic` drops the device.

```
curl -sS -H "$AUTH" -H "$JSON" \
  -d '{"id":"6F1C…","token":"80f1…","environment":"production","name":"iPhone","server":"home"}' \
  $B/ycc.v1.SessionService/RegisterPushDevice
```

```json
{"device":{"id":"6F1C…","name":"iPhone","environment":"production","server":"home","registeredAt":"2026-12-10T09:00:00Z"},"apnsConfigured":true}
```

`ListPushDevices` (`{}`) returns `devices` and `apnsConfigured`;
`RemovePushDevice` (`{"id":"6F1C…"}`) returns `removed`.

APNs is configured in the daemon's ycc.toml. `key_env` names the .p8 signing
key, resolved like a model `key_env` (environment, then the secrets store);
`ycc token set` reads one line, so flatten the key first. `topic` defaults to
the app's bundle id `dev.ycc.Ycc`.

```toml
[notify.apns]
key_id = "ABC123DEFG"
team_id = "TEAM123456"
key_env = "YCC_APNS_KEY"   # tr -d '\n' < AuthKey_ABC123DEFG.p8 | ycc token set YCC_APNS_KEY
```

Each push is an `alert` with `aps.alert` title and body, `thread-id` set to the
project, a `url` field holding the `ycc://` link, and no credentials. `question`,
`error`, `blocked` and `attention` are `time-sensitive`; other session kinds are
`active`; all play the default sound. A push APNs cannot deliver at once is kept
for 24 hours.

### Alertmanager intake

`POST /hooks/alertmanager[?project=<name>]` accepts a Prometheus Alertmanager
webhook (payload version 4) and pushes one `alert`-kind notification per group
through every sink. It is plain HTTP, not Connect, and has its own bearer token,
so Alertmanager never holds the daemon token:

```toml
[notify.alertmanager]
token_env = "YCC_ALERT_TOKEN"   # resolved like key_env
project = "wheeler"             # used when the request names none
```

Without `project` in the request or config, the daemon's sole project is used;
an unknown project is a 400. The title is the alert name with a count
(`DiskFull (2 firing)`, `DiskFull resolved`); the body is the distinct
`summary` annotations plus the first `description`. A firing group whose
highest `severity` label is `page`, `critical`, `crit`, `emergency` or `error`
is time-sensitive with sound; `warning`/`warn` is passive and silent; other
severities are active and silent; a resolved group is a passive follow-up. Taps
open `ycc://project/<name>`. The reply is `{"delivered":true}` or `false` when
nothing is configured or the kind or project is muted.

To point Alertmanager at it, store a random token for the daemon and write the
same value to a file Alertmanager can read:

```
openssl rand -hex 32 > /etc/alertmanager/ycc-token
ycc token set YCC_ALERT_TOKEN < /etc/alertmanager/ycc-token
```

```yaml
receivers:
  - name: ycc
    webhook_configs:
      - url: http://<daemon-host>:<port>/hooks/alertmanager?project=wheeler
        send_resolved: true
        http_config:
          authorization:
            credentials_file: /etc/alertmanager/ycc-token
```

Restart the daemon after changing `[notify]`.

### GetHealth

Latest result of each periodic dependency check (spec §14.2). Without `refresh` the
call makes no provider requests; `refresh: true` re-runs every check first (up to
~45 s). `status` is `pending`, `ok`, `warn`, `fail`, or `off`; clients alert on
`warn`/`fail`. A one-shot in-process daemon runs no checks and returns `{}`.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{}' $B/ycc.v1.SessionService/GetHealth
```

```json
{"checks":[
  {"id":"model:opus","label":"Model opus","status":"ok","detail":"Responded in 2.8s.","checkedAt":"2026-10-29T19:10:00Z"},
  {"id":"exa","label":"Web search (Exa)","status":"ok","detail":"Exa API responded.","checkedAt":"2026-10-29T19:10:00Z"},
  {"id":"disk:/","label":"Disk space (/)","status":"fail","detail":"6.1 GB free.","remedy":"Free space now: sessions, worktrees, and builds fail when the disk fills.","checkedAt":"2026-10-29T19:14:00Z"}
]}
```

### RecordUiEvents / GetUiAnalytics

Private client usage analytics (`docs/design/usage-analytics.md`). Clients batch
UI events — `visit`, `view` (with dwell `durationMs` and `attrs.from`), `action`
(with `via` and the `view` it happened on), `error` (with `attrs.code`) — and
send them best-effort; never surface a failure to the user. Names, views, `via`,
and attribute keys/values must match `[A-Za-z0-9_.:/-]` (no spaces) and carry no
user content; failing events are dropped and counted, and only a malformed
`client` rejects the batch (`invalid_argument`). A non-empty `catalog` replaces
the client's list of recordable views/actions used for "never used" reporting.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"client":"web","clientVersion":"1a2b3c","visitId":"k3j2",
  "events":[{"timeMs":"1791437804000","kind":"view","name":"session","durationMs":"4200","attrs":{"from":"home"}},
            {"timeMs":"1791437805000","kind":"action","name":"session.interrupt","view":"session","via":"shortcut"}],
  "catalog":[{"kind":"action","name":"session.interrupt","shortcut":"Esc"}]}' \
  $B/ycc.v1.SessionService/RecordUiEvents
```

```json
{"accepted":2,"stored":true}
```

`stored` is `false` on a one-shot in-process daemon, which discards events.
`GetUiAnalytics` (`{"days":30,"client":"ios"}`, both optional) returns the
summary `ycc analytics` renders: per-client visits, rows per
view/action/error/nav (`breakdown` keyed by previous view, `via`, or error code;
`contexts` keyed by view), open/submit/cancel flows, and catalog gaps.

#### Notification click-through (deep links)

Every session-scoped notification the daemon sends — `question`, `idle`,
`error`, `blocked`, whether fired automatically daemon-side or routed via this
RPC — links to `ycc://session/<sessionId>`: an ntfy **`Click` header** on the
webhook and the `url` field of an APNs push (with `?server=` added). A tap
lands directly on the session that needs attention. Alert-intake
notifications link to `ycc://project/<name>`. A `digest` gets a `Click` only when it is sent with a session id. The
daemon-owned work loop currently sends its digest with an empty session id, so
work-loop digest notifications have no `Click` header.

The `ycc://` scheme (registered by the iOS client) is:

| URL | Opens |
|-----|-------|
| `ycc://session/<id>` | the session view for `<id>` (resolving its project) |
| `ycc://session/<id>?server=<name>` | as above, first switching to the saved server profile named `<name>` |
| `ycc://project/<name>` | the session list filtered to project `<name>` (`?server=<name>` switches first, as above) |

An unknown/stale id (or unregistered project/server) lands gracefully on the
session list with an alert rather than a dead view.

---

### StartWorkLoop / ResizeWorkLoop / StopWorkLoop / GetWorkLoop

Drive the daemon-side unattended **work loop** (spec §9, §20.6; task 0179). The
loop starts fresh unattended `work` sessions up to its worker target, re-reading
the live backlog before each pick. A session that neither commits nor changes the
backlog puts its slot into no-progress backoff (2m, 5m, 15m, 30m, then hourly).
When all slots have exhausted 12h of patience, the loop finishes as stalled. Session and per-loop
budget caps remain daemon-enforced; every session rolls up into an incremental/final digest
with bounded continuation evidence.
Because it lives in the daemon, a loop **survives client disconnects**: any client
can start it, poll `GetWorkLoop`, `Subscribe` to `currentSessionId`, resize it, or stop
it gracefully. These RPCs take a `project` (empty is accepted only when the daemon
has exactly one project) and return a `WorkLoopInfo`.

- **`StartWorkLoop`** starts a loop. `failed_precondition` when one is already
  `running`/`stopping` for that workspace; `invalid_argument` for an unknown
  project.
- **`ResizeWorkLoop`** sets `parallel` (1..16) on a running or waiting loop. For
  example, `{"project":"myrepo","parallel":2}` targets two workers. Increasing the
  target admits more sessions under the normal claim and budget gates. Decreasing
  it leaves existing sessions alone; no new ones start until room opens under
  the new target. Clients displaying a particular loop send its `loopId` to avoid
  changing a replacement loop from a stale screen. Returns `invalid_argument`
  for an invalid target or unknown project, or `failed_precondition` for a
  mismatched ID or when no resizable loop exists.
- **`StopWorkLoop`** requests a *graceful* stop: the current session finishes and
  no next session is picked. A missing loop returns an empty response (no error).
- **`GetWorkLoop`** returns the current snapshot so a reconnecting client can
  observe state and Subscribe. Real-time loop-lifecycle streaming is deferred;
  polling `GetWorkLoop` plus `Subscribe(currentSessionId)` covers observation.
- **`GetWorkLoopPreflight`** reports what a loop started now would route around:
  `uncommittedInReview` (`WorkLoopDigestTask[]`, `reason` naming each task's
  uncommitted files) and `uncommittedPaths` (distinct files). A task is listed
  when its own backlog file is uncommitted or a session that focused it claims
  an uncommitted file. Clients show it in the start confirmation; a daemon
  without the RPC answers `unimplemented`, which clients treat as nothing to warn about.

The completion digest is pushed via the notifier (`digest` kind) when the loop
finishes with at least one session run — no client `Notify` call needed.

```
curl -sS -H "$AUTH" -H "$JSON" -d '{"project":"myrepo"}' \
  $B/ycc.v1.SessionService/StartWorkLoop
```

`WorkLoopInfo` shape:

| field | type | notes |
|-------|------|-------|
| `loopId` | string | stable id (`loop_<8-hex>`) |
| `project` | string | human project label |
| `state` | string | `running` \| `waiting` \| `stopping` \| `finished` |
| `parallel` | int32 | worker target; lowering it can temporarily leave more sessions working than the target |
| `currentSessionId` | string | most recently started session still working (Subscribe target); empty between sessions |
| `outcome` | string | human outcome line once finished |
| `startedAt` | string | RFC3339 |
| `sessionsRun` | int32 | number of sessions the loop drove |
| `sessions` | `WorkLoopSession[]` | bounded per-attempt records; see below |
| `completed` / `blocked` / `inReview` / `unfinished` / `created` | `WorkLoopDigestTask[]` | digest tasks classified against the backlog baseline at loop start |
| `totalTokens` | int64 (JSON string) | cumulative tokens across the run, including unpriced models |
| `totalCost` | double | cumulative priced cost (unpriced models add none) |
| `costStatus` | string | `priced` \| `unpriced` \| `partial` |
| `sessionTokenLimit` / `loopTokenLimit` | int64 (JSON string) | envelope captured at start; `0` means intentionally unbounded |
| `sessionCostLimit` / `loopCostLimit` | double | priced-cost envelope captured at start; `0` means intentionally unbounded |
| `sessionTimeLimitSecs` / `loopTimeLimitSecs` | int64 (JSON string) | currently `0`, explicitly unbounded |
| `costLimitsPricedOnly` | bool | cost caps/totals exclude usage without configured pricing |
| `resourceEnvelopeCaptured` | bool | false only when reading a pre-envelope persisted snapshot |
| `uncommittedInReview` / `uncommittedPaths` | `WorkLoopDigestTask[]` / int32 | the `GetWorkLoopPreflight` result captured at start |

`WorkLoopSession`: `sessionId`, `focus`, per-focus `attempt`, bounded `evidence`,
structured `errorKind` / `errorMessage` / `errorRetryable`, `tokens`, `cost`,
`priceStatus`, and `durationSecs`. When a failed session has no `session_idle`
report, `evidence` contains a bounded failure report synthesized from `session_error`.

`WorkLoopDigestTask`: `id`, `title`, `status`, `sha` (commit recorded for the
task), `verdictTally` (e.g. `approve×2 reject×1`), `tokens`, `cost`, `priceStatus`,
`reason` (blocked reason from the task work log for blocked tasks; uncommitted files
for `uncommittedInReview` rows), `attempts`,
`latestEvidence`, `remainingCriteria`, and `nextStep`.

---

## Event model

For client authors: the daemon's UI is a **projection of the event log**. Render
state by folding the event stream; a reconnect + replay-from-seq reproduces exactly
the same state. See spec §5.2 for the authoritative model.

### Event shape

Each `Event` (proto/protojson) carries:

| field | type | notes |
|-------|------|-------|
| `seq` | int64 (JSON string) | monotonic per session; `0` for transient events |
| `ts` | string | RFC3339 timestamp |
| `actor` | string | `coordinator` \| `implementer` \| `reviewer:<model>` \| `user` \| `system` |
| `type` | string | event kind (table below) |
| `dataJson` | string | embedded JSON string; type-specific payload — **parse it separately** |
| `transient` | bool | broadcast-only, never persisted (omitted when false) |

Common `type` values (initial set; full table in spec §5.2):

`session_started`, `model_turn`, `thinking`, `tool_call` / `tool_result`,
`subagent_spawned` / `subagent_finished`, `question_asked` / `question_answered`,
`pause_requested` / `pause_cancelled`, `interrupted` / `resumed`, `user_input` / `user_input_delivered`, `plan_proposed`,
`review_submitted`, `decision_made`, `doc_updated`, `commit_made`,
`plan_only_changed` / `plan_only_delivered` (see [`SetPlanOnly`](#setplanonly)),
`coordination_notice` (actor `system`, `{text, notices?:[{path, session}], board?:[{id, change}]}`:
another session's write to a file this session claims, or a project notice board digest, delivered
at a checkpoint; spec §7.3), `notice_posted` / `notice_cleared` (this session posted or cleared a
board notice: `{id, text, subject?, expires_at}` / `{id, reason}`), `claim_released` (the
coordinator released its claims on files it did not write: `{paths, held, reason}`; spec §7.3),
`lease_acquired` / `lease_released` (this session took, renewed or gave up an exclusive lease:
`{name, reason, expires_at, job?, renewed?}` / `{name, why}`; spec §7.3),
`context_view_changed`, `session_idle` / `session_error`, `session_stopped` /
`session_reopened`, `log`, and the transient `turn_delta`.

`context_view_changed` durably selects the exact coordinator summary replay must use;
it does not delete prior events. Its summary is labeled evidence, not new authority.

A `session_error` payload carries `msg` plus the daemon's failure classification:
`kind`, `status` (HTTP status when known), and `retryable` (bool). A retryable
error (rate-limit/server/network, exhausted automatic retries) can be re-attempted
with [`Resume`](#interrupt--resume); a non-retryable one (auth, invalid request,
context-length) cannot. Absence of the flag should be treated as retryable. An optional
`action` is recovery guidance; `switch_model` means bounded context rollover was already
used or could not safely preserve authority, so another rollover must not be offered.

### Replay-from-seq reconnection

1. On first `Subscribe`, use `fromSeq: 0` and fold every replayed event into your UI
   state, tracking the highest **persisted** `seq` you have seen.
2. On reconnect (dropped stream, app resumed), `Subscribe` again with
   `fromSeq: <last-persisted-seq>`. The server replays only `seq > fromSeq`, then
   tails live — no gap, no duplication.

Interactive clients should retry dropped subscriptions with bounded backoff,
requesting replay from the sequence before their last applied durable event so an
idle stream can confirm reconnection by replaying that event; the duplicate is
ignored. Authentication and missing-session errors need user action rather than
retries; transient actor tails are discarded on disconnect, while the draft and
transcript remain available.

### Transient events (must be tolerated)

Some events are ephemeral UI hints, not durable facts. A transient event:

- is marked **`transient: true`** and carries **`seq: 0`** (never assigned a
  sequence number);
- is **broadcast to live subscribers only** — never written to `events.jsonl`, never
  in transcripts or late replays;
- is **best-effort and lossy under backpressure** — a slow client may drop some;
- **must never advance your resume cursor** (it has no seq) — always resume from the
  last persisted seq.

Clients **must** tolerate seq-less events safely.

The motivating case is **`turn_delta`**: it streams a model's in-progress turn text
to live clients while the durable `model_turn` (written on turn completion) remains
the source of truth. Its payload is a **snapshot**, not an increment:
`{"text": <full-accumulated-text-so-far>}`. Keep a live tail row keyed by event
`actor` and replace that actor's latest snapshot each time; multiple subagents may
stream concurrently. A turn's tail is cleared by a same-actor terminating delta
`{"text":"","done":true}` (on success **or** error) and, redundantly, by the arrival
of that actor's persisted `model_turn`.

### The rule

> The UI is a projection of the log. Render state by folding events; a reconnect
> plus replay-from-seq reproduces the same state.

---

## Verification

The examples here were copy-paste-verified against a real daemon on loopback with a
token (`YCC_TOKEN=testtok ycc daemon --addr 127.0.0.1:8790 --workspace <tmp>`),
seeded with a persisted session (`events.jsonl` + `ResumeSession`). The
`ListSessions` / `GetSessionTranscript` / `ResumeSession` unary responses and the
`Subscribe` `connect+json` enveloped stream (data frames flag `0x00`, end-of-stream
frame flag `0x02` payload `{}`) shown above are actual daemon output, as is the 401
auth rejection. The automated end-to-end coverage lives in
`internal/server/remote_e2e_test.go`; the manual tailnet runbook is
[`plans/remote-access-smoke.md`](../plans/remote-access-smoke.md).
