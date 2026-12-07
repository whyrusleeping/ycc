// Pure session-list logic: merge per-project ListSessionHistory pages into the
// daemon-wide Recent feed (or one project's list), section it with needs-answer,
// to-revisit, then follow-up sessions pinned first, and derive row labels. Mirrors YccKit's
// SessionListModel so the web and iOS clients order and label rows alike.
import type { ProjectInfo, SessionSummary } from "../../gen/ycc/v1/ycc_pb";
import { shortSessionId } from "../coordination/model";

/** One project's loaded history pages. */
export interface HistoryLoad {
  project: string;
  sessions: SessionSummary[];
  pinned: SessionSummary[];
  nextCursor: string;
  /** Load failure message; the previous rows (if any) are kept. */
  error?: string;
}

export interface FeedRow {
  session: SessionSummary;
  /** Project argument for routing/RPCs ("" resolves server-side). */
  project: string;
  /**
   * Listed only for being to revisit (a pin, or past the paging frontier):
   * badge counts leave such rows out, as they would be without To revisit.
   */
  revisitOnly?: boolean;
}

export interface FeedSection {
  kind: "needsAnswer" | "toRevisit" | "followUp" | "all";
  title: string | null;
  rows: FeedRow[];
}

export interface Feed {
  rows: FeedRow[];
  hasMore: boolean;
  warning?: string;
  error?: string;
}

/**
 * The history queries a project list implies: one per distinct workspace
 * (aliases of the same path return the same logs). A daemon with no
 * registered project has no history to list.
 */
export function historyTargets(projects: ProjectInfo[]): string[] {
  if (projects.length === 0) return [];
  const seen = new Set<string>();
  const out: string[] = [];
  for (const p of projects) {
    const path = p.path.trim();
    const identity = path ? `path:${path}` : `name:${p.name}`;
    if (seen.has(identity)) continue;
    seen.add(identity);
    out.push(p.name);
  }
  return out;
}

/** Merge a cursor page into a load by session id (pinned live rows dedupe). */
export function mergePage(load: HistoryLoad, sessions: SessionSummary[], nextCursor: string): HistoryLoad {
  const merged = load.sessions.slice();
  const index = new Map(merged.map((s, i) => [s.sessionId, i]));
  for (const row of sessions) {
    const i = index.get(row.sessionId);
    if (i === undefined) {
      index.set(row.sessionId, merged.length);
      merged.push(row);
    } else {
      merged[i] = row;
    }
  }
  return { ...load, sessions: merged, nextCursor, error: undefined };
}

/** Update a bookmark without changing recency, paging, or other sessions. */
export function withFollowUp(loads: HistoryLoad[], project: string, sessionId: string, followUp: boolean, followUpAt: string): HistoryLoad[] {
  const patch = (s: SessionSummary) => s.sessionId === sessionId ? { ...s, followUp, followUpAt } : s;
  return loads.map((load) => load.project === project
    ? { ...load, sessions: load.sessions.map(patch), pinned: load.pinned.map(patch) }
    : load);
}

/**
 * Set a row's To revisit state (an optimistic Done or its Undo), leaving the
 * rest. An Undo passes the row it settled: if a refresh dropped it (it was
 * pinned only for being to revisit), it is pinned again.
 */
export function withToRevisit(
  loads: HistoryLoad[],
  project: string,
  sessionId: string,
  toRevisit: boolean,
  restore?: SessionSummary,
): HistoryLoad[] {
  const patch = (s: SessionSummary) => s.sessionId === sessionId ? { ...s, toRevisit } : s;
  return loads.map((load) => {
    if (load.project !== project) return load;
    const present = load.sessions.some((s) => s.sessionId === sessionId) || load.pinned.some((s) => s.sessionId === sessionId);
    const pinned = present || !restore ? load.pinned.map(patch) : [...load.pinned, { ...restore, toRevisit }];
    return { ...load, sessions: load.sessions.map(patch), pinned };
  });
}

export function onlyFollowUp(rows: FeedRow[]): FeedRow[] {
  return rows.filter((row) => row.session.followUp);
}

/**
 * Build the visible feed. `scope` null is the daemon-wide Recent feed; a name
 * restricts it to that project's loaded pages. In the aggregate, rows older
 * than the newest truncated project's oldest loaded row are held back until
 * that project pages past them, so the global order never has holes.
 */
