// The sidebar's Usage entry with a glanceable subscription allowance: a thin
// meter under the icon fills to the most used live window across the accounts
// in use, and a dot flags a window at 80% or more, or an account that needs a
// login. Without subscription accounts (or the RPC) it is the plain icon.
import { NavLink } from "react-router";
import { useSubscriptionUsage } from "../../api/queries";
import { Icon } from "../../ui/icons";
import { allowanceSummary, type AllowanceSummary } from "./model";

export function UsageNavItem({ to, label, summary }: { to: string; label: string; summary: AllowanceSummary | null }) {
  const title = summary ? `${label}\n${summary.title}` : label;
  const aria = summary ? `${label}. ${summary.title}` : label;
  const dot = summary?.alert ? (summary.tone === "over" || summary.needsLogin.length ? "attention" : "warn") : null;
  return (
    <NavLink to={to} className={({ isActive }) => `nav-item nav-usage${isActive ? " active" : ""}`} title={title} aria-label={aria} data-track="sidebar.usage">
      <Icon name="usage" size={17} />
      {summary && summary.percent !== null && (
        <span className={`nav-meter tone-${summary.tone}`} aria-hidden="true">
          <span className="nav-meter-fill" style={{ width: `${Math.max(summary.percent, 4)}%` }} />
        </span>
      )}
      {dot && <span className={`nav-dot tone-${dot}`} aria-hidden="true" />}
    </NavLink>
  );
}

/** The Usage entry fed by the shared (cached, slowly polled) allowance query. */
export function SidebarUsageNavItem({ to, label }: { to: string; label: string }) {
  const subscription = useSubscriptionUsage(true, true);
  return <UsageNavItem to={to} label={label} summary={allowanceSummary(subscription.data)} />;
}
