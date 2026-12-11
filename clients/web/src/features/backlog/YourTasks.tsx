// "Your tasks": open owner tasks (assignee: owner) across every project — the
// actions only the user can take that agent work waits on — with direct reply
// and one-tap interactive chat sessions.
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState, type FormEvent } from "react";
import { Link, useNavigate } from "react-router";
import { client, errorMessage, isUnauthorized } from "../../api/client";
import { authStore } from "../../api/auth";
import { installTask, queryKeys, useOwnerTasks } from "../../api/queries";
import { paths } from "../../app/paths";
import { track } from "../../app/analytics";
import type { OwnerTask } from "../../gen/ycc/v1/ycc_pb";
import { toast } from "../../ui/toast";
import { PriorityBadge, StatusPill, TaskLink } from "./parts";

/** "3 tasks waiting on you" for the sidebar; null when there are none. */
export function ownerTasksLine(count: number): string | null {
  if (count <= 0) return null;
  return `${count} ${count === 1 ? "task" : "tasks"} waiting on you`;
}

/** Opening prompt for a chat session working through an owner task with an agent. */
export function ownerChatPrompt({
  id,
  title,
  unblocks = [],
  draft = "",
}: {
  id: string;
  title: string;
  unblocks?: string[];
  draft?: string;
}): string {
  const titlePart = title.trim() ? `: ${title.trim()}` : "";
  const depList = unblocks.map((d) => d.trim()).filter(Boolean);
  const unblocksPart = depList.length > 0 ? ` (Unblocks: ${depList.join(", ")}.)` : "";
  const note = draft.trim();
  if (note) {
    return (
      `Owner task ${id}${titlePart}.${unblocksPart}\n\n` +
      `Read task ${id} and any tasks waiting on it, then respond to my note below. ` +
      `Once we settle it, record the outcome on ${id} (status "done" with outcome) or update the waiting tasks as we agree.\n\n` +
      `My note:\n${note}`
    );
  }
  return (
    `Let's work through owner task ${id}${titlePart}.${unblocksPart}\n\n` +
    `Read task ${id} and any tasks waiting on it, then briefly summarize what's needed from me and any options or open questions. ` +
    `Once we settle it, record the outcome on ${id} (status "done" with outcome) or update the waiting tasks as we agree.`
  );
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
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [startingKey, setStartingKey] = useState<string | null>(null);
  const tasks = owner.data?.tasks ?? [];

  const startChat = async (t: OwnerTask) => {
    const key = `${t.project}/${t.id}`;
    if (startingKey !== null) return;
    setStartingKey(key);
    try {
      const prompt = ownerChatPrompt({ id: t.id, title: t.title, unblocks: t.unblocks.map((d) => d.id) });
      const resp = await client.startSession({ project: t.project, mode: "chat", prompt });
      void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
      navigate(paths.session(t.project, resp.sessionId));
    } catch (err) {
      if (isUnauthorized(err)) {
        authStore.expire();
        return;
      }
      toast(`Couldn’t start chat for ${t.id}: ${errorMessage(err)}`, "error", { op: "your_tasks.chat", err });
    } finally {
      setStartingKey(null);
    }
  };

  return (
    <div className="page your-tasks-page">
      <header className="page-head">
        <h1>Your tasks</h1>
      </header>
      <p className="muted small">
        Things only you can do that agent work is waiting on, most-blocking first. Reply with an outcome to unblock waiting
        tasks, or start a chat to work through one with an agent.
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
          {tasks.map((t) => {
            const key = `${t.project}/${t.id}`;
            const starting = startingKey === key;
            return (
              <li key={key} className="your-task">
                <div className="your-task-head">
                  <span className="tag">{t.project}</span>
                  <TaskLink project={t.project} id={t.id} className="task-id-link mono" />
                  <Link to={paths.task(t.project, t.id)} className="your-task-title">
                    {t.title || "(untitled)"}
                  </Link>
                  <StatusPill status={t.status} />
                  <PriorityBadge priority={t.priority} />
                  <div className="your-task-actions">
                    <Link to={`${paths.task(t.project, t.id)}#respond`} className="btn small" data-track="your_tasks.reply">
                      Reply
                    </Link>
                    <button
                      type="button"
                      className="btn small primary"
                      disabled={startingKey !== null}
                      onClick={() => void startChat(t)}
                      data-track="your_tasks.chat"
                    >
                      {starting ? "Starting…" : "Chat"}
                    </button>
                  </div>
                </div>
                {t.summary && <p className="your-task-summary">{t.summary}</p>}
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
            );
          })}
        </ul>
      )}
    </div>
  );
}

