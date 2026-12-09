// Small shared backlog UI pieces: status pill, priority badge, and task links.
import { Link, type LinkProps } from "react-router";
import type { ReactNode } from "react";
import { paths } from "../../app/paths";
import { plainClick, useInspector } from "../inspector/inspector";
import { statusLabel } from "./model";
import { useTaskPreview } from "./TaskPreview";

export function StatusPill({ status }: { status: string }) {
  const s = status.toLowerCase();
  return <span className={`status-pill st-${s.replace(/[^a-z_]/g, "") || "unknown"}`}>{statusLabel(status)}</span>;
}

/** Marks an owner task (assignee: owner): the user's to do, never the work loop's. */
export function OwnerTag({ assignee }: { assignee?: string }) {
  if (assignee !== "owner") return null;
  return (
    <span className="tag warn owner-tag" title="Owner task: only you can do it; agent tasks that need it depend on it">
      your task
    </span>
  );
}

export function PriorityBadge({ priority }: { priority: number }) {
  if (priority <= 0) return <span className="prio prio-none">—</span>;
  return (
    <span className={`prio prio-${priority}`} title={`Priority ${priority} (1 is highest)`}>
      P{priority}
    </span>
  );
}

/** A task-number link with a preview and ordinary router navigation. */
export function TaskPreviewLink({
  project,
  id,
  children,
  ...props
}: Omit<LinkProps, "to" | "id"> & { project: string; id: string }) {
  const { trigger, preview } = useTaskPreview(project, id);
  return (
    <>
      <Link {...props} to={paths.task(project, id)} {...trigger}>
        {children ?? id}
      </Link>
      {preview}
    </>
  );
}

/**
 * A link to a task. In the inspector, a plain click swaps the inspector to
 * that task (the transcript stays beside it); elsewhere it routes to the
 * backlog. The href is always the real task URL (middle-click, copy link).
 */
export function TaskLink({
  project,
  id,
  inInspector,
  className = "task-link",
  title,
  children,
}: {
  project: string;
  id: string;
  inInspector?: boolean;
  className?: string;
  title?: string;
  children?: ReactNode;
}) {
  const inspector = useInspector();
  return (
    <TaskPreviewLink
      project={project}
      id={id}
      className={className}
      title={title ?? `Open task ${id}`}
      onClick={(e) => {
        e.stopPropagation();
        if (inInspector && plainClick(e)) {
          e.preventDefault();
          inspector.open({ kind: "task", project, taskId: id });
        }
      }}
    >
      {children}
    </TaskPreviewLink>
  );
}
