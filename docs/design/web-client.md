# Design: desktop web client

> Status: accepted; implementation phased through the backlog.

## Context

The daemon's Connect API already carries everything the iOS app does. A laptop user should be
able to drive ycc from a desktop browser with the same reach as that client; the terminal UI that
once filled this role has been retired. The first embedded web client was a deliberately narrow, phone-sized, dependency-free page
that watched and steered existing sessions through 11 of the service's RPCs. The native iOS app now
covers the phone, so the web client is redesigned as a desktop-first client targeting full
iOS parity.

## Decisions

### Desktop-first layout

The client targets laptop and desktop viewports (about 1024px wide and up). It does not maintain a
phone layout; narrow windows remain usable but are not a design target. The shell has three
regions:

- a sidebar with the project scope chips, the session inbox (meaningful state, needs-answer,
  follow-up and unread markers), and one row of icon links (labels as tooltips) to Backlog, Work
  loop, Workstreams, Watches, Usage, Files, History, Memory/Plans, and Settings, so the inbox keeps the
  height. The scope chips are the iOS home's: All plus every project, most recently active first,
  wrapping to rows (the narrow sidebar does not scroll sideways) and scrolling past four. A chip
  shows one live square per session with work in flight, hollow while the session only waits on
  its own background jobs, and one count for the loudest of waiting questions and unread sessions.
  The selected chip is inverted; clicking it again switches the sidebar list to Active and back,
  and the chip takes the live colour meanwhile. A project scope follows navigation: arriving at a
  page of another registered project (`/p/<project>/…`, a session included) selects that
  project's chip, while All stays selected and choosing a chip leaves an open session open.
  While workstreams are in flight, a labelled one-line Workstreams status sits under the
  work-loop lines, and workstream sessions carry a branch mark linking to them. While the scoped
  project's session coordination is on, a Live sessions line below them counts live sessions and
  active notices and opens `/p/<project>/live`: live sessions with intent, held task and claimed
  paths, and the notice board, where the user posts and clears notices. Active notices sit folded
  above a pending question's answer panel (the summary counts them), and `coordination_notice` rows
  (overlap notices and board digests) render as their own folded kind with session ids linked.
  Backlog rows, cards and task detail badge a task a live session holds (`held_by` on `ListBacklog`
  and `GetTask`, whatever session coordination is set to), naming the holder (a work-loop session
  by its short id) and linking to it; a held task reads as held, not actionable, and "Actionable
  only" leaves it out.
  Watch runs stay
  out of the inbox unless they ask a question or are flagged; they are listed on their watch. A run
  the user answered or messaged is theirs: inbox, Manual filter and unread marks. History
  pages a branch's commits (branch picker, including workstream branches) with session and task
  badges, and opens a commit's diff in the inspector;
- a main pane showing the selected surface, typically a session transcript with its composer. A
  project's page (`/p/<project>`) opens with the "Since you last looked" card (spec §18.5) above
  its sessions when anything changed: task links grouped as completed, blocked, in review and new
  for you, plus the work loop's line. The page fetches the digest once per visit and advances the
  shared seen mark once the card shows in a visible tab; the card stays until dismissed or the page
  is left;
- a closable, resizable inspector pane for contextual detail: task detail, commit or working-tree
  diffs, file contents, and expanded tool or reasoning rows, so detail opens beside the transcript
  instead of replacing it. Its width adapts to preserve a readable conversation at laptop widths;
  automatic narrowing does not overwrite the user's saved desktop width.

Routes are real URL paths (for example `/p/<project>/s/<session>`, `/p/<project>/backlog/<id>`) so
browser history, reload, multiple tabs, and bookmarks work. Desktop affordances are first-class:
a command palette, keyboard shortcuts listed in a help overlay, drag-and-drop and clipboard-paste
image attachments, and browser notifications for questions, idle completion, and errors while the
tab is in the background.

### Visual language

