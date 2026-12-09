// The new-session page: which project (asked when starting from the unscoped
// Recent feed, last-viewed project first), then a prompt starting chat. A
// project that needs onboarding is offered the onboarding preset. Option chips
// above the prompt hold project, workstream, plan only, coordinator model and
// thinking, and a more-options panel with mode and subagent model choices.
// The per-session choices and pictures go to StartSession, or with Workstream
// on → SpawnWorkstream (plus an optional task and base ref). On success it
// navigates straight into the live session.
import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { Link, useNavigate } from "react-router";
import { client, errorMessage, isUnauthorized } from "../../api/client";
import { authStore } from "../../api/auth";
import { queryKeys, useBacklog, useModels, useModes, useProjects } from "../../api/queries";
import { paths } from "../../app/paths";
import { track, useFlow, type Via } from "../../app/analytics";
import { lastViewedProject } from "../../app/memory";
import { openAddProject } from "../projects/ProjectDialogs";
import { AttachButton, PictureStrip, filesFrom, loadPictures, revokePictures, useDropZone } from "../attachments/pictures";
import { MAX_PICTURES } from "../attachments/attachments";
import type { Preset } from "../../gen/ycc/v1/ycc_pb";
import { ConfirmDialog } from "../../ui/ConfirmDialog";
import { Icon } from "../../ui/icons";
import { spawnableTasks } from "../workstreams/model";
import { NewSessionDraftStore } from "./drafts";
import { clampThinking, levelsNamed, thinkingTitle } from "../session/settings";
import { ThinkingSelect } from "../session/ThinkingSelect";
import { useTaskMentions } from "../session/TaskMentions";
import {
  applyPreset,
  buildStartRequest,
  buildWorkstreamRequest,
  canStart,
  initialMode,
  initialProject,
  modelChoices,
  planOnlyApplies,
  planOnlyOffered,
  projectChoices,
  promptIsOptional,
  presetNeedsConfirmation,
  suggestedPresets,
  withMode,
  type NewSessionDraft,
} from "./model";

/** The project picker's "Add project…" entry (never a project name: names cannot hold NUL). */
const ADD_PROJECT = "\u0000add";
const draftStore = new NewSessionDraftStore(loadPictures, revokePictures);

