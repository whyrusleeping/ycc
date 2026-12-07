// The session list: the daemon-wide Recent feed (or one project's sessions),
// needs-answer sessions pinned on top, then most recent first.
import { Link } from "react-router";
import { useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useProjects, useSessionFeed, useSetFollowUp } from "../../api/queries";
import { track } from "../../app/analytics";
import { markSessionDone, type DoneFrom } from "./done";
import { matchShortcut } from "../../app/actions";
import { DONE_SHORTCUT } from "../../app/shortcuts";
import { errorMessage } from "../../api/client";
import { paths } from "../../app/paths";
import { lastViewedProject } from "../../app/memory";
import { hitKindLabel, hitPath, indexingNote, searchableQuery, searchProject } from "./messageHits";
import { Snippet, useMessageSearch } from "./messageSearch";
import { TaskPreviewLink } from "../backlog/parts";
import { useLoopSessionIds } from "../workloop/hooks";
import { useReadMarks } from "./unread";
import { filterSessions, isInboxSession, SESSION_FILTERS, type SessionFilter } from "./attention";
import { setSidebarFilter, useSidebarFilter } from "./listFilter";
import { Icon } from "../../ui/icons";
import type { SessionSearchHit, SessionSummary } from "../../gen/ycc/v1/ycc_pb";
import {
  compactAge,
  compactState,
  displayProject,
  displayTitle,
  formatSessionDuration,
  lifecycleTone,
  metadataItems,
  needsAnswer,
  onlyFollowUp,
  sections,
  sessionDurationMs,
  taskChipLabels,
  taskIds,
  type FeedRow,
} from "./feed";

/** Re-render periodically so relative times stay fresh. */
function useNow(intervalMs = 30_000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), intervalMs);
    return () => clearInterval(t);
  }, [intervalMs]);
  return now;
}

/** Work in flight, whose row shows how long it has run rather than "now". */
function isWorking(s: SessionSummary): boolean {
  const tone = lifecycleTone(s);
  return tone === "running" || tone === "background";
}

/** How long a session has run since it started, with the start in the tooltip. */
export function RunTime({ s, now, className = "when" }: { s: SessionSummary; now: number; className?: string }) {
  const ran = sessionDurationMs(s, now);
  if (ran === null) return null;
  const text = formatSessionDuration(ran);
  return (
    <span className={className} title={`Started ${new Date(s.startedAt).toLocaleString()} · ${text} so far`}>
      {text}
    </span>
  );
}

/** A workstream session's branch marker; it links to the project's workstreams. */
function WorkstreamMark({ row, className }: { row: FeedRow; className: string }) {
  if (!row.session.workstreamId) return null;
  return (
    <Link
      to={paths.workstreams(row.project || null)}
      className={className}
      title={`Runs in workstream ${row.session.workstreamId} (its own worktree and branch) — open workstreams`}
      aria-label="Workstream session: open workstreams"
      data-track="sessions.workstream"
    >
      <Icon name="workstreams" size={11} />
    </Link>
  );
}

function FollowUpFlag({ s, pending, onToggle }: { s: SessionSummary; pending: boolean; onToggle: () => void }) {
  return (
    <button
      type="button"
      className={`follow-up-flag${s.followUp ? " flagged" : ""}`}
      aria-pressed={s.followUp}
      aria-label={s.followUp ? `Clear follow-up on ${displayTitle(s)}` : `Flag ${displayTitle(s)} for follow-up`}
      title={s.followUp ? `Flagged for follow-up${s.followUpAt ? ` since ${new Date(s.followUpAt).toLocaleString()}` : ""} — click to clear` : "Flag for follow-up"}
      data-track="sessions.follow_up"
      disabled={pending}
      onClick={onToggle}
    >
      ⚑
    </button>
  );
}

/** Takes a to-revisit row off the list (MarkSessionDone), with an Undo toast. */
export function DoneButton({ s, onDone, className = "revisit-done" }: { s: SessionSummary; onDone: () => void; className?: string }) {
  return (
    <button
      type="button"
      className={className}
      aria-label={`Done: take ${displayTitle(s)} off To revisit`}
      title="Done — take it off To revisit (it returns when the agent replies again)"
      onClick={onDone}
    >
      ✓
    </button>
  );
}

/**
 * A session row (sidebar and page lists alike), laid out like the iOS inbox
 * so a column of them scans:
 *
 *     ▪ project · 0431 0432              ⚑ 13m
 *       Title of the session, wrapping to at
 *       most two lines
 *
 * The gutter holds the one attention mark (needs-answer bell, else the unread
 * square), the where/when line is quiet mono with the age (or a running/error
 * state) right-aligned, and a row with nothing to say about where moves its
 * age onto the title line. The page list adds the session's mode to the
 * where line. A To revisit row ages from the agent's reply, adds a line of
 * it under the title, and offers Done.
 */