The look is terminal-leaning and quiet, shared with the iOS client: neutral near-black or
off-white grounds, 1px rules instead of card shadows, 2px corners, and IBM Plex Mono (bundled,
OFL) for chrome — navigation, labels, metadata, buttons, tool rows — with the system sans for
prose and titles. Status is a coloured mono word or a small square marker, not a filled pill, and
each row carries one attention signal. Lists show what a row is and when it last moved; model,
context, and turn counts belong to the session header, and raw ids appear only where they are
copied. Session rows, in the sidebar and in the main pane's session lists alike, use the iOS inbox
layout so a column of them scans: a leading gutter for the one attention mark (needs-answer bell,
else the unread mark, a small accent square), a quiet mono line with project and task ids and tags
(loop, watch, fork, and on the page a mode other than the default chat) and the age right-aligned
(replaced by the state while running, paused, or in error), then a two-line title, bold when
unread. Section headings are lowercase mono labels with the section's mark in the gutter. Tokens
live at the top of `src/styles.css` (palette, a seven-step type scale, radii); the iOS `Theme`
mirrors the palette.

Each colour has one role, on both clients:

| Token (web / iOS) | Role |
| --- | --- |
| `--accent`, `--accent-strong` / AccentColor, `accentFill` | Actions, the current location, links, search hits. Never a state. |
| `--ok`, `--live-glow` / `live`, `liveGlow` | Running work and success; the LED glow on running sessions. |
| `--fg-muted` / `.secondary` | Finished work (done, merged, finished loops). |
| `--warn` / `attention` | Only what needs the user: questions, follow-ups, proposals, warnings. |
| `--error` / `danger` | Errors and stuck (blocked) work. |
| `--info` / `info` | In review, queued, blocked-by-dependencies, and secondary categories. |
| `--selected` | Selected rows and cards: a neutral step above hover, never tinted. |
| `--user-bubble` / `userBubble` | The fill of the user's own turns in the transcript. |

Neutrals carry no hue cast. Two-way categories (model turns vs tool calls) use info and accent.

### Source, toolchain, and embedding

Source lives in `clients/web/` as a TypeScript React application built with Vite, with Node pinned
via `.nvmrc`. The Connect client is generated from `proto/ycc/v1/ycc.proto` by a local
`protoc-gen-es` plugin (`buf.gen.web.yaml`) into `clients/web/src/gen/`, and the generated code is
committed. A proto change therefore regenerates and commits the Go, Swift, and web outputs
together.

The production bundle is built into `internal/web/dist/` and committed, so `go build` and
`go test` still need no Node, npm, or network access; Node is needed only to change the web
client. The build writes a manifest containing a content hash of its inputs (sources, lockfile,
build configuration). A Go test recomputes that hash and fails when the committed bundle is stale
relative to its sources.

The daemon serves the bundle at `/` when `--web` is enabled, as before. Unknown non-asset paths fall
back to `index.html` for client-side routing; the Connect service keeps its own path prefix.
Fingerprinted assets are served as immutable and `index.html` is not cached, so a daemon upgrade
takes effect on reload.

### Data access

Every call goes through the generated typed client over the Connect protocol; no hand-written
wire framing or REST facade exists. Session transcripts use the daemon's indexed presentation APIs
(`GetSessionView`, `GetSessionViewPage`, `GetSessionViewDetail`, `SubscribeSessionView`), as the iOS
app does. This keeps long sessions bounded: the client loads the latest rows, pages earlier rows
on demand, fetches full row detail explicitly, and resubscribes from `indexed_through_seq` after a
disconnect. Transient updates such as live turn text replace a live tail and never move the
resume cursor.