export function NewSessionPage({ routeProject }: { routeProject: string | null }) {
  const projects = useProjects();
  const modes = useModes();
  const models = useModels("");
  const qc = useQueryClient();
  const navigate = useNavigate();
  const saved = useSyncExternalStore(draftStore.subscribe, draftStore.getSnapshot);
  const { draft, projectSeeded, starting } = saved;
  const setDraft = draftStore.update;
  const pictures = {
    pictures: draft.pictures,
    loading: saved.pendingPictures > 0,
    error: saved.pictureError,
    full: draft.pictures.length >= MAX_PICTURES,
    add: draftStore.add,
    remove: draftStore.remove,
  };
  const area = useRef<HTMLTextAreaElement>(null);
  const [pendingPreset, setPendingPreset] = useState<Preset | null>(null);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Leaving without starting records new_session.cancel.
  useFlow("new_session");

  // Seed the project once per visit when the list arrives (route project, or
  // the sole one); a project route also retargets a kept draft. Later list
  // refetches must not undo a choice made in the page's own picker.
  const seeded = useRef(false);
  useEffect(() => {
    if ((seeded.current && projectSeeded) || !projects.data) return;
    seeded.current = true;
    const project = initialProject(routeProject, projects.data);
    draftStore.seedProject(project, project === routeProject);
  }, [projects.data, projectSeeded, routeProject]);

  // Keep a valid mode selected: a kept draft's own, else the daemon's default (chat).
  useEffect(() => {
    const list = modes.data?.modes;
    if (!list?.length) return;
    setDraft((d) => (d.mode && list.some((m) => m.name === d.mode) ? d : { ...d, mode: initialMode(list, modes.data?.defaultMode) }));
  }, [modes.data]);

  // A kept draft (or an applied preset) in another mode shows the mode choice.
  const draftMode = draft.mode;
  const defaultModeName = modes.data ? initialMode(modes.data.modes, modes.data.defaultMode) : "";
  useEffect(() => {
    if (draftMode && defaultModeName && draftMode !== defaultModeName) setAdvancedOpen(true);
  }, [draftMode, defaultModeName]);

  const choice = useMemo(() => modelChoices(models.data), [models.data]);
  // Never keep overrides pointing at models that are no longer offered.
  useEffect(() => {
    if (!models.data) return;
    if (draft.model && !choice.models.some((m) => m.name === draft.model)) {
      setDraft((d) => ({ ...d, model: "" }));
    }
    const enabled = new Set(choice.models.map((m) => m.name));
    if (draft.subagentModels?.some((name) => !enabled.has(name))) {
      // A restricted list that loses its last entry still means none, not default.
      setDraft((d) => ({ ...d, subagentModels: d.subagentModels?.filter((name) => enabled.has(name)) }));
    }
  }, [draft.model, draft.subagentModels, models.data, choice.models]);

  // A start error is about the draft that was sent; editing pictures moves on.
  useEffect(() => setError(null), [pictures.pictures]);

  // The coordinator's thinking picker follows the selected (or default) model.
  const runModel = draft.model || choice.defaultModel;
  const thinkingLevels = levelsNamed(runModel, models.data?.models ?? []);
  const savedThinking = runModel === choice.defaultModel ? models.data?.coordinatorThinking ?? "" : "";
  const projectList = projects.data ?? [];
  const asking = projectSeeded && projectList.length > 1 && !draft.project;
  const choices = useMemo(() => projectChoices(projectList, lastViewedProject.get()), [projectList]);
  const presets = suggestedPresets(modes.data?.presets ?? [], projectList, draft.project);
  const full: NewSessionDraft = { ...draft, pictures: pictures.pictures };
  const gate = canStart(full, {
    projectsRegistered: projectList.length,
    defaultDisabled: choice.defaultDisabled,
    starting,
    loadingPictures: pictures.loading,
  });
  const drop = useDropZone((files) => void pictures.add(files), !asking && !starting);
  // The backlog feeds the workstream task picker and `#123` mentions (loaded once one is typed).
  const [mentioning, setMentioning] = useState(false);
  const startMentioning = useCallback(() => setMentioning(true), []);
  const backlog = useBacklog(draft.project, (draft.workstream || mentioning) && draft.project !== "");
  const mentions = useTaskMentions(
    area,
    draft.prompt,
    (prompt) => setDraft((d) => ({ ...d, prompt })),
    draft.project ? { tasks: backlog.data, onWanted: startMentioning } : undefined,
  );
  const tasks = useMemo(() => spawnableTasks(backlog.data ?? []), [backlog.data]);

  useEffect(() => {
    if (!asking) area.current?.focus();
  }, [asking]);

  const start = async (via: Via) => {
    if (!gate.ok || !draftStore.beginStart()) return;
    setError(null);
    try {
      let sessionId: string;
      if (draft.workstream) {
        const resp = await client.spawnWorkstream(buildWorkstreamRequest(full, tasks.find((t) => t.id === draft.taskId)));
        sessionId = resp.workstream?.sessionId ?? "";
        void qc.invalidateQueries({ queryKey: queryKeys.workstreamsAll });
      } else {
        sessionId = (await client.startSession(buildStartRequest(full))).sessionId;
      }
      track.submit("new_session", {
        via,
        mode: draft.mode,
        preset: !!draft.preset,
        prompt: draft.prompt.trim() !== "",
        pictures: pictures.pictures.length > 0,
        model: draft.model ? "override" : "default",
        workstream: draft.workstream,
        plan_only: planOnlyApplies(full),
      });
      if (draft.project) lastViewedProject.set(draft.project);
      draftStore.clear();
      void qc.invalidateQueries({ queryKey: queryKeys.sessionFeedAll });
      navigate(sessionId ? paths.session(draft.project, sessionId) : paths.workstreams(draft.project));
    } catch (err) {
      draftStore.startFailed();
      if (isUnauthorized(err)) {
        authStore.expire();
        return;
      }
      track.error("session.start", err);
      setError(errorMessage(err, "The session could not be started."));
    }
  };

  const loadError = projects.error ?? modes.error;
  if (loadError) {
    return (
      <div className="page">
        <h1>New session</h1>
        <p className="error">{errorMessage(loadError, "Couldn’t load the new-session options.")}</p>
      </div>
    );
  }
  if (!projectSeeded || modes.isPending) {
    return (
      <div className="page">
        <h1>New session</h1>
        <p className="muted">Loading…</p>
      </div>
    );
  }

  const modeList = modes.data?.modes ?? [];
  const selectedMode = modeList.find((m) => m.name === draft.mode);
  const otherMode = !!draft.mode && draft.mode !== defaultModeName;
  const subagentModels = draft.subagentModels;
  const offByDefault = choice.models.filter((m) => m.subagentDisabled).map((m) => m.name);
  const subagentSummary = subagentModels === undefined ? "default" : subagentModels.length ? `${subagentModels.length} selected` : "none";
  // The more-options chip names whatever it holds that is away from its default.
  const moreNotes = [
    otherMode ? selectedMode?.title || draft.mode : "",
    subagentModels !== undefined ? `subagents: ${subagentSummary}` : "",
  ].filter(Boolean);

  return (
    <div className={`new-session${drop.dragging ? " dragging" : ""}`} {...drop.handlers}>
      {drop.dragging && <div className="drop-overlay">Drop pictures to attach them to the opening prompt</div>}
      <header className="page-head new-session-head">
        <h1>New session</h1>
        {draft.project && projectList.length > 1 && <span className="muted">in {draft.project}</span>}
      </header>
      <div className="new-session-body">
        {asking ? (
          <section className="project-ask" aria-labelledby="ask-project">
            <h2 id="ask-project">Which project?</h2>
            <div className="choice-grid">
              {choices.map((name, i) => {
                const info = projectList.find((p) => p.name === name);
                return (
                  <button
                    key={name}
                    type="button"
                    className="choice-card"
                    autoFocus={i === 0}
                    data-track="new_session.pick_project"
                    onClick={() => setDraft((d) => ({ ...d, project: name }))}
                  >
                    <span className="choice-title">{name}</span>
                    {info?.path && <span className="choice-sub mono">{info.path}</span>}
                    {i === 0 && name === lastViewedProject.get() && <span className="tag">last viewed</span>}
                  </button>
                );
              })}
              <button
                type="button"
                className="choice-card add-card"
                data-track="new_session.add_project"
                onClick={() => openAddProject((p) => setDraft((d) => ({ ...d, project: p.name, preset: "", taskId: "" })))}
              >
                <span className="choice-title">+ Add project…</span>
                <span className="choice-sub">Register another workspace on the daemon host</span>
              </button>
            </div>
          </section>
        ) : (
          presets.length > 0 && (
            <section aria-labelledby="presets-heading">
              <h2 id="presets-heading" className="section-label">
                This project isn’t onboarded yet
              </h2>
              <div className="preset-grid">
                {presets.map((p) => (
                  <button
                    key={p.name}
                    type="button"
                    className={`choice-card preset-card${draft.preset === p.name ? " selected" : ""}`}
                    disabled={starting}
                    onClick={() => {
                      track.action("new_session.preset", "click", { mode: p.mode });
                      if (presetNeedsConfirmation(draft, p, modes.data?.presets ?? [])) {
                        setPendingPreset(p);
                      } else {
                        setDraft((d) => applyPreset(d, p));
                        area.current?.focus();
                      }
                    }}
                  >
                    <span className="choice-title">{p.title || p.name}</span>
                    {p.description && <span className="choice-sub clamp-2">{p.description}</span>}
                  </button>
                ))}
              </div>
            </section>
          )
        )}
      </div>
      <form
        className="new-session-composer"
        onSubmit={(e) => {
          e.preventDefault();
          void start("click");
        }}
      >
        {error && (
          <div className="banner error" role="alert">
            {error}
          </div>
        )}
        <div className="option-chips" role="group" aria-label="Session options">
          {projectList.length > 0 && (
            <label className="opt-chip" title="Project">
              <Icon name="files" size={13} />
              <select
                aria-label="Project"
                value={draft.project}
                disabled={starting}
                onChange={(e) => {
                  const value = e.target.value;
                  if (value === ADD_PROJECT) {
                    track.action("new_session.add_project", "click");
                    openAddProject((p) => setDraft((d) => ({ ...d, project: p.name, preset: "", taskId: "" })));
                    return;
                  }
                  setDraft((d) => ({ ...d, project: value, preset: "", taskId: "" }));
                }}
              >
                {!draft.project && <option value="">Choose…</option>}
                {choices.map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
                <option value={ADD_PROJECT}>Add project…</option>
              </select>
            </label>
          )}
          {projectList.length === 0 && (
            <>
              <button
                type="button"
                className="opt-chip"
                disabled={starting}
                title="Register another workspace on the daemon host"
                data-track="new_session.add_project"
                onClick={() => openAddProject((p) => setDraft((d) => ({ ...d, project: p.name, preset: "", taskId: "" })))}
              >
                <Icon name="plus" size={13} />
                Add project…
              </button>
              <span className="chip-note muted" title="No projects are registered; the daemon’s startup workspace is used">
                Default workspace
              </span>
            </>
          )}
          {projectList.length > 0 && (
            <button
              type="button"
              className="opt-chip opt-toggle"
              aria-pressed={draft.workstream}
              disabled={starting}
              title="Separate workstream: run in its own git worktree and branch instead of the project’s checkout"
              onClick={() => {
                const on = !draft.workstream;
                track.action("new_session.workstream", "click", { on });
                setDraft((d) => ({ ...d, workstream: on }));
              }}
            >
              <Icon name="workstreams" size={13} />
              Workstream
            </button>
          )}
          {planOnlyOffered(draft) && (
            <button
              type="button"
              className="opt-chip opt-toggle"
              aria-pressed={draft.planOnly}
              disabled={starting}
              title="The agent investigates, discusses and edits docs, backlog and plans, but not code, until you turn plan only off in the session"
              onClick={() => {
                const on = !draft.planOnly;
                track.action("new_session.plan_only", "click", { on });
                setDraft((d) => ({ ...d, planOnly: on }));
              }}
            >
              <Icon name="plan" size={13} />
              Plan only
            </button>
          )}
          {choice.models.length > 0 && (
            <span className="opt-chip model-chip">
              <Icon name="model" size={13} />
              {choice.showPicker ? (
                <select
                  aria-label="Coordinator model for this session"
                  value={draft.model}
                  disabled={starting}
                  onChange={(e) => {
                    const model = e.target.value;
                    track.action("new_session.model", "click", { model: model ? "override" : "default" });
                    // A picked level moves to one the new model supports.
                    setDraft((d) => ({ ...d, model, thinking: clampThinking(d.thinking, levelsNamed(model || choice.defaultModel, choice.models)) }));
                  }}
                  title="Coordinator model for this session only"
                >
                  {choice.defaultDisabled ? (
                    <option value="">Choose a model…</option>
                  ) : (
                    <option value="">Default{choice.defaultModel ? ` (${choice.defaultModel})` : ""}</option>
                  )}
                  {choice.models.map((m) => (
                    <option key={m.name} value={m.name}>
                      {m.name} · {m.model || m.backend}
                    </option>
                  ))}
                </select>
              ) : (
                <span title="Coordinator model">{choice.defaultModel}</span>
              )}
              <span className="opt-sep" aria-hidden>
                ·
              </span>
              <ThinkingSelect
                label="Coordinator thinking for this session"
                title="Coordinator thinking for this session only; your saved default is unchanged"
                value={draft.thinking}
                levels={thinkingLevels}
                defaultLabel={savedThinking ? `Default (${thinkingTitle(savedThinking)})` : "Default"}
                disabled={starting}
                onChange={(thinking) => {
                  track.action("new_session.thinking", "click", { thinking: thinking || "default" });
                  setDraft((d) => ({ ...d, thinking }));
                }}
              />
            </span>
          )}
          {draft.preset && <span className="tag">preset: {draft.preset}</span>}
          {!asking && (
            <button
              type="button"
              className={`opt-chip more-chip${moreNotes.length ? " changed" : ""}`}
              aria-expanded={advancedOpen}
              aria-controls={advancedOpen ? "new-session-more" : undefined}
              title="More options: mode and subagent models"
              data-track="new_session.advanced"
              onClick={() => setAdvancedOpen((o) => !o)}
            >
              <Icon name="sliders" size={13} />
              <span className="sr-only">More options</span>
              {moreNotes.length > 0 && <span>{moreNotes.join(" · ")}</span>}
            </button>
          )}
        </div>
        {advancedOpen && !asking && (
          <div id="new-session-more" className="new-session-more" role="group" aria-label="More options">
            <div className="mode-grid" role="group" aria-label="Mode">
              {modeList.map((m) => (
                <button
                  key={m.name}
                  type="button"
                  aria-pressed={draft.mode === m.name}
                  className={`choice-card mode-card${draft.mode === m.name ? " selected" : ""}`}
                  disabled={starting}
                  onClick={() => {
                    track.action("new_session.mode", "click", { mode: m.name });
                    setDraft((d) => withMode(d, m.name, modes.data?.presets ?? []));
                  }}
                >
                  <span className="choice-title">{m.title || m.name}</span>
                  {m.description && <span className="choice-sub">{m.description}</span>}
                </button>
              ))}
            </div>
            <fieldset className="settings-reviewers" disabled={starting}>
              <legend>Subagent models</legend>
              <label className="chip-select">
                <span>Allow</span>
                <select
                  aria-label="Subagent model policy"
                  value={subagentModels === undefined ? "default" : "custom"}
                  onChange={(e) => {
                    const custom = e.target.value === "custom";
                    setDraft((d) => ({ ...d, subagentModels: custom ? [] : undefined }));
                  }}
                >
                  <option value="default">{offByDefault.length ? "Default models" : "All enabled models (default)"}</option>
                  <option value="custom">Only selected models</option>
                </select>
              </label>
              <p className="muted small">
                Applies to the spawn_agent tool for this session, not the work mode’s implementer or reviewers.
                {subagentModels === undefined && offByDefault.length > 0 && ` Off by default: ${offByDefault.join(", ")}.`}
                {subagentModels !== undefined && " Leave all models unchecked to turn off this tool."}
              </p>
              {subagentModels !== undefined && (
                choice.models.length > 0 ? (
                  <div role="group" aria-label="Allowed subagent models">
                    {choice.models.map((m) => (
                      <label key={m.name} className="check">
                        <input
                          type="checkbox"
                          checked={subagentModels.includes(m.name)}
                          onChange={(e) => {
                            const checked = e.target.checked;
                            setDraft((d) => {
                              const names = d.subagentModels;
                              if (names === undefined) return d;
                              return { ...d, subagentModels: checked ? [...names, m.name] : names.filter((name) => name !== m.name) };
                            });
                          }}
                        />
                        {m.name}
                        {m.subagentDisabled && <span className="muted"> (off by default)</span>}
                      </label>
                    ))}
                  </div>
                ) : (
                  <p className="muted small">{models.error ? "Couldn’t load models." : models.data ? "No enabled models." : "Loading models…"}</p>
                )
              )}
            </fieldset>
          </div>
        )}
        {draft.workstream && (
          <div className="workstream-options">
            <p className="muted small">
              Gets its own git worktree and branch, so it can’t collide with other sessions; it merges back using the
              project’s integration setting. <Link to={paths.workstreams(draft.project || null)}>Workstreams</Link>
            </p>
            <div className="option-chips">
              <label className="chip-select">
                <span>Task</span>
                <select
                  aria-label="Backlog task for the workstream"
                  value={draft.taskId}
                  disabled={starting || backlog.isPending}
                  onChange={(e) => setDraft((d) => ({ ...d, taskId: e.target.value }))}
                >
                  <option value="">None (optional)</option>
                  {tasks.map((t) => (
                    <option key={t.id} value={t.id}>
                      {t.id} · {t.title}
                    </option>
                  ))}
                </select>
              </label>
              <label className="chip-select">
                <span>Base</span>
                <input
                  className="field mono chip-input"
                  aria-label="Branch or commit to start the workstream from"
                  value={draft.baseRef}
                  disabled={starting}
                  placeholder="HEAD"
                  onChange={(e) => setDraft((d) => ({ ...d, baseRef: e.target.value }))}
                />
              </label>
            </div>
          </div>
        )}
        <PictureStrip pictures={pictures.pictures} onRemove={pictures.remove} disabled={starting} />
        {pictures.error && <p className="error small">{pictures.error}</p>}
        <div className="composer-row">
          {mentions.popover}
          <AttachButton
            onFiles={(f) => {
              track.action("new_session.attach_image", "click", { source: "button" });
              void pictures.add(f);
            }}
            disabled={starting || asking}
            full={pictures.full}
          />
          <textarea
            ref={area}
            rows={3}
            value={draft.prompt}
            disabled={starting || asking}
            aria-label="Opening prompt"
            placeholder={
              asking
                ? "Choose a project first…"
                : promptIsOptional(draft.mode)
                  ? "What should the agent do? (optional — it picks the next ready task) · Enter to start, Shift+Enter for a newline"
                  : "What should the agent do? · Enter to start, Shift+Enter for a newline"
            }
            {...mentions.inputProps}
            onChange={(e) => {
              const prompt = e.target.value;
              setDraft((d) => ({ ...d, prompt }));
              mentions.sync(e.target);
            }}
            onPaste={(e) => {
              const files = filesFrom(e.clipboardData).filter((f) => f.type.startsWith("image/"));
              if (!files.length) return;
              e.preventDefault();
              track.action("new_session.attach_image", "keyboard", { source: "paste" });
              void pictures.add(files);
            }}
            onKeyDown={(e) => {
              if (mentions.onKeyDown(e)) return;
              if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                void start("keyboard");
              }
            }}
          />
          <button type="submit" className="btn primary" disabled={!gate.ok} title={gate.reason}>
            {starting ? "Starting…" : draft.workstream ? "Start workstream" : "Start"}
          </button>
        </div>
        <div className="new-session-foot muted small">
          {!gate.ok && gate.reason && !starting ? gate.reason : "\u00a0"}
          <Link to={routeProject ? paths.project(routeProject) : paths.home()} className="link cancel-link" data-track="new_session.cancel_link">
            Cancel
          </Link>
        </div>
      </form>
      <ConfirmDialog
        open={pendingPreset !== null}
        title="Replace your opening prompt?"
        body="Applying this suggestion will replace your edited prompt and select its mode. Your pictures will be kept."
        confirmLabel="Replace prompt"
        action="new_session.replace_prompt"
        onCancel={() => setPendingPreset(null)}
        onConfirm={() => {
          if (pendingPreset && !starting) setDraft((d) => applyPreset(d, pendingPreset));
          setPendingPreset(null);
          area.current?.focus();
        }}
      />
    </div>
  );
}
