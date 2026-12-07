// The session surface: header with status and phase-gated controls, the
// transcript, the answer panel for pending questions, and the composer.
// Sending to a persisted session reopens it transparently.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { needsAnthropicReconnect } from "../settings/anthropic";
import { openAnthropicLogin } from "../settings/AnthropicLogin";
import { useQueryClient } from "@tanstack/react-query";
import { queryKeys, useBacklog, useQuickReplies } from "../../api/queries";
import { openQuickReplies } from "../projects/ProjectDialogs";
import { useInspector } from "../inspector/inspector";
import { ConfirmDialog } from "../../ui/ConfirmDialog";
import { AnswerPanel } from "./AnswerPanel";
import { QuestionNotices } from "../coordination/parts";
import { Composer, composerKey, type ComposerHandle } from "./Composer";
import type { SessionController, SessionSnapshot } from "./controller";
import { showsTurnEnd } from "./projection";
import { Transcript } from "./Transcript";
import { useSessionController, useSessionSnapshot } from "./useSession";
import { compactTokenCount, formatSessionDuration, sessionDurationMs, toRevisit } from "../sessions/feed";
import { markSessionDone } from "../sessions/done";
import { DONE_SHORTCUT } from "../../app/shortcuts";
import type { SessionSummary } from "../../gen/ycc/v1/ycc_pb";
import { useDropZone } from "../attachments/pictures";
import { useTranscriptSearch } from "./SearchBar";
import { useRowJump, type RowJumpTarget } from "./rowJump";
import { FileLinksProvider } from "../files/FileRef";
import { useSessionFileLinks } from "../files/links";
import { Link, useNavigate } from "react-router";
import { paths } from "../../app/paths";
import { shortcutLabel, useAction, type AppAction } from "../../app/actions";
import { track } from "../../app/analytics";
import { requestIntent, useIntent } from "../../app/intents";
import { readMarks } from "../sessions/unread";
import { useUserPresent } from "../../ui/useVisible";
import { Icon } from "../../ui/icons";
import { CopyButton } from "../../ui/CopyButton";
import { MenuButton } from "../../ui/Menu";
import { CAPTURE_SHORTCUT_LABEL, openCapture } from "../backlog/CaptureDialog";
import { NewTaskDialog } from "../backlog/NewTaskDialog";
import { useTaskPreview } from "../backlog/TaskPreview";

/**
 * Quick replies answer a finished turn: none while the agent is running (it is
 * steered by typing) or while a pending question has its own answer panel.
 */
export function quickRepliesAllowed(snap: SessionSnapshot): boolean {
  if (snap.mode !== "live") return true;
  return snap.phase.kind !== "running" && !snap.pendingQuestion;
}

/** Header status; null when the session is simply idle (nothing worth saying). */
export function statusText(snap: SessionSnapshot): { text: string; tone: string } | null {
  switch (snap.conn) {
    case "loading":
      return { text: "Loading…", tone: "muted" };
    case "reconnecting":
      return { text: "Reconnecting…", tone: "warn" };
    case "failed":
      return { text: snap.failure ?? "Failed", tone: "error" };
    case "finished":
      if (snap.mode === "persisted") {
        return snap.reopening ? { text: "Starting…", tone: "warn" } : null;
      }
  }
  if (snap.pauseRequested) return { text: "Pausing at next checkpoint…", tone: "warn" };
  // An ask_user gate keeps the durable phase "running"; the agent is idle
  // until someone answers, so say so instead of "Running".
  if (snap.awaitsAnswer && snap.phase.kind === "running") return { text: "Needs your answer", tone: "warn" };
  switch (snap.phase.kind) {
    case "running":
      return { text: "Working", tone: "ok" };
    case "paused":
      return { text: "Paused", tone: "warn" };
    case "idle":
      return snap.awaitingJobs ? { text: "Waiting on background jobs", tone: "ok" } : null;
    case "error":
      return { text: `Error${snap.phase.message ? `: ${snap.phase.message}` : ""}`, tone: "error" };
    case "stopped":
      return { text: "Stopped", tone: "muted" };
  }
}