Unary reads are cached per query, refreshed on window focus, and invalidated by the mutations and
session events that change them. Mutations replace local state with the daemon's canonical response
rather than trusting optimistic edits. `UpdateTask` carries no revision, so the task editor sends
only the fields the user changed and re-reads the task just before saving: a field that also
changed on the daemon since editing began refuses the save (offering overwrite or discard), while
non-overlapping changes merge. Open drafts are kept per task for the life of the tab. Unread state
uses the daemon's shared per-session read marks (spec §18.6), so it agrees with iOS and survives a
change of browser or origin. Browser storage keeps only an optimistic copy that is re-pushed until
the daemon reflects it.

The default session inbox matches the iOS Recent list: every session except watch runs the user
has not answered or messaged, with
work-loop and other automatic sessions tagged rather than hidden. Only user-launched conversations,
automatic sessions a human subsequently engaged with, and manually flagged follow-ups are personal:
routine automatic memory grooming and work-loop sessions carry no personal unread markers, inbox
counts, Unread-filter membership, or per-session completion/error notifications. Questions waiting
for a human answer surface through list filters and search, except when the session is outside
the Manual filter. Above the inbox, the sidebar shows ambient status for
each live work loop, and for each loop that finished within the last day until dismissed: its
state, the task and session it is working on now, the tasks it completed (most recently worked
first), and its blocked and in-review counts. This status carries no unread marks or
notifications. The sidebar and keyboard next/previous navigation share
the same filter. The sidebar's Manual filter lists user-launched chats and work sessions in
which the user sent a follow-up message. Starting or flagging a work session, or answering an
agent's question, does not by itself qualify it. The main list provides visible search and
Inbox, Unread, Needs answer, Follow-up, Active, and All history filters; Active also lists
running automatic sessions, watch runs marked "watch". Live and flagged rows pass the aggregate
paging frontier as the daemon's pinned rows do, so
Active and the project badges see every live session. Its search matches
titles, projects, ids and tasks of loaded rows only, and paging remains available. Default palette
suggestions use the inbox; explicit palette search can reach all loaded history. Work-loop outcome
notifications remain separate from routine per-session notifications.

Message search reaches the rest of a project's history through `SearchSessions` (spec §18.6). The
list's search field and plain or `@` palette queries of two or more characters send a debounced
request for the current project: the list's scope, otherwise the last viewed project, otherwise the
sole registered one. The list shows up to 30 hits in a "Messages in <project>" section above the
loaded title matches, and the palette shows up to 8 after its five best fuzzy matches. Each hit
shows the session title, who wrote the message (you, the agent, a question or an answer), the
snippet with matched terms highlighted, and its age; the list also shows the session's
matching-message count. While the response reports `indexing`, both surfaces say that the history
is still being indexed (with indexed/total session counts) and re-query every two seconds until
it completes. Selecting a hit opens `/…/s/<id>?row=<row id>`. The session view pages earlier
history in until that row is loaded, says so while it pages, scrolls the row into the upper third,
unfolds it if needed and marks it with a brief accent fill. A row no longer in the session raises
an informational toast. Each navigation jumps again, even to the same URL.

Classification uses durable origin and human participation from session summaries, never title,
mode, or preset heuristics. Unknown legacy origins remain visible; current-loop membership is
positive evidence of automatic work. Hiding an automatic session changes presentation, not its
history or read mark. A manually launched grooming preset is still a personal conversation.
User-facing state describes work or attention, not whether a session happens to be in daemon memory;
the technical `live` flag is not a UI badge.

The daemon has no global change stream, so browser notifications are derived from the session-list
poll (`ListSessionHistory` per project) and the open session's stream. While notifications are on,
the list is polled every 15 seconds, also in a hidden tab (browsers may throttle long-hidden tabs to
about once a minute). A new question, a finished turn, or an error is notified only when the user is
away from that session, and at most once across tabs and reloads through a ledger in browser
storage. Permission is requested only from a user gesture; on an insecure origin (plain http on a
non-loopback address) the client explains why notifications are unavailable.

### To revisit

Accepted 2026-12-07 as a trial on the web client; the daemon contract is in spec §18.6.

