// "To revisit" Done: settle a session through the reply the user was shown
// (MarkSessionDone), optimistically, with an Undo toast that restores the
// daemon's previous mark.
import type { QueryClient } from "@tanstack/react-query";
import { client, errorMessage } from "../../api/client";
import { queryKeys } from "../../api/queries";
import { track } from "../../app/analytics";
import { toast } from "../../ui/toast";
import { displayTitle, withToRevisit, type FeedRow, type HistoryLoad } from "./feed";
import { readMarks } from "./unread";

/** Where a Done was invoked, for analytics. */
export type DoneFrom = "list" | "session" | "action" | "row_key";

function patch(qc: QueryClient, row: FeedRow, toRevisit: boolean, restore = false) {
  qc.setQueriesData<HistoryLoad[]>(
    { queryKey: queryKeys.sessionFeedAll },
    (loads) => loads && withToRevisit(loads, row.project, row.session.sessionId, toRevisit, restore ? row.session : undefined),
  );
}

function shortTitle(row: FeedRow): string {
  const title = displayTitle(row.session);
  return title.length > 48 ? `${title.slice(0, 47)}…` : title;
}

/**
 * Take a row off To revisit through the turn end it shows (the open session
 * offers Done only once its transcript holds that turn). The daemon also
 * advances the read mark; the local read store follows once it has.
 */
export async function markSessionDone(qc: QueryClient, row: FeedRow, from: DoneFrom) {
  const { project, session } = row;
  const through = session.turnEndedAt;
  if (!session.toRevisit || !through) return;
  await qc.cancelQueries({ queryKey: queryKeys.sessionFeedAll });
  patch(qc, row, false);
  try {
    const res = await client.markSessionDone({ project, sessionId: session.sessionId, doneThrough: through });
    readMarks.markRead(project, session.sessionId, through);
    toast(`Done: ${shortTitle(row)}`, "info", undefined, {
      label: "Undo",
      run: () => void undoSessionDone(qc, row, res.previousDoneThrough, from),
    });
  } catch (err) {
    patch(qc, row, true);
    toast(errorMessage(err, "Couldn’t mark the session done."), "error", { op: "sessions.done", err });
  }
  void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
}

async function undoSessionDone(qc: QueryClient, row: FeedRow, previous: string, from: DoneFrom) {
  track.action("sessions.done_undo", "click", { from });
  await qc.cancelQueries({ queryKey: queryKeys.sessionFeedAll });
  patch(qc, row, true, true);
  try {
    await client.markSessionDone({ project: row.project, sessionId: row.session.sessionId, doneThrough: previous, restore: true });
  } catch (err) {
    patch(qc, row, false);
    toast(errorMessage(err, "Couldn’t undo Done."), "error", { op: "sessions.done_undo", err });
  }
  void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
}