export function SessionRowView({
  row,
  showProject,
  active,
  now,
  variant,
  loopOwned = false,
  unread = false,
  onMarkRead,
  onToggleFollowUp,
  followUpPending = false,
  onDone,
}: {
  row: FeedRow;
  showProject: boolean;
  active: boolean;
  now: number;
  variant: "sidebar" | "page";
  /** Started by a work loop (marked like iOS's "via loop"). */
  loopOwned?: boolean;
  /** Agent activity this browser hasn't shown yet. */
  unread?: boolean;
  onMarkRead?: () => void;
  onToggleFollowUp: () => void;
  followUpPending?: boolean;
  /** Set on rows in the To revisit section; the caller records the click. */
  onDone?: (from?: DoneFrom) => void;
}) {
  const s = row.session;
  const revisit = !!onDone;
  const project = showProject || revisit ? displayProject(row) : "";
  const chips = taskChipLabels(s);
  const ids = taskIds(s);
  const state = compactState(s);
  const agedAt = revisit && s.turnEndedAt ? s.turnEndedAt : s.lastActivity || s.startedAt;
  const age = compactAge(agedAt, now);
  const asks = needsAnswer(s);
  const watchRun = s.origin === "watch";
  const modes = variant === "page" ? metadataItems(s) : [];
  const hasLead = !!project || chips.length > 0 || modes.length > 0 || loopOwned || watchRun || !!s.workstreamId || !!s.forkedFrom;
  const trail = (
    <span className="row-trail">
      <FollowUpFlag s={s} pending={followUpPending} onToggle={onToggleFollowUp} />
      {onDone && (
        <DoneButton
          s={s}
          onDone={() => {
            track.action("sessions.done", "click", { from: "list" });
            onDone("list");
          }}
        />
      )}
      {state && <span className={`row-state tone-${state.tone}`}>{state.label}</span>}
      {state && isWorking(s) ? (
        <RunTime s={s} now={now} />
      ) : (
        (!state || revisit) && age && (
          <span className="when" title={`${revisit ? "Agent replied " : ""}${new Date(agedAt).toLocaleString()}`}>
            {age}
          </span>
        )
      )}
    </span>
  );
  return (
    <div
      // The Done key acts on a focused To revisit row (before the open session's action).
      onKeyDown={
        onDone
          ? (e) => {
              if (e.defaultPrevented || !matchShortcut(e.nativeEvent, DONE_SHORTCUT)) return;
              e.preventDefault();
              track.action("sessions.done", "shortcut", { from: "row_key" });
              onDone("row_key");
            }
          : undefined
      }
      className={`session-row variant-${variant}${active ? " active" : ""}${asks ? " needs" : ""}${unread ? " unread" : ""}${state?.tone === "running" ? " running" : ""}`}
    >
      <span className="row-gutter">
        {asks ? (
          <span className="row-needs" title="Needs your answer" aria-label="Needs your answer" role="img">
            <Icon name="bell" size={12} />
          </span>
        ) : (
          unread && (
            <button
              type="button"
              className="unread-dot"
              title="New agent activity — click to mark read"
              aria-label={`Unread: mark ${displayTitle(s)} read`}
              data-track="sessions.mark_read"
              onClick={onMarkRead}
            />
          )
        )}
      </span>
      <div className="row-main">
        {hasLead && (
          <div className="row-head">
            <span className="row-where">
              <WorkstreamMark row={row} className="row-ws" />
              {project && <span className="project">{project}</span>}
              {chips.map((c) =>
                ids.includes(c) ? (
                  <TaskPreviewLink key={c} project={row.project} id={c} className="row-task" title={`Open task ${c}`} data-track="sessions.task_chip" />
                ) : (
                  <span key={c} className="row-task more" title={ids.slice(2).join(", ")}>
                    {c}
                  </span>
                ),
              )}
              {modes.map((m) => (
                <span key={m} className="row-loop">
                  {m}
                </span>
              ))}
              {loopOwned && <span className="row-loop" title="Started by the work loop">loop</span>}
              {watchRun && <span className="row-loop" title="A watch run (listed while it works or asks)">watch</span>}
              {s.forkedFrom && (
                <span className="row-loop" title={`Forked from ${s.forkedFrom}`}>
                  fork
                </span>
              )}
            </span>
            {trail}
          </div>
        )}
        <div className="row-title">
          <Link
            to={paths.session(row.project, s.sessionId)}
            className="session-row-link title-text"
            title={displayTitle(s)}
            data-track={revisit ? "sessions.open_revisit" : "sessions.open"}
            aria-current={active ? "page" : undefined}
          >
            {displayTitle(s)}
          </Link>
          {!hasLead && trail}
        </div>
        {revisit && s.replyPreview && (
          <div className="row-preview" title={s.replyPreview}>
            {s.replyPreview}
          </div>
        )}
      </div>
    </div>
  );
}

