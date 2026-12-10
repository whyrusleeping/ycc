# Client usage analytics

Goal: learn which parts of the clients the user actually uses — and where they struggle — so
improvement work can be aimed at real usage. Analytics are private, local, and owned by the
daemon; there is no third-party service.

## Flow

```
web / iOS       ──RecordUiEvents (batched, best-effort)──▶ daemon ──▶ <state>/ycc/analytics/
                                                                         events-YYYY-MM.jsonl
ycc analytics / GetUiAnalytics ◀── summarised report ◀───────────────── catalog.json
```

- Clients buffer events in memory and flush every ~30s, when hidden/backgrounded, and when the
  buffer reaches 100 events. A failed flush is dropped silently; analytics never surface errors,
  block UI, or retry aggressively. Recording must stay a few microseconds per event.
- Only a persistent daemon stores events (owner-only files, retained 12 months). The one-shot
  in-process daemon accepts and discards them (`stored=false`).
- `ycc analytics [--days N] [--client web|ios] [--json]` prints the summary. It uses a reachable
  daemon (or `--addr`) and otherwise reads the local state directory directly. The report names
  the raw JSONL directory so an agent can dig deeper with grep/jq.

## Privacy rule

Events carry **identifiers from a fixed vocabulary only**: screen names, action ids, input
methods, error codes, coarse enums. Never prompts, task titles, file paths, project/session ids,
search text, or any user content. The daemon enforces a charset (`[A-Za-z0-9_.:/-]`, no spaces) and
length bounds, dropping events that fail; that makes accidental prose leakage hard but is not a
substitute for clients following this rule.

## Event schema (`UiEvent`)

| field         | meaning |
|---------------|---------|
| `time_ms`     | client wall clock, unix ms (clamped by the daemon to a sane window) |
| `kind`        | `visit`, `view`, `action`, or `error` |
| `name`        | stable snake/dotted id, ≤80 chars |
| `view`        | the screen the event happened on (for `action`/`error`) |
| `via`         | how an action was invoked (see below) |
| `duration_ms` | `view`: visible dwell time; `action`: optional operation latency |
| `attrs`       | ≤8 enum-valued key/values, e.g. `from=backlog`, `code=unavailable`, `outcome=cancel` |

Request-level fields: `client` (`web`/`ios`; records from before the terminal UI was retired may say `tui`), `client_version`, `visit_id` (random per page
load / app foreground; groups events into visits), and an optional `catalog`.

### Kinds

- **`visit`** — a page load or app foreground. `name` = `start`. Useful attrs: `layout`
  (`narrow`/`wide`), `theme`, `input` (`touch`/`mouse`).
- **`view`** — a screen or modal surface was shown. Emitted when it is *left* (navigation, close,
  hide/background) so `duration_ms` is the visible dwell; `attrs.from` is the previous view. The
  daemon derives navigation paths (`from → name`) from these. The iOS client also stamps
  `display` (`outer` while the iPhone Duo's hinge is closed, `inner` while open, `main` on a
  device without a hinge) and `orientation` (`portrait`/`landscape`, from the window's aspect),
  and closes the current view's dwell when either changes (once the change has held for a second),
  so each event's dwell happened on one display; the continuing stretch has no `from`. The report
  totals dwell per `display.orientation` as `display` rows (`contexts` counts the screens seen
  there).
- **`action`** — the user did something. `name` is `<area>.<verb>` (`session.interrupt`,
  `backlog.promote`, `composer.attach_image`). `via` is one of `shortcut`, `palette`, `click`,
  `tap`, `menu`, `context_menu`, `swipe`, `gesture`, `keyboard`, `link`, `pull` (pull-to-refresh),
  `auto`. Flows that can be
  abandoned record their start and end (`new_session.open` … `new_session.submit` or
  `new_session.cancel`), so drop-off is visible.
- **`error`** — a user-visible failure (toast, banner, inline error). `name` = the operation
  (`backlog.update`), `attrs.code` = Connect code or a short enum. The iOS client also records
  every failed unary RPC from its transport interceptor as `rpc.<Method>` (cancellations
  excluded), which shows what fails on a flaky mobile link even when no alert is shown.

### Shared view names

Clients use the same names for equivalent screens so usage can be compared across clients:
`home`, `new_session`, `session`, `settings`, `project`, `projects`, `backlog`, `task`, `workloop`,
`workstreams`, `files`, `file`, `memory`, `plans`, `usage`, `session_usage`, `session_settings`,
`quick_capture`, `palette`, `help`, `drawer`, `connect`, `plan`, `new_task`, `add_project`,
`rename_project`, `anthropic_login`, `model_editor`, `tier_editor`, `loop_start`,
`workstream_spawn`, `your_tasks`, `complete_owner_task`, `not_found`. Add new names freely; keep them stable.

The iOS client instead treats backgrounding as leaving: it closes the current view's dwell,
flushes, and starts a new visit on the next foreground. The web client pauses a view's clock while the tab is hidden and ends its views on `pagehide`, so
one `view` event covers a visit to a screen across tab switches.

### Catalog

A client may send `catalog` entries (`kind`, `name`, optional `shortcut` label) naming everything
it *could* record — registered actions, screens. The daemon keeps the latest catalog per client and
the report lists catalog entries with zero recorded use in the window ("never used"), plus
actions that have a shortcut but are mostly invoked another way ("shortcut not learned").

The web client's catalog is built from its sources: `clients/web/scripts/trackedNames.ts` collects
every literal name it records (`data-track`, `track.action`, flows, modal views, menu and palette
action ids) and Vite defines the list at build time, so new instrumentation is catalogued without
a hand-kept list; names built at run time are added with `track.catalog`. The iOS client keeps its
catalog in `clients/ios/YccKit/Sources/YccKit/UsageAnalyticsCatalog.swift`; a source-scan test checks its entries.

## Report contents

Per client: visits, active days, versions seen; time per display and orientation; views by count
and total/median dwell; actions by count with `via` breakdown and the views they happen on; top
navigation paths; errors by code; an estimate of abandoned flows (opens minus submits and cancels
in the window, not matched per visit); and entries in the latest client catalog not observed in the window.

For day-by-day counts of a named action on one client, use the
[`jq` recipe in the CLI guide](../cli.md#daily-counts-for-a-ui-action) on the retained JSONL.
iOS records Done and Undo from both the Needs you queue and the session under the same action
IDs (`needs_you.done`, `needs_you.undo_done`). Their `from` attribute identifies the control
(`queue` or `session`) even when both are visible side by side; older queue events lack `from`.