/** Inline response composer rendered below an open owner task's body. */
export function OwnerTaskResponse({
  project,
  id,
  title,
  unblocks,
  focusTrigger,
}: {
  project: string;
  id: string;
  title: string;
  unblocks: string[];
  /** Increment to scroll this composer into view and focus its textarea. */
  focusTrigger: number;
}) {
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState<"done" | "chat" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const sectionRef = useRef<HTMLElement>(null);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const qc = useQueryClient();
  const navigate = useNavigate();

  // Reset local draft when switching to another task.
  useEffect(() => {
    setNote("");
    setError(null);
  }, [project, id]);

  useEffect(() => {
    if (focusTrigger <= 0) return;
    sectionRef.current?.scrollIntoView({ behavior: "smooth", block: "nearest" });
    textareaRef.current?.focus();
  }, [focusTrigger]);

  const submitDone = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    if (!note.trim()) {
      setError("Add a short note on your answer or what you did.");
      track.error("your_tasks.complete", "required");
      return;
    }
    setBusy("done");
    setError(null);
    try {
      const resp = await client.completeOwnerTask({ project, id, note: note.trim() });
      if (resp.task) installTask(qc, project, resp.task);
      toast(`Task ${id} done`, "info");
      setNote("");
    } catch (err) {
      if (isUnauthorized(err)) {
        authStore.expire();
        return;
      }
      track.error("your_tasks.complete", err);
      setError(`Not completed: ${errorMessage(err)}`);
    } finally {
      setBusy(null);
    }
  };

  const startChat = async () => {
    if (busy) return;
    setBusy("chat");
    setError(null);
    try {
      const prompt = ownerChatPrompt({ id, title, unblocks, draft: note });
      const resp = await client.startSession({ project, mode: "chat", prompt });
      void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
      navigate(paths.session(project, resp.sessionId));
    } catch (err) {
      if (isUnauthorized(err)) {
        authStore.expire();
        return;
      }
      setError(`Couldn’t start chat: ${errorMessage(err)}`);
    } finally {
      setBusy(null);
    }
  };

  const hasDraft = note.trim().length > 0;

  return (
    <section id="respond" ref={sectionRef} className="owner-response" aria-label="Your response">
      <div className="owner-response-head">
        <h3>Your response</h3>
        <span className="muted small">Reply here to unblock waiting tasks, or work through it in chat.</span>
      </div>
      {error && (
        <div className="banner error" role="alert">
          {error}
        </div>
      )}
      <form
        className="owner-response-form"
        onSubmit={(e) => void submitDone(e)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) {
            e.preventDefault();
            void submitDone();
          }
        }}
      >
        <textarea
          ref={textareaRef}
          rows={4}
          value={note}
          disabled={busy !== null}
          placeholder="Write your answer or what you did…"
          onChange={(e) => {
            setNote(e.target.value);
            if (error) setError(null);
          }}
        />
        <p className="muted small">
          Mark done records your note as the task’s Outcome and unblocks waiting tasks. Name credentials by{" "}
          <code>KEY_ENV</code> (<code>ycc token set KEY_ENV</code>), never values.
        </p>
        <div className="owner-response-actions">
          <button type="submit" className="btn primary" disabled={busy !== null || !hasDraft} data-track="task.owner_done">
            {busy === "done" ? "Saving…" : "Mark done"}
          </button>
          <button type="button" className="btn" disabled={busy !== null} onClick={() => void startChat()} data-track="task.owner_chat">
            {busy === "chat" ? "Starting chat…" : hasDraft ? "Discuss this in chat" : "Chat about this"}
          </button>
          <span className="muted small owner-response-hint">Ctrl/⌘+Enter marks it done</span>
        </div>
      </form>
    </section>
  );
}
