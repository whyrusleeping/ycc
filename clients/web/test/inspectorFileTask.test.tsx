// @vitest-environment jsdom
import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter, useLocation } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { client } from "../src/api/client";
import { queryKeys } from "../src/api/queries";
import { InspectorPane } from "../src/features/inspector/InspectorPane";
import { InspectorProvider, useInspector, type InspectorItem } from "../src/features/inspector/inspector";
import { GetPublicationsResponseSchema, GetTaskResponseSchema, ReadFileResponseSchema } from "../src/gen/ycc/v1/ycc_pb";

vi.mock("../src/api/client", async (original) => ({
  ...(await original<typeof import("../src/api/client")>()),
  client: { readFile: vi.fn(), getTask: vi.fn(), getPublications: vi.fn() },
}));
vi.mock("../src/features/backlog/TaskDetail", () => ({
  TaskDetailView: ({ project, taskId }: { project: string; taskId: string }) => <div>{project} task detail #{taskId}</div>,
}));

type FileItem = Extract<InspectorItem, { kind: "file" }>;
const checkout = "/projects/alpha";
const defaultPath = "backlog/0042-task.md";
const frontmatter = "---\nid: \"42\"\n---\n\n# Read the file\n";

function Harness({ item }: { item: FileItem }) {
  const { open } = useInspector();
  return <>
    <output>{useLocation().pathname}</output>
    <button onClick={() => open(item)}>Show file</button>
    <InspectorPane />
  </>;
}

let host: HTMLDivElement;
let root: Root;
let qc: QueryClient;
beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.resetAllMocks();
  qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
  vi.mocked(client.getPublications).mockResolvedValue(create(GetPublicationsResponseSchema));
});
afterEach(async () => {
  await act(() => root.unmount());
  host.remove();
  qc.clear();
  vi.unstubAllGlobals();
});

async function openFile(path: string, body = frontmatter, rootPath = checkout, sessionId = "") {
  vi.mocked(client.readFile).mockResolvedValue(create(ReadFileResponseSchema, {
    root: rootPath, path, data: new TextEncoder().encode(body),
  }));
  const item: FileItem = { kind: "file", path, project: "alpha", sessionId, isDirectory: false, lines: null };
  await act(() => root.render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={["/p/alpha/s/example"]}>
        <InspectorProvider><Harness item={item} /></InspectorProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  ));
  await act(() => host.querySelector("button")!.click());
  await waitFor(() => expect(fileHeading()).toBe("Read the file"));
}

// Flush React Query's scheduled observer notifications between assertions.
const waitFor = (assert: () => void) => vi.waitFor(async () => {
  await act(() => new Promise((resolve) => setTimeout(resolve, 0)));
  assert();
});
const fileHeading = () => host.querySelector('.file-markdown [role="heading"][aria-level="1"]')?.textContent;
const taskLink = () => host.querySelector<HTMLAnchorElement>(".inspector-subtitle a");
const respondWithTask = (path: string) => vi.mocked(client.getTask).mockResolvedValue(create(GetTaskResponseSchema, {
  task: { id: "0042", path },
}));

it("keeps the file viewer, links to the project task, and stacks it on a plain click", async () => {
  // Task detail belongs to the project, even when the file is read from a worktree.
  const path = "backlog/release.md";
  respondWithTask(`${checkout}/${path}`);
  await openFile(path, frontmatter, "/worktrees/alpha/w1", "session");
  await waitFor(() => expect(taskLink()?.textContent).toBe("Open task #0042"));
  expect(client.readFile).toHaveBeenCalledTimes(1);
  expect(client.getTask).toHaveBeenCalledWith({ project: "alpha", id: "0042" }, expect.anything());
  expect(taskLink()?.getAttribute("href")).toBe("/p/alpha/backlog/0042");

  // Let React handle the modified click, then cancel native navigation for jsdom.
  const modified = vi.fn((e: Event) => { expect(e.defaultPrevented).toBe(false); e.preventDefault(); });
  host.addEventListener("click", modified, { once: true });
  await act(() => taskLink()!.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, ctrlKey: true })));
  expect(modified).toHaveBeenCalledOnce();
  expect(taskLink()).not.toBeNull();

  await act(() => taskLink()!.click());
  expect(host.querySelector(".inspector-body")?.textContent).toBe("alpha task detail #0042");
  expect(host.querySelector("output")?.textContent).toBe("/p/alpha/s/example");
  await act(() => host.querySelector<HTMLButtonElement>('button[aria-label="Back"]')!.click());
  expect(fileHeading()).toBe("Read the file");
  expect(taskLink()?.textContent).toBe("Open task #0042");
});

it("does not offer a task for a different file with the same ID", async () => {
  respondWithTask(`${checkout}/${defaultPath}`);
  await openFile("backlog/copy.md");
  await waitFor(() => expect(qc.getQueryState(queryKeys.task("alpha", "0042"))?.status).toBe("success"));
  expect(taskLink()).toBeNull();
});

it("does not use a task-shaped filename or an ID embedded in prose", async () => {
  await openFile(defaultPath, "# Read the file\n\n---\nid: 42\n---\n");
  expect(client.getTask).not.toHaveBeenCalled();
  expect(taskLink()).toBeNull();
});

it("leaves the file viewer alone if the task lookup fails", async () => {
  vi.mocked(client.getTask).mockRejectedValue(new ConnectError("task missing", Code.NotFound));
  await openFile(defaultPath);
  await waitFor(() => expect(qc.getQueryState(queryKeys.task("alpha", "0042"))?.status).toBe("error"));
  expect(taskLink()).toBeNull();
  expect(host.textContent).not.toContain("task missing");
});
