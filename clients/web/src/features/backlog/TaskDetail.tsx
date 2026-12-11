// Task detail (backlog pane or inspector): GetTask with the markdown body and
// work log, in-place status changes (promoting proposed → todo is one click and
// never waits on a session: UpdateTask takes only the backlog store lock), the
// task's dependencies and focused sessions as links, the editor for the
// user-maintained frontmatter and body, and a confirmed delete. A failed save keeps the draft and
// shows why; a successful one replaces local state with the daemon's response.
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent, type ReactNode } from "react";
import { Link, useLocation, useNavigate } from "react-router";
import type { BacklogTaskSummary, TaskDetail } from "../../gen/ycc/v1/ycc_pb";
import { client, errorMessage, isUnauthorized } from "../../api/client";
import { authStore } from "../../api/auth";
import { installTask, queryKeys, useBacklog, useProjects, useSessionFeed, useTask } from "../../api/queries";
import { paths } from "../../app/paths";
import { useAction, type AppAction } from "../../app/actions";
import { Markdown } from "../markdown/Markdown";
import { FileLinksProvider, type FileLinkHandler } from "../files/FileRef";
import { InspectorHandoffLink, useInspector } from "../inspector/inspector";
import { CopyButton } from "../../ui/CopyButton";
import { ConfirmDialog } from "../../ui/ConfirmDialog";
import { toast } from "../../ui/toast";
import { track, useFlow } from "../../app/analytics";
import { displayTitle, lifecycleLabel, lifecycleTone, taskIds } from "../sessions/feed";
import {
  blockedLabel,
  deferredTitle,
  deferredUntil,
  isActionable,
  isOpenOwnerTask,
  normalizeTaskId,
  splitWorkLog,
  statusLabel,
  TASK_STATUSES,
  taskIdFromPath,
  untilText,
  type TaskStatus,
} from "./model";
import {
  changedFields,
  conflictMessage,
  draftFrom,
  draftStore,
  planSave,
  validateDraft,
  type DraftField,
  type OpenDraft,
  type TaskDraft,
} from "./draft";
import { OwnerTag, PriorityBadge, StatusPill, TaskLink } from "./parts";
import { ownerChatPrompt, OwnerTaskResponse } from "./YourTasks";
import { HeldBadge } from "../coordination/parts";

function handleAuth(err: unknown): boolean {
  if (isUnauthorized(err)) {
    authStore.expire();
    return true;
  }
  return false;
}

/** Change a task's status; resolves to the canonical detail (or null on failure, already reported). */
export async function changeTaskStatus(
  qc: ReturnType<typeof useQueryClient>,
  project: string,
  id: string,
  status: TaskStatus,
): Promise<TaskDetail | null> {
  try {
    const resp = await client.updateTask({ project, id, status });
    if (!resp.task) return null;
    installTask(qc, project, resp.task);
    return resp.task;
  } catch (err) {
    if (!handleAuth(err)) toast(`Couldn’t change task ${id} to ${statusLabel(status)}: ${errorMessage(err)}`, "error", { op: "backlog.status", err });
    return null;
  }
}

