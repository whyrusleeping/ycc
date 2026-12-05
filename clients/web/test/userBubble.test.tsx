// @vitest-environment jsdom
// User turns render as bubbles whose caption carries the delivery state the
// log recorded: a queued steer reads Queued until user_input_delivered.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { SessionController, type SessionApi } from "../src/features/session/controller";
import { Transcript } from "../src/features/session/Transcript";

vi.mock("../src/features/inspector/inspector", () => ({ useInspector: () => ({ open: vi.fn() }) }));

let container: HTMLDivElement;
let root: Root;
let controller: SessionController;

beforeEach(() => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });
  controller = new SessionController({} as unknown as SessionApi, "project", "session", { onUnauthorized: vi.fn(), onError: vi.fn() });
  container = document.createElement("div");
  document.body.append(container);
  root = createRoot(container);
});
afterEach(async () => {
  await act(() => root.unmount());
  controller.dispose();
  container.remove();
  vi.unstubAllGlobals();
});

function event(seq: number, type: string, data: object) {
  controller.projection.apply({ seq, ts: "2026-12-05T10:42:00Z", type, actor: "user", transient: false, dataJson: JSON.stringify(data) });
}
async function render() {
  await act(() =>
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <MemoryRouter>
          <Transcript
            controller={controller}
            snap={{ ...controller.getSnapshot(), rows: controller.projection.rows, installed: true, mode: "live", conn: "streaming" }}
            onEditFailed={vi.fn()}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    ),
  );
}
const bubbles = () => Array.from(container.querySelectorAll<HTMLElement>(".turn.user"));
const caption = (row: HTMLElement) => row.querySelector(".bubble-meta .delivery")!.textContent;

it("captions each user turn with its delivery state and keeps its fork action", async () => {
  event(1, "user_input", { text: "first" });
  event(2, "user_input", { text: "steer", queued: true });
  await render();
  const [first, steer] = bubbles();
  expect(first.querySelector(".bubble")!.textContent).toBe("first");
  expect(first.querySelector(".sr-only")!.textContent).toBe("You:");
  expect(caption(first)).toBe("✓ Delivered");
  expect(caption(steer)).toBe("◷ Queued");
  expect(steer.classList.contains("queued")).toBe(true);
  expect(first.querySelector('[data-track="transcript.fork"]')).not.toBeNull();

  event(3, "user_input_delivered", { seq: 2 });
  await render();
  expect(caption(bubbles()[1])).toBe("✓ Delivered");
});
