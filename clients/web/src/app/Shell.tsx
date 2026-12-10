// The desktop shell: sidebar (project scope chips, session list, navigation),
// main pane (the routed surface), and the closable, resizable inspector.
import { Link, NavLink, Outlet, useLocation, useNavigate, useParams } from "react-router";
import { useEffect, useLayoutEffect, useMemo, useRef } from "react";
import { useSessionFeed, useWorkLoops, useWorkstreams } from "../api/queries";
import { InspectorPane } from "../features/inspector/InspectorPane";
import { useInspector } from "../features/inspector/inspector";
import { SessionFilterSelect, SessionList } from "../features/sessions/SessionList";
import { reconnectActiveSessions } from "../features/session/useSession";
import { Toasts, toast } from "../ui/toast";
import { PROJECT_SECTIONS, paths, sectionPath, type ProjectSection } from "./paths";
import { scopeAfterNavigation, useScope } from "./scope";
import { authStore, getToken } from "../api/auth";
import { useQueryClient } from "@tanstack/react-query";
import { track } from "./analytics";
import { registerAction, shortcutLabel, useAction, useActionShortcuts, type AppAction, type Shortcut } from "./actions";
import { CAPTURE_SHORTCUT_LABEL, CaptureDialog, openCapture } from "../features/backlog/CaptureDialog";
import { IS_MAC } from "./platform";
import { canStart, canStop, currentSessionId, loopIndicator, loopState } from "../features/workloop/model";
import { useLoopSessionIds, useLoopWatcher } from "../features/workloop/hooks";
import { LoopStatus } from "../features/workloop/LoopStatus";
import { filterSessions, isInboxSession } from "../features/sessions/attention";
import { setSidebarFilter, useSidebarFilter } from "../features/sessions/listFilter";
import { loopIntentKey } from "../features/workloop/WorkLoopPage";
import { workstreamIndicator } from "../features/workstreams/model";
import { workstreamsIntentKey } from "../features/workstreams/WorkstreamsPage";
import { WorkstreamsSidebarLine } from "../features/workstreams/SidebarLine";
import { CoordinationSidebarLine } from "../features/coordination/SidebarLine";
import { requestIntent } from "./intents";
import { MenuButton } from "../ui/Menu";
import { Icon, type IconName } from "../ui/icons";
import { gitSyncTitle } from "../features/projects/model";
import { ScopeChips, type ScopeOption } from "../features/projects/ScopeChips";
import { ProjectDialogs, openAddProject, openRemoveProject, openRenameProject } from "../features/projects/ProjectDialogs";
import { AnthropicLoginDialog, openAnthropicLogin, openOpenAILogin } from "../features/settings/AnthropicLogin";
import { SETTINGS_INTENT } from "../features/settings/SettingsPage";
import { CommandPalette } from "../features/palette/Palette";
import { HelpOverlay } from "../features/palette/HelpOverlay";
import { openHelp, togglePalette } from "../features/palette/state";
import { useReadMarks } from "../features/sessions/unread";
import { projectActivity, projectsByRecency } from "../features/sessions/activity";
import { adjacentSession, nextNeedsAnswer } from "../features/sessions/navigation";
import { useSessionWatch } from "../features/notify/useSessionWatch";
import { NotificationPrompt, enableFromGesture, sendTestNotification } from "../features/notify/NotifyControls";
import { setNotificationsEnabled, useNotifyState } from "../features/notify/notifier";
import { backlogIntentKey } from "../features/backlog/BacklogPage";
import { memoryIntentKey } from "../features/memory/MemoryPage";
import type { FeedRow } from "../features/sessions/feed";
import { HealthBanner } from "../features/health/HealthPanel";
import { YourTasksBanner } from "../features/backlog/YourTasks";
import { SidebarUsageNavItem } from "../features/usage/SidebarMeter";

/** Shell-owned shortcuts (Alt chords leave text fields alone on macOS, where Option types characters). */
const SHORTCUTS = {
  palette: { key: "k", mod: true },
  help: { key: "?" },
  newSession: { code: "KeyN", alt: true, shift: true, inEditable: !IS_MAC },
  nextSession: { code: "ArrowDown", alt: true, inEditable: !IS_MAC },
  prevSession: { code: "ArrowUp", alt: true, inEditable: !IS_MAC },
  needsAnswer: { code: "KeyA", alt: true, inEditable: !IS_MAC },
  composer: { code: "KeyI", alt: true, inEditable: !IS_MAC },
  inspector: { code: "Backslash", alt: true, inEditable: !IS_MAC },
} satisfies Record<string, Shortcut>;