export function TaskDetailView({
  project,
  taskId,
  variant,
  onClose,
}: {
  project: string;
  taskId: string;
  variant: "pane" | "inspector";
  onClose?: () => void;
}) {
  const id = normalizeTaskId(taskId);
  const q = useTask(project, id);
  const backlog = useBacklog(project);
  const projects = useProjects();
  const qc = useQueryClient();
  const location = useLocation();
  const navigate = useNavigate();
  const [open, setOpen] = useState<OpenDraft | null>(() => draftStore.get(project, id) ?? null);
  const [statusBusy, setStatusBusy] = useState<string | null>(null);
  const [starting, setStarting] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [respondFocus, setRespondFocus] = useState(0);
  const [deleting, setDeleting] = useState(false);

  const summary = backlog.data?.find((t) => t.id === id);
  const task = q.data;
  const inInspector = variant === "inspector";

  const projectPath = projects.data?.find((p) => p.name === project)?.path ?? "";
  const inspector = useInspector();
  const showFile = inInspector ? inspector.push : inspector.open;
  const links = useMemo<FileLinkHandler>(
    () => ({
      // Task bodies live in backlog/: relative links (sibling tasks) resolve there.
      context: { project, sessionId: "", baseDirectory: "backlog", absoluteRoots: projectPath ? [projectPath] : [] },
      route: (ref) => {
        const target = taskIdFromPath(ref.path);
        return target ? paths.task(project, target) : null;
      },
      // Any other file opens in the viewer beside the task.
      open: (ref) =>
        showFile({ kind: "file", project, sessionId: "", path: ref.path, isDirectory: ref.isDirectory, lines: ref.lines }),
    }),
    [project, projectPath, showFile],
  );

  const setStatus = async (status: TaskStatus) => {
    if (statusBusy) return;
    const current = task ?? summary;
    if (status === "done" && current && isOpenOwnerTask(current)) {
      // The user completes an owner task inline below its body.
      setRespondFocus((n) => n + 1);
      return;
    }
    setStatusBusy(status);
    await changeTaskStatus(qc, project, id, status);
    setStatusBusy(null);
  };

  const startOwnerChat = async (t: TaskDetail) => {
    if (starting) return;
    setStarting(true);
    try {
      const prompt = ownerChatPrompt({ id: t.id, title: t.title, unblocks: dependents.map((d) => d.id) });
      const resp = await client.startSession({ project, mode: "chat", prompt });
      void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
      navigate(paths.session(project, resp.sessionId));
    } catch (err) {
      if (!handleAuth(err)) toast(`Couldn’t start chat for ${t.id}: ${errorMessage(err)}`, "error", { op: "task.owner_chat", err });
    } finally {
      setStarting(false);
    }
  };

  const startWork = async (t: TaskDetail) => {
    if (starting) return;
    setStarting(true);
    try {
      const prompt = `Work on task ${t.id}${t.title ? `: ${t.title}` : ""}.`;
      const resp = await client.startSession({ project, mode: "work", prompt });
      void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
      navigate(paths.session(project, resp.sessionId));
    } catch (err) {
      if (!handleAuth(err)) toast(`Couldn’t start work on ${t.id}: ${errorMessage(err)}`, "error", { op: "task.start_work", err });
    } finally {
      setStarting(false);
    }
  };

  const beginEdit = () => {
    if (!task) return;
    const next = { base: task, draft: draftFrom(task) };
    draftStore.set(project, id, next);
    setOpen(next);
  };
  const endEdit = () => {
    draftStore.delete(project, id);
    setOpen(null);
  };

  // Open tasks that lose this dependency (the daemon edits them; done tasks keep theirs).
  const dependents = (backlog.data ?? []).filter(
    (t) => t.status.toLowerCase() !== "done" && t.dependsOn.some((d) => normalizeTaskId(d) === id),
  );

  const deleteTask = async () => {
    if (deleting) return;
    setDeleting(true);
    try {
      await client.deleteTask({ project, id });
      // Close before dropping the cached detail so this view never refetches a missing task.
      if (inInspector) inspector.close();
      else onClose?.();
      draftStore.delete(project, id);
      qc.setQueryData<BacklogTaskSummary[]>(queryKeys.backlog(project), (list) => list?.filter((t) => t.id !== id));
      qc.removeQueries({ queryKey: queryKeys.task(project, id) });
      void qc.invalidateQueries({ queryKey: queryKeys.backlog(project) });
      // Dependents' depends_on changed; refresh them when next shown.
      void qc.invalidateQueries({ queryKey: ["task", project], refetchType: "none" });
      toast(`Deleted task ${id}.`, "info");
    } catch (err) {
      if (!handleAuth(err)) toast(`Couldn’t delete task ${id}: ${errorMessage(err)}`, "error", { op: "task.delete", err });
    } finally {
      setDeleting(false);
    }
  };

  // Focus the inline response composer when linked via #respond once loaded.
  const openOwnerLoaded = !!task && isOpenOwnerTask(task);
  useEffect(() => {
    if (openOwnerLoaded && location.hash === "#respond") {
      setRespondFocus((n) => n + 1);
    }
  }, [openOwnerLoaded, location.hash, project, id]);

  // Palette actions for the task on screen (the latest handlers, stable registrations).
  const latest = useRef({ startWork, startOwnerChat, beginEdit, setStatus });
  latest.current = { startWork, startOwnerChat, beginEdit, setStatus };
  const liveStatus = (task ?? summary)?.status.toLowerCase() ?? "";
  const canStart = !!task && liveStatus !== "done" && liveStatus !== "proposed" && !isOpenOwnerTask(task) && !starting;
  const canOwnerChat = openOwnerLoaded && !starting;
  const canEdit = !!task && !open;
  useAction(
    useMemo<AppAction | null>(
      () =>
        canStart
          ? {
              id: `task.startWork:${project}:${id}`,
              title: `${liveStatus === "in_review" ? "Continue" : "Start"} work on task ${id}`,
              group: "Backlog",
              keywords: "session work",
              run: () => task && void latest.current.startWork(task),
            }
          : canOwnerChat
            ? {
                id: `task.ownerChat:${project}:${id}`,
                title: `Chat about task ${id}`,
                group: "Backlog",
                keywords: "session owner chat",
                run: () => task && void latest.current.startOwnerChat(task),
              }
            : null,
      [canStart, canOwnerChat, liveStatus, project, id, task],
    ),
  );
  useAction(
    useMemo<AppAction | null>(
      () => (canEdit ? { id: `task.edit:${project}:${id}`, title: `Edit task ${id}`, group: "Backlog", run: () => latest.current.beginEdit() } : null),
      [canEdit, project, id],
    ),
  );
  useAction(
    useMemo<AppAction | null>(
      () =>
        liveStatus === "proposed"
          ? { id: `task.promote:${project}:${id}`, title: `Promote task ${id} to todo`, group: "Backlog", keywords: "accept", run: () => void latest.current.setStatus("todo") }
          : null,
      [liveStatus, project, id],
    ),
  );

  if (q.isError && !task) {
    const notFound = /not found|no such/i.test(errorMessage(q.error));
    return (
      <div className="task-detail">
        <TaskTopBar id={id} variant={variant} project={project} onClose={onClose} />
        <p className="error" role="alert">{notFound ? `Task ${id} was not found in this backlog.` : errorMessage(q.error)}</p>
        <button type="button" className="btn small" onClick={() => void q.refetch()}>
          Retry
        </button>
      </div>
    );
  }

  // Header fields come from the backlog row while the detail loads.
  const header = task ?? summary;
  if (!header) {
    return (
      <div className="task-detail">
        <TaskTopBar id={id} variant={variant} project={project} onClose={onClose} />
        <p className="muted">Loading task…</p>
      </div>
    );
  }
  const status = header.status.toLowerCase();
  const blocked = blockedLabel(header);
  // The holder follows the polled backlog row (as the table and board do), so
  // an open pane notices a claim or release; the detail's covers a row not yet loaded.
  const holder = summary ? summary.heldBy : header.heldBy;
  const actionable = isActionable({ status: header.status, ready: header.ready, heldBy: holder, assignee: header.assignee });
  const openOwner = isOpenOwnerTask(header);
  const until = deferredUntil(header);

  return (
    <div className={`task-detail variant-${variant}`}>
      <TaskTopBar id={id} variant={variant} project={project} onClose={onClose}>
        {!open && task && (
          <button
            type="button"
            className="btn small"
            onClick={beginEdit}
            title="Edit title, priority, dependencies, spec refs, and body"
            data-track="task.edit"
          >
            Edit
          </button>
        )}
        {!open && task && (
          <button
            type="button"
            className="btn ghost small danger-text"
            disabled={deleting}
            onClick={() => setConfirmDelete(true)}
            title="Delete this task from the backlog"
            data-track="task.delete"
          >
            {deleting ? "Deleting…" : "Delete"}
          </button>
        )}
      </TaskTopBar>
      <ConfirmDialog
        open={confirmDelete}
        title={`Delete task ${id}?`}
        body={
          `“${header.title || "(untitled)"}” will be removed from the backlog.` +
          (dependents.length
            ? ` ${dependents.length === 1 ? "Task" : "Tasks"} ${dependents.map((t) => t.id).join(", ")} will no longer depend on it.`
            : "")
        }
        confirmLabel="Delete"
        danger
        action="task.delete"
        onCancel={() => setConfirmDelete(false)}
        onConfirm={() => {
          setConfirmDelete(false);
          void deleteTask();
        }}
      />
      <h2 className="task-title">{header.title || "(untitled)"}</h2>
      <div className="task-status-row">
        <StatusPill status={header.status} />
        <PriorityBadge priority={header.priority} />
        <OwnerTag assignee={header.assignee} />
        <HeldBadge project={project} holder={holder} />
        {actionable && (
          <span className="tag ok" title="Accepted work whose dependencies are done: the work loop may pick it">
            actionable
          </span>
        )}
        {blocked && <span className="tag warn">blocked by deps</span>}
        {until !== null && (
          <span className="tag" title={deferredTitle(until)}>
            deferred · {untilText(until)}
          </span>
        )}
        <label className="status-select">
          <span className="sr-only">Status</span>
          <select
            aria-label="Status"
            value={statusBusy ?? ((TASK_STATUSES as readonly string[]).includes(status) ? status : "")}
            disabled={statusBusy !== null}
            onChange={(e) => {
              const next = e.target.value as TaskStatus;
              if (!next || next === status) return;
              track.action("task.status", "click", { to: next, surface: variant });
              void setStatus(next);
            }}
          >
            {!(TASK_STATUSES as readonly string[]).includes(status) && <option value="">{header.status || "unknown"}</option>}
            {TASK_STATUSES.map((s) => (
              <option key={s} value={s}>
                {statusLabel(s)}
              </option>
            ))}
          </select>
        </label>
        {status === "proposed" && (
          <button
            type="button"
            className="btn primary small"
            disabled={statusBusy !== null}
            data-track="task.promote"
            onClick={() => void setStatus("todo")}
            title="Accept this proposed task into the active backlog (status todo)"
          >
            {statusBusy === "todo" ? "Promoting…" : "Promote to todo"}
          </button>
        )}
        {statusBusy && statusBusy !== "todo" && <span className="muted small">Saving…</span>}
      </div>
      {open ? (
        <TaskEditor
          key={`${project}\u0000${id}`}
          project={project}
          id={id}
          open={open}
          onChange={(next) => {
            draftStore.set(project, id, next);
            setOpen(next);
          }}
          onDone={endEdit}
        />
      ) : (
        <>
          <TaskMeta project={project} task={task} header={header} blocked={blocked} deferred={until} inInspector={inInspector} />
          <FocusedSessions project={project} id={id} />
          {task && status === "in_review" && (
            // In review means the agent handed the task back to a person; say
            // so, rather than offering "start" as the obvious next step.
            <p className="muted small">
              Waiting for your review. Check the notes below, the session that worked on it, and any uncommitted changes. Then set
              the status to Done, or continue work to finish what’s left.
            </p>
          )}
          {task && status !== "done" && status !== "proposed" && !openOwner && (
            <div className="task-actions">
              <button type="button" className="btn primary" disabled={starting} data-track="task.startWork" onClick={() => void startWork(task)}>
                {starting ? "Starting…" : status === "in_review" ? "Continue work on this task" : "Start work on this task"}
              </button>
            </div>
          )}
          {task ? (
            <>
              <FileLinksProvider value={links}>
                <TaskBody body={task.body} />
              </FileLinksProvider>
              {openOwner && (
                <OwnerTaskResponse
                  project={project}
                  id={id}
                  title={task.title}
                  unblocks={dependents.map((d) => d.id)}
                  focusTrigger={respondFocus}
                />
              )}
            </>
          ) : (
            <p className="muted">Loading…</p>
          )}
        </>
      )}
    </div>
  );
}