/** The intent key that asks a session's controls to confirm Stop (palette). */
export function stopIntentKey(sessionId: string) {
  return `session-stop:${sessionId}`;
}

function Controls({ controller, snap }: { controller: SessionController; snap: SessionSnapshot }) {
  const [confirmStop, setConfirmStop] = useState(false);
  useIntent(
    stopIntentKey(controller.sessionId),
    useCallback((what: string) => {
      if (what === "stop") setConfirmStop(true);
    }, []),
  );
  if (snap.mode !== "live" || snap.conn === "finished" || snap.conn === "failed") return null;
  const busy = snap.control !== null;
  const pending = snap.control?.kind;
  const phase = snap.phase.kind;
  const buttons = [];
  if (phase === "running" && !snap.pauseRequested) {
    buttons.push(
      <button key="pause" type="button" className="btn" disabled={busy} title="Pause at the next safe checkpoint; an active tool is allowed to finish" data-track="session.interrupt" onClick={() => void controller.interrupt()}>
        {pending === "pause" ? "Requesting pause…" : "Pause"}
      </button>,
    );
  }
  if (snap.pauseRequested) {
    buttons.push(
      <button key="cancel" type="button" className="btn" disabled={busy} data-track="session.cancelPause" onClick={() => void controller.resume()}>
        {pending === "resume" ? "Cancelling…" : "Cancel pause"}
      </button>,
    );
  }
  if (phase === "paused") {
    buttons.push(
      <button key="resume" type="button" className="btn primary" disabled={busy} data-track="session.resume" onClick={() => void controller.resume()}>
        {pending === "resume" ? "Continuing…" : "Continue"}
      </button>,
    );
  }
  if (snap.phase.kind === "error" && needsAnthropicReconnect(snap.phase.message)) {
    buttons.push(
      <button key="anthropic" type="button" className="btn" data-track="session.anthropicLogin" onClick={() => openAnthropicLogin()} title="Sign in to Anthropic again on the daemon">
        Reconnect Anthropic…
      </button>,
    );
  }
  if (snap.phase.kind === "error" && snap.phase.retryable) {
    buttons.push(
      <button key="retry" type="button" className="btn primary" disabled={busy} data-track="session.retry" onClick={() => void controller.retry()}>
        {pending === "retry" ? "Retrying…" : "Retry"}
      </button>,
    );
  }
  const stoppable = phase !== "stopped";
  return (
    <div className="controls">
      {buttons}
      {stoppable && (
        <MenuButton
          className="btn ghost icon-btn"
          ariaLabel="More session actions"
          label={<Icon name="more" />}
          items={[
            snap.rolloverAvailable && phase !== "paused" && {
              id: "session.rollover",
              label: "Roll over coordinator context",
              disabled: busy,
              onSelect: () => void controller.rollover(),
            },
            {
              id: "session.stop",
              label: "Stop session…",
              danger: true,
              disabled: busy,
              onSelect: () => setConfirmStop(true),
            },
          ]}
        />
      )}
      <ConfirmDialog
        open={confirmStop}
        title="Stop this session?"
        body="Stopping terminates the agent and its background jobs instead of waiting for a safe checkpoint. Sending a message later continues the conversation."
        confirmLabel="Stop session"
        danger
        action="session.stop"
        onCancel={() => setConfirmStop(false)}
        onConfirm={() => {
          setConfirmStop(false);
          void controller.stopSession();
        }}
      />
    </div>
  );
}

