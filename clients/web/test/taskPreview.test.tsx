// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { queryKeys } from "../src/api/queries";
import { InspectorProvider } from "../src/features/inspector/inspector";
import { Markdown } from "../src/features/markdown/Markdown";

const { useTask } = vi.hoisted(() => ({ useTask: vi.fn((project: string, id: string) => ({
  data: { title: `${project} task ${id}`, status: "in_progress" },
})) }));
vi.mock("../src/api/queries", async (original) => ({ ...await original(), useTask }));

it("links only exact bare IDs from the current project, outside paths, code and link labels", async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  const host = document.createElement("div");
  const root = createRoot(host);
  const cache = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  cache.setQueryData(queryKeys.backlog("alpha"), [{ id: "0591" }]);
  cache.setQueryData(queryKeys.backlog("beta"), [{ id: "0592" }]);
  const text = "**0591**, (0592). `0591` or 591? Not 10591, 0591.md, backlog/0591-work.md, x0591, 1.0591 or `x = 0591`. [0591](https://example.com)";
  const render = (project: string) => act(() => root.render(
    <QueryClientProvider client={cache}><MemoryRouter><InspectorProvider>
      <Markdown project={project} text={text} />
    </InspectorProvider></MemoryRouter></QueryClientProvider>,
  ));
  const links = () => [...host.querySelectorAll("a")].map((a) => [a.textContent, a.getAttribute("href")]);
  try {
    await render("alpha");
    expect(links()).toEqual([["0591", "/p/alpha/backlog/0591"], ["0591", "/p/alpha/backlog/0591"], ["0591", "https://example.com/"]]);
    await render("beta");
    expect(links()).toEqual([["0592", "/p/beta/backlog/0592"], ["0591", "https://example.com/"]]);
  } finally {
    await act(() => root.unmount());
    cache.clear();
    vi.unstubAllGlobals();
  }
});

it("previews a scoped mention on hover or focus, not on transcript render", async () => {
  vi.useFakeTimers();
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  try {
    await act(() => root.render(<MemoryRouter><InspectorProvider><Markdown project="alpha" text={
      "See **#42** and `#0100`, not file#1234 or #12abc or `let x = '#1234'`. [#8888](https://example.com)"
    } /></InspectorProvider></MemoryRouter>));
    const links = host.querySelectorAll("a");
    expect([...links].map((l) => l.textContent)).toEqual(["#42", "#0100", "#8888"]);
    expect(links[0].pathname).toBe("/p/alpha/backlog/0042");
    expect(useTask).not.toHaveBeenCalled();
    await act(() => {
      links[0].dispatchEvent(new MouseEvent("mouseover", { bubbles: true }));
      vi.advanceTimersByTime(300);
    });
    const tip = document.querySelector('[role="tooltip"]')!;
    expect(tip.textContent).toContain("In progress");
    expect(tip.textContent).toContain("alpha task 0042");
    expect(links[0].getAttribute("aria-describedby")).toBe(tip.id);
    await act(() => {
      links[0].dispatchEvent(new MouseEvent("mouseout", { bubbles: true }));
      vi.advanceTimersByTime(300);
    });
    expect(document.querySelector('[role="tooltip"]')).toBeNull();
    await act(() => links[1].focus());
    expect(document.querySelector('[role="tooltip"]')?.textContent).toContain("alpha task 0100");
    await act(() => window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" })));
    expect(document.querySelector('[role="tooltip"]')).toBeNull();
    expect(document.activeElement).toBe(links[1]);
  } finally {
    await act(() => root.unmount());
    host.remove();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  }
});