const SECTION_ICONS: Record<(typeof PROJECT_SECTIONS)[number]["key"], IconName> = {
  backlog: "backlog",
  loop: "loop",
  workstreams: "workstreams",
  watches: "watches",
  usage: "usage",
  files: "files",
  history: "history",
  memory: "memory",
};

/**
 * Rarely used sections live in the footer's More menu rather than the icon row
 * (the palette and their routes reach them as before).
 */
const OVERFLOW_SECTIONS: ReadonlySet<ProjectSection> = new Set(["watches", "history"]);

const PALETTE_LABEL = shortcutLabel(SHORTCUTS.palette);
const NEW_SESSION_LABEL = shortcutLabel(SHORTCUTS.newSession);

/** Focus the pending question's answer box, else the message composer. */
function focusComposer(): boolean {
  const el =
    document.querySelector<HTMLElement>(".answer-panel .answer-q:not([hidden]) :is(.opt, textarea):not([disabled])") ??
    document.querySelector<HTMLElement>(".composer textarea:not([disabled])") ??
    document.querySelector<HTMLElement>(".new-session-composer textarea:not([disabled])");
  if (!el) return false;
  el.focus();
  return true;
}

/** Unread test for list rows: the open session is being read right now. */
function useRowUnread(): (row: FeedRow) => boolean {
  const marks = useReadMarks();
  const { sessionId } = useParams();
  const loopIds = useLoopSessionIds();
  return (row) => row.session.sessionId !== sessionId &&
    isInboxSession(row.session, loopIds.has(row.session.sessionId)) && marks.isUnread(row.session);
}

function ProjectSwitcher() {
  const { scope, setScope } = useScope();
  const { projects } = useSessionFeed(scope);
  const { feed: all } = useSessionFeed(null);
  const isUnread = useRowUnread();
  // Every row: automatic work (loops, grooms) counts as active; isUnread already applies the inbox rule.
  // Rows listed only for To revisit leave the chip counts as they were without it.
  const activity = projectActivity((all?.rows ?? []).filter((r) => !r.revisitOnly), isUnread);
  const navigate = useNavigate();
  const location = useLocation();
  const names = (projects ?? []).map((p) => p.name);
  // A remembered scope whose project was removed falls back to Recent.
  useEffect(() => {
    if (scope && projects && !names.includes(scope)) setScope(null);
  }, [scope, projects, names, setScope]);
  // Arriving at another project's page moves a project scope there. This
  // follows navigation only (once per pathname, after the project list has
  // loaded): a chip chosen while another project's session is open stays.
  const followed = useRef<string | null>(null);
  const projectsKnown = projects !== undefined;
  useEffect(() => {
    if (!projectsKnown || followed.current === location.pathname) return;
    followed.current = location.pathname;
    const next = scopeAfterNavigation(scope, location.pathname, names);
    if (next !== scope) setScope(next);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- a scope change alone must not move the scope
  }, [location.pathname, projectsKnown]);
  // The selected chip is "live" while the sidebar lists only active sessions.
  const live = useSidebarFilter() === "active";
  const options: ScopeOption[] = [
    { value: null, label: "All", activity: activity.total },
    // Most recently active first, as on iOS.
    ...projectsByRecency(projects ?? [], all?.rows ?? []).map((p) => ({
      value: p.name,
      label: p.name,
      activity: activity.byProject.get(p.name),
      detail: gitSyncTitle(p.git),
    })),
  ];
  return (
    <div className="project-switcher-row">
      <div className="project-switcher">
        <ScopeChips
          options={options}
          value={scope}
          live={live}
          onSelect={(next, position) => {
            // The selected chip again flips its list between everything and
            // active sessions only; another chip switches scope, landing on everything.
            if (next === scope) {
              track.action("sidebar.scope_live", "click", { to: live ? "all" : "active" });
              setSidebarFilter(live ? "inbox" : "active");
              return;
            }
            track.action("sidebar.scope", "click", { to: next ? "project" : "all", pos: String(position) });
            if (live) setSidebarFilter("inbox");
            setScope(next);
            // On a list page, follow the scope; elsewhere keep the current view.
            const onList = location.pathname === "/" || /^\/p\/[^/]+\/?$/.test(location.pathname);
            if (onList) navigate(next ? paths.project(next) : paths.home());
            // On the new-session page, retarget the draft at the new project.
            else if (next && /^(\/p\/[^/]+)?\/new\/?$/.test(location.pathname)) navigate(paths.newSession(next));
            // On the backlog, show the new project's backlog (or ask which one).
            else if (/^(\/p\/[^/]+)?\/backlog(\/|$)/.test(location.pathname)) navigate(paths.backlog(next));
            else if (/^(\/p\/[^/]+)?\/loop\/?$/.test(location.pathname)) navigate(paths.loop(next));
            else if (/^(\/p\/[^/]+)?\/workstreams\/?$/.test(location.pathname)) navigate(paths.workstreams(next));
            else if (/^(\/p\/[^/]+)?\/files(\/|$)/.test(location.pathname)) navigate(paths.files(next));
            // Branches differ between projects: the new project's checked-out HEAD.
            else if (/^(\/p\/[^/]+)?\/history\/?$/.test(location.pathname)) navigate(paths.history(next));
            else if (/^(\/p\/[^/]+)?\/(memory|plans)(\/|$)/.test(location.pathname)) navigate(paths.memory(next));
            else if (/^(\/p\/[^/]+)?\/usage\/?$/.test(location.pathname)) navigate(paths.usage(next, location.search));
          }}
        />
      </div>
      <MenuButton
        label="⋯"
        ariaLabel="Project actions"
        className="btn ghost small project-menu-btn"
        items={[
          { id: "projects.add", label: "Add project…", onSelect: () => openAddProject() },
          !!scope && { id: "projects.rename", label: `Rename ${scope}…`, onSelect: () => openRenameProject(scope) },
          !!scope && {
            id: "projects.remove",
            label: `Remove ${scope} from ycc…`,
            danger: true,
            title: "Deregister the project; nothing on disk is deleted",
            onSelect: () => openRemoveProject(scope),
          },
          { id: "projects.manage", label: "Manage projects", onSelect: () => navigate(paths.projects()) },
        ]}
      />
    </div>
  );
}

