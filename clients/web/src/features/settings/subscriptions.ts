// Subscription accounts in Settings: status wording and the 7-day limit
// editor's draft (ListSubscriptionAccounts / UpdateSubscriptionAccount).

/** Settings' wording for a pool status (SubscriptionAccount.pool_status). */
const POOL_STATUS: Record<string, { label: string; tone: "" | "live" | "warn" | "error" }> = {
  active: { label: "active", tone: "live" },
  soft_limit: { label: "soft cap", tone: "warn" },
  hard_limit: { label: "hard cap", tone: "error" },
  cooldown: { label: "cooldown", tone: "warn" },
  auth_failed: { label: "needs reconnect", tone: "error" },
  disabled: { label: "disabled", tone: "" },
  no_credentials: { label: "not signed in", tone: "warn" },
};

export function poolStatus(status: string): { label: string; tone: string } {
  return POOL_STATUS[status] ?? { label: status || "unknown", tone: "" };
}

/** An account's display name: its label, else its id. */
export function accountName(a: { id: string; label: string }): string {
  return a.label.trim() || a.id;
}

export interface LimitsDraft {
  soft: string;
  hard: string;
}

/** The editor's text for stored limits; 0 (unset) is empty. */
export function draftLimits(a: { softLimit: number; hardLimit: number }): LimitsDraft {
  const text = (v: number) => (v > 0 ? String(v) : "");
  return { soft: text(a.softLimit), hard: text(a.hardLimit) };
}

/** Parses a limit field: empty is 0 (off); anything else must be 0–100. */
export function parseLimit(text: string): number | null {
  const t = text.trim();
  if (t === "") return 0;
  if (!/^\d+(\.\d+)?$/.test(t)) return null;
  const v = Number(t);
  return v >= 0 && v <= 100 ? v : null;
}

/** Why the draft cannot be saved, or null. */
export function limitsProblem(d: LimitsDraft): string | null {
  const soft = parseLimit(d.soft);
  const hard = parseLimit(d.hard);
  if (soft === null || hard === null) return "Limits are percentages from 0 to 100 (empty or 0 is off).";
  if (soft > 0 && hard > 0 && soft > hard) return "The soft cap can’t be above the hard cap.";
  return null;
}

/** Whether the draft differs from the stored limits. */
export function limitsDirty(d: LimitsDraft, a: { softLimit: number; hardLimit: number }): boolean {
  return parseLimit(d.soft) !== a.softLimit || parseLimit(d.hard) !== a.hardLimit;
}
