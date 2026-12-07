// Session-list merge, ordering, sectioning, and labels.
import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { ProjectInfoSchema, SessionSummarySchema, type SessionSummary } from "../src/gen/ycc/v1/ycc_pb";
import {
  buildFeed,
  displayTitle,
  formatSessionDuration,
  historyTargets,
  lifecycleLabel,
  mergePage,
  onlyFollowUp,
  sections,
  sessionDurationMs,
  withFollowUp,
  withToRevisit,
  type HistoryLoad,
} from "../src/features/sessions/feed";

function s(id: string, minute: number, extra: MessageInitShape<typeof SessionSummarySchema> = {}): SessionSummary {
  const ts = `2026-01-01T00:${String(minute).padStart(2, "0")}:00.000Z`;
  return create(SessionSummarySchema, { sessionId: id, lastActivity: ts, startedAt: ts, status: "idle", ...extra });
}

const ids = (rows: { session: SessionSummary }[]) => rows.map((r) => r.session.sessionId);

describe("feed", () => {
  it("dedupes project aliases that share a workspace", () => {
    const projects = [
      create(ProjectInfoSchema, { name: "a", path: "/w/a" }),
      create(ProjectInfoSchema, { name: "alias", path: "/w/a" }),
      create(ProjectInfoSchema, { name: "b", path: "/w/b" }),
    ];
    expect(historyTargets(projects)).toEqual(["a", "b"]);
    expect(historyTargets([])).toEqual([]);
  });

  it("merges projects most-recent first and routes rows to their project", () => {
    const loads: HistoryLoad[] = [
      { project: "a", sessions: [s("a2", 50), s("a1", 10)], pinned: [], nextCursor: "" },
      { project: "b", sessions: [s("b1", 30)], pinned: [], nextCursor: "" },
    ];
    const feed = buildFeed(loads, null);
    expect(ids(feed.rows)).toEqual(["a2", "b1", "a1"]);
    expect(feed.rows.map((r) => r.project)).toEqual(["a", "b", "a"]);
    expect(feed.hasMore).toBe(false);
  });

  it("holds back rows older than a truncated project's frontier, but shows pinned live rows", () => {
    const loads: HistoryLoad[] = [
      { project: "a", sessions: [s("a2", 50), s("a1", 40)], pinned: [], nextCursor: "more" },
      { project: "b", sessions: [s("b2", 45), s("b1", 5)], pinned: [s("live", 1, { live: true })], nextCursor: "" },
    ];
    const feed = buildFeed(loads, null);
    expect(ids(feed.rows)).toEqual(["a2", "b2", "a1", "live"]);
    expect(feed.hasMore).toBe(true);
    // Paging a past its frontier releases the held-back row.
    loads[0] = mergePage(loads[0], [s("a0", 2)], "");
    expect(ids(buildFeed(loads, null).rows)).toEqual(["a2", "b2", "a1", "b1", "a0", "live"]);
  });

  it("lets a page's own live or flagged rows past another project's frontier", () => {
    // The daemon doesn't repeat a first-page row in pinned, so b's live and
    // flagged rows below a's frontier must still show (Active filter, badges).
    const loads: HistoryLoad[] = [
      { project: "a", sessions: [s("a2", 50), s("a1", 40)], pinned: [], nextCursor: "more" },
      {
        project: "b",
        sessions: [s("b-live", 20, { live: true, status: "running" }), s("b-flag", 10, { followUp: true }), s("b1", 5)],
        pinned: [],
        nextCursor: "",
      },
    ];
    expect(ids(buildFeed(loads, null).rows)).toEqual(["a2", "a1", "b-live", "b-flag"]);
  });

  it("scopes to one project including its pinned rows", () => {
    const loads: HistoryLoad[] = [
      { project: "a", sessions: [s("a1", 10)], pinned: [s("a-live", 1, { live: true })], nextCursor: "x" },
      { project: "b", sessions: [s("b1", 30)], pinned: [], nextCursor: "" },
    ];
    const feed = buildFeed(loads, "a");
    expect(ids(feed.rows)).toEqual(["a1", "a-live"]);
    expect(feed.hasMore).toBe(true);
  });

  it("updates follow-up in history and pinned rows without touching other projects or rows", () => {
    const row = s("same", 10);
    const other = s("other", 20);
    const loads: HistoryLoad[] = [
      { project: "a", sessions: [row, other], pinned: [row], nextCursor: "more" },
      { project: "b", sessions: [row], pinned: [row], nextCursor: "" },
    ];
    const flagged = withFollowUp(loads, "a", "same", true, "2026-01-02T00:00:00Z");
    expect(flagged[0].sessions[0]).toMatchObject({ followUp: true, followUpAt: "2026-01-02T00:00:00Z" });
    expect(flagged[0].pinned[0]).toEqual(flagged[0].sessions[0]);
    expect(flagged[0].sessions[1]).toBe(other);
    expect(flagged[1]).toBe(loads[1]);
    expect(row.followUp).toBe(false);
    const cleared = withFollowUp(flagged, "a", "same", false, "");
    expect(cleared[0].sessions[0]).toMatchObject({ followUp: false, followUpAt: "" });
    expect(cleared[0].pinned[0]).toMatchObject({ followUp: false, followUpAt: "" });
  });

  it("filters only flagged rows while retaining needs-answer sectioning", () => {
    const rows = buildFeed([{
      project: "a",
      sessions: [s("new", 50), s("flagged", 30, { followUp: true })],
      pinned: [s("asks", 1, { followUp: true, live: true, waitingInput: true })],
      nextCursor: "",
    }], null).rows;
    expect(ids(onlyFollowUp(rows))).toEqual(["flagged", "asks"]);
    expect(sections(onlyFollowUp(rows)).map((g) => [g.kind, g.title, ids(g.rows)])).toEqual([
      ["needsAnswer", "Needs answer", ["asks"]], ["followUp", "Follow up", ["flagged"]],
    ]);
    expect(sections(onlyFollowUp(rows).slice(0, 1)).map((g) => [g.kind, g.title])).toEqual([["followUp", null]]);
  });

  it("pins follow-up rows below needs-answer, including old pinned ones", () => {
    const rows = buildFeed([{
      project: "a",
      sessions: [s("new", 50), s("flag2", 40, { followUp: true }), s("old", 20)],
      pinned: [s("flag1", 1, { followUp: true }), s("asks", 2, { followUp: true, live: true, waitingInput: true })],
      nextCursor: "c",
    }], null).rows;
    expect(sections(rows).map((g) => [g.kind, g.title, ids(g.rows)])).toEqual([
      ["needsAnswer", "Needs answer", ["asks"]],
      ["followUp", "Follow up", ["flag2", "flag1"]],
      ["all", "Recent", ["new", "old"]],
    ]);
  });

  it("lists to-revisit rows once, oldest reply first, between needs-answer and follow-up", () => {
    const end = (minute: number) => `2026-01-01T00:${String(minute).padStart(2, "0")}:00.000Z`;
    const loads: HistoryLoad[] = [{
      project: "a",
      sessions: [
        s("new", 50),
        s("recent", 45, { toRevisit: true, followUp: true, turnEndedAt: end(44) }),
        s("asks", 40, { toRevisit: true, waitingInput: true }),
        s("flagged", 30, { followUp: true }),
        s("frontier", 20),
        // Beyond another project's paging frontier, as a live or flagged row would be.
        s("behind", 3, { toRevisit: true, turnEndedAt: end(2) }),
      ],
      pinned: [s("pinned", 1, { toRevisit: true, turnEndedAt: end(1) })],
      nextCursor: "",
    }, { project: "b", sessions: [s("b1", 10)], pinned: [], nextCursor: "c" }];
    const rows = buildFeed(loads, null).rows;
    expect(sections(rows).map((g) => [g.kind, g.title, ids(g.rows)])).toEqual([
      ["needsAnswer", "Needs answer", ["asks"]],
      ["toRevisit", "To revisit", ["pinned", "behind", "recent"]],
      ["followUp", "Follow up", ["flagged"]],
      ["all", "Recent", ["new", "frontier", "b1"]],
    ]);
    // Only rows listed for no other reason than To revisit are marked (badge counts skip them).
    expect(rows.filter((r) => r.revisitOnly).map((r) => r.session.sessionId)).toEqual(["behind", "pinned"]);
    // An optimistic Done moves the row to where it would otherwise be.
    const done = buildFeed(withToRevisit(loads, "a", "recent", false), null).rows;
    expect(sections(done).map((g) => [g.kind, ids(g.rows)])).toEqual([
      ["needsAnswer", ["asks"]], ["toRevisit", ["pinned", "behind"]], ["followUp", ["recent", "flagged"]], ["all", ["new", "frontier", "b1"]],
    ]);
  });

  it("re-pins a row an Undo restores after a refresh dropped it, without overwriting newer data", () => {
    const settled = s("old", 1, { toRevisit: false, turnEndedAt: "2026-01-01T00:01:00Z" });
    const refreshed: HistoryLoad[] = [{ project: "a", sessions: [s("new", 50)], pinned: [], nextCursor: "c" }];
    const undone = withToRevisit(refreshed, "a", "old", true, settled);
    expect(undone[0].pinned.map((r) => [r.sessionId, r.toRevisit])).toEqual([["old", true]]);
    const kept = withToRevisit([{ ...refreshed[0], sessions: [s("old", 55, { title: "newer" })] }], "a", "old", true, settled);
    expect(kept[0].pinned).toEqual([]);
    expect(kept[0].sessions[0]).toMatchObject({ title: "newer", toRevisit: true });
  });

  it("reports partial and total failures", () => {
    const ok: HistoryLoad = { project: "a", sessions: [s("a1", 1)], pinned: [], nextCursor: "" };
    const bad: HistoryLoad = { project: "b", sessions: [], pinned: [], nextCursor: "", error: "boom" };
    expect(buildFeed([ok, bad], null).warning).toContain("b");
    expect(buildFeed([bad], null).error).toBe("boom");
  });

  it("pins needs-answer sessions in their own section", () => {
    const rows = buildFeed(
      [
        {
          project: "a",
          sessions: [s("new", 50), s("asks", 10, { live: true, waitingInput: true }), s("old", 5)],
          pinned: [],
          nextCursor: "",
        },
      ],
      null,
    ).rows;
    const out = sections(rows);
    expect(out.map((x) => [x.kind, x.title, ids(x.rows)])).toEqual([
      ["needsAnswer", "Needs answer", ["asks"]],
      ["all", "Recent", ["new", "old"]],
    ]);
  });
});

