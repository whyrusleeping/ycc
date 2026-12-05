// The sidebar's scope chips: "All" plus every registered project, each
// carrying its live activity, so switching project is one click and every
// project's work in flight shows at a glance. Mirrors the iOS home's
// ScopeChipBar; a narrow sidebar wraps the chips instead of scrolling them
// sideways.
import { useEffect, useRef } from "react";
import { activityDescription, working, type Activity } from "../sessions/activity";

export interface ScopeOption {
  /** null is the daemon-wide feed. */
  value: string | null;
  label: string;
  activity?: Activity;
  /** Extra tooltip text (the project's git sync state). */
  detail?: string;
}

/**
 * A chip's trailing cue, as on iOS: one live square per session with work in
 * flight (filled while working, hollow while idle and only waiting on its own
 * background jobs), then one plain count for the loudest of waiting question >
 * unread.
 */
function ActivityCue({ activity }: { activity: Activity | undefined }) {
  if (!activity) return null;
  const count =
    activity.needsAnswer > 0 ? { n: activity.needsAnswer, tone: "waiting" } : activity.unread > 0 ? { n: activity.unread, tone: "unread" } : null;
  if (!count && activity.active <= 0) return null;
  return (
    <span className="scope-chip-cue" aria-hidden="true">
      {activity.active > 0 && (
        // Columns of three: a full column fits the chip's line height.
        <span className="activity-squares" style={{ gridTemplateRows: `repeat(${Math.min(activity.active, 3)}, 5px)` }}>
          {Array.from({ length: activity.active }, (_, i) => (
            <span key={i} className={i < working(activity) ? undefined : "awaiting-jobs"} />
          ))}
        </span>
      )}
      {count && <span className={`scope-chip-count ${count.tone}`}>{count.n}</span>}
    </span>
  );
}

export function ScopeChips({
  options,
  value,
  live,
  onSelect,
}: {
  options: readonly ScopeOption[];
  value: string | null;
  /** The selected scope lists only its active sessions (a second click toggles it). */
  live: boolean;
  /** Also called for the selected chip; `position` is the chip's index. */
  onSelect: (value: string | null, position: number) => void;
}) {
  const wrap = useRef<HTMLDivElement>(null);
  // A scope chosen elsewhere (palette, route) may sit below the fold of a long chip list.
  useEffect(() => {
    wrap.current?.querySelector<HTMLElement>('[aria-pressed="true"]')?.scrollIntoView?.({ block: "nearest" });
  }, [value]);
  return (
    <div className="scope-chips" role="group" aria-label="Projects" ref={wrap}>
      {options.map((o, i) => {
        const selected = o.value === value;
        const what = activityDescription(o.activity);
        const name = o.value === null ? "All projects" : o.label;
        const hint = selected ? (live ? "Showing active sessions only; click for all of them" : "Click again for active sessions only") : "";
        return (
          <button
            key={o.value ?? ""}
            type="button"
            className={`scope-chip${selected ? " selected" : ""}${selected && live ? " live" : ""}`}
            aria-pressed={selected}
            aria-label={[name, what, selected && live ? "active sessions only" : ""].filter(Boolean).join(", ")}
            title={[what ? `${name}: ${what}` : name, o.detail, hint].filter(Boolean).join("\n")}
            onClick={() => onSelect(o.value, i)}
          >
            <span className="scope-chip-name">{o.label}</span>
            <ActivityCue activity={o.activity} />
          </button>
        );
      })}
    </div>
  );
}
