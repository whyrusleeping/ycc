# Design: native iOS client

> Status: accepted and implemented in `clients/ios/`.

## Context

The daemon already owns sessions and exposes a remote Connect API. A phone client should observe,
answer, steer, and start work without duplicating the agent loop or relying on a continuously
foregrounded app. Native iOS behavior matters for credential storage, notifications, deep links,
and long-lived navigation state.

## Decisions

### Repository and transport

The app lives in this repository so its generated protocol bindings change atomically with the Go
server. XcodeGen defines the app project and a Swift package contains headless networking, event
projection, and model logic. Generated Swift protobuf and Connect sources are committed; building
the app does not require code generation or a JavaScript toolchain.

The app calls the daemon's existing Connect service directly. It does not introduce a mobile REST
facade, proxy daemon, or replicated session store. Calls use Connect binary protobuf, avoiding an
outer JSON decode around the per-event JSON strings; subscriptions replay from the last durable
sequence. Transient events never move the cursor. Reconnection clears stale live-tail state and
reduces replayed events idempotently. Initial transcript requests opt out of opaque provider replay
blocks (`omit_provider_state`); all display events and reducer state remain available, and the daemon's
source log is unchanged.

Unary transport response decoding and history reduction run off the UI executor. Replay publishes
atomically, discarding cancelled or superseded loads. Transient initial-fetch failures retry with
backoff rather than bypassing bulk replay through an event-by-event subscription. Initial rendering
mounts only the latest 200 durable rows; **Load earlier** reveals preceding pages while retaining the
previous first row as the reading anchor. Scrolling up to that row loads the page by itself once the
finger lifts, and each loaded page prefetches the next, so long sessions page in continuously. The full projection remains available for lifecycle,
questions, tool pairing, and reconnect cursors. This bounds initial eager layout without reintroducing
lazy-stack geometry failures during streaming; explicitly loaded pages and subsequent live rows can
grow the mounted history. A one-shot successful-replay edge replaces the loading scroll container
and pins the installed transcript at the latest row with bounded layout-settling corrections.
Reconnects and paging do not recreate the container, and user scrollback cancels initial pinning.

### State and credentials

A saved profile contains the daemon base URL and non-secret presentation metadata. Bearer tokens
live in Keychain, never preferences or logs. Authentication is established by a real RPC rather
than trusting local profile state. A 401 clears the active authenticated session while retaining
the profile so the user can re-enter or replace the token.

The app treats daemon data as authoritative and keeps only client-local navigation, drafts,
and preferences, plus a local cache of read marks that is pushed to the daemon. Read marks
themselves are daemon state shared with the web client (spec §18.6). Session, backlog, usage, and
workstream state are projections of
RPC responses/events and refresh when the app returns to the foreground. The home list refreshes
with one `ListHomeSessions` request whatever the project count (falling back to per-project
`ListSessionHistory` + `GetWorkLoop` on older daemons). If it fails, the loaded rows stay with a quiet
"Couldn’t refresh · updated …" note, and passive refreshes back off (5 s doubling to a minute) while
pull-to-refresh always retries. While the list or workspace list is on screen it also reloads every
30 s, and an open session whose stream finishes, resumes, or asks while its list row says otherwise
reloads it at once, so the two-pane sidebar beside the transcript stays current. Backlog task detail has an
explicit editor for title, status, priority, dependencies, spec references, and Markdown body;
`UpdateTask` saves the whole draft and the returned canonical detail replaces the projection.
Cancellation leaves the loaded task untouched, while a failed save retains the draft for retry.

### Settings

The global model editor can discover model ids and test a model draft, but these are intentionally
separate operations. Discovery queries the provider's listing endpoint and may fall back to curated
ids; it does not prove that generation works. **Test model** sends one small, potentially billed
inference request through the daemon using the exact unsaved backend, endpoint, model id, auth,
credential reference, and reasoning controls. The key remains daemon-side, the draft is neither
saved nor installed, and progress plus success/provider failure appear inline in the editor.

