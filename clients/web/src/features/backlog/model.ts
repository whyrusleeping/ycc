// Pure backlog-browser logic (mirrors YccKit BacklogModel/TaskDetailModel and
// internal/docs semantics): task statuses, the actionable flag, filtering and
// sorting the ListBacklog table, keyboard cursor movement, editable-list
// parsing, the body/work-log split, and task links inside task bodies.
import { clone, create } from "@bufbuild/protobuf";
import {
  BacklogTaskSummarySchema,
  type BacklogTaskSummary,
  type GetBacklogGroomResponse,
  type TaskDetail,
  type TaskHolder,
} from "../../gen/ycc/v1/ycc_pb";
import { relativeTime } from "../sessions/feed";

/** Statuses UpdateTask accepts, in workflow (board) order. */
export const TASK_STATUSES = ["proposed", "todo", "in_progress", "in_review", "blocked", "done"] as const;
export type TaskStatus = (typeof TASK_STATUSES)[number];

const LABELS: Record<TaskStatus, string> = {
  proposed: "Proposed",
  todo: "Todo",
  in_progress: "In progress",
  in_review: "In review",
  blocked: "Blocked",
  done: "Done",
};

export function isTaskStatus(s: string): s is TaskStatus {
  return (TASK_STATUSES as readonly string[]).includes(s);
}

export function statusLabel(status: string): string {
  const s = status.toLowerCase();
  return isTaskStatus(s) ? LABELS[s] : status || "Unknown";
}

/**
 * "Most interesting first" order used by the default sort: active work, then
 * queued, blocked, proposed, unknown, with done trailing (YccKit sortOrder).
 */
export function statusRank(status: string): number {
  switch (status.toLowerCase()) {
    case "in_progress":
      return 0;
    case "in_review":
      return 1;
    case "todo":
      return 2;
    case "blocked":
      return 3;
    case "proposed":
      return 4;
    case "done":
      return 6;
    default:
      return 5;
  }
}

/** Task fields readiness reads (a backlog row or a task's detail). */
interface ReadinessFields {
  status: string;
  ready: boolean;
  blockedBy: readonly string[];
  /** The live session holding the task; the work loop skips it (spec §9.1). */
  heldBy?: TaskHolder;
  /** The not_before deferral in Unix seconds (0n when unset). */
  notBeforeUnix?: bigint;
  /** "owner" for a task only the user can do (spec §6.2). */
  assignee?: string;
}

/** An open task assigned to the user: the work loop never picks it. */
export function isOpenOwnerTask(t: { status: string; assignee?: string }): boolean {
  return t.assignee === "owner" && t.status.toLowerCase() !== "done";
}

/**
 * When a todo or in-progress task's not_before deferral still lies ahead
 * (docs.DeferredAt), that instant in ms; otherwise null.
 */
export function deferredUntil(t: { status: string; notBeforeUnix?: bigint }, now: number = Date.now()): number | null {
  const s = t.status.toLowerCase();
  if (s !== "todo" && s !== "in_progress") return null;
  const at = Number(t.notBeforeUnix ?? 0n) * 1000;
  return at > now ? at : null;
}

/** "in 40m", "in 3h", "in 2d": how far off a future instant is. */
export function untilText(at: number, now: number = Date.now()): string {
  const m = Math.max(1, Math.round((at - now) / 60_000));
  if (m < 60) return `in ${m}m`;
  const h = Math.round(m / 60);
  if (h < 48) return `in ${h}h`;
  return `in ${Math.round(h / 24)}d`;
}

