// @vitest-environment jsdom
// Pins listed only for To revisit never feed browser notifications.
import { create } from "@bufbuild/protobuf";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";
import type { HistoryLoad } from "../src/features/sessions/feed";
import { useSessionWatch } from "../src/features/notify/useSessionWatch";
import { SessionSummarySchema } from "../src/gen/ycc/v1/ycc_pb";

const mocks = vi.hoisted(() => ({ loads: [] as HistoryLoad[], show: vi.fn() }));
vi.mock("../src/api/queries", () => ({ useSessionFeed: () => ({ loads: mocks.loads }) }));
vi.mock("../src/features/sessions/unread", () => ({ readMarks: { noteSummaries: vi.fn(), hasSeen: () => false } }));
vi.mock("../src/features/workloop/hooks", () => ({ useLoopSessionIds: () => new Set() }));
vi.mock("../src/features/notify/notifier", () => ({ notificationsActive: () => true, showNotification: mocks.show, userAway: () => true }));

it("does not notify about a known session that is now only a revisit pin", async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  const s = (fields: Parameters<typeof create<typeof SessionSummarySchema>>[1]) => create(SessionSummarySchema, fields);
  const page = s({ sessionId: "recent", mode: "chat", origin: "user", status: "idle", lastActivity: "2026-12-07T12:12:00.000Z" });
  const running = s({ sessionId: "old", mode: "chat", origin: "user", status: "running", live: true, lastActivity: "2026-12-07T12:08:00.000Z" });
  const finished = s({ ...running, live: false, status: "idle", toRevisit: true, lastActivity: "2026-12-07T12:10:00.000Z" });
  const root = createRoot(document.createElement("div"));
  const Watch = () => {
    useSessionWatch(null);
    return null;
  };
  const render = async (pinned: ReturnType<typeof s>[]) => {
    mocks.loads = [{ project: "p", sessions: [page], pinned, nextCursor: "older" }];
    await act(() => root.render(<MemoryRouter><Watch /></MemoryRouter>));
  };
  try {
    await render([running]);
    await render([finished]);
    expect(mocks.show).not.toHaveBeenCalled();
  } finally {
    await act(() => root.unmount());
    vi.unstubAllGlobals();
  }
});
