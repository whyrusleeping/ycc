// Subscription accounts in Settings: status wording and the priority + 7-day
// limit editor's draft (ListSubscriptionAccounts / UpdateSubscriptionAccount).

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
  priority: string;
  soft: string;
  hard: string;
}

/** The editor's text for stored priority and limits; 0 (default/unset) is empty. */
export function draftLimits(a: { priority?: number; softLimit: number; hardLimit: number }): LimitsDraft {
  const text = (v: number) => (v > 0 ? String(v) : "");
  const pri = a.priority ?? 0;
  return { priority: pri !== 0 ? String(pri) : "", soft: text(a.softLimit), hard: text(a.hardLimit) };
}

const INT32_MIN = -2147483648;
const INT32_MAX = 2147483647;

/** Parses a priority field: empty is 0 (default); otherwise a signed 32-bit integer. */
export function parsePriority(text: string): number | null {
  const t = text.trim();
  if (t === "") return 0;
  if (!/^-?\d+$/.test(t)) return null;
  const v = Number(t);
  if (!Number.isSafeInteger(v) || v < INT32_MIN || v > INT32_MAX) return null;
  return v === 0 ? 0 : v;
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
  if (parsePriority(d.priority) === null) return "Priority must be a whole number (empty or 0 is default; higher runs first).";
  const soft = parseLimit(d.soft);
  const hard = parseLimit(d.hard);
  if (soft === null || hard === null) return "Limits are percentages from 0 to 100 (empty or 0 is off).";
  if (soft > 0 && hard > 0 && soft > hard) return "The soft cap can’t be above the hard cap.";
  return null;
}

/** Whether the draft differs from the stored priority or limits. */
export function limitsDirty(d: LimitsDraft, a: { priority?: number; softLimit: number; hardLimit: number }): boolean {
  return parsePriority(d.priority) !== (a.priority ?? 0) || parseLimit(d.soft) !== a.softLimit || parseLimit(d.hard) !== a.hardLimit;
}