export function buildFeed(loads: HistoryLoad[], scope: string | null): Feed {
  const failed = loads.filter((l) => l.error);
  const error =
    loads.length > 0 && failed.length === loads.length ? failed[0].error ?? "Couldn’t load sessions." : undefined;
  const warning =
    failed.length > 0 && failed.length < loads.length
      ? `Some projects couldn’t be loaded: ${failed.map((l) => l.project || "(default)").join(", ")}.`
      : undefined;

  if (scope !== null) {
    const load = loads.find((l) => l.project === scope);
    if (!load) return { rows: [], hasMore: false, warning, error };
    const seen = new Set(load.sessions.map((s) => s.sessionId));
    const pins = new Set(load.pinned.filter((s) => !seen.has(s.sessionId) && !s.live && !s.followUp).map((s) => s.sessionId));
    const all = [...load.sessions, ...load.pinned.filter((s) => !seen.has(s.sessionId))];
    return {
      rows: sortedByRecency(all).map((session) => ({ session, project: load.project, ...(pins.has(session.sessionId) && { revisitOnly: true }) })),
      hasMore: load.nextCursor !== "",
      warning,
      error: load.error && load.sessions.length === 0 ? load.error : undefined,
    };
  }

  const frontiers = loads
    .filter((l) => l.nextCursor !== "" && l.sessions.length > 0)
    .map((l) => sortedByRecency(l.sessions)[l.sessions.length - 1]);
  const frontier = sortedByRecency(frontiers)[0];
  const seen = new Set<string>();
  const merged: FeedRow[] = [];
  for (const load of loads) {
    for (const session of load.sessions) {
      // Rows the daemon would have pinned had they been off the page (live,
      // flagged or to revisit) pass the frontier as pinned rows do, so the
      // Active filter and the badges see every live session.
      const behind = !!frontier && precedes(frontier, session) && !(session.live || session.followUp);
      if (behind && !session.toRevisit) continue;
      if (seen.has(session.sessionId)) continue;
      seen.add(session.sessionId);
      merged.push({ session, project: load.project, ...(behind && { revisitOnly: true }) });
    }
    for (const session of load.pinned) {
      if (seen.has(session.sessionId)) continue;
      seen.add(session.sessionId);
      const revisitOnly = !session.live && !session.followUp;
      merged.push({ session, project: load.project, ...(revisitOnly && { revisitOnly: true }) });
    }
  }
  const order = new Map(sortedByRecency(merged.map((r) => r.session)).map((s, i) => [s.sessionId, i]));
  merged.sort((a, b) => order.get(a.session.sessionId)! - order.get(b.session.sessionId)!);
  return { rows: merged, hasMore: loads.some((l) => l.nextCursor !== ""), warning, error };
}

export function needsAnswer(s: SessionSummary): boolean {
  return s.waitingInput;
}

/** The user's own session whose agent replied after their last Done (daemon-derived). */
export function toRevisit(s: SessionSummary): boolean {
  return s.toRevisit && !needsAnswer(s);
}

/**
 * Needs-answer rows pinned first, then to-revisit rows (oldest reply first),
 * then follow-up-flagged rows, then the rest, the others most-recent first.
 * Each row appears in the first section it qualifies for. A lone follow-up
 * section (the Follow-up filter) needs no header.
 */
export function sections(rows: FeedRow[]): FeedSection[] {
  const asks = rows.filter((r) => needsAnswer(r.session));
  const revisit = rows
    .filter((r) => toRevisit(r.session))
    .sort((a, b) => ms(a.session.turnEndedAt) - ms(b.session.turnEndedAt));
  const flagged = rows.filter((r) => !needsAnswer(r.session) && !toRevisit(r.session) && r.session.followUp);
  const rest = rows.filter((r) => !needsAnswer(r.session) && !toRevisit(r.session) && !r.session.followUp);
  const out: FeedSection[] = [];
  if (asks.length) out.push({ kind: "needsAnswer", title: "Needs answer", rows: asks });
  if (revisit.length) out.push({ kind: "toRevisit", title: "To revisit", rows: revisit });
  if (flagged.length) {
    out.push({ kind: "followUp", title: out.length || rest.length ? "Follow up" : null, rows: flagged });
  }
  if (rest.length) out.push({ kind: "all", title: out.length ? "Recent" : null, rows: rest });
  return out;
}

function ms(value: string): number {
  if (!value) return Number.NEGATIVE_INFINITY;
  const t = Date.parse(value.replace(/(\.\d{3})\d+/, "$1"));
  return Number.isNaN(t) ? Number.NEGATIVE_INFINITY : t;
}

export function recencyMs(s: SessionSummary): number {
  const a = ms(s.lastActivity);
  return a === Number.NEGATIVE_INFINITY ? ms(s.startedAt) : a;
}

/** The daemon's keyset order: last activity desc, start desc, id asc. */
export function precedes(a: SessionSummary, b: SessionSummary): boolean {
  const ra = recencyMs(a);
  const rb = recencyMs(b);
  if (ra !== rb) return ra > rb;
  const sa = ms(a.startedAt);
  const sb = ms(b.startedAt);
  if (sa !== sb) return sa > sb;
  return a.sessionId < b.sessionId;
}

export function sortedByRecency(sessions: SessionSummary[]): SessionSummary[] {
  return sessions.slice().sort((a, b) => (precedes(a, b) ? -1 : precedes(b, a) ? 1 : 0));
}

export function taskIds(s: SessionSummary): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of s.focusTasks) {
    const id = raw.trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    out.push(id);
  }
  return out;
}