function Sidebar() {
  const { scope } = useScope();
  const location = useLocation();
  const { sessionId } = useParams();
  const { refresh, isFetching, feed } = useSessionFeed(scope);
  const marks = useReadMarks();
  const isUnread = useRowUnread();
  const unreadRows = (feed?.rows ?? []).filter(isUnread);
  const qc = useQueryClient();
  const loops = useWorkLoops();
  const workstreams = useWorkstreams(scope ?? "");
  // The section links' data-track names are built at run time, so the
  // build-time analytics catalog cannot see them.
  useEffect(() => track.catalog(PROJECT_SECTIONS.map((s) => ({ kind: "action", name: `sidebar.${s.key}` }))), []);
  // Scoped: that project's activity; Recent: every project's.
  const loopBadge = loopIndicator(loops.filter((l) => scope === null || l.project === scope).map((l) => l.loop));
  const wsBadge = workstreamIndicator(workstreams.data);
  const sidebarFilter = useSidebarFilter();
  const navigate = useNavigate();
  const overflow = PROJECT_SECTIONS.filter((s) => OVERFLOW_SECTIONS.has(s.key));
  // The More button reads as active while one of its sections is open.
  const overflowActive = location.pathname.replace(/\/$/, "") === paths.hostPerformance() || overflow.some((s) => new RegExp(`^(/p/[^/]+)?/${s.key}(/|$)`).test(location.pathname));
  return (
    <nav className="sidebar" aria-label="Sidebar">
      <div className="sidebar-top">
        {/* Home is the full session list of the current scope. */}
        <Link to={scope ? paths.project(scope) : paths.home()} className="brand" title={scope ? `All ${scope} sessions` : "All sessions"} data-track="sidebar.home">
          ycc
        </Link>
        <span className="sidebar-top-actions">
          <button
            type="button"
            className="btn ghost small icon-btn sidebar-search"
            title={`Jump to anything, run any action (${PALETTE_LABEL})`}
            aria-label="Open the command palette"
            data-track="sidebar.palette"
            onClick={() => togglePalette()}
          >
            <Icon name="search" size={15} />
          </button>
          <Link
            to={paths.newSession(scope)}
            className="btn primary small"
            title={`Start a new session (${NEW_SESSION_LABEL})`}
            data-track="sidebar.new_session"
          >
            <Icon name="plus" size={14} /> New session
          </Link>
        </span>
      </div>
      <ProjectSwitcher />
      <LoopStatus scope={scope} />
      <WorkstreamsSidebarLine scope={scope} />
      <CoordinationSidebarLine scope={scope} />
      <div className="sidebar-heading">
        <SessionFilterSelect value={sidebarFilter} onChange={setSidebarFilter} sidebar />
        <span className="sidebar-heading-actions">
          {unreadRows.length > 0 && (
            <button
              type="button"
              className="btn ghost small mark-all-read"
              data-track="sidebar.mark_all_read"
              onClick={() => marks.markAllRead(unreadRows)}
              title={`Mark all ${unreadRows.length} unread ${unreadRows.length === 1 ? "session" : "sessions"} read`}
              aria-label={`Mark all ${unreadRows.length} unread ${unreadRows.length === 1 ? "session" : "sessions"} read`}
            >
              <span className="activity-badge unread" aria-hidden="true">{unreadRows.length}</span>
              <span className="mark-all-read-label" aria-hidden="true">Mark read</span>
            </button>
          )}
          <button
            type="button"
            className="btn ghost small"
            onClick={refresh}
            disabled={isFetching}
            data-track="sidebar.refresh"
            title="Refresh"
            aria-label="Refresh sessions"
          >
            <Icon name="refresh" size={13} />
          </button>
        </span>
      </div>
      <div className="sidebar-list">
        <SessionList scope={scope} activeSessionId={sessionId} variant="sidebar" />
      </div>
      <NotificationPrompt />
      <YourTasksBanner />
      <HealthBanner />
      {/* One row of labelled icons: the session list keeps the height. */}
      <div className="sidebar-nav">
        {PROJECT_SECTIONS.filter((s) => !OVERFLOW_SECTIONS.has(s.key)).map((s) => {
          // Backlog, work loop, and workstreams ask for a project when unscoped; other sections need one.
          const to = sectionPath(s.key, scope);
          const badge = s.key === "loop" ? loopBadge : s.key === "workstreams" ? wsBadge : null;
          const label = badge ? `${s.label}: ${badge.title}` : s.label;
          // Memory & plans covers the plan library's routes too.
          const plansActive = s.key === "memory" && /^\/p\/[^/]+\/plans(\/|$)/.test(location.pathname);
          // Usage carries the subscription allowance meter.
          if (s.key === "usage" && to) return <SidebarUsageNavItem key={s.key} to={to} label={s.label} />;
          return to ? (
            <NavLink
              key={s.key}
              to={to}
              className={({ isActive }) => `nav-item${isActive || plansActive ? " active" : ""}`}
              title={label}
              aria-label={label}
              data-track={`sidebar.${s.key}`}
            >
              <Icon name={SECTION_ICONS[s.key]} size={17} />
              {badge && <span className={`nav-dot tone-${badge.tone}`} aria-hidden="true" />}
            </NavLink>
          ) : (
            <span key={s.key} className="nav-item disabled" title={`${s.label}: choose a project first`} aria-label={`${s.label}: choose a project first`}>
              <Icon name={SECTION_ICONS[s.key]} size={17} />
            </span>
          );
        })}
        <span className="nav-sep" aria-hidden="true" />
        <NavLink to={paths.settings()} className="nav-item" title="Settings" aria-label="Settings" data-track="sidebar.settings">
          <Icon name="settings" size={17} />
        </NavLink>
        <MenuButton
          label={<Icon name="more" size={17} />}
          ariaLabel="More"
          title="More: watches, history, host performance, keyboard shortcuts"
          className={`btn ghost nav-item nav-more${overflowActive ? " active" : ""}`}
          items={[
            ...overflow.map((s) => {
              const to = sectionPath(s.key, scope);
              return {
                id: `sidebar.${s.key}`,
                label: s.label,
                disabled: !to,
                title: to ? undefined : `${s.label}: choose a project first`,
                onSelect: () => {
                  if (to) navigate(to);
                },
              };
            }),
            { id: "hostPerformance.open", label: "Host performance", onSelect: () => navigate(paths.hostPerformance()) },
            { id: "help.open", label: "Keyboard shortcuts", shortcut: "?", onSelect: () => openHelp() },
            !!getToken() && {
              id: "auth.signOut",
              label: "Forget token and sign out",
              onSelect: () => {
                qc.clear();
                authStore.forgetToken();
              },
            },
          ]}
        />
      </div>
    </nav>
  );
}

