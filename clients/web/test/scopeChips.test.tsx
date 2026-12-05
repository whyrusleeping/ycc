// The sidebar's scope chips: live squares (filled for working sessions, hollow
// for sessions idle and only waiting on their own background jobs), the one
// count beside them, the selected chip, and the recency order.
import { create } from "@bufbuild/protobuf";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { ScopeChips, type ScopeOption } from "../src/features/projects/ScopeChips";
import { projectsByRecency, type Activity } from "../src/features/sessions/activity";
import { SessionSummarySchema } from "../src/gen/ycc/v1/ycc_pb";

const activity = (a: Partial<Activity>): Activity => ({ needsAnswer: 0, unread: 0, active: 0, awaitingJobs: 0, ...a });
const render = (options: ScopeOption[], value: string | null = null, live = false) =>
  renderToStaticMarkup(<ScopeChips options={options} value={value} live={live} onSelect={() => {}} />);
const squares = (markup: string) => [...markup.matchAll(/<span( class="awaiting-jobs")?><\/span>/g)].map((m) => (m[1] ? "hollow" : "filled"));

describe("ScopeChips", () => {
  it("draws working sessions filled and sessions waiting on jobs hollow", () => {
    const markup = render([{ value: "ycc", label: "ycc", activity: activity({ active: 3, awaitingJobs: 1 }) }]);
    expect(squares(markup)).toEqual(["filled", "filled", "hollow"]);
    expect(markup).toContain('aria-label="ycc, 2 working, 1 waiting on jobs"');
  });

  it("does not draw a project with only waiting sessions like a working one", () => {
    const markup = render([{ value: "ycc", label: "ycc", activity: activity({ active: 2, awaitingJobs: 2 }) }]);
    expect(squares(markup)).toEqual(["hollow", "hollow"]);
  });

  it("shows one count, a waiting question before unread, beside the squares", () => {
    const both = render([{ value: "ycc", label: "ycc", activity: activity({ needsAnswer: 2, unread: 5, active: 1 }) }]);
    expect(both).toContain('<span class="scope-chip-count waiting">2</span>');
    expect(both).not.toContain("scope-chip-count unread");
    expect(squares(both)).toEqual(["filled"]);
    const unread = render([{ value: "ycc", label: "ycc", activity: activity({ unread: 5 }) }]);
    expect(unread).toContain('<span class="scope-chip-count unread">5</span>');
    expect(render([{ value: "ycc", label: "ycc", activity: activity({}) }])).not.toContain("scope-chip-cue");
  });

  it("marks the selected chip, and its active-only view", () => {
    const options = [{ value: null, label: "All" }, { value: "ycc", label: "ycc" }];
    expect(render(options, "ycc")).toMatch(/class="scope-chip selected" aria-pressed="true" aria-label="ycc"/);
    expect(render(options, "ycc")).toMatch(/class="scope-chip" aria-pressed="false" aria-label="All projects"/);
    expect(render(options, "ycc", true)).toMatch(/class="scope-chip selected live" aria-pressed="true" aria-label="ycc, active sessions only"/);
  });
});

describe("projectsByRecency", () => {
  const row = (project: string, id: string, minute: number) => ({
    project,
    session: create(SessionSummarySchema, { sessionId: id, lastActivity: `2026-01-01T00:${String(minute).padStart(2, "0")}:00Z` }),
  });

  it("orders projects by their newest session, quiet ones last in registration order", () => {
    const projects = ["quiet-a", "old", "new", "quiet-b"].map((name) => ({ name }));
    const rows = [row("old", "o1", 5), row("new", "n1", 1), row("new", "n2", 9), row("old", "o2", 2)];
    expect(projectsByRecency(projects, rows).map((p) => p.name)).toEqual(["new", "old", "quiet-a", "quiet-b"]);
  });
});