export function taskChipLabels(s: SessionSummary): string[] {
  const ids = taskIds(s);
  return ids.length > 2 ? [...ids.slice(0, 2), `+${ids.length - 2}`] : ids;
}

function escapeRegExp(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

/** Row title without leading task boilerplate; falls back to mode + short id. */
export function displayTitle(s: SessionSummary): string {
  let title = s.title.trim();
  const ids = taskIds(s);
  const idSet = new Set(ids);
  if (title.startsWith("[")) {
    const close = title.indexOf("]");
    if (close > 0) {
      const inside = title.slice(1, close).split(",").map((x) => x.trim());
      if (inside.length && inside.every((x) => x && idSet.has(x))) title = title.slice(close + 1).trim();
    }
  }
  for (const id of ids) {
    const e = escapeRegExp(id);
    for (const re of [new RegExp(`^work\\s+on\\s+task\\s+${e}\\s*[:\\-–—]\\s*`, "i"), new RegExp(`^${e}\\s*[:\\-–—]\\s*`)]) {
      if (re.test(title)) {
        title = title.replace(re, "").trim();
        break;
      }
    }
  }
  if (title) return title;
  const mode = s.mode.trim() || "session";
  const short = shortSessionId(s.sessionId);
  return short ? `${mode} · ${short}` : mode;
}

/** User-facing state, independent of whether the daemon still holds the session. */
export function lifecycleLabel(s: SessionSummary): string | null {
  if (s.waitingInput) return "Needs your answer";
  if (s.live && s.awaitingJobs) return "Waiting on background jobs";
  switch (s.status.toLowerCase()) {
    case "running":
      return "Working";
    case "paused":
      return "Paused";
    case "error":
      return "Error";
    case "stopped":
      return "Stopped";
    default:
      return null;
  }
}

export function lifecycleTone(s: SessionSummary): string {
  if (s.waitingInput) return "waiting";
  if (s.live && s.awaitingJobs) return "background";
  return ["running", "paused", "error", "stopped"].includes(s.status.toLowerCase()) ? s.status.toLowerCase() : "idle";
}

/**
 * The state a compact (sidebar) row shows in place of its age: only work in
 * flight or something wrong. A waiting question is already the row's gutter
 * bell and section, and stopped or idle sessions show when they last moved.
 */
export function compactState(s: SessionSummary): { label: string; tone: string } | null {
  const tone = lifecycleTone(s);
  return ["running", "background", "paused", "error"].includes(tone) ? { label: tone, tone } : null;
}

export function compactTokenCount(tokens: number): string | null {
  if (!(tokens > 0)) return null;
  const dec = (v: number) => {
    if (v >= 100 || Math.round(v) === v) return v.toFixed(0);
    const r = v.toFixed(1);
    return r.endsWith(".0") ? r.slice(0, -2) : r;
  };
  if (tokens < 1_000) return String(tokens);
  if (tokens < 999_500) return dec(tokens / 1_000) + "K";
  if (tokens < 999_500_000) return dec(tokens / 1_000_000) + "M";
  return dec(tokens / 1_000_000_000) + "B";
}

export function metadataItems(s: SessionSummary): string[] {
  // Chat is the default and goes unsaid; model, context and turn counts live
  // in the session header, not on every row.
  const mode = s.mode.trim();
  return mode && mode !== "chat" ? [mode] : [];
}

/** Display name for a row's project, falling back to the workspace folder. */
export function displayProject(row: FeedRow): string {
  if (row.project) return row.project;
  const ws = row.session.workspace.trim().replace(/\/+$/, "");
  const base = ws.slice(ws.lastIndexOf("/") + 1);
  return base;
}

/** Compact relative time ("now", "5m", "3h", "2d", or a date). */
export function relativeTime(iso: string, now: number = Date.now()): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return "";
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 45) return "now";
  const m = Math.round(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.round(m / 60);
  if (h < 24) return `${h}h ago`;
  const d = Math.round(h / 24);
  if (d < 14) return `${d}d ago`;
  return new Date(t).toLocaleDateString();
}

/**
 * How long the session has run: from its start to now while the daemon holds
 * it, else to its last activity. Null when the start is unknown.
 */
export function sessionDurationMs(s: Pick<SessionSummary, "startedAt" | "lastActivity" | "live">, now: number = Date.now()): number | null {
  const start = Date.parse(s.startedAt);
  if (Number.isNaN(start)) return null;
  const last = Date.parse(s.lastActivity);
  const end = s.live || Number.isNaN(last) ? now : last;
  return Math.max(0, end - start);
}

/** Minute-grained duration: "<1m", "42m", "2h 05m", "3d 4h". */
export function formatSessionDuration(ms: number): string {
  const m = Math.floor(ms / 60_000);
  if (m < 1) return "<1m";
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `${h}h ${String(m % 60).padStart(2, "0")}m`;
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}

/** relativeTime without the " ago" suffix, for right-aligned row ages. */
export function compactAge(iso: string, now: number = Date.now()): string {
  return relativeTime(iso, now).replace(/ ago$/, "");
}
