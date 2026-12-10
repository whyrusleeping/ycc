// "Since you last looked" (GetProjectDigest, spec §18.5): the pure summary a
// project home's digest card shows. A port of YccKit's ProjectDigestSummary.
import type { GetProjectDigestResponse, ProjectDigestLoop, ProjectDigestTask } from "../../gen/ycc/v1/ycc_pb";

export interface DigestGroup {
  key: "completed" | "blocked" | "in_review" | "owner";
  label: string;
  tasks: ProjectDigestTask[];
}

export interface DigestSummary {
  /** "3 completed · 1 blocked · 1 waiting on you". */
  headline: string;
  groups: DigestGroup[];
  /** The loop's line, or null when the digest carries no loop. */
  loop: string | null;
}

/** How many tasks a group lists before "+N more". */
export const DIGEST_GROUP_LIMIT = 4;

/**
 * The card's content, or null when nothing changed after the digest's
 * baseline (the card is hidden). Of the open owner tasks it lists only those
 * opened after the baseline; the "waiting on you" banner counts them all.
 */
export function digestSummary(d: GetProjectDigestResponse | null | undefined): DigestSummary | null {
  if (!d || !d.changed) return null;
  const since = Date.parse(d.since);
  const newOwner = d.ownerTasks.filter((t) => Date.parse(t.changedAt) > since);
  const groups: DigestGroup[] = [];
  const push = (key: DigestGroup["key"], label: string, tasks: ProjectDigestTask[]) => {
    if (tasks.length) groups.push({ key, label, tasks });
  };
  push("completed", "Completed", d.completed);
  push("blocked", "Blocked", d.blocked);
  push("in_review", "In review", d.inReview);
  push("owner", "New for you", newOwner);
  const parts: string[] = [];
  if (d.completed.length) parts.push(`${d.completed.length} completed`);
  if (d.blocked.length) parts.push(`${d.blocked.length} blocked`);
  if (d.inReview.length) parts.push(`${d.inReview.length} in review`);
  if (newOwner.length) parts.push(`${newOwner.length} new for you`);
  const loop = d.loop ? loopLine(d.loop) : null;
  if (!parts.length && loop) parts.push(loop);
  return { headline: parts.join(" · ") || "Changes", groups, loop };
}

/** "Work loop finished: <outcome>" or "Work loop running · 3 sessions, 2 completed". */
export function loopLine(l: ProjectDigestLoop): string {
  const counts: string[] = [];
  if (l.sessionsRun) counts.push(`${l.sessionsRun} ${l.sessionsRun === 1 ? "session" : "sessions"}`);
  if (l.completed) counts.push(`${l.completed} completed`);
  if (l.blocked) counts.push(`${l.blocked} blocked`);
  if (l.inReview) counts.push(`${l.inReview} in review`);
  const tail = counts.length ? ` · ${counts.join(", ")}` : "";
  if (l.state === "finished") return `Work loop finished${l.outcome ? `: ${l.outcome}` : ""}${tail}`;
  return `Work loop ${l.state || "running"}${tail}`;
}