Unread clears when a session is opened, which is when the user starts owing it a decision, and the
follow-up flag has to be set by hand at that moment. "To revisit" keeps a conversation listed
until the user settles it. Opening a session marks it seen, never settled.

A session is to revisit when all of these hold:

- it is the user's own by the Manual filter's rule: a user-launched chat, a work session in which
  the user sent a follow-up message, or a watch run the user answered or messaged;
- its coordinator's latest turn has ended, by a reply or an error, and the session is not
  running, paused, or idle on its own background jobs;
- no question is pending (a pending question lists under "Needs answer" instead);
- that turn ended after the session's done mark.

The state does not depend on the session being in daemon memory. It ends when the user sends a
message, since the session then runs, and returns when that turn ends. It also ends when the user
marks the row Done. Done records the turn the client was showing, so a Done sent from a stale
list does not settle a later reply, and it also marks the session read. Undo restores the
previous mark. Nothing expires and there is no cap; there is no bulk Done.

The daemon derives the state so that every client agrees. Session summaries carry it with the
time the turn ended and a one-line preview of the reply, and the first history page pins
to-revisit rows the way it pins live and flagged ones, so an old row cannot fall off the list.
Done marks are daemon-held per session, beside the read marks, and begin with a baseline when
the feature is first used: turns that ended before it are not listed.

The sidebar inbox and the main session list show a "To revisit" section below "Needs answer" and
above "Follow up", in every scope, oldest reply first. Like needs-answer rows, to-revisit rows
stay listed under every filter and search. A row appears in the first section it qualifies for.
Rows show the project, how long ago the agent replied, and the preview; unread styling is
unchanged, so a row the user has opened reads as seen. Done is on the row (a button, and
Alt+Shift+D on a focused row or for the open session) and beside the session's latest reply, and raises a toast with
Undo. The section heading carries the count; chip counts, unread marks, follow-up flags, and
notifications are unchanged.

Backlog tasks do not join this list: in review is a stage, not a request to the user. Snoozing
with a note and a feed of routine completions are left until the trial has been reviewed. The iOS
client lists to-revisit rows, with Done and Undo, in its "Needs you" queue
(docs/design/ios-client.md).

### Session input and pictures

Starting, re-opening, and steering sessions use the same RPCs as the other clients: `StartSession`
(project, mode, opening-prompt preset, optional per-session coordinator model and thinking level,
prompt, pictures),
`ResumeSession` (the read-only history paints first, then the view goes live from its cursor), and
`SendInput`. Starting from the daemon-wide inbox asks which project, offering the last viewed
one first. Per-session reasoning and role models are changed with `SetThinking` and
`SetRoleConfig` scoped to the session, which leave the saved defaults unchanged; per-session usage is
`GetUsage` grouped by session and model, filtered to that session.

