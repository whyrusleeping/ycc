// @vitest-environment jsdom
import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider, skipToken, useQuery } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryKeys } from "../src/api/queries";
import { SessionList } from "../src/features/sessions/SessionList";
import { buildFeed, type HistoryLoad } from "../src/features/sessions/feed";
import { MarkSessionDoneResponseSchema, SessionSummarySchema } from "../src/gen/ycc/v1/ycc_pb";

const { done, toast, track } = vi.hoisted(() => ({ done: vi.fn(), toast: vi.fn(), track: vi.fn() }));
vi.mock("../src/api/client", () => ({
  client: { markSessionDone: done, markSessionsRead: vi.fn(async () => ({ marks: [] })) },
  errorMessage: (_err: unknown, fallback: string) => fallback,
}));
vi.mock("../src/ui/toast", () => ({ toast }));
vi.mock("../src/app/analytics", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/app/analytics")>();
  return { ...actual, track: { ...actual.track, action: track } };
});
vi.mock("../src/features/workloop/hooks", () => ({ useLoopSessionIds: () => new Set() }));
vi.mock("../src/features/session/useSession", () => ({ requestReopen: vi.fn() }));
vi.mock("../src/api/queries", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api/queries")>();
  return {
    ...actual,
    useSessionFeed: (scope: string | null) => {
      const { data } = useQuery<HistoryLoad[]>({ queryKey: actual.queryKeys.sessionFeed(["work"]), queryFn: skipToken });
      return { feed: data && buildFeed(data, scope), isLoading: false, loadOlder: vi.fn(), loadingOlder: false };
    },
  };
});

let container: HTMLDivElement;
let root: Root;
let qc: QueryClient;
const key = queryKeys.sessionFeed(["work"]);
const replied = "2026-07-04T17:10:32.643Z";
const earlier = "2026-07-04T09:00:00.000Z";

beforeEach(async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  done.mockReset();
  toast.mockReset();
  track.mockReset();
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  container = document.createElement("div");
  document.body.append(container);
  root = createRoot(container);
  qc.setQueryData<HistoryLoad[]>(key, [{
    project: "work",
    sessions: [
      create(SessionSummarySchema, { sessionId: "one", title: "Investigate the crash", toRevisit: true, turnEndedAt: replied, replyPreview: "Found the cause in the parser", lastActivity: replied }),
      create(SessionSummarySchema, { sessionId: "two", title: "Second session", lastActivity: earlier }),
    ],
    pinned: [],
    nextCursor: "",
  }]);
  await act(() => root.render(
    <QueryClientProvider client={qc}>
      <MemoryRouter><SessionList scope="work" variant="page" /></MemoryRouter>
    </QueryClientProvider>,
  ));
});

afterEach(async () => {
  await act(() => root.unmount());
  qc.clear();
  container.remove();
  vi.unstubAllGlobals();
});

async function flush() {
  await new Promise((resolve) => setTimeout(resolve, 10));
}

const doneButton = () => container.querySelector<HTMLButtonElement>(".session-section.toRevisit .revisit-done");
const cachedOne = () => qc.getQueryData<HistoryLoad[]>(key)![0].sessions[0];

describe("To revisit", () => {
  it("lists the row with its preview and count, marks it done optimistically, and undoes", async () => {
    const section = container.querySelector(".session-section.toRevisit")!;
    expect(section.querySelector(".section-title")?.textContent).toBe("To revisit1");
    expect(section.querySelector(".row-preview")?.textContent).toBe("Found the cause in the parser");
    expect(section.querySelector(".session-row-link")?.getAttribute("data-track")).toBe("sessions.open_revisit");

    let resolve!: (value: ReturnType<typeof create<typeof MarkSessionDoneResponseSchema>>) => void;
    done.mockReturnValueOnce(new Promise((ok) => { resolve = ok; }));
    await act(async () => { doneButton()!.click(); await flush(); });
    expect(track).toHaveBeenCalledWith("sessions.done", "click", { from: "list" });
    expect(done).toHaveBeenCalledWith({ project: "work", sessionId: "one", doneThrough: replied });
    // Optimistic: the row leaves the section before the daemon answers.
    expect(cachedOne().toRevisit).toBe(false);
    expect(container.querySelector(".session-section.toRevisit")).toBeNull();

    await act(async () => { resolve(create(MarkSessionDoneResponseSchema, { previousDoneThrough: earlier, doneThrough: replied })); await flush(); });
    expect(toast).toHaveBeenCalledWith("Done: Investigate the crash", "info", undefined, { label: "Undo", run: expect.any(Function) });
    const undo = toast.mock.calls[0][3].run as () => void;

    done.mockResolvedValueOnce(create(MarkSessionDoneResponseSchema, { doneThrough: earlier }));
    await act(async () => { undo(); await flush(); });
    expect(track).toHaveBeenCalledWith("sessions.done_undo", "click", { from: "list" });
    expect(done).toHaveBeenLastCalledWith({ project: "work", sessionId: "one", doneThrough: earlier, restore: true });
    expect(cachedOne().toRevisit).toBe(true);
    expect(doneButton()).not.toBeNull();
  });

  it("marks a focused row done with the Done key and shows its project", async () => {
    const row = container.querySelector(".session-section.toRevisit .session-row")!;
    expect(row.querySelector(".project")?.textContent).toBe("work");
    done.mockResolvedValueOnce(create(MarkSessionDoneResponseSchema, { doneThrough: replied }));
    const link = row.querySelector<HTMLAnchorElement>(".session-row-link")!;
    await act(async () => {
      link.dispatchEvent(new KeyboardEvent("keydown", { bubbles: true, code: "KeyD", key: "Î", altKey: true, shiftKey: true }));
      await flush();
    });
    expect(track).toHaveBeenCalledWith("sessions.done", "shortcut", { from: "row_key" });
    expect(done).toHaveBeenCalledWith({ project: "work", sessionId: "one", doneThrough: replied });
    expect(cachedOne().toRevisit).toBe(false);
  });

  it("puts the row back when Done fails", async () => {
    done.mockRejectedValueOnce(new Error("offline"));
    await act(async () => { doneButton()!.click(); await flush(); });
    expect(cachedOne().toRevisit).toBe(true);
    expect(doneButton()).not.toBeNull();
    expect(toast).toHaveBeenCalledWith("Couldn’t mark the session done.", "error", { op: "sessions.done", err: expect.any(Error) });
  });
});
