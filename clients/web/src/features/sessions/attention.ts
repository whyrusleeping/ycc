// Inbox eligibility is separate from read watermarks: hiding automatic work
// neither deletes its history nor pretends the user has read it.
import type { SessionSummary } from "../../gen/ycc/v1/ycc_pb";
import { displayProject, displayTitle, needsAnswer, taskIds, toRevisit, type FeedRow } from "./feed";
import { isActive } from "./activity";

export type SessionFilter = "inbox" | "manual" | "unread" | "questions" | "followup" | "active" | "all";

export const SESSION_FILTERS: readonly { value: SessionFilter; label: string }[] = [
  { value: "inbox", label: "Your inbox" },
  { value: "manual", label: "Manual" },
  { value: "unread", label: "Unread" },
  { value: "questions", label: "Needs answer" },
  { value: "followup", label: "Follow-up" },
  { value: "active", label: "Active" },
  { value: "all", label: "All history" },
];

/**
 * Unknown legacy origin stays visible; current-loop membership is positive
 * evidence. Watch runs live on their watch's timeline until the user engages:
 * a pending question or a follow-up flag brings one into the inbox, and once
 * answered or messaged it stays there as the user's own session.
 */
export function isInboxSession(s: SessionSummary, loopOwned = false): boolean {
  if (s.waitingInput || s.followUp) return true;
  if (s.humanParticipated || s.origin === "user") return true;
  if (s.origin === "watch") return false;
  if (["work_loop", "memory_groom", "automation"].includes(s.origin ?? "")) return false;
  return !loopOwned;
}

/**
 * Whether a row belongs in the default session list, like iOS's Recent: every
 * session, automatic work included (it is tagged, not hidden), except watch
 * runs the user has not engaged with, which live on their watch unless they
 * ask or are flagged. Unread marks and notifications still follow isInboxSession.
 */
export function isListedSession(s: SessionSummary): boolean {
  return s.origin !== "watch" || s.waitingInput || s.followUp || s.humanParticipated;
}

/**
 * Pending questions and to-revisit sessions stay visible within the selected
 * session scope, even during search.
 */
export function filterSessions(
  rows: readonly FeedRow[],
  filter: SessionFilter,
  query: string,
  unread: (row: FeedRow) => boolean,
  loopIds: ReadonlySet<string>,
  activeSessionId?: string,
): FeedRow[] {
  const needle = query.trim().toLocaleLowerCase();
  return rows.filter((row) => {
    const s = row.session;
    let include: boolean;
    switch (filter) {
      case "inbox": include = isListedSession(s); break;
      case "manual":
        include = (s.mode === "chat" && s.origin === "user") || (s.mode === "work" && s.humanFollowUp)
          || (s.origin === "watch" && s.humanParticipated); // A watch run the user answered is theirs.
        if (!include) return false; // Neither an open row nor a pending question makes the session manual.
        break;
      case "unread": include = isInboxSession(s, loopIds.has(s.sessionId)) && unread(row); break;
      case "questions": include = false; break;
      case "followup": include = s.followUp; break;
      case "active": include = isActive(s); break;
      case "all": include = true; break;
    }
    // Keep the selected sidebar row as a navigation anchor after it becomes read.
    if (needsAnswer(s) || toRevisit(s) || s.sessionId === activeSessionId) return true;
    const text = [displayTitle(s), displayProject(row), s.sessionId, ...taskIds(s)].join(" ").toLocaleLowerCase();
    return include && (!needle || text.includes(needle));
  });
}