Every model picker has a thinking picker beside it, limited to the levels that model supports
(`ModelInfo.thinking_levels`; a role with several reviewer models offers any of their levels). A
level already in effect stays listed even when unsupported, since saved values are not rewritten.
When the model changes, a picked level moves to the nearest supported one by the daemon's clamp
rule (spec §7.4). Pickers for a new session, a Start work run, a watch, and a review tier slot also
offer "Default" (the model's saved level, or the reviewers role level for a slot), shown with the
level when it is known. Session settings shows each role's model with its thinking level and
applies both to that session only (`SetRoleConfig` and `SetThinking` with the session id); global
Settings keeps its role and thinking defaults. The model editor edits the `thinking_levels`
override as a set of levels; turning it off sends an empty list, which restores the backend
default.

### Navigation and interaction

One workspace drawer anchors project selection and cross-project recents. Project/session routes
flow through a single router so list taps, notifications, and `ycc://` links share authentication
and project selection. Navigation is hub-and-spoke: the recents list is the hub, and a cross-link
jump between screens (session → backlog, task → session, drawer → anywhere) replaces the stack
rather than pushing, so a single Back always returns to recents. Only genuine drill-ins (recents →
session, backlog → task) push; task dependency references are lateral hops that swap the detail
screen in place, so a blocked task leads directly to each blocker without growing the stack when
dependencies cross-link. A deep link identifies a project/session but never carries credentials.

A chip bar above the list switches scope in one tap (Needs you, Recent, then pinned projects in the order they
were pinned, then the rest by recency; a project chip's long-press menu pins or unpins it, and pins
persist on the device), each project and Recent chip carrying a live square per session with work in flight and the loudest question/unread count.
A working session (running or paused) has a filled square; one idle and only waiting on its own
background jobs has a hollow one, and the drawer badges count the two apart the same way. The
closed Workspaces button mirrors the loudest question/unread dot and, under its icon, the
working and waiting-on-jobs counts beside a filled and a hollow square, with every count in its
accessibility label.
Tapping the selected chip again toggles that scope between its latest sessions and its **live**
view, which fills the chip in the live colour and marks the title: only sessions running,
paused, idle on their own background jobs, or asking a question, under a "Live" header with
questions pinned above. It lists the same sessions the squares count, running watch runs
included and marked "watch run", needs no paging since the daemon pins every live row onto the
first page, and any scope change lands back on the latest view.

Usage analytics showed the phone used mostly for brief check-ins that answer questions and flip
chips to scan projects, so the first chip, **Needs you**, gathers what waits on the user across
every project in place of the list. Its chip shows the question count in the attention colour,
then the to-revisit count.

Under "Needs answer" come sessions asking a question, newest first. They include watch runs and
a stopped or restarted session's restorable question, which answering reopens. Each row shows its
project, age, title and the question's prompt, and a batch notes how many questions follow. A
single question with options shows them as buttons that answer it in one tap. A batch, a
free-text question or a gate the queue could not read offers "Answer in the session". The queue
reads each gate with a one-row `GetSessionView`, plus the gate row's detail when the bounded state
abbreviates a long prompt or option. It reads the gate again whenever the row's `last_activity`
changes, and meanwhile keeps the earlier gate on screen with its buttons disabled. The tap sends
`AnswerQuestion` naming the ask its buttons were drawn for (`expected_question_seq`, from the
state's `pending_question_seq`), so the daemon refuses an index meant for a question since
answered elsewhere or replaced, however the new one is worded. A daemon that does not report the
seq gets "Answer in the session" instead of buttons. An answered row leaves the queue
at once (that row version only, so a newer ask loaded meanwhile stays) and the list reloads. A
failed or refused answer keeps the row, says why above the queue, and reads its gate again.

Under "To revisit" come the user's finished conversations (`to_revisit`, spec §18.6), oldest
reply first. Each row shows the reply's age and preview, with Done (also a trailing swipe) calling
`MarkSessionDone` with the row's `turn_ended_at`. That exact reply leaves the queue at once and
stays settled through reloads that raced the Done, until a refresh started after the daemon
confirmed it reloads that project; from then on the daemon's rows decide, and a newer reply lists
again. An Undo bar
then stays for eight seconds and restores the previous mark. The home refresh asks
`ListHomeSessions` for `pin_needs_you`, so replies to revisit and questions beyond a project's
first page are in the queue too; the session lists and badges leave out pins that are neither live
nor flagged. Tapping a row opens its session; opening it marks it read, not Done. The transcript
also offers Done below the reply when that session is on To revisit and the loaded rows include
the listed turn end. It settles the same turn, with the same eight-second Undo, without leaving
the conversation.

A project scope's list opens with the "Since you last looked" card (spec §18.5) when anything
changed since the last look. Tapping the card opens a project recap for that window, with new owner
tasks and reviews first, blocked and completed work, and the latest work loop's run-wide totals.
Task rows show the full title and recorded context when available. Explicit links open a task or
the work loop; closing the recap leaves the card in place. Selecting the project loads the digest; returning to the app refreshes a card on
screen from its own baseline, or looks for news when there is none. Loading never acknowledges:
the shared seen mark advances to the digest's `as_of` only while the card is on screen (home list
showing, app active), and the card stays until × dismisses it or another scope is chosen.

In the phone layout in portrait (the Duo's cover display included), the home opens on Needs you
when the queue holds anything once the first load completes. It does the same after the app
returns from ten minutes or more in the background, once a reload succeeds. A question that
arrives later never moves the user off the scope they picked. Picking any other scope leaves the
queue.

From Recent, New chat and Backlog open straight into a likely project (the one last browsed, else
the one with the latest activity, else a sole project); the composer or backlog names that project
at its top with a picker, so the guess stays visible and one tap to change. Only without such a
guess does a chooser ask first. Holding either toolbar button lists the projects in chip order.

New session starts in the daemon's default mode (chat, `ListModes` `default_mode`); the mode choice
sits behind a trailing icon-only chip and moves to the front of the chip row once another mode is
selected. The only suggestion card is the onboarding-placed preset, for a project that needs
onboarding. The other presets appear where they apply, placed by `Preset.placement` rather than
by name (spec §9): the project overflow menu has onboarding (re-onboard once onboarded) and the
docs check, the backlog's overflow menu (which also holds the sort order) has backlog grooming and
re-onboarding, and Memory keeps "Groom now". Starting from a backlog task still opens work mode.
A tap on a task's start button uses the default roles; a long press opens a sheet that picks this
session's coordinator, implementer, and reviewers with their thinking levels (seeded with the
defaults, which stay unchanged) and an optional separate workstream. The coordinator model and
thinking ride on `StartSession`/`SpawnWorkstream`; changed implementer/reviewers and their picked
levels follow at once through session-scoped `SetRoleConfig` and `SetThinking`, and if that fails
the user is told which choices were not applied.

New session's separate-workstream chip (labelled **Workstream**; off for every new composer, like
the web toggle) sends the same mode, model, thinking level, applied preset, prompt, and pictures through
`SpawnWorkstream` instead of `StartSession`, with an optional ready backlog task that stands in for
an unwritten prompt, then opens the workstream's session. Workstream sessions carry a branch mark in
the session list, and their context menu opens Workstreams. The home overflow menu reaches
Workstreams in every scope; the unscoped feed opens it across all projects with its own project
filter.