/** App-wide actions the shell owns (the command palette lists the same registry). */
function useShellActions() {
  const { scope } = useScope();
  const { project, sessionId } = useParams();
  const navigate = useNavigate();
  const target = project ?? scope;
  // In a session, the captured task opens beside the transcript.
  const inSession = !!sessionId;
  const loops = useWorkLoops();
  const capture = useMemo<AppAction>(
    () => ({
      id: "backlog.capture",
      title: "Quick capture a backlog item…",
      group: "Backlog",
      // Option+letter types characters on macOS: leave text fields alone there.
      shortcut: { code: "KeyN", alt: true, label: CAPTURE_SHORTCUT_LABEL, inEditable: !IS_MAC },
      run: () => openCapture(target ?? null, { beside: inSession }),
    }),
    [target, inSession],
  );
  useAction(capture);
  // Work-loop and workstream actions need a project: the route's, else the sidebar scope.
  const state = loopState(target ? loops.find((l) => l.project === target)?.loop : null);
  const loopStartable = !!target && canStart(state);
  const loopStoppable = !!target && canStop(state);
  const startLoop = useMemo<AppAction | null>(
    () =>
      target && loopStartable
        ? {
            id: "loop.start",
            title: `Start the work loop in ${target}…`,
            group: "Work loop",
            run: () => {
              requestIntent(loopIntentKey(target), "start");
              navigate(paths.loop(target));
            },
          }
        : null,
    [target, loopStartable, navigate],
  );
  const stopLoop = useMemo<AppAction | null>(
    () =>
      target && loopStoppable
        ? {
            id: "loop.stop",
            title: `Stop the work loop in ${target}…`,
            group: "Work loop",
            run: () => {
              requestIntent(loopIntentKey(target), "stop");
              navigate(paths.loop(target));
            },
          }
        : null,
    [target, loopStoppable, navigate],
  );
  const spawn = useMemo<AppAction | null>(
    () =>
      target
        ? {
            id: "workstreams.spawn",
            title: `Spawn a workstream in ${target}…`,
            group: "Workstreams",
            run: () => {
              requestIntent(workstreamsIntentKey(target), "spawn");
              navigate(paths.workstreams(target));
            },
          }
        : null,
    [target, navigate],
  );
  const addProject = useMemo<AppAction>(
    () => ({ id: "projects.add", title: "Add a project…", group: "Projects", run: () => openAddProject() }),
    [],
  );
  const manageProjects = useMemo<AppAction>(
    () => ({ id: "projects.manage", title: "Manage projects", group: "Projects", run: () => navigate(paths.projects()) }),
    [navigate],
  );
  const openFiles = useMemo<AppAction>(
    () => ({
      id: "files.open",
      title: target ? `Browse files in ${target}` : "Browse project files…",
      group: "Files",
      run: () => navigate(paths.files(target ?? null)),
    }),
    [target, navigate],
  );
  const openMemory = useMemo<AppAction>(
    () => ({
      id: "memory.open",
      title: target ? `Open memory & plans for ${target}` : "Open project memory & plans…",
      group: "Memory",
      run: () => navigate(paths.memory(target ?? null)),
    }),
    [target, navigate],
  );
  const openUsage = useMemo<AppAction>(
    () => ({
      id: "usage.open",
      title: target ? `Open usage for ${target}` : "Open usage (all projects)",
      group: "Usage",
      run: () => navigate(paths.usage(target ?? null)),
    }),
    [target, navigate],
  );
  const openUsageAll = useMemo<AppAction | null>(
    () =>
      target
        ? { id: "usage.openAll", title: "Open usage across all projects", group: "Usage", run: () => navigate(paths.usage(null)) }
        : null,
    [target, navigate],
  );
  const openSettings = useMemo<AppAction>(
    () => ({ id: "settings.open", title: "Open settings", group: "Settings", run: () => navigate(paths.settings()) }),
    [navigate],
  );
  const addModel = useMemo<AppAction>(
    () => ({
      id: "settings.addModel",
      title: "Add a model…",
      group: "Settings",
      run: () => {
        requestIntent(SETTINGS_INTENT, "addModel");
        navigate(paths.settings("models"));
      },
    }),
    [navigate],
  );
  const reviewTiers = useMemo<AppAction>(
    () => ({ id: "settings.reviewTiers", title: "Edit review tiers", group: "Settings", run: () => navigate(paths.settings("reviews")) }),
    [navigate],
  );
  const anthropicLogin = useMemo<AppAction>(
    () => ({ id: "settings.anthropicLogin", title: "Connect / reconnect Claude subscription…", group: "Settings", run: () => openAnthropicLogin() }),
    [],
  );
  const openaiLogin = useMemo<AppAction>(
    () => ({ id: "settings.openaiLogin", title: "Connect / reconnect ChatGPT subscription…", group: "Settings", run: () => openOpenAILogin() }),
    [],
  );
  const openPlans = useMemo<AppAction | null>(
    () => (target ? { id: "plans.open", title: `Open the plan library of ${target}`, group: "Memory", run: () => navigate(paths.plans(target)) } : null),
    [target, navigate],
  );
  const groom = useMemo<AppAction | null>(
    () =>
      target
        ? {
            id: "memory.groom",
            title: `Groom memory in ${target} now`,
            group: "Memory",
            keywords: "memory-groom prune",
            run: () => {
              requestIntent(memoryIntentKey(target), "groom");
              navigate(paths.memory(target));
            },
          }
        : null,
    [target, navigate],
  );
  const openBacklog = useMemo<AppAction>(
    () => ({ id: "backlog.open", title: target ? `Open the backlog of ${target}` : "Open a backlog…", group: "Backlog", run: () => navigate(paths.backlog(target ?? null)) }),
    [target, navigate],
  );
  const newTask = useMemo<AppAction | null>(
    () =>
      target
        ? {
            id: "backlog.newTask",
            title: `New task in ${target}…`,
            group: "Backlog",
            keywords: "create add",
            run: () => {
              requestIntent(backlogIntentKey(target), "newTask");
              navigate(paths.backlog(target));
            },
          }
        : null,
    [target, navigate],
  );
  const openLoop = useMemo<AppAction>(
    () => ({ id: "loop.open", title: target ? `Open the work loop of ${target}` : "Open a work loop…", group: "Work loop", run: () => navigate(paths.loop(target ?? null)) }),
    [target, navigate],
  );
  const loopSession = target ? currentSessionId(loops.find((l) => l.project === target)?.loop) : "";
  const followLoop = useMemo<AppAction | null>(
    () =>
      target && loopSession
        ? {
            id: "loop.follow",
            title: `Follow the work loop’s live session in ${target}`,
            group: "Work loop",
            run: () => navigate(paths.session(target, loopSession)),
          }
        : null,
    [target, loopSession, navigate],
  );
  const openWorkstreams = useMemo<AppAction>(
    () => ({
      id: "workstreams.open",
      title: target ? `Open the workstreams of ${target}` : "Open workstreams…",
      group: "Workstreams",
      run: () => navigate(paths.workstreams(target ?? null)),
    }),
    [target, navigate],
  );
  const renameProject = useMemo<AppAction | null>(
    () => (scope ? { id: "projects.rename", title: `Rename project ${scope}…`, group: "Projects", run: () => openRenameProject(scope) } : null),
    [scope],
  );
  const removeProject = useMemo<AppAction | null>(
    () =>
      scope
        ? { id: "projects.remove", title: `Remove ${scope} from ycc…`, group: "Projects", keywords: "deregister delete", run: () => openRemoveProject(scope) }
        : null,
    [scope],
  );
  useAction(openPlans);
  useAction(groom);
  useAction(openBacklog);
  useAction(newTask);
  useAction(openLoop);
  useAction(followLoop);
  useAction(openWorkstreams);
  useAction(renameProject);
  useAction(removeProject);
  useAction(openUsage);
  useAction(openUsageAll);
  useAction(openSettings);
  useAction(addModel);
  useAction(reviewTiers);
  useAction(anthropicLogin);
  useAction(openaiLogin);
  useAction(startLoop);
  useAction(stopLoop);
  useAction(spawn);
  useAction(addProject);
  useAction(manageProjects);
  useAction(openFiles);
  useAction(openMemory);
  useActionShortcuts();
}