Every model picker has a thinking picker beside it: new session (sent as `coordinator_thinking`
with `StartSession` or `SpawnWorkstream`), each role in the session panel, the Settings role rows,
review-tier reviewer slots, and the watch editor. Each offers only the selected model's
`ModelInfo.thinking_levels` (a reviewers picker offers any reviewer model's), keeps a current level
outside that list visible rather than rewriting it, and, where the RPC allows, offers the model's
default as a blank choice. Changing the model moves a picked level with the daemon's clamp rule
(spec §7.4). The model editor edits the `thinking_levels` override; with it off, the backend's
default list applies.

New session is a project and a prompt, starting chat (`ListModes.defaultMode`). A row of compact
chips sits directly above the prompt: the project (a native select that also offers **Add
project…**), the **Workstream** and **Plan only** toggles, the coordinator model and its thinking
level side by side, and a trailing more-options chip. That chip opens a panel above the row with the
mode choice and subagent models, names whatever there is away from its default (a mode other than
chat, a subagent restriction), and the panel opens by itself when a kept draft or applied preset is
in another mode. The only suggestion is the onboarding preset,
for a project that needs onboarding. Presets otherwise appear where they apply, by their `placement`:
the project page offers onboarding (**Re-onboard** once the project is onboarded) and **Check docs
against code**; the backlog page's **⋯** menu offers backlog grooming and re-onboarding; the Memory
page grooms memory. These actions start the preset at once with its own opening prompt and open the
session. Starting from a backlog task starts work.

New session's **Workstream** toggle (off for every new draft) sends the same mode, model, preset,
prompt, and pictures through `SpawnWorkstream` instead of `StartSession`, with an optional backlog
task and base ref (fields shown above the chips while it is on), then opens the workstream's
session. A chat (in the project's tree) can also start with **Plan only** on; that toggle is offered
only then. In an open chat, the composer's
**Plan only** toggle calls `SetPlanOnly` (re-opening a persisted session first, as a send does) and
shows the requested value until the durable state confirms it; while it is on, the composer is
outlined in the accent and the header shows a **plan only** marker. The palette offers the same
toggle, and the transcript shows each change as a lifecycle line.
In the session composer and the new-session prompt, typing `#` and digits opens a popover of the
project's backlog tasks whose id starts with them (id, title, status; an exact id first, then newest).
Arrow keys move, Enter or Tab inserts the zero-padded `#0613`, Escape dismisses, and a click also
inserts. In conversation text, `#613` opens task 0613 in the inspector. A standalone `0613`
opens the same view only if that exact ID exists in the project's backlog. Links to backlog
files still open the file inspector; **Open task** there leads to task detail, with Back to the file.
An unsent new-session draft keeps its prompt, project, mode, model, preset, and picture previews in
memory for the life of the tab, across route changes but not reload or tab closure. Reopening it
through a project route (New session with a sidebar project selected, or switching that project
while on the page) moves the draft to that project and keeps the rest of it. Starting
successfully clears it; a failed start retains it. Applying a preset asks before replacing an edited
nonempty prompt. Model and review-tier editors confirm before discarding unsaved changes on Cancel,
close, or Escape and cannot close during a save. Model-role and default-tier selectors use explicit
Apply so keyboard browsing does not write intermediate choices; inline failures are announced.

Pictures are attached by file picker, clipboard paste, or drag-and-drop. The client mirrors the
daemon's attachment policy so obvious misses fail early: non-picture files and more than four
pictures are refused, a mislabeled type is corrected from the bytes, and an oversized still picture
is downscaled and re-encoded as JPEG. Everything else is left to the daemon, which stays the
authority; its validation error is shown verbatim and no session is created. Transcript pictures
are fetched with `GetSessionAttachment` into object URLs (the Content-Security-Policy allows
`blob:` images) and fall back to their logged metadata when the bytes are unavailable.

### Authentication

Static assets are public; every RPC stays behind the daemon's bearer-token middleware. The page asks
for the token, validates it with an authenticated RPC, and keeps it in browser local storage for that
origin. The token is never placed in a URL, query string, fragment, or daemon log. A 401 returns the
user to token entry. This suits a private-network personal tool; a shared or untrusted browser
profile is outside the trust model.

### Rendering safety

Model, tool, and file text is untrusted. Markdown is rendered with raw HTML disabled, links are
restricted to safe schemes, and code, diffs, and tool output render as text with syntax
highlighting applied to escaped tokens. No event payload is inserted as HTML. The file viewer
renders SVG only as an `<img>` from a `data:` URL (no script, no external loads, and an opaque
origin if opened alone); `blob:` URLs, which carry the app's origin, are built only for raster
images and PDFs (`frame-src blob:` admits the PDF frame). Markdown images that name project files
render through ReadFile under the same rules; remote images are never fetched and show as a link
with their alt text. HTML files render by default (with a source toggle) in an `<iframe sandbox>`
`srcdoc` frame: no script, forms or top navigation, an opaque origin, and a leading CSP that admits
only inline styles and `data:` images and fonts (the frame also inherits the app's policy, whose
`style-src` therefore allows `'unsafe-inline'`); in-page anchors stay in the frame and other links
open an unsandboxed new tab without an opener. Markdown files in the file viewer render raw HTML as GitHub does, through its
sanitization allowlist (unknown tags keep their text, script-like elements and comments vanish, no
`class`, `style`, `id` or event handler survives), built as React elements with `<a>` and `<img>`
under the markdown link and image rules; model and user text keeps raw HTML literal. The shared transcript
invariants in spec §18 apply: model and user turns are prominent, tool, reasoning, review, and
system detail folds, question plumbing coalesces into one exchange, and new events never move a
reader who has scrolled away from the live edge. A user turn is a right-aligned bubble on the
`--user-bubble` fill with a caption under it: its time and delivery state (Delivered, or Queued
for a steer), or for a message not yet in the log Sending, Sent, or Not sent. An idle report that
merely carries the agent's plain final reply (the daemon folds the repeated model turn into it, as
in every chat turn) renders as that agent turn; a report produced by a control tool (`finish`,
`request_integration`, `report_blocked`) keeps its distinct result card. Routine job/subagent
lifecycle notices join foldable tool/reasoning activity; failed tools/jobs and pending questions
remain prominent and search can still reveal any folded row.

### Usage analytics

`src/app/analytics.ts` records private usage events for the daemon's `RecordUiEvents`
(docs/design/usage-analytics.md): a `Recorder` buffers them and flushes every 30s, at 100 events,
and with `fetch(keepalive)` when the tab hides or the page goes away. The shell feeds the route
(`track.route`, mapped to an id-free view name by `routeView`); `Modal` (`view`/`flow` props),
the palette, and `useTrackedView` stack modal surfaces above it, pausing the view below; a hidden
tab pauses the clock, and `pagehide` ends every view. Registry actions record their id via
`invokeAction` (`via` = shortcut, palette, or click; anything after a `:` in an id is dropped);
`MenuItem.id`, `ConfirmDialog`'s `action` (`<action>.confirm`/`.cancel`), `CopyButton`'s `what`,
and a `data-track="<action id>"` attribute (one capture-phase click listener) cover other
controls; error toasts take a `{ op, err }` report and inline form errors call `track.error`.
Only fixed-vocabulary names and enum attrs are recorded, never user content.

### Reachability

The daemon binds an ordinary address chosen by the operator. Tailscale, an SSH tunnel, or another
private network provides reachability outside ycc; the daemon does not embed tsnet. Non-loopback
token enforcement applies regardless of whether web assets are enabled.

### Verification

Projection and reducer logic is unit-tested with Vitest, including the shared
`testdata/event-contract/` fixtures that YccKit also consumes. Go tests cover asset
routing, history fallback, cache headers, authentication boundaries, and bundle freshness. Manual
browser verification follows `plans/web-client-smoke.md`.

## Rejected alternatives

- Keeping the dependency-free vanilla client: full parity (backlog editing, settings, workstreams,
  usage, diffs, markdown) would grow one untyped script far beyond what can be maintained, and
  hand-rolled wire framing duplicates what the generated Connect client provides.
- Building the bundle during `go build` or `go generate`: this would make every Go build depend on
  Node and the npm registry.
- A separate SPA server: it adds deployment and version-skew failure modes.
- A REST/SSE facade: it duplicates the public API and event semantics.
- Keeping a phone layout alongside the desktop one: the iOS app covers the phone, and a dual layout
  doubles the UI work for every surface.
- Embedding tsnet: it couples ycc to one private-network implementation without changing the client
  protocol.

## Superseded design

The first web client (backlog tasks 0145, 0152, 0153) was a phone-sized, framework-free page
embedded as hand-written `index.html`/`app.js`/`app.css`. It parsed Connect streaming envelopes
itself, folded raw `Subscribe` events client-side, and covered session discovery, transcripts,
input, questions, interrupt/resume, and stop. It was replaced by the client described above once
that client reached the same session-level coverage.