function TaskTopBar({
  id,
  variant,
  project,
  onClose,
  children,
}: {
  id: string;
  variant: "pane" | "inspector";
  project: string;
  onClose?: () => void;
  children?: ReactNode;
}) {
  return (
    <div className="task-topbar">
      <span className="chip task-id">{id}</span>
      <span className="spacer" />
      {children}
      {variant === "inspector" && (
        <InspectorHandoffLink to={paths.task(project, id)} className="btn ghost small" title="Open this task in the backlog browser">
          Open in backlog
        </InspectorHandoffLink>
      )}
      {variant === "pane" && onClose && (
        <button type="button" className="btn ghost small" onClick={onClose} aria-label="Close task" title="Close (Esc)">
          ×
        </button>
      )}
    </div>
  );
}

function TaskMeta({
  project,
  task,
  header,
  blocked,
  deferred,
  inInspector,
}: {
  project: string;
  task: TaskDetail | undefined;
  header: { dependsOn: string[]; blockedBy: string[] };
  blocked: string | null;
  deferred: number | null;
  inInspector: boolean;
}) {
  const backlog = useBacklog(project);
  const byId = new Map((backlog.data ?? []).map((t) => [t.id, t]));
  const blocking = new Set(header.blockedBy.map(normalizeTaskId));
  return (
    <dl className="task-meta">
      {header.dependsOn.length > 0 && (
        <>
          <dt>Depends on</dt>
          <dd className="dep-list">
            {header.dependsOn.map((dep) => {
              const nid = normalizeTaskId(dep);
              const row = byId.get(nid);
              return (
                <span key={dep} className={`dep${blocking.has(nid) ? " blocking" : ""}`}>
                  <TaskLink project={project} id={nid} inInspector={inInspector} title={row ? `${nid}: ${row.title}` : undefined}>
                    {nid}
                  </TaskLink>
                  {row ? <span className="dep-title">{row.title}</span> : <span className="dep-title muted">not in backlog</span>}
                  {row && <StatusPill status={row.status} />}
                </span>
              );
            })}
          </dd>
        </>
      )}
      {blocked && (
        <>
          <dt>Readiness</dt>
          <dd className="warn">{blocked}</dd>
        </>
      )}
      {deferred !== null && (
        <>
          <dt>Deferred until</dt>
          <dd title={deferredTitle(deferred)}>
            {new Date(deferred).toLocaleString()} ({untilText(deferred)})
          </dd>
        </>
      )}
      {task && task.specRefs.length > 0 && (
        <>
          <dt>Spec refs</dt>
          <dd>
            <ul className="spec-refs">
              {task.specRefs.map((r) => (
                <li key={r}>{r}</li>
              ))}
            </ul>
          </dd>
        </>
      )}
      {task?.created && (
        <>
          <dt>Created</dt>
          <dd>{task.created}</dd>
        </>
      )}
      {task?.updated && (
        <>
          <dt>Updated</dt>
          <dd>{task.updated}</dd>
        </>
      )}
      {task?.path && (
        <>
          <dt>File</dt>
          <dd className="task-path">
            <span className="mono" title={task.path}>
              {task.path.split("/").slice(-2).join("/")}
            </span>{" "}
            <CopyButton text={task.path} title="Copy the task file path" what="task_path" />
          </dd>
        </>
      )}
    </dl>
  );
}