/** Palette, help, navigation, unread, notification, and account actions. */
function useNavigationActions() {
  const { scope } = useScope();
  const { sessionId } = useParams();
  const navigate = useNavigate();
  const inspector = useInspector();
  const qc = useQueryClient();
  const { feed: scoped, refresh } = useSessionFeed(scope);
  const { feed: all } = useSessionFeed(null);
  const marks = useReadMarks();
  const notify = useNotifyState();
  const active = sessionId ?? null;
  const loopIds = useLoopSessionIds();
  const sidebarFilter = useSidebarFilter();
  const isUnread = useRowUnread();
  const personal = (r: FeedRow) => isInboxSession(r.session, loopIds.has(r.session.sessionId));
  // Navigation follows the sidebar filter; mark-read actions cover the personal inbox.
  const rows = {
    scoped: (scoped?.rows ?? []).filter(personal),
    all: (all?.rows ?? []).filter(personal),
    visible: filterSessions(scoped?.rows ?? [], sidebarFilter, "", isUnread, loopIds, sessionId),
  };
  const latest = useRef(rows);
  latest.current = rows;
  // The open session at the moment an action runs: read from the URL, which
  // a navigation updates before the shell re-renders (rapid key repeats).
  const activeNow = () => {
    const m = /\/s\/([^/]+)\/?$/.exec(window.location.pathname);
    return m ? decodeURIComponent(m[1]) : null;
  };
  const go = (row: FeedRow | null, none: string) => {
    if (row) navigate(paths.session(row.project, row.session.sessionId));
    else toast(none, "info");
  };
  const fixed = useMemo<AppAction[]>(
    () => [
      { id: "palette.open", title: "Command palette", group: "General", shortcut: SHORTCUTS.palette, run: () => togglePalette() },
      { id: "help.open", title: "Keyboard shortcuts", group: "General", keywords: "help keys", shortcut: SHORTCUTS.help, run: () => openHelp() },
      {
        id: "session.new",
        title: scope ? `New session in ${scope}` : "New session",
        group: "Sessions",
        keywords: "start chat work",
        shortcut: SHORTCUTS.newSession,
        run: () => navigate(paths.newSession(scope)),
      },
      {
        id: "nav.nextSession",
        title: "Next session in the list",
        group: "Navigation",
        shortcut: SHORTCUTS.nextSession,
        run: () => go(adjacentSession(latest.current.visible, activeNow(), 1), "No next session."),
      },
      {
        id: "nav.prevSession",
        title: "Previous session in the list",
        group: "Navigation",
        shortcut: SHORTCUTS.prevSession,
        run: () => go(adjacentSession(latest.current.visible, activeNow(), -1), "No previous session."),
      },
      {
        id: "nav.nextNeedsAnswer",
        title: "Next session waiting for an answer",
        group: "Navigation",
        keywords: "question needs answer",
        shortcut: SHORTCUTS.needsAnswer,
        run: () => go(nextNeedsAnswer(latest.current.all, activeNow()), "No other session is waiting for an answer."),
      },
      {
        id: "nav.focusComposer",
        title: "Focus the message box",
        group: "Navigation",
        keywords: "composer input answer type",
        shortcut: SHORTCUTS.composer,
        run: () => {
          if (!focusComposer()) toast("There is no message box on this page.", "info");
        },
      },
      {
        id: "nav.toggleInspector",
        title: "Toggle the inspector pane",
        group: "Navigation",
        keywords: "detail side panel close",
        shortcut: SHORTCUTS.inspector,
        run: () => {
          if (!inspector.toggle()) toast("Nothing to show in the inspector yet.", "info");
        },
      },
      { id: "hostPerformance.open", title: "Open host performance", group: "Navigation", keywords: "cpu gpu memory utilization", run: () => navigate(paths.hostPerformance()) },
      { id: "sessions.refresh", title: "Refresh the session list", group: "Sessions", keywords: "reload", run: refresh },
    ],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [scope, navigate, inspector.toggle],
  );
  useEffect(() => {
    const offs = fixed.map((a) => registerAction(a));
    return () => offs.forEach((off) => off());
  }, [fixed]);
  const unreadScoped = rows.scoped.filter((r) => r.session.sessionId !== active && marks.isUnread(r.session)).length;
  const unreadAll = rows.all.filter((r) => r.session.sessionId !== active && marks.isUnread(r.session)).length;
  useAction(
    useMemo<AppAction | null>(
      () =>
        unreadScoped > 0
          ? {
              id: "sessions.markAllRead",
              title: scope ? `Mark all ${scope} sessions read (${unreadScoped})` : `Mark all sessions read (${unreadScoped})`,
              group: "Sessions",
              keywords: "unread clear",
              run: () => marks.markAllRead(latest.current.scoped),
            }
          : null,
      [unreadScoped, scope, marks],
    ),
  );
  useAction(
    useMemo<AppAction | null>(
      () =>
        scope && unreadAll > unreadScoped
          ? {
              id: "sessions.markAllReadEverywhere",
              title: `Mark sessions in every project read (${unreadAll})`,
              group: "Sessions",
              keywords: "unread clear all projects",
              run: () => marks.markAllRead(latest.current.all),
            }
          : null,
      [scope, unreadAll, unreadScoped, marks],
    ),
  );
  const notifyAction = useMemo<AppAction | null>(() => {
    if (notify.support === "unsupported") return null;
    if (notify.active)
      return { id: "notify.toggle", title: "Turn desktop notifications off", group: "Notifications", run: () => setNotificationsEnabled(false) };
    if (notify.support === "granted")
      return { id: "notify.toggle", title: "Turn desktop notifications on", group: "Notifications", run: () => setNotificationsEnabled(true) };
    return {
      id: "notify.toggle",
      title: "Enable desktop notifications…",
      group: "Notifications",
      keywords: "alerts permission",
      run: () => {
        // Insecure/denied pages explain why on the settings card.
        if (notify.support === "default") void enableFromGesture();
        else navigate(paths.settings("notifications"));
      },
    };
  }, [notify.support, notify.active, navigate]);
  useAction(notifyAction);
  useAction(
    useMemo<AppAction | null>(
      () => (notify.support === "granted" ? { id: "notify.test", title: "Send a test notification", group: "Notifications", run: sendTestNotification } : null),
      [notify.support],
    ),
  );
  useAction(
    useMemo<AppAction | null>(
      () =>
        getToken()
          ? {
              id: "auth.signOut",
              title: "Forget token and sign out of this daemon",
              group: "General",
              keywords: "logout token",
              run: () => {
                qc.clear();
                authStore.forgetToken();
              },
            }
          : null,
      [qc],
    ),
  );
}

