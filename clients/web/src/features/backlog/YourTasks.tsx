// "Your tasks": open owner tasks (assignee: owner) across every project — the
// actions only the user can take that agent work waits on — and the dialog
// that completes one with an outcome note (CompleteOwnerTask).
import { useQueryClient } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import { Link } from "react-router";
import { client, errorMessage, isUnauthorized } from "../../api/client";
import { authStore } from "../../api/auth";
import { installTask, useOwnerTasks } from "../../api/queries";
import { paths } from "../../app/paths";
import { track } from "../../app/analytics";
import type { OwnerTask } from "../../gen/ycc/v1/ycc_pb";
import { Modal } from "../../ui/Modal";
import { toast } from "../../ui/toast";
import { PriorityBadge, StatusPill, TaskLink } from "./parts";

/** "3 tasks waiting on you" for the sidebar; null when there are none. */
export function ownerTasksLine(count: number): string | null {
  if (count <= 0) return null;
  return `${count} ${count === 1 ? "task" : "tasks"} waiting on you`;
}

/** The sidebar's "waiting on you" indicator: shown while owner tasks are open. */
export function YourTasksBanner() {
  const owner = useOwnerTasks();
  const line = ownerTasksLine(owner.data?.tasks.length ?? 0);
  if (!line) return null;
  return (
    <Link to={paths.yours()} className="health-banner tone-warn your-tasks-banner" role="status" title="Open Your tasks" data-track="sidebar.your_tasks">
      <span className="health-banner-mark" aria-hidden="true" />
      <span className="health-banner-text">{line}</span>
    </Link>
  );
}

export function YourTasksPage() {
  const owner = useOwnerTasks();
  const [completing, setCompleting] = useState<OwnerTask | null>(null);
  const tasks = owner.data?.tasks ?? [];
  return (
    <div className="page your-tasks-page">
      <header className="page-head">
        <h1>Your tasks</h1>
      </header>
      <p className="muted small">
        Things only you can do that agent work is waiting on, most-blocking first. Mark one done with a short note; the
        tasks waiting on it become ready.
      </p>
      {owner.data?.errors.map((e) => (
        <p key={e} className="error small">
          {e}
        </p>
      ))}
      {owner.isPending ? (
        <p className="muted">Loading…</p>
      ) : owner.isError ? (
        <p className="error">{errorMessage(owner.error)}</p>
      ) : tasks.length === 0 ? (
        <div className="empty-state">
          <p>Nothing is waiting on you.</p>
        </div>
      ) : (
        <ul className="your-tasks-list">
          {tasks.map((t) => (
            <li key={`${t.project}/${t.id}`} className="your-task">
              <div className="your-task-head">
                <span className="tag">{t.project}</span>
                <TaskLink project={t.project} id={t.id} className="task-id-link mono" />
                <Link to={paths.task(t.project, t.id)} className="your-task-title">
                  {t.title || "(untitled)"}
                </Link>
                <StatusPill status={t.status} />
                <PriorityBadge priority={t.priority} />
                <button type="button" className="btn small primary your-task-done" onClick={() => setCompleting(t)} data-track="your_tasks.done">
                  Done…
                </button>
              </div>
              {t.unblocks.length > 0 ? (
                <div className="your-task-unblocks small">
                  <span className="muted">
                    Unblocks {t.unblocks.length} {t.unblocks.length === 1 ? "task" : "tasks"}:
                  </span>
                  {t.unblocks.map((d) => (
                    <span key={d.id} className="your-task-dependent">
                      <TaskLink project={t.project} id={d.id} className="dep-chip" title={`${d.id} ${d.title} (${d.status})`} />
                      <span className="muted">{d.title}</span>
                    </span>
                  ))}
                </div>
              ) : (
                <div className="muted small">No open task depends on it.</div>
              )}
            </li>
          ))}
        </ul>
      )}
      <CompleteOwnerTaskDialog
        project={completing?.project ?? ""}
        id={completing?.id ?? ""}
        title={completing?.title ?? ""}
        open={completing !== null}
        onClose={() => setCompleting(null)}
      />
    </div>
  );
}

/** Marks an owner task done with the user's outcome note. */
export function CompleteOwnerTaskDialog({
  project,
  id,
  title,
  open,
  onClose,
}: {
  project: string;
  id: string;
  title: string;
  open: boolean;
  onClose: () => void;
}) {
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const qc = useQueryClient();
  const close = () => {
    if (busy) return;
    setNote("");
    setError(null);
    onClose();
  };
  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    if (!note.trim()) {
      setError("Add a short note on what you did.");
      track.error("your_tasks.complete", "required");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const resp = await client.completeOwnerTask({ project, id, note: note.trim() });
      track.submit("complete_owner_task");
      if (resp.task) installTask(qc, project, resp.task);
      toast(`Task ${id} done`, "info");
      setNote("");
      onClose();
    } catch (err) {
      if (isUnauthorized(err)) {
        authStore.expire();
        return;
      }
      track.error("your_tasks.complete", err);
      setError(`Not completed: ${errorMessage(err)}`);
    } finally {
      setBusy(false);
    }
  };
  return (
    <Modal open={open} onClose={close} title={`Done: ${id}`} className="task-form-dialog" view="complete_owner_task" flow="complete_owner_task">
      <form
        className="task-editor"
        onSubmit={(e) => void submit(e)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) {
            e.preventDefault();
            void submit();
          }
        }}
      >
        <p className="muted small">
          {project} · {title}
        </p>
        {error && (
          <div className="banner error" role="alert">
            {error}
          </div>
        )}
        <label className="field-label">
          Outcome note <span className="muted small">what you did, for the agents waiting on it</span>
          <textarea rows={5} value={note} onChange={(e) => setNote(e.target.value)} autoFocus />
        </label>
        <p className="muted small">
          Name credentials by their environment variable (set with <code>ycc token set KEY_ENV</code>), never their values.
        </p>
        <div className="editor-actions">
          <span className="muted small">Ctrl/⌘+Enter marks it done</span>
          <button type="button" className="btn ghost" onClick={close} disabled={busy}>
            Cancel
          </button>
          <button type="submit" className="btn primary" disabled={busy}>
            {busy ? "Saving…" : "Mark done"}
          </button>
        </div>
      </form>
    </Modal>
  );
}