/** Live sessions whose task focus includes this task (usually one). */
function FocusedSessions({ project, id }: { project: string; id: string }) {
  const { feed } = useSessionFeed(null);
  const rows = (feed?.rows ?? []).filter(
    (r) =>
      (project === "" || r.project === project) &&
      taskIds(r.session).some((t) => normalizeTaskId(t) === id),
  );
  if (!rows.length) return null;
  return (
    <div className="focused-sessions">
      <div className="label">Sessions focused on this task</div>
      <ul>
        {rows.slice(0, 6).map((r) => (
          <li key={r.session.sessionId}>
            <Link to={paths.session(r.project, r.session.sessionId)}>{displayTitle(r.session)}</Link>{" "}
            {lifecycleLabel(r.session) && <span className={`badge badge-${lifecycleTone(r.session)}`}>{lifecycleLabel(r.session)}</span>}
          </li>
        ))}
      </ul>
    </div>
  );
}

function TaskBody({ body }: { body: string }) {
  const { main, workLog } = splitWorkLog(body);
  return (
    <div className="task-body">
      {main.trim() ? <Markdown text={main} /> : <p className="muted">No description.</p>}
      {workLog !== null && (
        <details className="work-log" open>
          <summary>Work log</summary>
          {workLog.trim() ? <Markdown text={workLog} /> : <p className="muted small">No entries yet.</p>}
        </details>
      )}
    </div>
  );
}

