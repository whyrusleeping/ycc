// The "Since you last looked" card's pure summary (YccKit ProjectDigestSummary parity).
import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { GetProjectDigestResponseSchema, ProjectDigestLoopSchema, ProjectDigestTaskSchema } from "../src/gen/ycc/v1/ycc_pb";
import { digestSummary, loopLine } from "../src/features/projects/digest";

const since = "2026-12-10T12:00:00.000Z";
const task = (id: string, changedAt: string, status = "done", owner = false) =>
  create(ProjectDigestTaskSchema, { id, title: `Task ${id}`, status, changedAt, owner });

describe("digestSummary", () => {
  it("hides the card when nothing changed, even with open owner tasks", () => {
    expect(digestSummary(null)).toBeNull();
    const quiet = create(GetProjectDigestResponseSchema, {
      since,
      changed: false,
      ownerTasks: [task("0009", "2026-12-01T00:00:00.000Z", "todo", true)],
    });
    expect(digestSummary(quiet)).toBeNull();
  });

  it("counts completions, blocks, reviews and only new owner tasks", () => {
    const d = create(GetProjectDigestResponseSchema, {
      since,
      changed: true,
      completed: [task("0002", "2026-12-10T14:00:00.000Z"), task("0001", "2026-12-10T13:00:00.000Z")],
      blocked: [task("0003", "2026-12-10T13:00:00.000Z", "blocked")],
      ownerTasks: [task("0005", "2026-12-10T13:30:00.000Z", "todo", true), task("0004", "2026-12-01T00:00:00.000Z", "todo", true)],
    });
    const s = digestSummary(d)!;
    expect(s.headline).toBe("2 completed · 1 blocked · 1 new for you");
    expect(s.groups.map((g) => [g.key, g.tasks.map((t) => t.id)])).toEqual([
      ["completed", ["0002", "0001"]],
      ["blocked", ["0003"]],
      ["owner", ["0005"]],
    ]);
    expect(s.loop).toBeNull();
  });

  it("falls back to the loop line when the loop is the only change", () => {
    const d = create(GetProjectDigestResponseSchema, {
      since,
      changed: true,
      loop: create(ProjectDigestLoopSchema, { state: "finished", outcome: "backlog drained", sessionsRun: 3, completed: 2 }),
    });
    const s = digestSummary(d)!;
    expect(s.loop).toBe("Work loop finished: backlog drained · 3 sessions, 2 completed");
    expect(s.headline).toBe(s.loop);
  });
});

describe("loopLine", () => {
  it("names a live loop's state", () => {
    expect(loopLine(create(ProjectDigestLoopSchema, { state: "waiting", sessionsRun: 1 }))).toBe("Work loop waiting · 1 session");
    expect(loopLine(create(ProjectDigestLoopSchema, { state: "running" }))).toBe("Work loop running");
  });
});