export function Shell() {
  const inspector = useInspector();
  const shell = useRef<HTMLDivElement>(null);
  const { setAvailableWidth } = inspector;
  useLayoutEffect(() => {
    const element = shell.current!;
    const sidebar = element.querySelector<HTMLElement>(":scope > .sidebar")!;
    const measure = () => setAvailableWidth(element.clientWidth - sidebar.getBoundingClientRect().width);
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    observer.observe(sidebar);
    return () => observer.disconnect();
  }, [setAvailableWidth]);
  const { sessionId } = useParams();
  const { pathname } = useLocation();
  // The routed surface is the bottom of the analytics view stack.
  useEffect(() => track.route(pathname), [pathname]);
  useShellActions();
  useNavigationActions();
  useLoopWatcher();
  useSessionWatch(sessionId ?? null);
  useEffect(() => {
    // A file dropped outside a drop zone must not navigate the tab to it.
    const guard = (e: DragEvent) => {
      if (Array.from(e.dataTransfer?.types ?? []).includes("Files")) e.preventDefault();
    };
    window.addEventListener("dragover", guard);
    window.addEventListener("drop", guard);
    return () => {
      window.removeEventListener("dragover", guard);
      window.removeEventListener("drop", guard);
    };
  }, []);
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState === "visible") reconnectActiveSessions();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, []);
  return (
    <div
      ref={shell}
      className={`shell${inspector.item ? " with-inspector" : ""}`}
      style={inspector.item ? { gridTemplateColumns: `var(--sidebar-width) minmax(0, 1fr) ${inspector.width}px` } : undefined}
    >
      <Sidebar />
      <main className="main">
        <Outlet />
      </main>
      <InspectorPane />
      <CaptureDialog />
      <ProjectDialogs />
      <AnthropicLoginDialog />
      <CommandPalette />
      <HelpOverlay />
      <Toasts />
    </div>
  );
}
