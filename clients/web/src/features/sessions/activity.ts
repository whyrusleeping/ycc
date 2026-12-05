// Per-project activity counts for the sidebar's scope chips (pure): sessions
// waiting for an answer, sessions with unread agent activity, and live
// sessions with work in flight (working, or idle and only waiting on their own
// background jobs), as the iOS scope chips count them.
import { needsAnswer, recencyMs, type FeedRow } from "./feed";
import type { SessionSummary } from "../../gen/ycc/v1/ycc_pb";

export interface Activity {
  needsAnswer: number;
  unread: number;
  /** Live sessions running or paused, or idle while delegated work will resume them. */
  active: number;
  /** The part of `active` that is idle and only waiting on its own background jobs; the rest is working. */
  awaitingJobs: number;
}

const empty = (): Activity => ({ needsAnswer: 0, unread: 0, active: 0, awaitingJobs: 0 });

/** Active sessions doing work (running or paused), as opposed to waiting on jobs. */
export const working = (a: Activity): number => a.active - a.awaitingJobs;

/** Idle while its own background jobs will resume it (counted in `active`, apart from working). */
function isAwaitingJobs(s: SessionSummary): boolean {
  return s.live && s.status.toLowerCase() === "idle" && s.awaitingJobs;
}

/** Work in flight (YccKit's ProjectActivity.active); a persisted log's status is history. */
export function isActive(s: SessionSummary): boolean {
  if (!s.live) return false;
  switch (s.status.toLowerCase()) {
    case "running":
    case "paused":
      return true;
    case "idle":
      return s.awaitingJobs;
    default:
      return false;
  }
}

export function projectActivity(rows: readonly FeedRow[], isUnread: (row: FeedRow) => boolean): { total: Activity; byProject: Map<string, Activity> } {
  const total = empty();
  const byProject = new Map<string, Activity>();
  for (const row of rows) {
    const waiting = needsAnswer(row.session);
    // A waiting session is never unread or active (it is live and blocked), so they don't double count.
    const unread = !waiting && isUnread(row);
    const active = !waiting && isActive(row.session);
    if (!waiting && !unread && !active) continue;
    const a = byProject.get(row.project) ?? empty();
    for (const counts of [a, total]) {
      if (waiting) counts.needsAnswer++;
      if (unread) counts.unread++;
      if (active) counts.active++;
      if (active && isAwaitingJobs(row.session)) counts.awaitingJobs++;
    }
    byProject.set(row.project, a);
  }
  return { total, byProject };
}

/**
 * Projects ordered by their newest loaded session, most recent first (YccKit's
 * projectsByRecency); projects with no loaded session keep registration order
 * at the end.
 */
export function projectsByRecency<P extends { name: string }>(projects: readonly P[], rows: readonly FeedRow[]): P[] {
  const latest = new Map<string, number>();
  for (const row of rows) {
    const at = recencyMs(row.session);
    if (at > (latest.get(row.project) ?? Number.NEGATIVE_INFINITY)) latest.set(row.project, at);
  }
  const at = (p: P) => latest.get(p.name) ?? Number.NEGATIVE_INFINITY;
  // Array.prototype.sort is stable: ties keep registration order.
  return projects.slice().sort((a, b) => (at(a) === at(b) ? 0 : at(b) > at(a) ? 1 : -1));
}

/** "1 waiting for an answer, 2 unread, 1 working, 1 waiting on jobs" (empty when quiet), for labels and tooltips. */
export function activityDescription(a: Activity | undefined): string {
  if (!a) return "";
  const parts: string[] = [];
  if (a.needsAnswer) parts.push(`${a.needsAnswer} waiting for an answer`);
  if (a.unread) parts.push(`${a.unread} unread`);
  if (working(a)) parts.push(`${working(a)} working`);
  if (a.awaitingJobs) parts.push(`${a.awaitingJobs} waiting on jobs`);
  return parts.join(", ");
}
