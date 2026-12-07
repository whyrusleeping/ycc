// Toasts with an action (an Undo) are never merged, so each keeps its own action.
import { afterEach, describe, expect, it, vi } from "vitest";
vi.mock("../src/app/analytics", () => ({ track: { error: vi.fn() } }));
import { currentToasts, dismissToast, toast } from "../src/ui/toast";

afterEach(() => currentToasts().forEach((t) => dismissToast(t.id)));

describe("toast actions", () => {
  it("keeps one Undo per toast even for the same text", () => {
    const a = vi.fn();
    const b = vi.fn();
    toast("Done: Investigate", "info", undefined, { label: "Undo", run: a });
    toast("Done: Investigate", "info", undefined, { label: "Undo", run: b });
    const shown = currentToasts();
    expect(shown).toHaveLength(2);
    shown.forEach((t) => t.action!.run());
    expect(a).toHaveBeenCalledOnce();
    expect(b).toHaveBeenCalledOnce();
  });

  it("still merges plain repeats", () => {
    toast("Saved", "info");
    toast("Saved", "info");
    expect(currentToasts().map((t) => t.count)).toEqual([2]);
  });
});