A project's overflow menu also opens **Watches** (docs/design/watches.md): each watch with its
latest status, next run or paused/expired state, and any question a run is waiting on, with
pause/resume, run now and delete. A watch's screen leads with the runs waiting on an answer, then
its controls, definition, notes, standing decisions and report timeline; runs and decisions push
their session so Back returns to the watch. A sheet like the web editor creates a watch (the
list's + or empty state, then its screen opens) or edits its definition (the watch's Edit, or a
row's context menu), with the name fixed once created. Watch runs stay out of the session lists
and drawer badges unless they ask a
question or are flagged; once the user answers or messages one it stays listed as their own
session. A running unlisted run still counts as a
live square and shows in the live view.

A project's overflow menu also opens **History** (`ListCommits`): one local branch's commits,
newest first, with subject, short sha, author, age and +/- line counts, paging in as the list
scrolls. A picker under the title switches branch, with in-flight workstream branches grouped and
marked; the checked-out branch is requested as HEAD. A row pushes the commit's diff
(`GetCommitDiff`), and a commit a ycc session recorded carries task and session badges that push
the task or the session, so Back returns to the history.

Backlog cards and rows and task detail badge a task a live session holds (`held_by` on
`ListBacklog` and `GetTask`, re-read every 20 seconds, whatever session coordination is set to),
naming the holder (a work-loop session by its short id) and opening it on tap; a held task shows
no Ready mark.

While a project's session coordination is on (spec §7.3; switched per project under Settings ›
Session coordination through `SetProjectSettings`), its overflow menu also opens **Live sessions**
(`ListProjectNotices`, re-read every 20 seconds): each live session with its activity, intent, the
tasks it holds (or held earlier) and the paths it has changed but not committed, and the active
notices with subject, poster, age and expiry. A form posts a notice (text, optional subject, 30
minutes to 24 hours), and a swipe clears one with an optional reason; turned off meanwhile, the
screen says so and points to Settings. The answer panel lists the active notices below
the options; and `coordination_notice` events (overlap notices and board digests) render as their
own folded transcript rows. Session ids in notice text link to their session through the deep-link
router, which resolves the project. Notice and intent text is untrusted peer content, shown as plain
text.