/** Header readout of how long the session has run since it started. */
function RunningFor({ timing }: { timing: Pick<SessionSummary, "startedAt" | "lastActivity" | "live"> }) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!timing.live) return;
    const t = setInterval(() => setNow(Date.now()), 30_000);
    return () => clearInterval(t);
  }, [timing.live]);
  const ran = sessionDurationMs(timing, now);
  if (ran === null) return null;
  const text = formatSessionDuration(ran);
  return (
    <span className="meta-minor" title={`Started ${new Date(timing.startedAt).toLocaleString()}`}>
      {timing.live ? "up" : "ran"} {text}
    </span>
  );
}

function FocusTaskChip({ project, id }: { project: string; id: string }) {
  const inspector = useInspector();
  const { trigger, preview } = useTaskPreview(project, id);
  const open = inspector.item?.kind === "task" && inspector.item.taskId === id && inspector.item.project === project;
  return (
    <>
      <button
        type="button"
        className={`chip task-chip${open ? " active" : ""}`}
        title={`Task ${id} — open beside the transcript`}
        aria-pressed={open}
        data-track="session.task_chip"
        onClick={() => (open ? inspector.close() : inspector.open({ kind: "task", project, taskId: id }))}
        {...trigger}
      >
        task {id}
      </button>
      {preview}
    </>
  );
}

