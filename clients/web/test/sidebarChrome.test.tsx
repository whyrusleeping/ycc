// The sidebar's glanceable chrome: the subscription allowance meter on the
// Usage entry (most constrained window, the 80% warning, signed-out accounts,
// hidden without accounts) and the one-line live-sessions strip.
import { create } from "@bufbuild/protobuf";
import { renderToStaticMarkup } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { describe, expect, it } from "vitest";
import { SubscriptionUsageAccountSchema, SubscriptionUsageWindowSchema } from "../src/gen/ycc/v1/ycc_pb";
import { ALLOWANCE_WARN_PERCENT, allowanceSummary, type AllowanceSummary } from "../src/features/usage/model";
import { UsageNavItem } from "../src/features/usage/SidebarMeter";
import { coordinationLine } from "../src/features/coordination/model";

const NOW = Date.parse("2026-12-08T12:00:00Z");
const inHours = (h: number) => BigInt(Math.round(NOW / 1000 + h * 3600));
const win = (label: string, usedPercent: number, resetsAtUnix = inHours(2)) =>
  create(SubscriptionUsageWindowSchema, { id: label, label, usedPercent, resetsAtUnix });
const acct = (o: Record<string, unknown>) => create(SubscriptionUsageAccountSchema, { provider: "anthropic", accountId: "default", poolStatus: "active", ...o });

describe("allowanceSummary", () => {
  it("is omitted without subscription accounts or anything to report", () => {
    expect(allowanceSummary(undefined, NOW)).toBeNull();
    expect(allowanceSummary([], NOW)).toBeNull();
    // Configured, but the provider reports no window (allowance unavailable).
    expect(allowanceSummary([acct({ state: "unavailable", message: "no data" })], NOW)).toBeNull();
    // Only disabled accounts: not in use.
    expect(allowanceSummary([acct({ poolStatus: "disabled", windows: [win("5-hour", 95)] })], NOW)).toBeNull();
  });

  it("shows the most constrained live window across the accounts in use", () => {
    const s = allowanceSummary(
      [
        acct({ windows: [win("5-hour", 22), win("7-day", 41)] }),
        acct({ accountId: "work", label: "Work", windows: [win("5-hour", 64, inHours(3.5))] }),
        acct({ provider: "openai", poolStatus: "disabled", windows: [win("weekly", 99)] }),
      ],
      NOW,
    )!;
    expect(s).toMatchObject({ percent: 64, account: "Anthropic · Work", window: "5-hour", tone: "ok", alert: false, needsLogin: [] });
    expect(s.title).toBe("Subscription allowance — Anthropic · Work 5-hour: 64% used, resets in 3h 30m");
  });

  it("ignores a window whose reset has passed", () => {
    const s = allowanceSummary([acct({ windows: [win("5-hour", 97, inHours(-0.5)), win("7-day", 30, 0n)] })], NOW)!;
    expect(s.percent).toBe(30);
    expect(s.window).toBe("7-day");
    expect(s.title).not.toContain("resets");
  });

  it(`warns from ${ALLOWANCE_WARN_PERCENT}% and marks a full window over`, () => {
    const at = (p: number) => allowanceSummary([acct({ windows: [win("7-day", p)] })], NOW)!;
    expect(at(79.4)).toMatchObject({ tone: "ok", alert: false });
    expect(at(80)).toMatchObject({ tone: "warn", alert: true });
    expect(at(99)).toMatchObject({ tone: "warn", alert: true });
    expect(at(100)).toMatchObject({ tone: "over", alert: true });
    // Out-of-range reports are clamped.
    expect(at(140).percent).toBe(100);
    expect(at(Number.NaN).percent).toBe(0);
  });

  it("flags accounts that need a login, even with no window to show", () => {
    const s = allowanceSummary([acct({ poolStatus: "auth_failed", windows: [win("5-hour", 12)] })], NOW)!;
    expect(s).toMatchObject({ percent: null, tone: "ok", alert: true, needsLogin: ["Anthropic"] });
    expect(s.title).toBe("Subscription allowance — Anthropic needs a login");
    const both = allowanceSummary(
      [
        acct({ windows: [win("7-day", 50)] }),
        acct({ provider: "openai", poolStatus: "no_credentials" }),
        acct({ accountId: "work", poolStatus: "auth_failed" }),
      ],
      NOW,
    )!;
    expect(both).toMatchObject({ percent: 50, alert: true, needsLogin: ["Openai", "Anthropic · work"] });
    expect(both.title).toContain("· Openai, Anthropic · work need a login");
  });
});

describe("UsageNavItem", () => {
  const render = (summary: AllowanceSummary | null) =>
    renderToStaticMarkup(
      <MemoryRouter>
        <UsageNavItem to="/usage" label="Usage" summary={summary} />
      </MemoryRouter>,
    );
  const summary = (accounts: Parameters<typeof allowanceSummary>[0]) => allowanceSummary(accounts, NOW);

  it("is the plain icon link without an allowance", () => {
    const markup = render(null);
    expect(markup).toContain('aria-label="Usage"');
    expect(markup).toContain('href="/usage"');
    expect(markup).not.toContain("nav-meter");
    expect(markup).not.toContain("nav-dot");
  });

  it("fills a quiet meter below the warning threshold", () => {
    const markup = render(summary([acct({ windows: [win("7-day", 42)] })]));
    expect(markup).toContain('class="nav-meter tone-ok"');
    expect(markup).toContain("width:42%");
    expect(markup).toContain("Usage. Subscription allowance — Anthropic 7-day: 42% used");
    expect(markup).not.toContain("nav-dot");
  });

  it("adds a warning dot at the threshold and an attention dot when full or signed out", () => {
    expect(render(summary([acct({ windows: [win("7-day", 85)] })]))).toContain('class="nav-dot tone-warn"');
    expect(render(summary([acct({ windows: [win("7-day", 100)] })]))).toContain('class="nav-dot tone-attention"');
    const signedOut = render(summary([acct({ poolStatus: "auth_failed" })]));
    expect(signedOut).toContain('class="nav-dot tone-attention"');
    expect(signedOut).not.toContain("nav-meter");
  });

  it("keeps a sliver of fill visible at 0%", () => {
    expect(render(summary([acct({ windows: [win("7-day", 0)] })]))).toContain("width:4%");
  });
});

describe("coordinationLine", () => {
  const line = (o: Partial<Parameters<typeof coordinationLine>[0]>) =>
    coordinationLine({ on: true, loaded: true, sessions: 0, notices: 0, leases: 0, ...o });

  it("shows only what is relevant", () => {
    expect(line({ loaded: false, sessions: 3 })).toBeNull();
    expect(line({})).toBeNull();
    expect(line({ sessions: 1 })).toEqual({ state: "1 live", tone: "idle" });
    expect(line({ sessions: 3, leases: 1, notices: 2 })).toEqual({ state: "3 live · 1 lease · 2 notices", tone: "waiting" });
    expect(line({ notices: 1 })).toEqual({ state: "1 notice", tone: "waiting" });
  });

  it("with coordination off, shows only held leases", () => {
    expect(line({ on: false, loaded: false })).toBeNull();
    expect(line({ on: false, sessions: 4 })).toBeNull();
    expect(line({ on: false, leases: 2 })).toEqual({ state: "2 leases", tone: "idle" });
  });
});