describe("labels", () => {
  it("strips task boilerplate from titles and falls back to mode + id", () => {
    expect(displayTitle(s("x", 1, { title: "Work on task 0198: fix it", focusTasks: ["0198"] }))).toBe("fix it");
    expect(displayTitle(s("x", 1, { title: "[0198] fix it", focusTasks: ["0198"] }))).toBe("fix it");
    expect(displayTitle(s("abcdef123456", 1, { title: "", mode: "work" }))).toBe("work · abcdef1234…");
    expect(displayTitle(s("s_amber-cedar-4f2a", 1, { title: "", mode: "work" }))).toBe("work · amber-cedar");
  });

  it("labels attention-worthy lifecycle states", () => {
    expect(lifecycleLabel(s("x", 1, { live: true, waitingInput: true, status: "running" }))).toBe("Needs your answer");
    expect(lifecycleLabel(s("x", 1, { live: true, awaitingJobs: true }))).toBe("Waiting on background jobs");
    expect(lifecycleLabel(s("x", 1, { status: "idle" }))).toBeNull();
    expect(lifecycleLabel(s("x", 1, { live: true, status: "idle" }))).toBeNull();
    expect(lifecycleLabel(s("x", 1, { status: "error" }))).toBe("Error");
  });

  it("formats session durations to the minute", () => {
    const min = 60_000;
    expect(formatSessionDuration(59_999)).toBe("<1m");
    expect(formatSessionDuration(59 * min)).toBe("59m");
    expect(formatSessionDuration(60 * min)).toBe("1h 00m");
    expect(formatSessionDuration((47 * 60 + 59) * min)).toBe("47h 59m");
    expect(formatSessionDuration(48 * 60 * min)).toBe("2d 0h");
  });

  it("measures a session from its start to now while live, else to its last activity", () => {
    const start = "2026-01-01T00:00:00.000Z";
    const now = Date.parse("2026-01-01T03:00:00.000Z");
    const last = "2026-01-01T01:30:00.000Z";
    expect(sessionDurationMs({ startedAt: start, lastActivity: last, live: true }, now)).toBe(3 * 3_600_000);
    expect(sessionDurationMs({ startedAt: start, lastActivity: last, live: false }, now)).toBe(90 * 60_000);
    expect(sessionDurationMs({ startedAt: start, lastActivity: "", live: false }, now)).toBe(3 * 3_600_000);
    expect(sessionDurationMs({ startedAt: "", lastActivity: last, live: true }, now)).toBeNull();
  });
});