export function SessionView({
  project,
  sessionId,
  title,
  focusTasks = [],
  mode,
  timing,
  revisit,
  focusRow = null,
}: {
  project: string;
  sessionId: string;
  title: string;
  /** Backlog tasks the session is focused on (from its history summary). */
  focusTasks?: readonly string[];
  /** The session's mode from its history summary, when known. */
  mode?: string;
  /** Start, last activity and liveness from its history summary, when known. */
  timing?: Pick<SessionSummary, "startedAt" | "lastActivity" | "live">;
  /** Its history summary, for the To revisit Done beside the latest reply. */
  revisit?: SessionSummary;
  /** Open scrolled to this row (a session search hit). */
  focusRow?: RowJumpTarget | null;
}) {
  const controller = useSessionController(project, sessionId);
  const snap = useSessionSnapshot(controller);
  const inspector = useInspector();
  const [creatingTask, setCreatingTask] = useState(false);
  const composer = useRef<ComposerHandle>(null);
  const status = statusText(snap);
  const search = useTranscriptSearch(controller, snap.rows);
  const showSearch = search.show;
  const jump = useRowJump(controller, snap.installed, focusRow);
  // File references in the transcript open the viewer in the inspector,
  // resolved against this session's live worktree.
  const fileLinks = useSessionFileLinks(project, sessionId, "main");
  // Ctrl/Cmd-F searches this session's transcript (including history that
  // is not loaded yet) instead of the browser's find-in-page.
  useAction(
    useMemo<AppAction>(
      () => ({
        id: "session.search",
        title: "Search this session’s transcript",
        group: "Session",
        keywords: "find",
        shortcut: { key: "f", mod: true },
        run: showSearch,
      }),
      [showSearch],
    ),
  );
  // Done (To revisit) while the list still holds the reply this view shows.
  const doneQc = useQueryClient();
  const revisitRow = useMemo(
    () => (revisit && toRevisit(revisit) ? { project, session: revisit } : null),
    [project, revisit],
  );
  // Only while the loaded transcript shows the reply that ended the listed
  // turn, so Done never settles a reply this view has not shown.
  const showDone =
    !!revisitRow && showsTurnEnd(snap.rows, Number(revisitRow.session.turnEndSeq)) &&
    snap.phase.kind !== "running" && snap.pendingMessages.length === 0;
  useAction(
    useMemo<AppAction | null>(
      () =>
        revisitRow && showDone
          ? {
              id: "sessions.done",
              title: "Done: take this session off To revisit",
              group: "Sessions",
              keywords: "revisit settle finished",
              shortcut: DONE_SHORTCUT,
              run: () => void markSessionDone(doneQc, revisitRow, "action"),
            }
          : null,
      [doneQc, revisitRow, showDone],
    ),
  );
  // Plan only is a chat guardrail; a session showing it on can always turn it off.
  const planOnlyToggle = mode === "chat" || snap.planOnly;
  useSessionActions(controller, snap, project, sessionId, planOnlyToggle);
  useAction(
    useMemo<AppAction>(
      () => ({
        id: "session.newTask",
        title: "New backlog task (form)…",
        group: "Backlog",
        keywords: "add create todo",
        run: () => setCreatingTask(true),
      }),
      [],
    ),
  );
  // What is on screen is read: keep this session's read mark at the newest
  // event shown (not while the tab is hidden or the window unfocused: nobody
  // is looking, and marking it read would suppress its notification).
  // Streaming moves the stamp many times a second: write at most once a
  // second, and at once when the view goes away.
  const visible = useUserPresent();
  const seen = useRef<{ ts: string; timer: ReturnType<typeof setTimeout> | null }>({ ts: "", timer: null });
  useEffect(() => {
    if (!visible || !snap.installed || !snap.lastEventTimestamp) return;
    const s = seen.current;
    s.ts = snap.lastEventTimestamp;
    if (s.timer) return;
    readMarks.markRead(project, sessionId, s.ts);
    s.timer = setTimeout(() => {
      s.timer = null;
      readMarks.markRead(project, sessionId, s.ts);
    }, 1000);
  }, [visible, snap.installed, snap.lastEventTimestamp, project, sessionId]);
  useEffect(() => {
    const s = seen.current;
    return () => {
      if (s.timer) clearTimeout(s.timer);
      s.timer = null;
      if (s.ts) readMarks.markRead(project, sessionId, s.ts);
      void readMarks.flush();
    };
  }, [project, sessionId]);
  // The session list's status/needs-answer markers follow this session's
  // durable lifecycle: refresh them when it changes.
  const qc = useQueryClient();
  const lifecycleKey = `${snap.mode}|${snap.phase.kind}|${snap.pendingQuestion?.rowId ?? ""}|${snap.awaitingJobs}`;
  const firstLifecycle = useRef(true);
  useEffect(() => {
    if (!snap.installed) return;
    if (firstLifecycle.current) {
      firstLifecycle.current = false;
      return;
    }
    void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
  }, [qc, lifecycleKey, snap.installed]);
  const ctx = snap.contextTokens !== null ? compactTokenCount(snap.contextTokens) : null;
  // A persisted session accepts input too: sending re-opens it transparently.
  const canCompose = snap.mode === "persisted" || (snap.mode === "live" && snap.conn !== "finished");
  // The backlog loads once the user first types a `#123` mention.
  const [mentioning, setMentioning] = useState(false);
  const backlog = useBacklog(project, mentioning && project !== "");
  const startMentioning = useCallback(() => setMentioning(true), []);
  const drop = useDropZone((files) => composer.current?.addFiles(files), canCompose);
  const settingsOpen =
    inspector.item?.kind === "sessionSettings" &&
    inspector.item.project === project &&
    inspector.item.sessionId === sessionId;
  const changesOpen =
    inspector.item?.kind === "workingChanges" &&
    inspector.item.project === project &&
    inspector.item.sessionId === sessionId &&
    !inspector.item.taskId;
  const activityOpen =
    inspector.item?.kind === "activity" && inspector.item.project === project && inspector.item.sessionId === sessionId;

  let placeholder = "Message the agent… (Enter to send, Shift+Enter for a newline)";
  // A persisted log's last phase says nothing about the next turn: keep the default.
  const livePhase = snap.mode === "live";
  if (livePhase && snap.awaitsAnswer) placeholder = "Type an answer to the pending question…";
  else if (livePhase && snap.phase.kind === "paused") placeholder = "Steer the paused session; sending continues it…";
  else if (livePhase && snap.phase.kind === "running") placeholder = "Send a steer — delivered at the next checkpoint…";
  const quickReplyIdle = quickRepliesAllowed(snap);
  const quickReplyData = useQuickReplies(project, canCompose).data;
  const quickReplies = useMemo(
    () =>
      quickReplyData && [
        ...quickReplyData.global.map((r) => ({ label: r.label, text: r.text, kind: r.id || "global" })),
        ...quickReplyData.project.map((r) => ({ label: r.label, text: r.text, kind: "project" })),
      ],
    [quickReplyData],
  );

  return (
    <div className={`session${drop.dragging ? " dragging" : ""}`} {...drop.handlers}>
      {drop.dragging && <div className="drop-overlay">Drop pictures to attach them</div>}
      <header className="session-head">
        <div className="session-title">
          <h1 title={title}>{title}</h1>
          <div className="session-meta">
            {status && <span className={`status status-${status.tone}`}>{status.text}</span>}
            {snap.planOnly && (
              <span className="chip plan-only-chip" title="Plan only: the agent investigates and edits docs, backlog and plans, but not code">
                <Icon name="plan" size={12} />
                Plan only
              </span>
            )}
            {project && <span>{project}</span>}
            {focusTasks.map((id) => (
              <FocusTaskChip key={id} project={project} id={id} />
            ))}
            {timing && <RunningFor timing={timing} />}
            {snap.coordinatorModel && <span className="meta-minor">{snap.coordinatorModel}</span>}
            {ctx && (
              <span className="meta-minor" title="Context the coordinator is carrying">
                {ctx} ctx
              </span>
            )}
            <CopyButton text={sessionId} label={sessionId} className="session-id mono" title="Copy the session id" what="session_id" />
          </div>
        </div>
        <div className="session-actions">
          <button
            type="button"
            className={`btn ghost${search.open ? " active" : ""}`}
            title="Search this session (Ctrl/Cmd-F)"
            aria-label="Search"
            aria-pressed={search.open}
            data-track="session.search"
            onClick={() => (search.open ? search.close() : search.show())}
          >
            <Icon name="search" />
            <span className="btn-label">Search</span>
          </button>
          <button
            type="button"
            className={`btn ghost${changesOpen ? " active" : ""}`}
            title="Working changes: the diff in this session’s worktree"
            aria-label="Working changes"
            aria-pressed={changesOpen}
            data-track="session.workingChanges"
            onClick={() =>
              changesOpen ? inspector.close() : inspector.open({ kind: "workingChanges", project, sessionId })
            }
          >
            <Icon name="diff" />
            <span className="btn-label">Changes</span>
          </button>
          <button
            type="button"
            className={`btn ghost${activityOpen ? " active" : ""}`}
            title="Activity: this session’s agents and background jobs, with a timeline and their output"
            aria-label="Activity"
            aria-pressed={activityOpen}
            data-track="session.activity"
            onClick={() => (activityOpen ? inspector.close() : inspector.open({ kind: "activity", project, sessionId }))}
          >
            <Icon name="activity" />
            <span className="btn-label">Activity</span>
          </button>
          <Link
            className="btn ghost"
            to={paths.files(project || null, "", { session: sessionId })}
            title="Browse this session’s files (its live worktree)"
            aria-label="Files"
            data-track="session.files"
          >
            <Icon name="files" />
            <span className="btn-label">Files</span>
          </Link>
          <MenuButton
            className="btn ghost"
            ariaLabel="Add a backlog task"
            title={`Add a task to ${project || "this project"}’s backlog without leaving the session`}
            label={
              <>
                <Icon name="plus" />
                <span className="btn-label">Task</span>
              </>
            }
            items={[
              {
                id: "backlog.capture",
                label: "Quick capture…",
                shortcut: CAPTURE_SHORTCUT_LABEL,
                title: "Describe a task in a sentence and let the capture agent write it up",
                onSelect: () => openCapture(project || null, { beside: true }),
              },
              {
                id: "session.newTask",
                label: "New task…",
                title: "Fill in the task form yourself",
                onSelect: () => setCreatingTask(true),
              },
            ]}
          />
          <button
            type="button"
            className={`btn ghost${settingsOpen ? " active" : ""}`}
            aria-pressed={settingsOpen}
            aria-label="Session settings"
            data-track="session.settings"
            title="Thinking, models, context, and usage for this session"
            onClick={() =>
              settingsOpen ? inspector.close() : inspector.open({ kind: "sessionSettings", project, sessionId })
            }
          >
            <Icon name="settings" />
            <span className="btn-label">Settings</span>
          </button>
          <Controls controller={controller} snap={snap} />
        </div>
      </header>
      {snap.conn === "failed" && snap.failure !== "unauthorized" && (
        <div className="banner error">
          {snap.failure}{" "}
          <button type="button" className="link" data-track="session.reconnect" onClick={() => controller.reconnect()}>
            Retry
          </button>
        </div>
      )}
      {jump.seeking && (
        <div className="banner" role="status">
          Loading earlier history to reach the matching message…
        </div>
      )}
      <FileLinksProvider value={fileLinks}>
        <Transcript
          controller={controller}
          snap={snap}
          onEditFailed={(t, pictures) => composer.current?.setDraft(t, pictures)}
          search={search}
          rowJump={jump}
          footer={
            revisitRow && showDone ? (
              <div className="revisit-bar">
                <span className="muted">On your To revisit list</span>
                <button
                  type="button"
                  className="btn ghost small"
                  title={`Take it off To revisit until the agent replies again (${shortcutLabel(DONE_SHORTCUT)})`}
                  onClick={() => {
                    track.action("sessions.done", "click", { from: "session" });
                    void markSessionDone(doneQc, revisitRow, "session");
                  }}
                >
                  ✓ Done
                </button>
              </div>
            ) : undefined
          }
        />
      </FileLinksProvider>
      {snap.mode === "live" && snap.pendingQuestion ? (
        // The panel takes the composer's place: text sent now could only
        // answer the question anyway (the composer keeps its draft).
        // Active project notices sit above it: they may hold the context
        // the question asks about.
        <>
          <QuestionNotices project={project} />
          <AnswerPanel
            key={snap.pendingQuestion.rowId}
            controller={controller}
            question={snap.pendingQuestion}
            inFlight={snap.answerInFlight}
            submitted={snap.answeredRowId === snap.pendingQuestion.rowId}
          />
        </>
      ) : (
        canCompose && (
          <Composer
            ref={composer}
            sessionKey={composerKey(project, sessionId)}
            placeholder={placeholder}
            picturesBlocked={livePhase && snap.awaitsAnswer ? "Answer the pending question before sending pictures." : undefined}
            sendAttrs={{ phase: snap.awaitsAnswer ? "question" : snap.pauseRequested ? "pausing" : snap.phase.kind }}
            onSend={(t, pictures) => void controller.send(t, pictures)}
            quickReplies={quickReplyIdle ? quickReplies : undefined}
            onEditQuickReplies={() => openQuickReplies(project)}
            taskMentions={project ? { tasks: backlog.data, onWanted: startMentioning } : undefined}
            planOnly={
              planOnlyToggle
                ? { on: snap.planOnly, pending: snap.planOnlyPending, onToggle: (on) => void controller.setPlanOnly(on) }
                : undefined
            }
          />
        )
      )}
      <NewTaskDialog
        project={project}
        open={creatingTask}
        onClose={() => setCreatingTask(false)}
        onCreated={(t) => inspector.open({ kind: "task", project, taskId: t.id })}
      />
    </div>
  );
}