interface SaveState {
  busy: boolean;
  error: string | null;
  conflict: { fields: DraftField[]; current: TaskDetail } | null;
}

function TaskEditor({
  project,
  id,
  open,
  onChange,
  onDone,
}: {
  project: string;
  id: string;
  open: OpenDraft;
  onChange: (next: OpenDraft) => void;
  onDone: () => void;
}) {
  const qc = useQueryClient();
  const [state, setState] = useState<SaveState>({ busy: false, error: null, conflict: null });
  const [confirmDiscard, setConfirmDiscard] = useState(false);
  const { draft, base } = open;
  const dirty = changedFields(base, draft).length > 0;
  const invalid = validateDraft(draft, id);
  useFlow("task_edit");

  const set = <K extends keyof TaskDraft>(key: K, value: TaskDraft[K]) => onChange({ base, draft: { ...draft, [key]: value } });

  // A validation/RPC error is about the draft that was sent: clear it once the
  // user edits. A conflict stays visible until the next save decides again.
  useEffect(() => {
    setState((s) => (s.error && !s.conflict ? { ...s, error: null } : s));
  }, [draft]);

  const save = async (force = false) => {
    if (state.busy) return;
    setState({ busy: true, error: null, conflict: null });
    let current: TaskDetail | null = null;
    try {
      current = (await client.getTask({ project, id })).task ?? null;
      if (current) qc.setQueryData(queryKeys.task(project, id), current);
    } catch (err) {
      if (handleAuth(err)) return;
      // The update below reports the real problem (missing task, daemon down).
    }
    const plan = planSave({ project, id, base, current, draft, force });
    switch (plan.kind) {
      case "invalid":
        track.error("task.save", "invalid");
        setState({ busy: false, error: plan.message, conflict: null });
        return;
      case "noop":
        track.submit("task_edit", { changed: false });
        setState({ busy: false, error: null, conflict: null });
        onDone();
        return;
      case "conflict":
        track.error("task.save", "conflict");
        setState({ busy: false, error: conflictMessage(id, plan.fields), conflict: { fields: plan.fields, current: plan.current } });
        return;
      case "save":
        break;
    }
    try {
      const resp = await client.updateTask(plan.request);
      if (!resp.task) throw new Error("The daemon returned no task.");
      installTask(qc, project, resp.task);
      track.submit("task_edit", { changed: true, force });
      setState({ busy: false, error: null, conflict: null });
      onDone();
      toast(`Saved task ${id}.`, "info");
    } catch (err) {
      if (handleAuth(err)) return;
      track.error("task.save", err);
      setState({ busy: false, error: `Not saved: ${errorMessage(err)} Your draft is kept.`, conflict: null });
    }
  };

  const discardForCurrent = () => {
    const current = state.conflict?.current;
    setState({ busy: false, error: null, conflict: null });
    if (current) qc.setQueryData(queryKeys.task(project, id), current);
    onDone();
  };

  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    void save(false);
  };
  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey) && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void save(false);
    }
  };

  return (
    <form className="task-editor" onSubmit={onSubmit} onKeyDown={onKeyDown} aria-label={`Edit task ${id}`}>
      {state.error && (
        <div className={`banner ${state.conflict ? "warn" : "error"}`} role="alert">
          <div>{state.error}</div>
          {state.conflict && (
            <div className="banner-actions">
              <button type="button" className="btn small danger" onClick={() => void save(true)} disabled={state.busy}>
                Overwrite with my draft
              </button>
              <button type="button" className="btn small" onClick={discardForCurrent} disabled={state.busy}>
                Discard my draft, load theirs
              </button>
            </div>
          )}
        </div>
      )}
      <label className="field-label">
        Title
        <input
          className="field"
          value={draft.title}
          onChange={(e) => set("title", e.target.value)}
          aria-invalid={!draft.title.trim()}
          autoFocus
        />
      </label>
      <div className="editor-row">
        <label className="field-label">
          Priority
          <select value={draft.priority} onChange={(e) => set("priority", Number(e.target.value))}>
            {[1, 2, 3, 4, 5].map((p) => (
              <option key={p} value={p}>
                P{p}
                {p === 1 ? " · highest" : p === 5 ? " · lowest" : ""}
              </option>
            ))}
          </select>
        </label>
        <label className="field-label grow">
          Depends on
          <input
            className="field mono"
            value={draft.dependsOn}
            placeholder="task ids, e.g. 0410, 0411"
            onChange={(e) => set("dependsOn", e.target.value)}
          />
        </label>
      </div>
      <label className="field-label">
        Spec refs <span className="muted small">one per line · a section title, or path#Section</span>
        <textarea rows={2} value={draft.specRefs} onChange={(e) => set("specRefs", e.target.value)} />
      </label>
      <label className="field-label">
        Body <span className="muted small">Markdown · description, acceptance criteria, work log</span>
        <textarea className="mono body-input" rows={18} value={draft.body} onChange={(e) => set("body", e.target.value)} />
      </label>
      <div className="editor-actions">
        <span className="muted small">{invalid ?? (dirty ? "Unsaved changes · Ctrl/⌘+Enter saves" : "No changes")}</span>
        <button type="button" className="btn" disabled={state.busy} onClick={() => (dirty ? setConfirmDiscard(true) : onDone())}>
          Cancel
        </button>
        <button type="submit" className="btn primary" disabled={state.busy}>
          {state.busy ? "Saving…" : "Save"}
        </button>
      </div>
      <ConfirmDialog
        open={confirmDiscard}
        title="Discard your changes?"
        body={`Your unsaved edits to task ${id} will be lost.`}
        confirmLabel="Discard"
        danger
        action="task_edit.discard"
        onCancel={() => setConfirmDiscard(false)}
        onConfirm={() => {
          setConfirmDiscard(false);
          onDone();
        }}
      />
    </form>
  );
}
