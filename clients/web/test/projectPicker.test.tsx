// The project picker's live squares: filled for working sessions, hollow for
// sessions idle and only waiting on their own background jobs.
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { ActivityBadges } from "../src/features/projects/ProjectPicker";

const squares = (markup: string) => [...markup.matchAll(/<span( class="awaiting-jobs")?><\/span>/g)].map((m) => (m[1] ? "hollow" : "filled"));

describe("ActivityBadges", () => {
  it("draws working sessions filled and sessions waiting on jobs hollow", () => {
    const markup = renderToStaticMarkup(<ActivityBadges activity={{ needsAnswer: 0, unread: 0, active: 3, awaitingJobs: 1 }} />);
    expect(squares(markup)).toEqual(["filled", "filled", "hollow"]);
    expect(markup).toContain('title="2 working · 1 waiting on jobs"');
  });

  it("does not draw a project with only waiting sessions like a working one", () => {
    const markup = renderToStaticMarkup(<ActivityBadges activity={{ needsAnswer: 0, unread: 0, active: 2, awaitingJobs: 2 }} />);
    expect(squares(markup)).toEqual(["hollow", "hollow"]);
    expect(markup).toContain('title="2 waiting on jobs"');
  });
});