/** Register the open session's actions (palette) for its current state. */
function useSessionActions(
  controller: SessionController,
  snap: SessionSnapshot,
  project: string,
  sessionId: string,
  planOnlyToggle: boolean,
) {
  const inspector = useInspector();
  const navigate = useNavigate();
  const live = snap.mode === "live" && snap.conn !== "finished" && snap.conn !== "failed";
  const phase = snap.phase.kind;
  const idle = snap.control === null;
  const can = {
    interrupt: live && idle && phase === "running" && !snap.pauseRequested,
    cancelPause: live && idle && snap.pauseRequested,
    resume: live && idle && phase === "paused",
    retry: live && idle && phase === "error" && snap.phase.kind === "error" && snap.phase.retryable,
    rollover: live && idle && snap.rolloverAvailable && phase !== "paused" && phase !== "stopped",
    stop: live && idle && phase !== "stopped",
    planOnly: planOnlyToggle && !snap.planOnlyPending,
  };
  const g = "Session";
  useAction(
    useMemo(
      () => (can.interrupt ? { id: "session.interrupt", title: "Pause this session at the next safe checkpoint", group: g, keywords: "interrupt pause steer", run: () => void controller.interrupt() } : null),
      [can.interrupt, controller],
    ),
  );
  useAction(
    useMemo(
      () => (can.cancelPause ? { id: "session.cancelPause", title: "Cancel the pending pause", group: g, run: () => void controller.resume() } : null),
      [can.cancelPause, controller],
    ),
  );
  useAction(
    useMemo(
      () => (can.resume ? { id: "session.resume", title: "Continue this paused session", group: g, keywords: "resume", run: () => void controller.resume() } : null),
      [can.resume, controller],
    ),
  );
  useAction(
    useMemo(
      () => (can.retry ? { id: "session.retry", title: "Retry after the error", group: g, run: () => void controller.retry() } : null),
      [can.retry, controller],
    ),
  );
  useAction(
    useMemo(
      () =>
        can.rollover
          ? { id: "session.rollover", title: "Roll over the coordinator context", group: g, keywords: "compact context", run: () => void controller.rollover() }
          : null,
      [can.rollover, controller],
    ),
  );
  useAction(
    useMemo(
      () =>
        can.stop
          ? { id: "session.stop", title: "Stop this session…", group: g, keywords: "terminate kill end", run: () => requestIntent(stopIntentKey(sessionId), "stop") }
          : null,
      [can.stop, sessionId],
    ),
  );
  const planOnlyOn = snap.planOnly;
  useAction(
    useMemo(
      () =>
        can.planOnly
          ? {
              id: "session.planOnly",
              title: planOnlyOn ? "Turn plan only off (let the agent implement)" : "Turn plan only on (no code edits)",
              group: g,
              keywords: "plan mode guardrail docs",
              run: () => void controller.setPlanOnly(!planOnlyOn),
            }
          : null,
      [can.planOnly, planOnlyOn, controller],
    ),
  );
  useAction(
    useMemo(
      () => ({
        id: "session.workingChanges",
        title: "Show this session’s working changes",
        group: g,
        keywords: "diff git",
        run: () => inspector.open({ kind: "workingChanges", project, sessionId }),
      }),
      // eslint-disable-next-line react-hooks/exhaustive-deps
      [inspector.open, project, sessionId],
    ),
  );
  useAction(
    useMemo(
      () => ({
        id: "session.activity",
        title: "Show this session’s agents and background jobs",
        group: g,
        keywords: "activity subagents jobs timeline output",
        run: () => inspector.open({ kind: "activity", project, sessionId }),
      }),
      // eslint-disable-next-line react-hooks/exhaustive-deps
      [inspector.open, project, sessionId],
    ),
  );
  useAction(
    useMemo(
      () => ({
        id: "session.settings",
        title: "Session settings (thinking, models, context, usage)",
        group: g,
        keywords: "thinking model rollover usage",
        run: () => inspector.open({ kind: "sessionSettings", project, sessionId }),
      }),
      // eslint-disable-next-line react-hooks/exhaustive-deps
      [inspector.open, project, sessionId],
    ),
  );
  useAction(
    useMemo(
      () => ({
        id: "session.files",
        title: "Browse this session’s files",
        group: g,
        keywords: "worktree",
        run: () => navigate(paths.files(project || null, "", { session: sessionId })),
      }),
      [navigate, project, sessionId],
    ),
  );
}