/** The list filter; the sidebar shows it as its heading. */
export function SessionFilterSelect({
  value,
  onChange,
  sidebar = false,
}: {
  value: SessionFilter;
  onChange: (filter: SessionFilter) => void;
  sidebar?: boolean;
}) {
  const filters = sidebar ? SESSION_FILTERS : SESSION_FILTERS.filter((item) => item.value !== "manual");
  return (
    <select
      aria-label="Filter sessions"
      className={sidebar ? "sidebar-filter" : undefined}
      value={value}
      data-track="sessions.filter"
      onChange={(e) => onChange(e.target.value as SessionFilter)}
    >
      {filters.map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
    </select>
  );
}

/**
 * Full-text message hits for the list's search (SearchSessions over one
 * project's whole history, beyond the loaded rows the title filter sees).
 */
function MessageResults({ scope, query, now }: { scope: string | null; query: string; now: number }) {
  const projects = useProjects();
  // The home feed spans projects; it searches the last one viewed (or the sole one).
  const project = searchProject(scope ?? lastViewedProject.get(), projects.data);
  const search = useMessageSearch(project, query, 30);
  if (!searchableQuery(query) || projects.isPending) return null;
  const resp = search.response;
  const note = indexingNote(resp);
  const hits = resp?.hits.filter((h) => h.session) ?? [];
  return (
    <section className="session-section message-results" aria-busy={search.pending}>
      <h3 className="section-title">
        <span className="row-gutter" aria-hidden="true" />
        {project ? `Messages in ${project}` : "Messages"}
      </h3>
      {project === null ? (
        <p className="muted pad small">Open a project to search its messages.</p>
      ) : (
        <>
          {note && (
            <p className="muted pad small search-indexing" role="status">
              {note}
            </p>
          )}
          {search.error ? (
            <p className="error pad small">{errorMessage(search.error, "Couldn’t search messages.")}</p>
          ) : !resp ? (
            <p className="muted pad small">Searching messages…</p>
          ) : hits.length === 0 ? (
            <p className="muted pad small">{search.pending ? "Searching messages…" : "No messages match."}</p>
          ) : (
            hits.map((hit) => <MessageHitRow key={hit.session!.sessionId} project={project} hit={hit} now={now} />)
          )}
          {resp?.nextCursor && hits.length > 0 && <p className="muted pad small">Showing the best {hits.length} sessions; refine the search to narrow them.</p>}
        </>
      )}
    </section>
  );
}

function MessageHitRow({ project, hit, now }: { project: string; hit: SessionSearchHit; now: number }) {
  const s = hit.session!;
  const at = hit.timestamp || s.lastActivity || s.startedAt;
  const age = compactAge(at, now);
  return (
    <div className="session-row variant-page message-hit">
      <span className="row-gutter" />
      <div className="row-main">
        <div className="row-head">
          <span className="row-where">
            <span>{hitKindLabel(hit.kind).toLowerCase()}</span>
            {hit.matchCount > 1 && <span>{hit.matchCount} matching messages</span>}
          </span>
          {age && (
            <span className="row-trail">
              <span className="when" title={new Date(at).toLocaleString()}>
                {age}
              </span>
            </span>
          )}
        </div>
        <div className="row-title">
          <Link to={hitPath(project, hit)} className="session-row-link title-text" title={displayTitle(s)} data-track="sessions.search_hit">
            {displayTitle(s)}
          </Link>
        </div>
        <div className="message-hit-snippet">
          <Snippet spans={hit.snippet} />
        </div>
      </div>
    </div>
  );
}

export function SessionList({
  scope,
  activeSessionId,
  variant,
}: {
  scope: string | null;
  activeSessionId?: string;
  variant: "sidebar" | "page";
}) {
  const { feed, isLoading, error, loadOlder, loadingOlder } = useSessionFeed(scope);
  const now = useNow();
  const followUp = useSetFollowUp();
  const qc = useQueryClient();
  const [pageFilter, setPageFilter] = useState<SessionFilter>("inbox");
  const sidebarFilter = useSidebarFilter();
  const filter = variant === "sidebar" ? sidebarFilter : pageFilter;
  const setFilter = variant === "sidebar" ? setSidebarFilter : setPageFilter;
  const [query, setQuery] = useState("");
  const followUpOnly = filter === "followup";
  const loopIds = useLoopSessionIds();
  const marks = useReadMarks();
  // The open session is being read right now.
  const isUnread = (row: FeedRow) => row.session.sessionId !== activeSessionId &&
    isInboxSession(row.session, loopIds.has(row.session.sessionId)) && marks.isUnread(row.session);
  if (isLoading) return <p className="muted pad">Loading sessions…</p>;
  if (error) return <p className="error pad">{errorMessage(error, "Couldn’t load sessions.")}</p>;
  if (!feed) return null;
  if (feed.error) return <p className="error pad">{feed.error}</p>;
  const flagged = onlyFollowUp(feed.rows);
  const visibleRows = filterSessions(feed.rows, filter, query, isUnread, loopIds, activeSessionId);
  // While searching, message hits come first; label the title matches below them.
  const searching = variant === "page" && searchableQuery(query) !== "";
  const groups = sections(visibleRows);
  const unreadRows = visibleRows.filter(isUnread);
  return (
    <div className={`session-list variant-${variant}`}>
      {/* The sidebar's filter lives in its heading (Shell); flagged rows already have their own section there. */}
      {variant === "page" && (
        <div className="session-list-toolbar">
          <SessionFilterSelect value={filter} onChange={setFilter} />
          <input type="search" className="field" aria-label="Search sessions and messages" placeholder="Search sessions and messages…" value={query} onChange={(e) => setQuery(e.target.value)} />
          <button
            type="button"
            className="btn ghost small follow-up-filter"
            aria-pressed={followUpOnly}
            data-track="sessions.follow_up_filter"
            onClick={() => setFilter(followUpOnly ? "inbox" : "followup")}
          >
            Follow-up ({flagged.length})
          </button>
        </div>
      )}
      {feed.warning && <p className="warn pad small">{feed.warning}</p>}
      {variant === "page" && unreadRows.length > 0 && (
        <div className="unread-bar">
          <span className="unread-dot static" aria-hidden="true" />
          <span>
            {unreadRows.length} {unreadRows.length === 1 ? "session has" : "sessions have"} new agent activity
          </span>
          <button
            type="button"
            className="btn ghost small"
            data-track="sessions.mark_all_read"
            onClick={() => marks.markAllRead(unreadRows)}
          >
            Mark all read
          </button>
        </div>
      )}
      {variant === "page" && <MessageResults scope={scope} query={query} now={now} />}
      {groups.length === 0 && (
        <div className="pad empty-list">
          <p className="muted">{followUpOnly ? "No sessions flagged for follow-up." : feed.rows.length === 0 ? "No sessions yet." : query.trim() ? "No loaded sessions in this view match by title." : "No sessions match this view."}</p>
          {feed.rows.length === 0 && !followUpOnly && variant === "page" && (
            <Link to={paths.newSession(scope)} className="btn primary small" data-track="sessions.start_first">
              Start a session
            </Link>
          )}
        </div>
      )}
      {groups.map((g) => (
        <section key={g.kind} className={`session-section ${g.kind}`}>
          {(g.title || searching) && (
            <h3 className="section-title">
              {/* Like iOS's section labels: the mark sits in the rows' attention gutter. */}
              <span className="row-gutter" aria-hidden="true">
                {!g.title ? null : g.kind === "needsAnswer" ? <Icon name="bell" size={12} /> : g.kind === "followUp" ? "⚑" : null}
              </span>
              {g.title ?? "Sessions"}
              {g.kind === "toRevisit" && <span className="section-count">{g.rows.length}</span>}
            </h3>
          )}
          {g.rows.map((row) => (
            <SessionRowView
              key={`${row.project}\u0000${row.session.sessionId}`}
              row={row}
              showProject={scope === null}
              active={row.session.sessionId === activeSessionId}
              now={now}
              variant={variant}
              loopOwned={loopIds.has(row.session.sessionId)}
              unread={isUnread(row)}
              onMarkRead={() => marks.markSummaryRead(row)}
              onToggleFollowUp={() => void followUp.toggle(row)}
              followUpPending={followUp.isPending(row)}
              onDone={g.kind === "toRevisit" ? (from = "list") => void markSessionDone(qc, row, from) : undefined}
            />
          ))}
        </section>
      ))}
      {feed.hasMore && (
        <div className="pad">
          <button type="button" className="btn ghost small" disabled={loadingOlder} data-track="sessions.load_older" onClick={() => void loadOlder()}>
            {loadingOlder ? "Loading…" : "Load older sessions"}
          </button>
        </div>
      )}
    </div>
  );
}
