// The sidebar scope follows navigation to another registered project's page,
// but never leaves All.
import { describe, expect, it } from "vitest";
import { scopeAfterNavigation } from "../src/app/scope";

const projects = ["ycc-demo", "vals", "my project"];

describe("scopeAfterNavigation", () => {
  it("moves a project scope to the route's registered project", () => {
    expect(scopeAfterNavigation("ycc-demo", "/p/vals/s/s_1", projects)).toBe("vals");
    expect(scopeAfterNavigation("ycc-demo", "/p/vals/new", projects)).toBe("vals");
    expect(scopeAfterNavigation("vals", "/p/my%20project/backlog/0002", projects)).toBe("my project");
  });

  it("keeps All, routes without a project, and unregistered projects", () => {
    expect(scopeAfterNavigation(null, "/p/vals/s/s_1", projects)).toBeNull();
    expect(scopeAfterNavigation("vals", "/s/s_1", projects)).toBe("vals");
    expect(scopeAfterNavigation("vals", "/settings", projects)).toBe("vals");
    expect(scopeAfterNavigation("vals", "/p/gone/s/s_1", projects)).toBe("vals");
    expect(scopeAfterNavigation("vals", "/p/%E0%A4%A/s/s_1", projects)).toBe("vals");
  });
});