/** The hover/detail sentence for a deferred task. */
export function deferredTitle(at: number): string {
  const when = new Date(at).toLocaleString(undefined, { weekday: "short", month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
  return `Deferred until ${when}: the work loop skips it until then`;
}

/** Accepted active agent work — todo or in progress — whose dependencies are all done. */
function eligible(t: { status: string; ready: boolean; assignee?: string }): boolean {
  const s = t.status.toLowerCase();
  return t.ready && (s === "todo" || s === "in_progress") && t.assignee !== "owner";
}

/**
 * Work-loop eligibility (docs.EligibilityFor plus the held-task rule): accepted
 * active work whose dependencies are all done and that no live session holds.
 * Proposed tasks never are.
 */
export function isActionable(t: { status: string; ready: boolean; heldBy?: TaskHolder; assignee?: string }): boolean {
  return eligible(t) && !t.heldBy;
}

export interface Readiness {
  kind: "actionable" | "held" | "blocked" | "deferred" | "gated" | "none";
  label: string;
  title: string;
}

/**
 * The Ready column: actionable work, work a live session holds,
 * dependency-blocked or deferred work, or the lifecycle gate that keeps a
 * dependency-ready task from being picked.
 */
export function readiness(t: ReadinessFields, now: number = Date.now()): Readiness {
  const s = t.status.toLowerCase();
  if (s === "done") return { kind: "none", label: "", title: "" };
  if (t.assignee === "owner") {
    return { kind: "gated", label: "your task", title: "Owner task: yours to resolve; reply with an outcome or work through it in chat" };
  }
  if (eligible(t)) {
    if (t.heldBy) {
      return { kind: "held", label: "held", title: "A live session is working on it: the work loop leaves it to that session" };
    }
    return { kind: "actionable", label: "✓ actionable", title: "Accepted work whose dependencies are done: the work loop may pick it" };
  }
  if (!t.ready) {
    const until = deferredUntil(t, now);
    const deps = blockedLabel(t);
    if (until !== null && !deps) return { kind: "deferred", label: `deferred · ${untilText(until, now)}`, title: deferredTitle(until) };
    if (!deps && (t.notBeforeUnix ?? 0n) > 0n) {
      // The deferral has passed; the row still says not ready until the next refresh.
      return { kind: "deferred", label: "deferred · due", title: "Its deferral has passed: the work loop may pick it again" };
    }
    const title = deps ?? "Blocked by dependencies";
    if (until === null) return { kind: "blocked", label: "blocked", title };
    return { kind: "blocked", label: "blocked · deferred", title: `${title}; ${deferredTitle(until)}` };
  }
  switch (s) {
    case "proposed":
      return { kind: "gated", label: "needs promotion", title: "Proposed tasks are not accepted scope until promoted to todo" };
    case "in_review":
      return { kind: "gated", label: "awaiting review", title: "In review: not picked until it returns to todo or is done" };
    case "blocked":
      return { kind: "gated", label: "on hold", title: "Status blocked: not picked until unblocked" };
    default:
      return { kind: "gated", label: "—", title: `Status ${t.status || "unknown"} is not picked by the work loop` };
  }
}

/** "Blocked by 0173, 0174" for a not-done row with open dependencies. */
export function blockedLabel(t: { status: string; ready: boolean; blockedBy: readonly string[] }): string | null {
  if (t.ready || t.blockedBy.length === 0 || t.status.toLowerCase() === "done") return null;
  return `Blocked by ${t.blockedBy.join(", ")}`;
}

/** A task id as the store normalizes it: numeric ids are zero-padded to 4. */
export function normalizeTaskId(id: string): string {
  const trimmed = id.trim();
  if (/^\d+$/.test(trimmed)) return String(Number(trimmed)).padStart(4, "0");
  return trimmed;
}

/** Ascending id order: numeric ids numerically, before non-numeric ids. */
export function compareIds(a: string, b: string): number {
  const na = /^\d+$/.test(a) ? Number(a) : null;
  const nb = /^\d+$/.test(b) ? Number(b) : null;
  if (na !== null && nb !== null && na !== nb) return na < nb ? -1 : 1;
  if (na !== null && nb === null) return -1;
  if (na === null && nb !== null) return 1;
  return a === b ? 0 : a < b ? -1 : 1;
}

export type SortKey = "id" | "title" | "status" | "priority" | "deps" | "actionable";
export type SortDir = "asc" | "desc";
export interface BacklogSort {
  key: SortKey;
  dir: SortDir;
}

/** Status (active work first), then priority, newest first. */
export const DEFAULT_SORT: BacklogSort = { key: "status", dir: "asc" };

/** The direction a column starts in when first clicked. */
export function defaultDir(key: SortKey): SortDir {
  return key === "id" ? "desc" : "asc";
}

/** Clicking a column header: flip the active column, else start the new one. */
export function toggleSort(current: BacklogSort, key: SortKey): BacklogSort {
  if (current.key === key) return { key, dir: current.dir === "asc" ? "desc" : "asc" };
  return { key, dir: defaultDir(key) };
}

function priorityOf(t: BacklogTaskSummary): number {
  return t.priority > 0 ? t.priority : 99;
}

function primary(a: BacklogTaskSummary, b: BacklogTaskSummary, key: SortKey): number {
  switch (key) {
    case "id":
      return compareIds(a.id, b.id);
    case "title":
      return a.title.localeCompare(b.title, undefined, { sensitivity: "base", numeric: true });
    case "status":
      return statusRank(a.status) - statusRank(b.status) || priorityOf(a) - priorityOf(b);
    case "priority":
      return priorityOf(a) - priorityOf(b);
    case "deps":
      return a.blockedBy.length - b.blockedBy.length || a.dependsOn.length - b.dependsOn.length;
    case "actionable":
      // Actionable first, then held or ready-but-gated, then blocked.
      return rankActionable(a) - rankActionable(b);
  }
}

function rankActionable(t: BacklogTaskSummary): number {
  if (isActionable(t)) return 0;
  return t.ready ? 1 : 2;
}

/**
 * Sort rows by a column. Ties fall back to newest id first (ids are
 * allocated monotonically) so the order is total and stable.
 */
export function sortTasks(tasks: readonly BacklogTaskSummary[], sort: BacklogSort): BacklogTaskSummary[] {
  const sign = sort.dir === "asc" ? 1 : -1;
  return tasks
    .map((t, i) => ({ t, i }))
    .sort((x, y) => {
      const p = primary(x.t, y.t, sort.key) * sign;
      if (p !== 0) return p;
      if (sort.key !== "id") {
        const id = compareIds(y.t.id, x.t.id);
        if (id !== 0) return id;
      }
      return x.i - y.i;
    })
    .map((x) => x.t);
}

export interface BacklogFilter {
  /** Whitespace-separated terms; every term must match id, title, status, a dependency, or "deferred". */
  text: string;
  /** Statuses to show; empty shows every status (done subject to showDone). */
  statuses: TaskStatus[];
  /** Include done tasks when no status filter names done explicitly. */
  showDone: boolean;
  /** Only work-loop eligible tasks (not held by a live session). */
  actionableOnly: boolean;
}

export const DEFAULT_FILTER: BacklogFilter = { text: "", statuses: [], showDone: false, actionableOnly: false };

export function isFiltered(f: BacklogFilter): boolean {
  return f.text.trim() !== "" || f.statuses.length > 0 || f.actionableOnly;
}

function matchesText(t: BacklogTaskSummary, terms: string[], now: number): boolean {
  if (!terms.length) return true;
  const deferred = deferredUntil(t, now) !== null ? ["deferred"] : [];
  const hay = [t.id, t.title, t.status, statusLabel(t.status), ...t.dependsOn, ...deferred].join("\n").toLowerCase();
  return terms.every((term) => {
    const bare = term.replace(/^#/, "");
    if (/^\d+$/.test(bare) && normalizeTaskId(bare) === t.id) return true;
    return hay.includes(bare);
  });
}

export function filterTasks(tasks: readonly BacklogTaskSummary[], f: BacklogFilter, now: number = Date.now()): BacklogTaskSummary[] {
  const terms = f.text.toLowerCase().split(/\s+/).filter(Boolean);
  const statuses = new Set<string>(f.statuses);
  return tasks.filter((t) => {
    const s = t.status.toLowerCase();
    if (statuses.size > 0 && !statuses.has(s)) return false;
    if (s === "done" && !f.showDone && !statuses.has("done")) return false;
    if (f.actionableOnly && !isActionable(t)) return false;
    return matchesText(t, terms, now);
  });
}

/** Per-status counts over the whole backlog (for the status filter chips). */
export function statusCounts(tasks: readonly BacklogTaskSummary[]): Record<string, number> {
  const out: Record<string, number> = {};
  for (const t of tasks) out[t.status.toLowerCase()] = (out[t.status.toLowerCase()] ?? 0) + 1;
  return out;
}

/**
 * j/k (or arrow) movement over the visible rows: from no cursor, down starts
 * at the first row and up at the last; movement clamps at the ends; a cursor
 * on a row that is no longer visible restarts from the top.
 */
export function moveCursor(ids: readonly string[], current: string | null, delta: number): string | null {
  if (!ids.length) return null;
  const i = current === null ? -1 : ids.indexOf(current);
  if (i < 0) return delta >= 0 ? ids[0] : ids[ids.length - 1];
  return ids[Math.max(0, Math.min(ids.length - 1, i + delta))];
}

/** How the backlog page lays tasks out. */
export type BacklogView = "table" | "board";

/** Card order within a board column: priority then newest, or newest created first. */
export type BoardSort = "priority" | "newest";

export interface BoardColumn {
  /** The column's status (a TASK_STATUSES value, or an unknown status the store returned). */
  status: string;
  /** Matching cards in the board's BoardSort order. */
  tasks: BacklogTaskSummary[];
  /** Each card's TodoGroup, for Todo under priority order (its dividers); null otherwise. */
  groups: TodoGroup[] | null;
  /** Folded to a narrow strip (done while "Show done" is off); still a drop target. */
  collapsed: boolean;
}

/**
 * Where a Todo card sits under priority order: ready work, then work deferred
 * by not_before alone, then work waiting on dependencies.
 */
export type TodoGroup = "ready" | "deferred" | "waiting";

export function todoGroup(t: BacklogTaskSummary, now: number = Date.now()): TodoGroup {
  if (t.ready) return "ready";
  return t.blockedBy.length === 0 && deferredUntil(t, now) !== null ? "deferred" : "waiting";
}

const TODO_GROUP_RANK: Record<TodoGroup, number> = { ready: 0, deferred: 1, waiting: 2 };

function compareCards(a: BacklogTaskSummary, b: BacklogTaskSummary, order: BoardSort, now: number, decisionsTaskId?: string | null): number {
  const status = a.status.toLowerCase();
  // Pin the standing "Backlog groom: decisions needed" task to the top of Proposed.
  if (status === "proposed" && decisionsTaskId) {
    const aDec = a.id === decisionsTaskId;
    const bDec = b.id === decisionsTaskId;
    if (aDec !== bDec) return aDec ? -1 : 1;
  }
  // In Todo under priority order, ready work leads so actionable tasks are not
  // buried; deferred work follows, soonest first, then dependency-blocked work.
  if (order === "priority" && status === "todo") {
    const ga = todoGroup(a, now);
    const gb = todoGroup(b, now);
    if (ga !== gb) return TODO_GROUP_RANK[ga] - TODO_GROUP_RANK[gb];
    if (ga === "deferred") {
      const w = Number(a.notBeforeUnix - b.notBeforeUnix);
      if (w !== 0) return w;
    }
  }
  // Done is history: newest first. Otherwise priority first unless sorting by newest.
  if (order === "priority" && status !== "done") {
    const p = priorityOf(a) - priorityOf(b);
    if (p !== 0) return p;
  }
  // Ids are allocated monotonically, so the highest id is the most recently created.
  return compareIds(b.id, a.id);
}

/**
 * The kanban board: one column per status in workflow order (only the
 * filtered statuses when a status filter is on). Text and actionable filters
 * narrow the cards. Done stays on the board as a collapsed drop target while
 * "Show done" is off, so dragging a card to done always works. Tasks with a
 * status outside TASK_STATUSES get trailing columns rather than vanishing.
 */
export function boardColumns(
  tasks: readonly BacklogTaskSummary[],
  f: BacklogFilter,
  order: BoardSort = "priority",
  options?: { decisionsTaskId?: string | null; now?: number },
): BoardColumn[] {
  const now = options?.now ?? Date.now();
  const cards = filterTasks(tasks, { ...f, showDone: true }, now);
  const groups = new Map<string, BacklogTaskSummary[]>();
  for (const t of cards) {
    const s = t.status.toLowerCase();
    const g = groups.get(s);
    if (g) g.push(t);
    else groups.set(s, [t]);
  }
  const statuses: string[] = f.statuses.length ? TASK_STATUSES.filter((s) => f.statuses.includes(s)) : [...TASK_STATUSES];
  for (const s of [...groups.keys()].sort()) if (!isTaskStatus(s) && !f.statuses.length) statuses.push(s);
  const decisionsId = options?.decisionsTaskId ? normalizeTaskId(options.decisionsTaskId) : null;
  return statuses.map((status) => {
    const tasks = (groups.get(status) ?? []).sort((a, b) => compareCards(a, b, order, now, decisionsId));
    return {
      status,
      tasks,
      groups: status === "todo" && order === "priority" ? tasks.map((t) => todoGroup(t, now)) : null,
      collapsed: status === "done" && !f.showDone && !f.statuses.includes("done"),
    };
  });
}

export type BoardDirection = "up" | "down" | "left" | "right";

/**
 * Keyboard movement over the board's expanded columns (card ids per column):
 * up/down within a column (clamped), left/right to the nearest non-empty
 * column keeping the row where possible. With no cursor (or one no longer on
 * the board) any move starts at the first card.
 */
export function moveBoardCursor(columns: readonly (readonly string[])[], current: string | null, dir: BoardDirection): string | null {
  const first = columns.find((c) => c.length > 0);
  if (!first) return null;
  const col = current === null ? -1 : columns.findIndex((c) => c.includes(current));
  if (col < 0 || current === null) return first[0];
  const row = columns[col].indexOf(current);
  switch (dir) {
    case "up":
      return columns[col][Math.max(0, row - 1)];
    case "down":
      return columns[col][Math.min(columns[col].length - 1, row + 1)];
    case "left":
    case "right": {
      const step = dir === "left" ? -1 : 1;
      for (let c = col + step; c >= 0 && c < columns.length; c += step) {
        if (columns[c].length) return columns[c][Math.min(row, columns[c].length - 1)];
      }
      return current;
    }
  }
}

/** The neighbouring workflow status (Shift+←/→ on a board card), or null at the ends. */
export function adjacentStatus(status: string, step: -1 | 1): TaskStatus | null {
  const i = TASK_STATUSES.indexOf(status.toLowerCase() as TaskStatus);
  if (i < 0) return null;
  return TASK_STATUSES[i + step] ?? null;
}

/** A summary row with its status replaced (the optimistic board move). */
export function withStatus(t: BacklogTaskSummary, status: string): BacklogTaskSummary {
  const next = clone(BacklogTaskSummarySchema, t);
  next.status = status;
  return next;
}

/** Dependency ids typed as "0410, 0411" (commas, whitespace, or newlines). */
export function parseIdList(text: string): string[] {
  return dedupe(text.split(/[\s,]+/));
}

/** Spec references, one per line (a section title may contain commas or spaces). */
export function parseLines(text: string): string[] {
  return dedupe(text.split("\n"));
}

function dedupe(parts: string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of parts) {
    const v = raw.trim();
    if (!v || seen.has(v)) continue;
    seen.add(v);
    out.push(v);
  }
  return out;
}

/**
 * Split a task body at its `## Work log` heading (outside code fences) so the
 * detail view can show the description and the log as separate sections.
 * `workLog` is null when the body has no such heading.
 */
export function splitWorkLog(body: string): { main: string; workLog: string | null } {
  const lines = body.split("\n");
  let fence: string | null = null;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const f = /^\s{0,3}(`{3,}|~{3,})/.exec(line);
    if (f) {
      if (fence === null) fence = f[1][0];
      else if (f[1][0] === fence) fence = null;
      continue;
    }
    if (fence === null && /^#{2}\s+work\s+log\s*#*\s*$/i.test(line)) {
      return {
        main: lines.slice(0, i).join("\n").trimEnd(),
        workLog: lines.slice(i + 1).join("\n").trim(),
      };
    }
  }
  return { main: body.trimEnd(), workLog: null };
}

/**
 * The task a root-relative file reference names, when it is a backlog task
 * file (`backlog/0412-some-slug.md`), so task bodies can link sibling tasks.
 */
export function taskIdFromPath(path: string): string | null {
  const m = /^backlog\/(\d+)(?:-[^/]*)?\.md$/i.exec(path);
  return m ? normalizeTaskId(m[1]) : null;
}

/** The list row for a created/updated task's canonical detail. */
export function summaryFromDetail(d: TaskDetail): BacklogTaskSummary {
  return create(BacklogTaskSummarySchema, {
    id: d.id,
    title: d.title,
    status: d.status,
    priority: d.priority,
    dependsOn: [...d.dependsOn],
    ready: d.ready,
    blockedBy: [...d.blockedBy],
    heldBy: d.heldBy,
    notBeforeUnix: d.notBeforeUnix,
    assignee: d.assignee,
  });
}

/** Replace (or append) a row with a task's canonical detail. */
export function upsertSummary(list: readonly BacklogTaskSummary[], d: TaskDetail): BacklogTaskSummary[] {
  const row = summaryFromDetail(d);
  const i = list.findIndex((t) => t.id === d.id);
  if (i < 0) return [...list, row];
  const next = list.slice();
  next[i] = row;
  return next;
}

/** True when an automatic backlog groom ended without finishing cleanly. */
export function groomFailed(status: GetBacklogGroomResponse): boolean {
  const run = status.lastGroom;
  if (!run || status.groomSessionId === run.sessionId) return false;
  return Number(run.finishedUnix) === 0 || (run.outcome !== "" && run.outcome !== "finished");
}

/**
 * The latest automatic groom (GetBacklogGroom): its state, when, and how many
 * changed tasks it took on. "" when none has run.
 */
export function lastGroomLine(status: GetBacklogGroomResponse, now: number = Date.now()): string {
  const run = status.lastGroom;
  if (!run) return "";
  const at = (unix: bigint) => relativeTime(new Date(Number(unix) * 1000).toISOString(), now);
  const tasks = (n: number) => `${n} changed ${n === 1 ? "task" : "tasks"}`;
  const left = run.deferred > 0 ? `, ${run.deferred} left for the next run` : "";
  if (status.groomSessionId && status.groomSessionId === run.sessionId) {
    return `Running · started ${at(run.startedUnix)} · reviewing ${tasks(run.batch.length)}${left}`;
  }
  if (Number(run.finishedUnix) === 0) {
    return `Interrupted · started ${at(run.startedUnix)} · ${tasks(run.batch.length)} not reviewed`;
  }
  const outcome = run.outcome || "finished";
  const head = `${outcome[0].toUpperCase()}${outcome.slice(1)} ${at(run.finishedUnix)}`;
  return outcome === "finished"
    ? `${head} · reviewed ${tasks(run.batch.length)}${left}`
    : `${head} · ${tasks(run.changed)} still to review`;
}

/**
 * The groom strip's one line: a running or failed latest run, else how close
 * the next automatic groom is (changed tasks against the threshold, then the
 * cooldown). Daemons that do not report progress get the latest run.
 */
export function groomLine(status: GetBacklogGroomResponse, now: number = Date.now()): string {
  const run = status.lastGroom;
  const running = !!run && status.groomSessionId !== "" && status.groomSessionId === run.sessionId;
  if (running || groomFailed(status)) return lastGroomLine(status, now);
  const pending = status.pendingChanged;
  const changed = pending === undefined ? "" : ` · ${pending} changed`;
  if (!status.autoGroom) return `Automatic grooming off${changed}`;
  if (pending === undefined) return run ? lastGroomLine(status, now) : "Not run yet";
  if (pending < status.churnThreshold) return `${pending} of ${status.churnThreshold} tasks changed`;
  const wait = Number(status.nextEligibleUnix) * 1000 - now;
  if (wait > 0) {
    const m = Math.ceil(wait / 60_000);
    return `Due in ${m < 60 ? `${m}m` : `${Math.round(m / 60)}h`}${changed}`;
  }
  return `Due${changed} · starts with the next session`;
}
