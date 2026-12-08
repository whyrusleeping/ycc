// The sidebar's live-sessions strip: one quiet line under the loop and
// workstream lines, a single link to the live sessions view. While the scoped
// project's session coordination is on it counts live sessions, held leases and
// active notices, and only while there are any; while it is off it appears
// only while a session holds a lease (coordinationLine).
import { Link } from "react-router";
import { useLeaseHolders, useProjectNotices } from "../../api/queries";
import { paths } from "../../app/paths";
import { coordinationLine } from "./model";

export function CoordinationSidebarLine({ scope }: { scope: string | null }) {
  const board = useProjectNotices(scope ?? "");
  // With coordination off the line shows only while a session holds a lease.
  const holders = useLeaseHolders(scope ?? "");
  if (!scope) return null;
  const live = board.on ? (board.data?.sessions ?? []) : holders;
  const line = coordinationLine({
    on: board.on,
    loaded: !!board.data,
    sessions: board.data?.sessions.length ?? 0,
    notices: board.data?.notices.length ?? 0,
    leases: live.reduce((n, s) => n + s.leases.length, 0),
  });
  if (!line) return null;
  return (
    <div className="loop-status ws-status coord-status">
      <Link to={paths.coordination(scope)} className="loop-status-head loop-status-link" title={`Live sessions: ${line.state}`} data-track="sidebar.coordination_status.open">
        <span className={`row-gutter loop-mark tone-${line.tone}`} aria-hidden="true" />
        <span className="loop-status-title">Live sessions</span>
        <span className="loop-status-done">{line.state}</span>
      </Link>
    </div>
  );
}