A project's session list has a message search field (`SearchSessions`, spec §18.6; the unscoped
feed has none). Two or more characters send a debounced query for that project, and the list gives
way to up to 30 hits under "messages in <project>": the session title, the message's age, the
snippet with matched terms highlighted, who wrote it, and the session's matching-message count.
While the response reports `indexing`, a note says the history is still being indexed (with
indexed/total session counts) and the query repeats every two seconds until it completes. A hit
pushes its session opened at the matching row: the transcript pages earlier history in until the
row is loaded (saying so above the composer), scrolls it to the top, and briefly tints it; follow
mode stays off as when opening at an unread reply. A row no longer in the session says so and the
transcript opens at the latest row instead.

Project files are browsable read-only through the daemon's project-confined `ListFiles`/`ReadFile`
(from the project overflow menu, or a session's menu for its own worktree). Text files render
with line numbers and a small built-in syntax highlighter, markdown, SVG and HTML render by default
with a source toggle (SVG as an image, HTML as a static page, both in script-disabled web views whose
page CSP blocks every load but inline styles and `data:` images; HTML link taps open http(s) and
mailto outside the app and never navigate the view), and images and PDFs preview inline. Agent output cites files as markdown links and, far more
often, as inline-code paths (`internal/x.go:42`); both are tappable wherever a file-link context is
installed (transcripts with their question cards, the answer panel, task bodies, memory, rendered
markdown files). Code spans are recognized
conservatively (known extensions or well-known names, no whitespace) and resolve from the project
root; explicit links resolve against the document's directory. A link from a transcript or the
answer panel opens a sheet with its own navigation stack, so the transcript never loses its place
and a drafted answer is kept; links inside a
file push within whichever stack shows it. Links from a workstream session open that worktree's
copy, with a visible note when the worktree has been reclaimed and the main checkout is shown.
A line of only markdown images (`![alt](path)`) naming project files draws them inline through
`ReadFile` (downsampled and height-capped; cached so a row scrolled back in keeps its height, and
re-read once 15 s old since agents overwrite screenshot paths), and tapping one opens the viewer;
remote images are never fetched and, like unreadable files, show as a linked "Image: alt".

Transcript behavior follows the shared client contract in spec §18: durable rows, stable per-actor
transient live tails for concurrent agents, no scroll jumps while reading history, structured
questions, graceful interrupt/steer/resume, and confirmed hard stop. A pending `ask_user` question
takes the composer's place in an answer panel, as on the web, so the transcript above stays
scrollable and its pictures, files and folded steps open while an answer is drafted. The panel
shows the prompt, the options (in two columns on a wide pane such as the iPhone Duo's inner display)
and an answer field; its prompt and options scroll inside it past two fifths of the height the
keyboard leaves, less on a short screen. A single question is answered by an option tap or the
typed text; a batch steps through its questions one at a time and sends them together. The
chevron (or Esc) folds the panel to a "A question is waiting" bar above the composer, and Show, a
tap on the question's card, or ⌘⇧A unfolds it. Drafts belong to the session screen, so folding the
panel or a failed answer's rollback keeps them; a new question starts empty with the panel open, and
an answer given elsewhere closes it. Within a session, each
subagent receives a stable plant emoji from a fixed palette; every actor-owned durable or live row
keeps the emoji alongside the textual actor identity, while coordinator/user/system rows remain
unadorned. Like the web client, a run of eight or more consecutive tool, reasoning, and routine
job/subagent lifecycle rows folds behind one summary header (step count, per-tool counts, elapsed
time) that keeps the newest three steps visible; failed tools/jobs break a run so they stay
prominent. Expanding a run opens its steps under the header and releases follow-latest, as paging
does. User-message picture metadata carries opaque
session attachment ids; the app lazily fetches retained bytes through the authenticated daemon API
and renders thumbnails, degrading to a labelled placeholder for legacy or reclaimed payloads.
Outgoing pictures reach the composer draft two ways — the Photos picker and pasting an image
directly into the message field (a UIKit-backed text view, since SwiftUI text fields refuse image
pastes) — both funneled through one normalize/merge pipeline that caps count and per-image bytes to
the daemon's limits. In both new-session and existing-session composers, Return inserts a newline
(with normal IME composition handling); it never submits the draft. Sending requires the explicit
send/start control (or ⌘↩ on a hardware keyboard), avoiding accidental sends while composing
multiline messages.
Typing `#` and digits in either composer lists the project's matching backlog tasks (id, title,
status) above it, matched as on the web; tapping one writes the zero-padded `#0613 `. The backlog
loads on the first mention.
While a live session runs, a stop control sits beside send (which still steers): a tap opens the
confirmed hard stop, and a long-press also offers the graceful pause at the next checkpoint.
Daemon work loops remain daemon-owned because iOS background execution cannot reliably host
long-running work. While a project's loop is active, that project's home list leads with a one-line
loop status that opens the loop screen; it polls only while the list is on screen. A session's
header names its focused task ids between the project and the model, from the session list row
and the session view state (`SessionViewState.focus_tasks`), so a claim outside the loaded pages
still shows. Tapping the header jumps to the opening prompt its title comes from, paging earlier
history in first and leaving follow-latest off as other scrollback does; a long-press also offers
each focused task's detail.

"Send file to project…", in the home overflow menu of a selected project and in a session's
action menu, sends any file from the system document picker into the project's `.ycc/uploads`
through the chunked upload RPCs (docs/remote-api.md). The sheet comes up at once, while YccKit's
`FileUploadModel` opens the file (through a file coordinator, so a cloud file downloads first).
The model then hashes the file, begins the upload with its SHA-256 (the daemon verifies it on
finish), and sends chunks of at most 4 MiB. After a dropped connection it waits 1, 2, 4 and then
5 seconds between attempts and resumes from the offset `GetUpload` reports, never from zero.
After 40 consecutive failures it stops, and Retry resumes; an upload the daemon no longer has
begins again. If the connection drops while the daemon finishes, Retry only resends the finish
for the same upload. If a resend finds the upload gone, the file was most likely saved: the sheet
says so, without a path, and offers no blind resend. A sheet shows progress with Cancel until
FinishUpload is first sent. Cancel sends `CancelUpload` (resent a few times) for the partial
upload, including one that `BeginUpload` returns after the tap. A partial upload the daemon never
hears about stays until a later upload to the project clears stale ones. While the upload runs,
the sheet stays up, the screen does not auto-lock, and a background-task assertion keeps sending
briefly after the user switches apps; once iOS suspends the app, sending resumes when it returns
to the foreground. No background `URLSession` is used. The finished sheet shows the
project-relative path with Copy.
From a session, the path is also appended to the composer draft as a code span, so the agent
learns where the file is. It is absolute when the session works outside the primary checkout (a
workstream worktree). A share-sheet ("Share → ycc") extension is not built.

Usage analytics (`docs/design/usage-analytics.md`) are recorded by YccKit's `UsageAnalytics`
(thread-safe, unit-tested off-device) and wired in `App/Analytics.swift`: the home router's top
destination is the current screen, `.trackedView`/`.trackedFlow` mark sheets and pushed surfaces
(flows record open/submit/cancel), key controls call `Analytics.action`, and `LatencyInterceptor`
reports failed unary RPCs. Batches go to the active daemon every 30s and on backgrounding (under a
background-task assertion); failures are dropped.

### Hardware keyboard

A Bluetooth keyboard drives the app without touch; touch behavior is unchanged. Screens register
their shortcuts while on screen, like the web client's action registry: YccKit's `KeyResolver`
decides which registration a key runs (only the topmost sheet's, a focus area's over an unscoped
one, a screen's over the app shell's). Chords with ⌘, ⌥ or ⌃ also work while typing, from any field;
plain keys (j, k, Space, /, and Tab, Esc and Return) are offered only by the app's own responders
and only while a shortcut wants them, so they never swallow typed text or an alert's Esc and Return.
Global shortcuts use ⌘ because ⌥ and ⌃ with letters type characters and move the cursor in the
message box. iPhone has no keyboard focus system, so the app tracks the focused area (session list,
transcript, message box, other screen) and marks it with an accent line or row outline from the
first key press until the next touch. With a keyboard connected, an invisible responder holds first
responder whenever no text field does, and while the keyboard is in use it moves onto a sheet that
comes up over the focused message box, so keys reach that sheet.

The app shell offers ⌘/ (shortcut list), ⌘N (new chat in the open screen's project; from Recent, as
the New chat button), ⌘B (backlog; from Recent, as the Backlog button), ⌘F (the open screen's project's message search, iOS 18 and later),
⌘0 (workspaces), ⌘1…⌘9 (scope chips by position: ⌘1 Needs you, ⌘2 Recent, the selected one again toggling live), ⌘\ (two-pane
sidebar), ⌘, (settings) and ⌘[ (back). Tab and ⇧Tab move between the list, transcript and message
box; ⌃Tab and ⌃⇧Tab open the next or previous session of the list; ⌥Tab and ⌥⇧Tab go through the
sessions waiting on the user in any project, questions first, then unread. Esc steps out: from the
message box to the transcript, then to the list beside it (two-pane) or back. In the list, ↑/↓ or
j/k move a row outline and Return opens the session ready to type. In a session, Return still
inserts a newline and ⌘↩ sends; Tab in the message box writes the first `#` task suggestion; with
the transcript focused, arrows or j/k scroll, Space pages, ⌘↓ jumps to latest and ⌘↑ to the opening
prompt, and Page Up/Down scroll it even while typing; ⌘[ and Esc on a diff or task pushed from the
session return to it. ⌘. opens the stop confirmation and confirms it when pressed again, ⌥⌘. pauses
at the next checkpoint, and ⌘R takes the status banner's Retry or Continue. With a keyboard
connected a session opens with its message box focused, which raises no on-screen keyboard. New chat
starts with ⌘↩ and the project chooser takes arrows and Return; both close with Esc. While the
list holds focus, its scope counts as the open screen's project, so a project just picked in the
sidebar or Go to is the one ⌘N, ⌘B, ⌘⇧N and Go to act on even with another project's session
beside it.

⌘K opens Go to, the web palette's counterpart, from any screen, message box included. It
fuzzy-matches the loaded sessions of every project (waiting and unread ones boosted), the projects
(picking one scopes the list), the open screen's project's screens by name (from Recent, the last
browsed project's), other projects' as "project › Screen", Settings, and the actions the screen has
registered, including overflow-menu entries that have no keys. ↑/↓ or ⌃N/⌃P move, Return opens the
pick as its touch entry would, and Esc or ⌘K closes, returning focus where it was; a leading `>` or
`@` narrows to actions or sessions. A sheet (New chat, settings) keeps its own keys, as
with every shortcut: ⌘K works once it is closed, so a half-written sheet is never dismissed by a jump.

Screens add keys of their own, as the web has them. In the backlog, ↑/↓ or j/k move an outlined
cursor through a lane (the list: through all rows), ←/→ or h/l move across board lanes, ⇧← and ⇧→
move the task to the neighbouring status (the card's move menu), Return opens it, and `/` opens a
filter field (only the keyboard shows it) narrowing cards and rows by id or title; Return keeps the
filter and Esc clears it. On a task ⌘E edits, and Esc closes the task (from the two-pane detail's
first screen, it steps out as elsewhere). In a session ⌘⇧A unfolds the pending question's answer
panel; while it shows, 1–9 pick an option of the current question (marked, with its keys shown; a
single question is answered at once, as by a tap), Tab and ⇧Tab move between a batch's questions
(from an answer field, into the next one's), ⌘↩ submits and Esc folds the panel; the message box's
keys stand down meanwhile. ⌃1…⌃9 send the swipe menu's quick replies by
position through the same undo window, which ⌘Z closes. ⌘⇧N captures a task in the open screen's
project (from Recent with nothing open, the project chooser first), its title ready to type: the
web's Alt+N, as ⌥N types a character in the message box. Sheets with a submit (task editor, capture,
watch editor) take ⌘↩ and Esc, and the live sessions screen's notice form ⌘↩ to post and Esc to
discard the draft. Esc in those forms works from their text fields too: a key an action marks as
acting from text fields is installed with UIKit while text is typed, as chords are. ⌘/ works on
these sheets too, listing the sheet's keys over it.

### Size classes and the fold

The app targets iPhone only (device family 1); iPad is not a target. The iPhone Duo's inner display
reports regular width and regular height, so regular width is reachable on an iPhone, and only that
combination gets a separate layout. Compact width, and regular width with compact height (a large
iPhone in landscape), keep the phone stack and drawer described above; the Duo's cover display is
compact in both orientations.

On a regular-by-regular display the home screen has two columns: a sidebar with the session list and
a detail column with the open screen. The sidebar replaces the drawer. Its first page is the drawer's
workspace list (Recent sessions, projects with their badges, Add project, Usage, Settings,
Disconnect). Picking a scope pushes the scoped session list, whose Workspaces button (still badged
with the loudest question or unread count) goes back. The list keeps the phone's toolbar, overflow
menu and scope chip row, so switching scope stays one tap; the chip row stands in for the title,
which the narrow sidebar bar could only show truncated, and costs no more height than the large title
did. With a single project (no chips) the overflow menu switches between the latest and live views
instead. Everything the sidebar opens lands in the detail column: a session row, search hit, the
loop status line, the backlog, overflow destinations,
Usage and Settings each replace the detail stack (`HomeRouter.select`) rather than push or swap
within it; new sessions and deep links land the same way. The detail column has a placeholder root
and its first screen has no Back; drill-ins inside it (backlog → task, history → diff) push as
before. A sidebar toggle (`sidebar.leading`) in the detail toolbar collapses or restores the sidebar
so diffs, backlog lanes, and transcripts can use the full inner display width; while it is hidden, a
rightward swipe from the leading edge drags it back out (unless a drill-in's back swipe owns that
edge), and while it is shown, a leftward swipe starting just right of its divider pushes it away (the
screen's trailing edge stays with the quick-reply swipe). Returning to the
empty placeholder restores the sidebar automatically. The sidebar marks the row of the open session
even after drilling into a session from another detail screen.

In landscape the inner display's toolbar buttons and status items form a rail down the trailing
edge. New chat moves there from the sidebar's toolbar, as its own button just below the open
screen's (`.primaryAction` after a fixed spacer, which sorts after their `.topBarTrailing` items),
so it is under the right hand and stays available while the sidebar is hidden; in portrait it stays
in the sidebar's toolbar. A window wider than tall without the rail (the inner display upright,
shared with another app above) gets the same button just right of the open screen's. A session's
input bar keeps to the content width, beside the rail.

The detail column is the same navigation stack in both layouts, and the sidebar is added beside it,
so folding and unfolding keep the open screen with its scroll position and composer draft. Opened
on the cover, a session becomes the detail when unfolded; open in the detail, it is the top of the
phone stack when folded. A drawer left open is closed on unfolding.

The sidebar is 38% of the width, between 280 and 360 pt (329 pt across the landscape inner display,
280 pt in portrait). While the hinge is partly open with the fold running top to bottom (book pose),
the column boundary moves onto the fold (`onHingeChange` and the fold's division region, iOS 27.1),
so neither column's content spans it; flat, the transcript gets the wider column. In portrait the
fold runs across both columns; in that tabletop pose the list and transcript scroll across it like
any other scrolling content, and the composer stays at the bottom. The app does not use
`NavigationSplitView`: its compact collapse would replace the phone stack, drawer and chips, and
swapping containers on a size-class change would rebuild the open session.

### Recent-session loading

Recent publishes each project's history as it arrives, retaining prior rows for pending or
failed projects. Supplemental work-loop badges never gate history display; failed badge requests
retain known ownership, while successful empty results clear it. Aggregate ordering and duplicate
routing follow registry order, not request completion order. Histories are sorted on ingestion;
section/filter reads preserve that order without re-parsing timestamps. Rows older than the newest
truncated project's oldest loaded row wait for that project to page past them, except live and
flagged rows, which pass as the daemon's pinned rows do. Listing sessions never
creates read marks. Only opening a session or an explicit mark-read action does, so a fresh install
shows the daemon's shared unread state rather than baselining its first list as read.

### Notifications

The daemon pushes to the app through APNs, so owner-facing notifications need no third-party app.
Once connected, the app asks for notification permission, registers with APNs, and registers its
device token, APNs environment (read from the embedded provisioning profile; none means
production), and its own name for the connection with that daemon. It re-registers when the token
or connection changes and retries a failed registration when it becomes active. Settings →
Notifications shows the permission and registration state and lists the daemon's devices, which
can be removed. Payloads carry a `ycc://` route (with `?server=` naming the connection) and short
text, never a bearer token; a tap goes through the same deep-link router as `ycc://` URLs, and the
app also shows pushes while it is open. Questions and paging alerts are time-sensitive. The
ntfy-compatible webhook remains for users without the app or an APNs key.

## Alternatives rejected

- A web wrapper would reduce initial UI work but would not provide the desired Keychain,
  notification, deep-link, and native navigation behavior.
- A client-owned work loop would stop when iOS suspends the app and could race another client.
- Copying generated code by hand or generating during every build makes protocol drift easy and
  builds dependent on network tooling.
- Separate per-feature networking models create competing session projections; shared headless
  models keep event reduction and auth failure handling consistent.

## Verification boundary

Headless models and frame/reducer logic are automated in the Swift package; project generation and
compilation are build checks. `plans/ios-client-smoke.md` contains only the release checks that
need a simulator/device, Keychain, app lifecycle, real networking, and native navigation.
