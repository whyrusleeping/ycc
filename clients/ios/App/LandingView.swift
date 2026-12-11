import SwiftUI
import YccKit
import YccProto

/// The authenticated home screen: the daemon's session history, most-recent
/// first, with a needs-answer section pinned to the top. Live rows stream when
/// opened; persisted rows render the replayed transcript. A mid-session `.unauthorized` failure routes back
/// to the connect screen via ``AppModel/handleUnauthorized()``.
///
/// A left-edge workspace drawer owns project selection plus global settings,
/// while the
/// project-scoped destinations (backlog / workstreams / usage) hang off the
/// toolbar of the project's own session list — they need a project, and the
/// drawer's unscoped Recent-sessions feed has none to give them. On a
/// regular-by-regular display (the iPhone Duo's inner display) the list and
/// the workspace list share a sidebar beside the open screen instead
/// (``TwoPaneLayout``).
struct LandingView: View {
    @Environment(AppModel.self) private var app
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.horizontalSizeClass) private var horizontalSizeClass
    @Environment(\.verticalSizeClass) private var verticalSizeClass

    @State private var model: SessionListModel?
    /// The app cache generation the session list model was created under; its
    /// project list must never repopulate a cache cleared by a server switch.
    @State private var modelCacheGeneration: UInt64 = 0
    /// The navigation router. Path-driven so the drawer can open a destination
    /// over whatever is currently on screen, and shared through the environment
    /// so cross-links between screens replace the stack instead of piling onto
    /// it — one Back always returns here (see ``HomeRouter``).
    @State private var router = HomeRouter()
    /// Whether the workspace drawer is revealed.
    @State private var drawerOpen = false
    /// Whether the two-pane sidebar is shown beside the detail column.
    @State private var sidebarVisible = true
    /// The shell is taller than wide (the inner display held upright).
    @State private var isPortrait = false
    /// The two-pane sidebar's own stack: empty shows the workspace list (the
    /// drawer's contents), `.sessions` the scoped session list.
    @State private var sidebarPath: [SidebarPage] = [.sessions]
    /// The pending "new session" composer presentation, carrying the project it
    /// must open in. Kept as the sheet's *item* (rather than a bare flag plus a
    /// separate project `@State`) so the composer can never be presented with a
    /// stale project and silently fall back to the last-*started* one.
    @State private var newSessionRequest: NewSessionRequest?
    /// Whether the unscoped feed's backlog project picker is visible.
    @State private var showBacklogProjectPicker = false
    /// The last project the user actually looked at, remembered across launches.
    /// The unscoped Recent Sessions feed has no project of its own, so this is
    /// the choice its backlog chooser offers first.
    @AppStorage("ycc.lastViewedProject") private var lastViewedProject = ""
    /// A deep-link routing failure (unknown/stale session or project) to surface
    /// as an alert — a graceful landing instead of navigating into a dead view.
    @State private var deepLinkError: String?
    /// Whether the "add project" sheet is shown (from the drawer).
    @State private var showAddProject = false
    /// "Send file to project…": the document picker, then the upload sheet.
    @State private var showSendFile = false
    @State private var sendFileProject = ""
    /// A registered project awaiting destructive deregistration confirmation.
    @State private var projectToRemove: Ycc_V1_ProjectInfo?
    /// A project-removal failure to show independently of session-list content.
    @State private var projectRemovalError: String?
    /// A registered project awaiting a new name in the rename prompt.
    @State private var projectToRename: Ycc_V1_ProjectInfo?
    /// The rename prompt's draft text, seeded with the current name.
    @State private var renameDraft = ""
    /// A rename failure (collision, unknown name) surfaced as its own alert.
    @State private var projectRenameError: String?
    @State private var followUpError: String?
    /// Daemon dependency health, behind the alert row atop the list; created
    /// with the list model for the same connection.
    @State private var health: HealthModel?
    @State private var showHealth = false
    /// Open owner tasks across projects, behind the "waiting on you" row
    /// atop the list; created with the list model for the same connection.
    @State private var ownerTasks: OwnerTasksModel?
    /// The scoped project's "Since you last looked" card; created with the
    /// list model for the same connection.
    @State private var projectDigest: ProjectDigestModel?
    @State private var projectRecap: ProjectRecap?
    @State private var recapDestination: HomeDestination?
    /// The project overflow's preset actions (onboarding, docs check), placed
    /// by the daemon; created with the list model for the same connection.
    @State private var presetActions: PresetActionsModel?
    /// Message search (`SearchSessions`) behind the project list's search
    /// field; created with the list model for the same connection.
    @State private var search: SessionSearchModel?
    @State private var searchText = ""
    /// The scoped project's work loop, behind the status line atop its
    /// session list while the loop is active.
    @State private var projectLoop: WorkLoopModel?
    /// The hardware keyboard's highlighted row in the session list (a
    /// session id), while the list has keyboard focus.
    @State private var listCursor: String?
    /// The message search field's focus, for ⌘F and `/`.
    @FocusState private var searchFieldFocused: Bool
    /// The ⌘K switcher while it shows, with what it lists (taken as it opens).
    @State private var goTo: GoToRequest?
    /// The switcher's pick, acted on once it has closed.
    @State private var goToChoice: GoToItem?
    /// Keyboard focus as the switcher opened, restored when it closes
    /// without a pick.
    @State private var goToReturnFocus: KeyRegion?
    /// ⌘⇧N's capture sheet, with the backlog it captures into (none yet:
    /// the project chooser first).
    @State private var captureRequest: CaptureRequest?
    /// The subscription allowance at a glance (drawer header meter, home
    /// warning pill); created with the list model for the same connection.
    @State private var allowance: SubscriptionAllowanceMeterModel?
    /// The "Needs you" queue's gates, one-tap answers and Done.
    @State private var needsYou: NeedsYouModel?
    /// The queue and the transcript share one timed Undo offer.
    private var doneReceipt: NeedsYouDoneReceipt? { needsYou?.doneReceipt }
    /// Open on "Needs you" once a load that succeeds after this moment
    /// completes, when the queue holds anything (phone layout in portrait):
    /// set at launch and on returning after a while away; nil once decided.
    @State private var needsYouDefaultAfter: Date? = .distantPast
    @State private var backgroundedAt: Date?
    // Split into shell → presentations → observers because a single modifier
    // chain of this length makes the type checker give up ("unable to
    // type-check this expression in reasonable time").
    var body: some View {
        observers(keyboardPresentations(presentations(cacheFeeds(shell))))
    }

    /// Publish the session list's project registry to the app-level cache so
    /// the backlog / workstreams / usage / composer screens never have to gate
    /// their first paint on their own `ListProjects` round trip.
    private func cacheFeeds(_ content: some View) -> some View {
        content
        .onChange(of: model?.projects, initial: true) { _, _ in publishProjects() }
        // A first load that returns no projects leaves `projects` unchanged;
        // the loaded flag still makes the (empty) list authoritative.
        .onChange(of: model?.hasLoadedProjects) { _, _ in publishProjects() }
    }

    private func publishProjects() {
        // The initial empty list means "not loaded yet", not "no projects".
        guard let model, model.hasLoadedProjects else { return }
        // Only the connection this list model was built for may feed the cache.
        app.dataCache.updateProjects(model.projects, ifGeneration: modelCacheGeneration)
    }

    private var shell: some View {
        DrawerContainer(isOpen: $drawerOpen, edgeSwipeEnabled: !twoPane && router.path.isEmpty) {
            // The sidebar shows the workspace list in the two-pane layout.
            if !twoPane {
                workspaces(inSidebar: false)
            }
        } content: {
            // With the sidebar hidden, the leading edge pulls it back out,
            // except under a drill-in, where it belongs to the back swipe.
            TwoPaneLayout(
                showsSidebar: showsSidebar,
                onEdgeSwipeOpen: twoPane && router.path.count <= 1 ? {
                    Analytics.action("sidebar.show", via: .swipe)
                    sidebarVisible = true
                } : nil,
                // A leftward swipe at its divider pushes it away again
                // wherever the detail bar carries the sidebar button.
                onEdgeSwipeClose: twoPane && !router.path.isEmpty ? {
                    Analytics.action("sidebar.hide", via: .swipe)
                    sidebarVisible = false
                    if KeyboardHub.shared.focus == .list {
                        setKeyboardFocus(detailRegion)
                    }
                } : nil
            ) {
                sidebar
            } detail: {
                navigation
            }
        }
        .environment(router)
        .onGeometryChange(for: Bool.self) { $0.isPortrait } action: { isPortrait = $0 }
        .keyActions(.shell, keyboardActions)
    }

    /// Regular width and height: the iPhone Duo's inner display. The session
    /// list moves into a sidebar beside the open screen, and the sidebar takes
    /// over the drawer. A regular-width iPhone in landscape
    /// (compact height) keeps the phone layout.
    private var twoPane: Bool {
        horizontalSizeClass == .regular && verticalSizeClass == .regular
    }

    /// Whether the two-pane sidebar is currently on screen.
    private var showsSidebar: Bool {
        twoPane && sidebarVisible
    }

    /// In a two-pane layout wider than tall, New chat sits in the detail
    /// column's bar after the open screen's buttons (the trailing rail in
    /// landscape): within the right hand's reach, and on screen while the
    /// sidebar is hidden. In portrait the detail bar is the title's, so New
    /// chat stays in the sidebar's bar.
    private var newChatInRail: Bool {
        twoPane && !isPortrait
    }

    /// The session list is on screen: the root of the phone stack, or visible
    /// in the two-pane sidebar.
    private var homeListVisible: Bool {
        twoPane ? (sidebarVisible && sidebarPath == [.sessions]) : router.path.isEmpty
    }

    /// The workspace list is on screen: the open drawer, or the visible
    /// sidebar's first page.
    private var workspacesVisible: Bool {
        twoPane ? (sidebarVisible && sidebarPath.isEmpty) : drawerOpen
    }

    /// Rows or badges derived from the session list are on screen: the list
    /// itself or the workspace list.
    private var homeFeedVisible: Bool {
        homeListVisible || workspacesVisible
    }

    /// The sheets, dialogs, and alerts hung off the shell.
    private func presentations(_ content: some View) -> some View {
        content
        .sheet(isPresented: $showBacklogProjectPicker) {
            if let model {
                // Preselect the project the user last browsed: the backlog
                // they most likely mean.
                ProjectChoiceSheet(
                    model: model, title: "Backlog",
                    actionPrefix: "Open backlog for",
                    flow: "project_choice_backlog",
                    preferred: lastViewedProject
                ) { project in
                    showBacklogProjectPicker = false
                    show(.backlog(project: project))
                }
            }
        }
        .sheet(item: $newSessionRequest) { request in
            if request.choosingProject, let model {
                // Same request id, so picking a project swaps this sheet's
                // content for the composer in place instead of dismissing
                // and re-presenting.
                ProjectChoiceSheet(
                    model: model, title: "New chat", actionPrefix: "Start in",
                    flow: "project_choice_new_session"
                ) { project in
                    newSessionRequest?.project = project
                    newSessionRequest?.choosingProject = false
                }
            } else if let client = app.client {
                // The composer opens in the project the user was last looking
                // at; the chip inside it can still move the session elsewhere.
                NewSessionView(
                    client: client,
                    initialProject: request.project,
                    cache: app.dataCache
                ) { sessionID, project, title in
                    // NewSessionView records the flow's submit (with whether
                    // it spawned a workstream).
                    newSessionRequest = nil
                    // Follow the session's project so the list shows it when
                    // the user backs out of the live view.
                    if model?.selectedProject != project {
                        model?.selectedProject = project
                        Task { await model?.refresh() }
                    }
                    if sessionID.isEmpty {
                        // A workstream the daemon reported without a session:
                        // show it where it can be followed.
                        show(.workstreams(project: project))
                    } else {
                        show(.session(id: sessionID, project: project, live: true, title: title))
                    }
                }
                .trackedFlow("new_session")
            }
        }
        .sheet(isPresented: $showAddProject) {
            if let client = app.client {
                AddProjectView(client: client) { project in
                    // Select and refresh so the new project shows up in the
                    // drawer (and every other picker's next load).
                    model?.selectedProject = project.name
                    Task { await model?.refresh() }
                }
                .trackedFlow("add_project")
            }
        }
        .sheet(item: $projectRecap, onDismiss: {
            if let destination = recapDestination {
                recapDestination = nil
                show(destination)
            }
        }) { recap in
            if let client = app.client {
                ProjectRecapSheet(recap: recap, client: client) { destination in
                    recapDestination = destination
                    projectRecap = nil
                }
            }
        }
        .sheet(isPresented: $showHealth) {
            if let health {
                HealthSheet(model: health)
                    .trackedView("health")
            }
        }
        .sendFileFlow(isPresented: $showSendFile, project: sendFileProject)
        .confirmationDialog(
            "Remove \(projectToRemove?.name ?? "project")?",
            isPresented: Binding(
                get: { projectToRemove != nil },
                set: { if !$0 { projectToRemove = nil } }),
            titleVisibility: .visible,
            presenting: projectToRemove
        ) { project in
            Button("Remove project", role: .destructive) {
                removeProject(project)
            }
            Button("Cancel", role: .cancel) { projectToRemove = nil }
        } message: { project in
            Text("This removes \(project.name) from ycc. It does not delete the workspace or any files on the daemon host.")
        }
        .alert(
            "Couldn’t remove project",
            isPresented: Binding(
                get: { projectRemovalError != nil },
                set: { if !$0 { projectRemovalError = nil } }),
            presenting: projectRemovalError
        ) { _ in
            Button("OK", role: .cancel) { projectRemovalError = nil }
        } message: { message in
            Text(message)
        }
        .alert(
            "Rename \(projectToRename?.name ?? "project")",
            isPresented: Binding(
                get: { projectToRename != nil },
                set: { if !$0 { projectToRename = nil } }),
            presenting: projectToRename
        ) { project in
            TextField("Project name", text: $renameDraft)
                .autocorrectionDisabled()
                .textInputAutocapitalization(.never)
            Button("Rename") { renameProject(project) }
            Button("Cancel", role: .cancel) { projectToRename = nil }
        } message: { _ in
            Text("Only the registry name changes — the workspace path, sessions, and workstreams follow it.")
        }
        .alert(
            "Couldn’t rename project",
            isPresented: Binding(
                get: { projectRenameError != nil },
                set: { if !$0 { projectRenameError = nil } }),
            presenting: projectRenameError
        ) { _ in
            Button("OK", role: .cancel) { projectRenameError = nil }
        } message: { message in
            Text(message)
        }
        .alert(
            "Couldn’t update follow-up flag",
            isPresented: Binding(
                get: { followUpError != nil },
                set: { if !$0 { followUpError = nil } }),
            presenting: followUpError
        ) { _ in
            Button("OK", role: .cancel) { followUpError = nil }
        } message: { message in
            Text(message)
        }
        .alert(
            "Couldn’t open link",
            isPresented: Binding(
                get: { deepLinkError != nil },
                set: { if !$0 { deepLinkError = nil } }),
            presenting: deepLinkError
        ) { _ in
            Button("OK", role: .cancel) { deepLinkError = nil }
        } message: { message in
            Text(message)
        }
        .presetActionAlerts(presetActions, app: app)
        .sheet(isPresented: Binding(
            get: { KeyboardHub.shared.showsShortcutList },
            set: { KeyboardHub.shared.showsShortcutList = $0 })
        ) {
            KeyboardShortcutListSheet(groups: KeyboardHub.shared.shortcutList)
        }
        .sheet(item: $goTo, onDismiss: finishGoTo) { request in
            GoToSwitcherSheet(sources: request.sources) { goToChoice = $0 }
        }
    }

    /// Sheets only the keyboard opens: ⌘⇧N's task capture.
    private func keyboardPresentations(_ content: some View) -> some View {
        content
        .sheet(item: $captureRequest) { request in
            if let backlog = request.backlog {
                QuickCaptureView(model: backlog, namesProject: true, focusesTitle: true)
                    .trackedFlow("quick_capture")
            } else if let model {
                // Same request id, so the pick swaps the chooser for the form
                // in place.
                ProjectChoiceSheet(
                    model: model, title: "Capture task", actionPrefix: "Capture in",
                    flow: "project_choice_capture", preferred: lastViewedProject
                ) { project in
                    captureRequest?.backlog = captureBacklog(project)
                }
            }
        }
    }

    /// The lifecycle and change observers hung off the shell. Two groups: as
    /// one modifier chain the type checker no longer finishes in time.
    private func observers(_ content: some View) -> some View {
        needsYouObservers(modelObservers(lifecycleObservers(content)))
    }

    /// The "Needs you" queue: its gates, its default, its Undo bar.
    private func needsYouObservers(_ content: some View) -> some View {
        content
        // Read each asking row's gate while the queue shows, again whenever
        // the row changes (a new question, or the same one after activity).
        .onChange(of: needsYouQuestionRows.map { $0.session.sessionID + "|" + $0.session.lastActivity },
                  initial: true) { _, _ in
            let rows = needsYouQuestionRows
            guard !rows.isEmpty else { return }
            needsYou?.load(rows)
        }
        .onChange(of: needsYou?.unauthorized ?? false) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
        // Each successful load stamps lastUpdated (also when its
        // supplemental requests finish after the loading flag clears).
        .onChange(of: model?.lastUpdated) { _, _ in applyNeedsYouDefault() }
        .onChange(of: scenePhase) { _, phase in
            switch phase {
            case .background:
                backgroundedAt = Date()
            case .active:
                // Back after ten minutes or more: a fresh check-in, which
                // opens on what needs the user once the list reloads.
                if let away = backgroundedAt, Date().timeIntervalSince(away) >= 600 {
                    needsYouDefaultAfter = Date()
                }
                backgroundedAt = nil
            default:
                break
            }
        }
        // The Undo bar stays a few seconds, and goes with the queue.
        .task(id: doneReceipt) {
            guard doneReceipt != nil else { return }
            try? await Task.sleep(nanoseconds: 8_000_000_000)
            guard !Task.isCancelled else { return }
            withAnimation(.snappy) { needsYou?.dismissDoneReceipt() }
        }
        .onChange(of: model?.showsNeedsYou ?? false) { _, _ in
            needsYou?.clearError()
        }
    }

    /// Load, polling, scene and navigation triggers.
    private func lifecycleObservers(_ content: some View) -> some View {
        content
        .task {
            await ensureLoaded()
            await consumePendingDeepLink()
        }
        // Keep the drawer's cached git badges current while it is visible. Changing
        // workspacesVisible cancels this task, so the lightweight poll stops
        // immediately when the drawer closes.
        .task(id: workspacesVisible) {
            guard workspacesVisible else { return }
            await model?.refreshProjects()
            while !Task.isCancelled {
                do {
                    try await Task<Never, Never>.sleep(nanoseconds: 10_000_000_000)
                } catch {
                    return
                }
                await model?.refreshProjects()
            }
        }
        // Sessions finish, start and ask while the list sits on screen (the
        // two-pane sidebar beside an open session, above all, which no
        // return-to-list refreshes): reload it every 30 s while it shows,
        // like the web client's feed. Throttled and backed off as any
        // passive refresh.
        .task(id: homeFeedVisible && scenePhase == .active) {
            guard homeFeedVisible, scenePhase == .active else { return }
            // The allowance meter rides along: throttled to one cheap read
            // a minute by its model.
            await allowance?.refreshIfStale()
            while !Task.isCancelled {
                do {
                    try await Task<Never, Never>.sleep(nanoseconds: 30_000_000_000)
                } catch {
                    return
                }
                await model?.refreshIfStale()
                await allowance?.refreshIfStale()
                await ownerTasks?.refresh()
            }
        }
        // Passive triggers are throttled: a refresh that succeeded within the
        // last few seconds is fresh enough (each costs round trips on a
        // remote link). Pull-to-refresh and post-mutation reloads stay forced.
        .onChange(of: scenePhase) { _, phase in
            if phase == .active {
                Task { await model?.refreshIfStale() }
                Task { await health?.refresh() }
                Task { await ownerTasks?.refresh() }
                // Coming back to the app: refresh the card, or look for news.
                Task { await loadProjectDigest() }
            }
        }
        .onChange(of: app.pendingDeepLink) { _, link in
            if link != nil { Task { await consumePendingDeepLink() } }
        }
        // Apply locally-known answers straight away, so the inbox and drawer
        // badges stop nagging the moment the user answers rather than at the
        // next manual refresh.
        .onChange(of: app.answeredQuestionSessions) { _, answered in
            guard !answered.isEmpty else { return }
            for sessionID in answered { model?.markAnswered(sessionID: sessionID) }
            app.clearAnsweredQuestionNotices()
        }
        // Returning to the inbox is a strong signal that its rows are stale:
        // the agent has usually moved on while the user was inside a session.
        .onChange(of: router.path.isEmpty) { _, isAtRoot in
            if isAtRoot {
                // Phone: back at the root, the list is what has focus.
                if !twoPane, KeyboardHub.shared.focus != nil { KeyboardHub.shared.focus = .list }
                if twoPane && !sidebarVisible {
                    withAnimation(.snappy) { sidebarVisible = true }
                }
                Task { await model?.refreshIfStale() }
                Task { await health?.refresh() }
                Task { await ownerTasks?.refresh() }
            }
        }
        // Each visit to a project looks at what changed since the last one.
        .task(id: model?.selectedProject) {
            await loadProjectDigest()
        }
        .onChange(of: projectDigest?.unauthorized ?? false) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }

        // The scoped project's loop line: polled only while the home list is
        // on screen and the app is active.
        .task(id: ProjectLoopKey(
            project: model?.selectedProject,
            polling: homeListVisible && scenePhase == .active)) {
            await pollProjectLoop()
        }
        // The drawer has no place in the two-pane layout; one left open while
        // unfolding must not reappear on the next fold. A sidebar hidden
        // before folding must come back when unfolding to the placeholder,
        // which has no button to show it.
        .onChange(of: twoPane) { _, isTwoPane in
            if isTwoPane {
                drawerOpen = false
                if router.path.isEmpty { sidebarVisible = true }
            }
        }
    }

    /// The detail screen takes precedence when the queue is beside it in the sidebar.
    private var analyticsScreen: String {
        router.path.last?.analyticsView ?? (homeListVisible && model?.showsNeedsYou == true ? "needs_you" : "home")
    }

    /// Analytics, auth, search and scope observers.
    private func modelObservers(_ content: some View) -> some View {
        content
        // Usage analytics: the stack's top screen, with the drawer as an
        // overlay while it is open.
        .onChange(of: analyticsScreen, initial: true) { _, screen in
            UsageAnalytics.shared.setScreen(screen)
        }
        // Two-pane, the other way: a project-wide screen switched to another
        // project by its own picker carries a project-scoped sidebar along.
        .onChange(of: router.path.last) { old, new in
            guard twoPane, let old, let new, old.screenKind == new.screenKind,
                  let project = new.projectScope, !project.isEmpty,
                  old.projectScope != project,
                  let model, let scope = model.selectedProject, scope != project else { return }
            model.selectedProject = project
        }
        // Two-pane, the session list stays on screen beside an opened
        // session, so no return to it refreshes the list. A live session the
        // list has not loaded (one just started, from New chat or any other
        // screen) reloads it, so the new row shows up in the sidebar.
        .onChange(of: router.path.last) { _, new in
            guard twoPane, case let .session(id, _, true, _, _, _)? = new,
                  let model, model.session(sessionID: id) == nil else { return }
            Task { await model.refresh() }
        }
        .onChange(of: workspacesVisible) { _, open in
            if open { UsageAnalytics.shared.present("drawer") } else { UsageAnalytics.shared.dismiss("drawer") }
        }
        .onChange(of: model?.unauthorized ?? false) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
        .onChange(of: search?.unauthorized ?? false) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
        // Message search follows the scoped project; the unscoped feed has none.
        .task(id: MessageSearchKey(project: model?.selectedProject, text: searchText)) {
            await search?.run(project: model?.selectedProject, input: searchText)
        }
        // Remember the scope the user actually browses, so Backlog from the
        // unscoped feed preselects where they were.
        .onChange(of: model?.selectedProject) { _, project in
            if let project, !project.isEmpty {
                lastViewedProject = project
                // Two-pane: the detail column's project-wide screens (the
                // backlog board, work loop, …), including any under a pushed
                // task, follow the sidebar's scope.
                if twoPane {
                    let rescoped = router.path.map { $0.rescoped(to: project) ?? $0 }
                    if rescoped != router.path { router.path = rescoped }
                }
            }
            // The unscoped feed has no search field to show the query in.
            if project == nil { searchText = "" }
        }
    }

    // MARK: - Shell

    /// The workspace list: the slide-over drawer on a phone, the sidebar's
    /// first page in the two-pane layout.
    @ViewBuilder
    private func workspaces(inSidebar: Bool) -> some View {
        if let model {
            WorkspaceDrawer(
                serverName: app.store.activeProfile?.name ?? "",
                model: model,
                activeDestination: inSidebar ? router.path.first : nil,
                allowance: allowance?.summary,
                onReturnToSessions: inSidebar ? { sidebarPath = [.sessions] } : nil,
                onSelectProject: { project in
                    Analytics.action("drawer.select_project")
                    Analytics.action("scope.select", attrs: ["from": inSidebar ? "sidebar" : "drawer"])
                    // Filtering is client-side over the aggregate load, so this
                    // is instant — no refetch, no spinner.
                    model.selectedProject = project
                    if inSidebar {
                        sidebarPath = [.sessions]
                    } else {
                        closeDrawer()
                    }
                },
                onOpen: { destination in
                    closeDrawer()
                    show(destination)
                },
                onAddProject: {
                    closeDrawer()
                    showAddProject = true
                },
                onRenameProject: { project in
                    Analytics.action("drawer.rename_project", via: .contextMenu)
                    closeDrawer()
                    renameDraft = project.name
                    projectToRename = project
                },
                onRemoveProject: { project in
                    Analytics.action("drawer.remove_project", via: .contextMenu)
                    closeDrawer()
                    projectToRemove = project
                },
                onDisconnect: {
                    Analytics.action("drawer.disconnect")
                    closeDrawer()
                    app.disconnect()
                })
        }
    }

    /// The two-pane layout's sidebar: the workspace list, with the scoped
    /// session list pushed over it. The list's Workspaces button pops back.
    private var sidebar: some View {
        NavigationStack(path: $sidebarPath) {
            workspaces(inSidebar: true)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
                .background { Color(.secondarySystemBackground).ignoresSafeArea() }
                .navigationTitle("Workspaces")
                .toolbar(.hidden, for: .navigationBar)
                .navigationDestination(for: SidebarPage.self) { _ in
                    home(inSidebar: true)
                        // The Workspaces button goes back, keeping its badge.
                        .navigationBarBackButtonHidden()
                }
        }
    }

    /// The detail column's stack — on a phone the whole home stack, rooted at
    /// the session list. In the two-pane layout the list sits in the sidebar,
    /// so the root is a placeholder and the first screen has no Back: a
    /// sidebar pick replaces it.
    private var navigation: some View {
        @Bindable var router = router
        return NavigationStack(path: $router.path) {
            Group {
                if twoPane {
                    detailPlaceholder
                        .toolbar { railNewChat }
                } else {
                    home(inSidebar: false)
                }
            }
            .navigationDestination(for: HomeDestination.self) { destination in
                // Only the top screen's bar shows, and it is the first one
                // exactly when the stack holds one screen.
                // Screens build their models once from the route. A route
                // replaced in place (a lateral task → dependency task or
                // session → session move, a sidebar pick or project switch
                // in two-pane) would otherwise keep the old screen's @State
                // under the new value; the screen identity rebuilds it, while
                // parameter changes (title, live, a search hit's row) keep it.
                self.destination(destination)
                    .overlay(alignment: .top) { KeyFocusMarker(region: .detail) }
                    .id(destination.viewIdentity)
                    .navigationBarBackButtonHidden(twoPane && router.path.count <= 1)
                    .toolbar {
                        if twoPane {
                            ToolbarItem(placement: .topBarLeading) {
                                Button {
                                    Analytics.action(sidebarVisible ? "sidebar.hide" : "sidebar.show")
                                    withAnimation(.snappy) { sidebarVisible.toggle() }
                                } label: {
                                    Label(
                                        sidebarVisible ? "Hide sidebar" : "Show sidebar",
                                        systemImage: "sidebar.leading")
                                }
                            }
                        }
                        railNewChat
                    }
            }
        }
        // Links inside a file viewer on this stack push the next file here.
        .environment(\.fileNavigator, FileNavigator { router.path.append(.file($0)) })
    }

    /// New chat at the end of the detail bar's trailing buttons (see
    /// ``newChatInRail``), a fixed gap after the open screen's: under them in
    /// the landscape rail, beside them in a horizontal bar. `.primaryAction`,
    /// not `.topBarTrailing`: this outer toolbar's trailing items would come
    /// before the screen's own.
    @ToolbarContentBuilder
    private var railNewChat: some ToolbarContent {
        if newChatInRail {
            if #available(iOS 26.0, *) {
                ToolbarSpacer(.fixed, placement: .primaryAction)
            }
            ToolbarItem(placement: .primaryAction) { newChatButton }
        }
    }

    /// The closed Workspaces menu mirrors the drawer's loudest badge, so a
    /// question — or unread agent output — in another project is visible
    /// without opening anything.
    @ViewBuilder
    private var workspacesAttentionCue: some View {
        let activity = model?.totalActivity ?? ProjectActivity()
        if activity.needsAnswer > 0 {
            Circle()
                .fill(Theme.attention)
                .frame(width: 8, height: 8)
                .offset(x: 7, y: -6)
        } else if activity.unread > 0 {
            Circle()
                .fill(Color.accentColor)
                .frame(width: 8, height: 8)
                .offset(x: 7, y: -6)
        }
    }

    /// Live counts under the closed Workspaces menu, as the drawer's Recent
    /// row shows them: a filled square and count for working sessions, a
    /// hollow one for sessions only waiting on their jobs.
    @ViewBuilder
    private var workspacesLiveCue: some View {
        let activity = model?.totalActivity ?? ProjectActivity()
        if activity.active > 0 {
            HStack(spacing: 4) {
                if activity.working > 0 { workspacesLiveCount(activity.working, hollow: false) }
                if activity.awaitingJobs > 0 { workspacesLiveCount(activity.awaitingJobs, hollow: true) }
            }
            .font(.system(size: 8, weight: .semibold, design: .monospaced))
            .foregroundStyle(Color.secondary)
            .fixedSize()
            .offset(y: 11)
        }
    }

    private func workspacesLiveCount(_ count: Int, hollow: Bool) -> some View {
        HStack(spacing: 2) {
            LiveSquare(hollow: hollow)
            Text("\(count)")
        }
    }

    /// The Workspaces button's spoken name, carrying every cue's counts
    /// (iOS 26+ toolbars drop an accessibility value).
    private var workspacesAccessibilityLabel: String {
        (["Workspaces"] + (model?.totalActivity ?? ProjectActivity()).accessibilityParts).joined(separator: ", ")
    }

    private var detailPlaceholder: some View {
        ContentUnavailableView {
            Label("No session open", systemImage: "bubble.left.and.bubble.right")
        } description: {
            Text("Pick a session from the list, or start a new chat.")
        } actions: {
            Button("New chat") { beginNewSession() }
                .buttonStyle(.accent)
        }
    }

    /// The scoped session list with its toolbar: the phone stack's root, or
    /// the two-pane sidebar's session page. Both carry the scope chips; the
    /// sidebar's workspace list behind its page picks the scope too.
    private func home(inSidebar: Bool) -> some View {
        let showsChips = model?.showsProjectFilter ?? false
        return Group {
            if let model {
                if let project = model.selectedProject, let search {
                    messageSearchable(model, project: project, search: search, inSidebar: inSidebar)
                } else {
                    content(model)
                }
            } else {
                ProgressView()
            }
        }
        // A Done's Undo, over the queue (or its empty state) for a few seconds.
        .safeAreaInset(edge: .bottom, spacing: 0) {
            if let receipt = doneReceipt, model?.showsNeedsYou == true {
                NeedsYouUndoBar(title: receipt.title) { undoDone(receipt) }
                    .transition(.move(edge: .bottom).combined(with: .opacity))
            }
        }
        .topBar {
            VStack(spacing: 0) {
                if let model, model.showsProjectFilter {
                    ScopeChipBar(model: model, onTogglePin: { project in
                        Analytics.action(model.isPinned(project) ? "scope.unpin" : "scope.pin", via: .contextMenu)
                        withAnimation(.snappy) { model.togglePin(project) }
                    }, onSelectNeedsYou: {
                        guard !model.showsNeedsYou else { return }
                        Analytics.action("scope.needs_you", attrs: ["from": "chip"])
                        model.selectNeedsYou()
                    }) { project, position in
                        // Tapping the selected chip again flips its scope
                        // between latest and live; another chip switches scope
                        // (landing on latest).
                        if project == model.selectedProject && !model.showsNeedsYou {
                            Analytics.action("scope.toggle_live",
                                attrs: ["from": "chip", "to": model.showsLiveOnly ? "latest" : "live"])
                            model.showsLiveOnly.toggle()
                            return
                        }
                        Analytics.action("scope.select", attrs: ["from": "chip", "pos": String(position)])
                        // Client-side filter over the aggregate load: instant.
                        model.selectedProject = project
                    }
                }
                // Only when the allowance needs a look (a window at 80% or
                // more, a capped account, a login to redo); quiet otherwise.
                if let summary = allowance?.summary, summary.needsAttention {
                    AllowanceAttentionPill(summary: summary) {
                        Analytics.action("usage.allowance_meter", attrs: ["from": "home"])
                        show(.usage(project: ""))
                    }
                    .padding(.horizontal, 16)
                    .padding(.top, model?.showsProjectFilter == true ? 0 : 8)
                    .padding(.bottom, 8)
                    .transition(.opacity)
                }
            }
        }
        .navigationTitle(model.map(Self.title) ?? "Recent")
        // Inline, not large: a large title expanding back on scroll-to-top
        // animates behind the pinned chip bar and the bar jumps down, so the
        // title flickers behind the toolbar buttons. The selected chip
        // already names the scope. A sidebar without chips (a single
        // project) keeps the large title: its narrow bar leaves an inline
        // title almost no room beside the buttons.
        .navigationBarTitleDisplayMode(inSidebar && !showsChips ? .large : .inline)
        .toolbar {
            if inSidebar && showsChips {
                // The chip row replaces the title: squeezed between the
                // sidebar's buttons it truncated to a letter or two.
                ToolbarItem(placement: .principal) {
                    Color.clear.frame(width: 1, height: 1).accessibilityHidden(true)
                }
            }
            ToolbarItem(placement: .topBarLeading) {
                Button {
                    if inSidebar {
                        Analytics.action("sidebar.workspaces")
                        sidebarPath = []
                    } else {
                        Analytics.action("drawer.open")
                        // The container owns the open/close animation.
                        drawerOpen = true
                    }
                } label: {
                    // A plain image plus the cue, not a Label: iOS 26+
                    // toolbars render a Label's icon alone and drop overlays.
                    Image(systemName: "line.3.horizontal")
                        .overlay(alignment: .topTrailing) { workspacesAttentionCue }
                        .overlay(alignment: .bottom) { workspacesLiveCue }
                        .accessibilityElement(children: .ignore)
                        .accessibilityLabel(workspacesAccessibilityLabel)
                }
            }
            projectDestinations(inSidebar: inSidebar)
            if !newChatInRail {
                ToolbarItem(placement: .topBarTrailing) { newChatButton }
            }
        }
    }

    /// The project-scoped destinations. Backlog earns its own glyph (it is the
    /// one users reach for constantly) and remains available on the daemon-wide
    /// Recent Sessions feed, where it asks which project's backlog to open. The
    /// rest sit behind an overflow menu, as in the session view. The overflow
    /// itself is not project-scoped: on the unscoped feed it offers Workstreams
    /// across all projects, and "Mark all read" in either scope. Each opens
    /// through the router rather than a `NavigationLink`, so from the two-pane
    /// sidebar it lands in the detail column.
    @ToolbarContentBuilder
    private func projectDestinations(inSidebar: Bool) -> some ToolbarContent {
        ToolbarItem(placement: .topBarTrailing) {
            // Tap: the scoped (or most likely) project's backlog, whose
            // project chip switches; hold: any project's.
            Menu {
                projectPickMenu(title: "Backlog for…") { project in
                    Analytics.action("backlog.project_menu", via: .contextMenu)
                    show(.backlog(project: project))
                }
            } label: {
                Label("Backlog", systemImage: "checklist")
            } primaryAction: {
                openBacklog()
            }
            .disabled(model?.newSessionProjectChoices.isEmpty ?? true)
        }
        ToolbarItem(placement: .topBarTrailing) {
            Menu {
                if let project = model?.selectedProject {
                    Button { show(HomeDestination.workLoop(project: project)) } label: {
                        Label("Work loop", systemImage: "arrow.triangle.2.circlepath")
                    }
                    Button { show(HomeDestination.workstreams(project: project)) } label: {
                        Label("Workstreams", systemImage: "arrow.triangle.branch")
                    }
                    // Session coordination is per project and off by default;
                    // while off the screen still lists exclusive lease holders.
                    Button { show(HomeDestination.liveSessions(project: project)) } label: {
                        Label("Live sessions", systemImage: "person.2.wave.2")
                    }
                    Button { show(HomeDestination.watches(project: project)) } label: {
                        Label("Watches", systemImage: "eye")
                    }
                    Button { show(HomeDestination.usage(project: project)) } label: {
                        Label("Usage", systemImage: "chart.bar")
                    }
                    Button { show(HomeDestination.memory(project: project)) } label: {
                        Label("Memory", systemImage: "brain")
                    }
                    Button {
                        show(.file(FileRoute(
                            project: project, reference: FileReference(path: "", isDirectory: true))))
                    } label: {
                        Label("Files", systemImage: "folder")
                    }
                    Button { show(HomeDestination.history(project: project)) } label: {
                        Label("History", systemImage: "clock")
                    }
                    Button {
                        Analytics.action("send_file.open", via: .menu, attrs: ["from": "project"])
                        sendFileProject = project
                        showSendFile = true
                    } label: {
                        Label("Send file to project…", systemImage: "square.and.arrow.up")
                    }
                    if let presetActions {
                        Section {
                            presetActionButtons(
                                presetActions, project: project,
                                placements: [PresetPlacement.onboarding, PresetPlacement.project],
                                needsOnboarding: model?.projects
                                    .first(where: { $0.name == project })?.needsOnboardingStatus,
                                open: { show($0) })
                        }
                    }
                } else {
                    // On the unscoped feed, Workstreams lists every
                    // project's, with its own project filter.
                    Button { show(HomeDestination.workstreams(project: "")) } label: {
                        Label("Workstreams", systemImage: "arrow.triangle.branch")
                    }
                }
                if inSidebar, let model, !model.showsProjectFilter {
                    // The scope chip's second tap, for a sidebar without
                    // chips (a single project).
                    Divider()
                    Button {
                        Analytics.action("scope.toggle_live",
                            attrs: ["from": "menu", "to": model.showsLiveOnly ? "latest" : "live"])
                        model.showsLiveOnly.toggle()
                    } label: {
                        if model.showsLiveOnly {
                            Label("Show latest sessions", systemImage: "clock.arrow.circlepath")
                        } else {
                            Label("Show live sessions", systemImage: "dot.radiowaves.left.and.right")
                        }
                    }
                }
                if (model?.unreadCount ?? 0) > 0 {
                    Divider()
                    Button {
                        Analytics.action("sessions.mark_all_read", via: .menu)
                        model?.markAllRead()
                    } label: {
                        Label("Mark all read", systemImage: "envelope.open")
                    }
                }
            } label: {
                Label("More", systemImage: "ellipsis.circle")
            }
        }
    }

    @ViewBuilder
    private func destination(_ destination: HomeDestination) -> some View {
        // Defensive: a mid-session disconnect nils the client; RootView swaps to
        // the connect screen, so these branches are effectively unreachable —
        // but never force-unwrap in a lazily-built destination.
        if let client = app.client {
            switch destination {
            case let .session(id, project, live, title, focusRow, tasks):
                SessionView(
                    client: client, project: project, sessionID: id,
                    live: live, title: title,
                    focusRowID: focusRow.isEmpty ? nil : focusRow,
                    focusTasks: tasks,
                    models: app.dataCache.sessionModels, sessionList: model, needsYou: needsYou)
            case let .taskDetail(project, taskID, title, focusReply):
                TaskDetailView(
                    client: client, project: project,
                    taskID: taskID, taskTitle: title,
                    focusReply: focusReply,
                    cache: app.dataCache)
                .keyActions(.screen, [
                    KeyAction("task.close", "Close the task", group: "Task", KeyChord(.escape),
                              inSwitcher: false) { closeTaskFromKeyboard() },
                ])
            case let .backlog(project):
                BacklogView(initialProject: project)
            case let .workLoop(project):
                WorkLoopView(project: project)
            case let .workstreams(project):
                WorkstreamsView(initialProject: project)
            case let .liveSessions(project):
                LiveSessionsView(client: client, project: project, cache: app.dataCache)
            case let .watches(project):
                WatchesView(client: client, project: project)
            case let .watch(project, name):
                WatchDetailView(client: client, project: project, name: name, sessionList: model)
            case let .usage(project):
                UsageView(initialProject: project)
            case let .memory(project):
                MemoryView(client: client, project: project)
            case let .file(route):
                FileScreen(route: route)
            case let .history(project):
                CommitHistoryView(client: client, project: project, sessionList: model)
            case let .commitDiff(project, sha):
                DiffView(title: "Commit \(CommitFormat.shortSha(sha))", content: .commit(project: project, sha: sha))
            case .yourTasks:
                if let ownerTasks {
                    YourTasksView(model: ownerTasks)
                }
            case .settings:
                GlobalSettingsView(client: client, cache: app.dataCache, health: health) {
                    // A project's session coordination changed: refresh
                    // the project list.
                    Task { await model?.refreshProjects() }
                }
            }
        }
    }

    /// Open a row of the home list: a drill-in push on the phone stack; in
    /// the two-pane layout it replaces whatever the detail column shows.
    private func openFromList(_ destination: HomeDestination) {
        if twoPane {
            router.select(destination)
        } else {
            router.path.append(destination)
        }
    }

    /// Open a destination from the home screen (toolbar, menus, drawer,
    /// composer, deep links): a jump on the phone stack (``HomeRouter/open(_:)``);
    /// in the two-pane layout it replaces the detail column's stack, never a
    /// lateral move within it.
    private func openYourTasks() {
        Analytics.action("home.your_tasks")
        show(.yourTasks)
    }

    private func show(_ destination: HomeDestination) {
        if twoPane {
            router.select(destination)
        } else {
            router.open(destination)
        }
    }

    private func closeDrawer() {
        drawerOpen = false
    }

    /// New chat: tap starts in the scoped (or most likely) project, whose
    /// name heads the composer as its project picker; hold lists the
    /// projects to start in directly.
    private var newChatButton: some View {
        Menu {
            projectPickMenu(title: "New chat in…") { project in
                Analytics.action("new_session.project_menu", via: .contextMenu)
                newSessionRequest = NewSessionRequest(project: project)
            }
        } label: {
            Label("New chat", systemImage: "square.and.pencil")
        } primaryAction: {
            beginNewSession()
        }
    }

    /// The projects in scope-chip order (pinned first), for a toolbar
    /// button's long-press menu.
    @ViewBuilder
    private func projectPickMenu(title: String, pick: @escaping (String) -> Void) -> some View {
        if let model {
            Section(title) {
                ForEach(model.scopeChipProjects, id: \.name) { project in
                    Button {
                        pick(project.name)
                    } label: {
                        Label(project.name, systemImage: model.isPinned(project.name) ? "pin" : "folder")
                    }
                }
            }
        }
    }

    /// Backlog from home: the scoped project's, else the most likely one's
    /// (its project chip switches), else the chooser.
    private func openBacklog() {
        guard let model else { return }
        if let project = model.confidentProject(preferred: lastViewedProject) {
            show(.backlog(project: project))
        } else if model.newSessionProjectChoices.count > 1 {
            showBacklogProjectPicker = true
        } else if let project = model.newSessionProjectChoices.first {
            show(.backlog(project: project))
        }
    }

    /// Open the composer. A project-scoped list already answers "which project",
    /// so it starts straight away. The unscoped Recent sessions feed starts in
    /// a confident guess (``SessionListModel/confidentProject(preferred:)``)
    /// with the project named at the composer's top as its picker: a silent
    /// guess once put chats in the wrong workspace, so the choice is shown,
    /// not hidden. With no confident guess it *asks*, preselecting the most
    /// recently active project.
    private func beginNewSession() {
        guard let model else { return }
        if !model.requiresProjectChoiceForNewSession, let project = model.selectedProject {
            newSessionRequest = NewSessionRequest(project: project)
            return
        }
        // A confident guess (the project last browsed, or the most recently
        // active one) opens the composer straight in it: its project picker
        // sits at the top, named, so the choice stays visible and one tap
        // away without a chooser sheet every time.
        if let project = model.confidentProject(preferred: lastViewedProject) {
            newSessionRequest = NewSessionRequest(project: project)
            return
        }
        let choices = model.newSessionProjectChoices
        if choices.count > 1 {
            newSessionRequest = NewSessionRequest(project: nil, choosingProject: true)
        } else {
            // Sole project (or none registered): nothing to choose between — let
            // the composer resolve it and show its project chip.
            newSessionRequest = NewSessionRequest(project: choices.first)
        }
    }

    // MARK: - Hardware keyboard

    /// The app-wide shortcuts and the session list's keys
    /// (docs/design/ios-client.md, "Hardware keyboard"). Screens add their
    /// own (SessionView's message and transcript keys).
    private var keyboardActions: [KeyAction] {
        let hub = KeyboardHub.shared
        // The switcher lists Backlog, Settings and the scopes as screens
        // and projects of its own, and leaves out keys only worth pressing.
        var actions: [KeyAction] = [
            KeyAction("keyboard.shortcuts", "Keyboard shortcuts", group: "Navigate",
                      .key("/", .command), keywords: "help keys") { hub.presentShortcutList() },
            KeyAction("nav.go_to", "Go to…", group: "Navigate",
                      .key("k", .command), inSwitcher: false) { openGoTo() },
            KeyAction("nav.new_chat", "New chat", group: "Navigate",
                      .key("n", .command), keywords: "new session start") { newChatFromKeyboard() },
            KeyAction("nav.backlog", "Backlog", group: "Navigate",
                      .key("b", .command), inSwitcher: false) { backlogFromKeyboard() },
            // The backlog's own (same id) wins there, adding to its list.
            KeyAction("backlog.capture", "Capture a task", group: "Navigate",
                      .key("n", [.command, .shift]), keywords: "new task backlog add") { captureFromKeyboard() },
            KeyAction("nav.workspaces", "Workspaces", group: "Navigate",
                      .key("0", .command), keywords: "drawer projects") { toggleWorkspaces() },
            KeyAction("nav.settings", "Settings", group: "Navigate",
                      .key(",", .command), inSwitcher: false) { keyboardShow(.settings) },
            KeyAction("nav.back", "Back", group: "Navigate",
                      .key("[", .command)) { keyboardBack() },
        ]
        // Focusing a search field from code needs iOS 18.
        if #available(iOS 18.0, *) {
            actions.append(KeyAction("nav.search", "Search the project's messages", group: "Navigate",
                                     .key("f", .command)) { focusMessageSearch() })
        }
        if twoPane {
            actions.append(KeyAction("nav.sidebar", "Show or hide the sidebar", group: "Navigate",
                                     .key("\\", .command)) { toggleSidebarFromKeyboard() })
        }
        for position in 0..<9 {
            actions.append(KeyAction(
                "nav.scope_\(position + 1)", "Scope: Needs you, Recent, then projects (again: live)", group: "Navigate",
                .key(String(position + 1), .command),
                listLabel: "⌘1…⌘9", hidden: position > 0, inSwitcher: false
            ) { selectScopeFromKeyboard(position) })
        }
        actions += [
            KeyAction("focus.next", "Next area", group: "Focus",
                      KeyChord(.tab), whileTyping: true, inSwitcher: false) { cycleFocus(forward: true) },
            KeyAction("focus.previous", "Previous area", group: "Focus",
                      KeyChord(.tab, .shift), whileTyping: true, inSwitcher: false) { cycleFocus(forward: false) },
            KeyAction("focus.out", "Step out (to the list, or back)", group: "Focus",
                      KeyChord(.escape), inSwitcher: false) { stepOut() },
            KeyAction("sessions.next", "Next session in the list", group: "Sessions",
                      KeyChord(.tab, .control)) { cycleSessions(forward: true) },
            KeyAction("sessions.previous", "Previous session in the list", group: "Sessions",
                      KeyChord(.tab, [.control, .shift])) { cycleSessions(forward: false) },
            KeyAction("sessions.next_attention", "Next session that needs you", group: "Sessions",
                      KeyChord(.tab, .option)) { cycleAttention(forward: true) },
            KeyAction("sessions.previous_attention", "Previous session that needs you", group: "Sessions",
                      KeyChord(.tab, [.option, .shift])) { cycleAttention(forward: false) },
        ]
        actions += switcherOnlyActions
        // The list's keys, only while the list shows.
        if homeListVisible && !drawerOpen {
            actions += [
                KeyAction("list.down", "Next row", group: "Session list",
                          KeyChord(.down), .key("j"), region: .list) { moveListCursor(1) },
                KeyAction("list.up", "Previous row", group: "Session list",
                          KeyChord(.up), .key("k"), region: .list) { moveListCursor(-1) },
                KeyAction("list.open", "Open, ready to type", group: "Session list",
                          KeyChord(.returnKey), KeyChord(.right), region: .list) { openListCursor() },
            ]
            if #available(iOS 18.0, *) {
                actions.append(KeyAction("list.search", "Search the project's messages", group: "Session list",
                                         .key("/"), region: .list) { focusMessageSearch() })
            }
        }
        return actions
    }

    /// The home list overflow's actions, which have no keys: the switcher
    /// lists them by name.
    private var switcherOnlyActions: [KeyAction] {
        guard let model else { return [] }
        var actions = [
            KeyAction("sessions.toggle_live", model.showsLiveOnly ? "Show latest sessions" : "Show live sessions",
                      group: "Sessions", keywords: "live running filter scope") {
                Analytics.action("scope.toggle_live",
                    attrs: ["from": "keyboard", "to": model.showsLiveOnly ? "latest" : "live"])
                model.showsLiveOnly.toggle()
                revealList()
                setKeyboardFocus(.list)
            },
        ]
        if model.unreadCount > 0 {
            actions.append(KeyAction("sessions.mark_all_read", "Mark all read", group: "Sessions",
                                     keywords: "unread clear") {
                Analytics.action("sessions.mark_all_read", via: .keyboard)
                model.markAllRead()
            })
        }
        // The scoped list's presets (onboarding, docs check), as its
        // overflow offers them.
        if let presetActions, let project = model.selectedProject {
            let needsOnboarding = model.projects.first(where: { $0.name == project })?.needsOnboardingStatus
            for preset in presetActions.presets(at: [PresetPlacement.onboarding, PresetPlacement.project]) {
                let title = PresetPlacement.actionLabel(preset, needsOnboarding: needsOnboarding)
                actions.append(KeyAction("preset.\(preset.name)", title, group: project,
                                         keywords: "preset start session") {
                    guard !presetActions.isStarting else { return }
                    Analytics.action("preset.start", via: .keyboard, attrs: ["placement": preset.placement])
                    Task {
                        if let id = await presetActions.start(preset, project: project) {
                            keyboardShow(.session(id: id, project: project, live: true, title: title))
                        }
                    }
                })
            }
        }
        return actions
    }

    /// ⌘K: the Go-to switcher, listing what the screen offers now.
    private func openGoTo() {
        guard let model else { return }
        let hub = KeyboardHub.shared
        let open = openSessionID
        let sessions = model.allSessions.filter(SessionListModel.isListed).map { session in
            GoToSession(
                session, project: model.project(for: session),
                displayProject: model.displayProject(for: session),
                unread: session.sessionID != open && model.isUnread(session))
        }
        goToChoice = nil
        goToReturnFocus = hub.focus
        closeDrawer()
        // From Recent, the project last browsed (as the web palette does).
        let fallback = model.projects.contains { $0.name == lastViewedProject } ? lastViewedProject : nil
        goTo = GoToRequest(sources: GoToSources(
            sessions: sessions, openSessionID: open,
            projects: model.scopeChipProjects.map(\.name),
            target: keyboardProject ?? fallback, actions: hub.switcherActions(),
            // ⌘B opens the target's backlog only when it is the open screen's.
            screenShortcuts: keyboardProject == nil ? [.settings: "⌘,"] : [.backlog: "⌘B", .settings: "⌘,"]))
    }

    /// The switcher has closed: open its pick, or put focus back.
    private func finishGoTo() {
        guard let item = goToChoice else {
            if let focus = goToReturnFocus { setKeyboardFocus(focus) }
            return
        }
        goToChoice = nil
        var attrs = ["kind": item.kind.rawValue]
        if case let .action(id) = item.target { attrs["id"] = id }
        Analytics.action("palette.jump", via: .keyboard, attrs: attrs)
        switch item.target {
        case let .session(id, project, live, title):
            keyboardShow(.session(id: id, project: project, live: live, title: title))
        case let .scope(project):
            if model?.selectedProject != project { model?.selectedProject = project }
            revealList()
            listCursor = nil
            setKeyboardFocus(.list)
        case let .screen(screen, project):
            keyboardShow(Self.destination(screen, project: project))
        case let .action(id):
            KeyboardHub.shared.run(id: id)
        }
    }

    /// The screen a switcher entry names, as its menu entry opens it.
    private static func destination(_ screen: GoToScreen, project: String) -> HomeDestination {
        switch screen {
        case .backlog: return .backlog(project: project)
        case .workLoop: return .workLoop(project: project)
        case .workstreams: return .workstreams(project: project)
        case .liveSessions: return .liveSessions(project: project)
        case .watches: return .watches(project: project)
        case .usage: return .usage(project: project)
        case .memory: return .memory(project: project)
        case .files: return .file(FileRoute(project: project, reference: FileReference(path: "", isDirectory: true)))
        case .history: return .history(project: project)
        case .settings: return .settings
        }
    }

    /// The project the open screen is about, else the list's scope. While
    /// the list holds focus, its scope wins over the detail column's screen,
    /// so a project just picked there (or in Go to) is the one ⌘B, ⌘N and
    /// Go to's screens act on.
    private var keyboardProject: String? {
        if KeyboardHub.shared.focus == .list, keyboardRegions.contains(.list),
           let scope = model?.selectedProject, !scope.isEmpty {
            return scope
        }
        if let top = router.path.last {
            switch top {
            case let .session(_, project, _, _, _, _) where !project.isEmpty: return project
            case let .taskDetail(project, _, _, _): return project
            case let .watch(project, _): return project
            case let .commitDiff(project, _): return project
            case let .file(route): return route.project
            default:
                if let project = top.projectScope, !project.isEmpty { return project }
            }
        }
        return model?.selectedProject
    }

    /// The session the detail column or phone stack shows, if any.
    private var openSessionID: String? {
        for destination in router.path.reversed() {
            if case let .session(id, _, _, _, _, _) = destination { return id }
        }
        return nil
    }

    /// The areas Tab moves between, in order.
    private var keyboardRegions: [KeyRegion] {
        var regions: [KeyRegion] = []
        if twoPane ? (sidebarVisible && sidebarPath == [.sessions]) : router.path.isEmpty {
            regions.append(.list)
        }
        if let top = router.path.last {
            if case .session = top {
                regions += [.transcript, .composer]
            } else {
                regions.append(.detail)
            }
        }
        return regions
    }

    /// The keyboard's notion of what the open screen is.
    private var detailRegion: KeyRegion? {
        guard let top = router.path.last else { return nil }
        if case .session = top { return .transcript }
        return .detail
    }

    private func setKeyboardFocus(_ region: KeyRegion?) {
        if region == .list { ensureListCursor() }
        KeyboardHub.shared.focus = region
    }

    private func cycleFocus(forward: Bool) {
        let regions = keyboardRegions
        guard let next = KeyCycling.neighbor(of: KeyboardHub.shared.focus, in: regions, forward: forward)
        else { return }
        setKeyboardFocus(next)
    }

    /// Esc: close the drawer, return the sidebar to its sessions, or move
    /// out of the open screen — to the list beside it (two-pane), or back.
    private func stepOut() {
        if drawerOpen {
            closeDrawer()
            return
        }
        if twoPane {
            if sidebarVisible && sidebarPath.isEmpty {
                sidebarPath = [.sessions]
                setKeyboardFocus(.list)
            } else if KeyboardHub.shared.focus != .list {
                if !sidebarVisible { withAnimation(.snappy) { sidebarVisible = true } }
                // Out of a session lands on its row.
                if let open = openSessionID, listCursorRows.contains(open) { listCursor = open }
                setKeyboardFocus(.list)
            }
        } else if !router.path.isEmpty {
            keyboardBack()
        }
    }

    /// ⌘[: the toolbar's Back. The two-pane detail's first screen has none.
    private func keyboardBack() {
        guard router.path.count > (twoPane ? 1 : 0) else { return }
        router.path.removeLast()
        setKeyboardFocus(router.path.isEmpty ? (twoPane ? nil : .list) : detailRegion)
    }

    /// Open a screen from the keyboard; it takes focus.
    private func keyboardShow(_ destination: HomeDestination) {
        closeDrawer()
        show(destination)
        if case .session = destination {
            setKeyboardFocus(.composer)
        } else {
            setKeyboardFocus(.detail)
        }
    }

    /// ⌘N: a new chat in the open screen's project; from the unscoped feed
    /// with nothing open, as the New chat button.
    private func newChatFromKeyboard() {
        closeDrawer()
        if let project = keyboardProject {
            newSessionRequest = NewSessionRequest(project: project)
        } else {
            beginNewSession()
        }
    }

    /// ⌘B: the open screen's project's backlog, or as the Backlog button.
    private func backlogFromKeyboard() {
        if let project = keyboardProject {
            keyboardShow(.backlog(project: project))
        } else if let project = model?.confidentProject(preferred: lastViewedProject) {
            keyboardShow(.backlog(project: project))
        } else if let choices = model?.newSessionProjectChoices {
            if choices.count > 1 {
                showBacklogProjectPicker = true
            } else if let project = choices.first {
                keyboardShow(.backlog(project: project))
            }
        }
    }

    /// ⌘⇧N: capture a task in the open screen's project; from the unscoped
    /// feed with nothing open, the project chooser first.
    private func captureFromKeyboard() {
        guard app.client != nil, let choices = model?.newSessionProjectChoices else { return }
        closeDrawer()
        if let project = keyboardProject {
            captureRequest = CaptureRequest(backlog: captureBacklog(project))
        } else if choices.count > 1 {
            captureRequest = CaptureRequest()
        } else if let project = choices.first {
            captureRequest = CaptureRequest(backlog: captureBacklog(project))
        }
    }

    /// A backlog to capture into, loaded so the cache it updates stays whole.
    private func captureBacklog(_ project: String) -> BacklogModel? {
        guard let client = app.client else { return nil }
        let backlog = BacklogModel(source: client, selectedProject: project, cache: app.dataCache)
        Task { await backlog.refresh() }
        return backlog
    }

    /// Esc on a task: back to the screen it came from (the backlog), or out
    /// of the detail column when it is the first screen there.
    private func closeTaskFromKeyboard() {
        if router.path.count > (twoPane ? 1 : 0) {
            keyboardBack()
        } else {
            stepOut()
        }
    }

    /// Bring the session list on screen (phone root, two-pane sidebar).
    private func revealList() {
        closeDrawer()
        if twoPane {
            if !sidebarVisible { withAnimation(.snappy) { sidebarVisible = true } }
            sidebarPath = [.sessions]
        } else {
            router.popToRoot()
        }
    }

    /// ⌘1…⌘9: the scope chip at that position (⌘1 Needs you, ⌘2 Recent);
    /// the selected one again toggles its live view, like a second tap.
    private func selectScopeFromKeyboard(_ position: Int) {
        guard let model, model.showsProjectFilter else { return }
        let projects = model.scopeChipProjects
        guard position <= projects.count + 1 else { return }
        if position == 0 {
            if !model.showsNeedsYou {
                Analytics.action("scope.needs_you", via: .keyboard, attrs: ["from": "keyboard"])
                model.selectNeedsYou()
            }
        } else {
            let scope = position == 1 ? nil : projects[position - 2].name
            if scope == model.selectedProject && !model.showsNeedsYou {
                model.showsLiveOnly.toggle()
            } else {
                model.selectedProject = scope
            }
        }
        revealList()
        listCursor = nil
        setKeyboardFocus(.list)
    }

    /// ⌘0: the workspace list (drawer, or the sidebar's first page), or
    /// back to the sessions from it.
    private func toggleWorkspaces() {
        if twoPane {
            if sidebarVisible && sidebarPath.isEmpty {
                sidebarPath = [.sessions]
                setKeyboardFocus(.list)
            } else {
                if !sidebarVisible { withAnimation(.snappy) { sidebarVisible = true } }
                sidebarPath = []
                // The workspace list has no keyboard rows: the hidden
                // session list must not keep taking j, k and Return.
                if KeyboardHub.shared.focus == .list { setKeyboardFocus(nil) }
            }
        } else {
            drawerOpen.toggle()
        }
    }

    private func toggleSidebarFromKeyboard() {
        withAnimation(.snappy) { sidebarVisible.toggle() }
        if !sidebarVisible, KeyboardHub.shared.focus == .list {
            setKeyboardFocus(detailRegion)
        }
    }

    /// ⌘F and `/`: the message search of the open screen's project (the
    /// unscoped feed has none), scoping the list to it.
    private func focusMessageSearch() {
        guard let model, let project = keyboardProject else { return }
        if model.selectedProject != project { model.selectedProject = project }
        revealList()
        setKeyboardFocus(.list)
        // After the list (and its field) is back on screen.
        DispatchQueue.main.async { searchFieldFocused = true }
    }

    /// The rows the list cursor moves over: the search hits while a query
    /// shows them, else the list's sessions in display order.
    private var listCursorRows: [String] {
        guard let model else { return [] }
        if model.selectedProject != nil, let search,
           !SessionSearchModel.searchableQuery(searchText).isEmpty {
            return search.hits.map(\.session.sessionID)
        }
        var seen = Set<String>()
        return model.sections.flatMap(\.sessions).map(\.sessionID).filter { seen.insert($0).inserted }
    }

    private func isListCursor(_ sessionID: String) -> Bool {
        let hub = KeyboardHub.shared
        return hub.showsFocus && hub.focus == .list && listCursor == sessionID
    }

    private func ensureListCursor() {
        let rows = listCursorRows
        if let listCursor, rows.contains(listCursor) { return }
        if let open = openSessionID, rows.contains(open) {
            listCursor = open
        } else {
            listCursor = rows.first
        }
    }

    private func moveListCursor(_ step: Int) {
        let rows = listCursorRows
        guard !rows.isEmpty else { return }
        guard let current = listCursor, let index = rows.firstIndex(of: current) else {
            listCursor = step > 0 ? rows.first : rows.last
            return
        }
        listCursor = rows[min(max(index + step, 0), rows.count - 1)]
    }

    /// Return on a row: open it, ready to type in it.
    private func openListCursor() {
        // Only a row the list shows (a search or filter may have hidden it).
        guard let model, let id = listCursor, listCursorRows.contains(id) else { return }
        if model.selectedProject != nil, let search,
           !SessionSearchModel.searchableQuery(searchText).isEmpty,
           let hit = search.hits.first(where: { $0.session.sessionID == id }) {
            openFromList(.session(
                id: hit.session.sessionID, project: model.selectedProject ?? "",
                live: hit.session.live,
                title: SessionListModel.displayTitle(for: hit.session),
                focusRow: hit.rowID,
                tasks: SessionListModel.taskIDs(for: hit.session)))
        } else if let session = model.session(sessionID: id) {
            if model.showsNeedsYou, let section = model.needsYouQueue.first(where: { section in
                section.sessions.contains { $0.sessionID == id }
            }) {
                Analytics.action("needs_you.open", via: .keyboard, attrs: ["kind": section.kind.rawValue])
            }
            openFromList(sessionDestination(session, model: model))
        } else {
            return
        }
        setKeyboardFocus(.composer)
    }

    private func sessionDestination(_ session: Ycc_V1_SessionSummary, model: SessionListModel) -> HomeDestination {
        .session(
            id: session.sessionID,
            project: model.project(for: session),
            live: session.live,
            title: SessionListModel.displayTitle(for: session))
    }

    /// ⌃Tab: the next or previous session of the list, opened in place of
    /// the one shown. From the list it moves the list's row along.
    private func cycleSessions(forward: Bool) {
        guard let model else { return }
        // Only the two-pane list stays on screen beside the session.
        let inList = twoPane && KeyboardHub.shared.focus == .list
        let rows = listCursorRows
        guard let next = KeyCycling.neighbor(
            of: inList ? listCursor : openSessionID, in: rows, forward: forward),
              let session = model.session(sessionID: next) else { return }
        if inList { listCursor = next }
        show(sessionDestination(session, model: model))
        if !inList { setKeyboardFocus(.composer) }
    }

    /// ⌥Tab: the next or previous session waiting on the user, in any
    /// project: questions first, then unread.
    private func cycleAttention(forward: Bool) {
        guard let model else { return }
        let queue = model.attentionSessions
        guard let next = KeyCycling.neighbor(
            of: openSessionID, in: queue.map(\.sessionID), forward: forward),
              let session = queue.first(where: { $0.sessionID == next }) else { return }
        closeDrawer()
        show(sessionDestination(session, model: model))
        setKeyboardFocus(.composer)
    }

    // MARK: - Session list

    // Flagged sessions are surfaced by the pinned "Follow up" section inside
    // the list, so there is no separate filter chrome above it.
    @ViewBuilder
    private func content(_ model: SessionListModel) -> some View {
        if model.isLoading && model.sessions.isEmpty {
            ProgressView()
        } else if let errorMessage = model.errorMessage, model.sessions.isEmpty {
            refreshableUnavailable(model) {
                ContentUnavailableView(
                    "Couldn’t load sessions",
                    systemImage: "exclamationmark.triangle",
                    description: Text(errorMessage))
            }
        } else if model.sessions.isEmpty && model.showsNeedsYou {
            refreshableUnavailable(model) {
                ContentUnavailableView {
                    Label("Nothing needs you", systemImage: "tray")
                } description: {
                    // A failed Undo of the last row's Done says so here.
                    Text(needsYou?.errorMessage ?? model.partialWarning
                        ?? "No session is asking a question, and no finished conversation is left to revisit.")
                } actions: {
                    Button("Recent sessions") {
                        Analytics.action("scope.select", attrs: ["from": "needs_you_empty", "pos": "0"])
                        model.selectedProject = nil
                    }
                    .buttonStyle(.accent)
                }
            }
        } else if model.sessions.isEmpty {
            refreshableUnavailable(model) {
                ContentUnavailableView {
                    Label(
                        emptyTitle(model),
                        systemImage: model.partialWarning == nil
                            ? "bubble.left.and.bubble.right"
                            : "exclamationmark.triangle")
                } description: {
                    Text(model.partialWarning ?? (model.showsLiveOnly
                        ? (twoPane
                            ? "No session is running or waiting on background work. More › Show latest sessions lists the rest."
                            : "No session is running or waiting on background work. Tap the chip again for the latest sessions.")
                        : "Start one with the compose button."))
                } actions: {
                    if model.partialWarning == nil && !model.showsLiveOnly {
                        Button("New chat") { beginNewSession() }
                            .buttonStyle(.accent)
                    }
                }
            }
        } else {
            sessionList(model)
        }
    }

    // MARK: - Message search

    /// A project's session list with its message search field: once the field
    /// holds a searchable query, the list gives way to the matching messages.
    private func messageSearchable(
        _ model: SessionListModel, project: String, search: SessionSearchModel, inSidebar: Bool
    ) -> some View {
        Group {
            if SessionSearchModel.searchableQuery(searchText).isEmpty {
                content(model)
            } else {
                messageResults(project: project, search: search)
            }
        }
        .searchable(
            text: $searchText,
            // Always shown in the sidebar: an automatic drawer field hides on
            // scroll and reveals on the way back to the top, and the scope
            // chip bar pinned below it then jumped up and down every frame
            // until the reveal settled.
            placement: inSidebar ? .navigationBarDrawer(displayMode: .always) : .automatic,
            prompt: "Search messages")
        .modifier(SearchFieldFocus(isFocused: $searchFieldFocused))
        .autocorrectionDisabled()
        .textInputAutocapitalization(.never)
    }

    private func messageResults(project: String, search: SessionSearchModel) -> some View {
        ScrollViewReader { proxy in
        List {
            if let note = search.indexingNote {
                Label(note, systemImage: "hourglass")
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
            if let error = search.errorMessage {
                Label(error, systemImage: "exclamationmark.triangle.fill")
                    .font(.footnote)
                    .foregroundStyle(Theme.attention)
            }
            if !search.hits.isEmpty {
                Section {
                    ForEach(search.hits, id: \.session.sessionID) { hit in
                        Button {
                            Analytics.action("sessions.open_search_hit")
                            // A drill-in pushes, as a session row does.
                            openFromList(.session(
                                id: hit.session.sessionID, project: project,
                                live: hit.session.live,
                                title: SessionListModel.displayTitle(for: hit.session),
                                focusRow: hit.rowID,
                                tasks: SessionListModel.taskIDs(for: hit.session)))
                        } label: {
                            MessageHitRow(hit: hit)
                        }
                        .foregroundStyle(.primary)
                        .overlay { KeyCursorOutline(isShown: isListCursor(hit.session.sessionID)) }
                        .id(hit.session.sessionID)
                    }
                } header: {
                    Text("messages in \(project)")
                        .font(.caption.monospaced())
                        .textCase(nil)
                }
            }
        }
        .sessionListStyle(flat: twoPane)
        .overlay {
            if search.hits.isEmpty {
                if search.isSearching || search.query.isEmpty {
                    if search.errorMessage == nil { ProgressView() }
                } else if !search.indexing {
                    ContentUnavailableView.search(text: search.query)
                }
            }
        }
        .onChange(of: listCursor) { _, id in
            guard let id else { return }
            withAnimation { proxy.scrollTo(id) }
        }
        }
    }

    private func emptyTitle(_ model: SessionListModel) -> String {
        if model.showsLiveOnly { return "Nothing live" }
        guard let project = model.selectedProject else { return "No sessions yet" }
        return "Nothing in \(project) yet"
    }

    /// The scope's name, marked while its live view shows.
    private static func title(_ model: SessionListModel) -> String {
        if model.showsNeedsYou { return "Needs you" }
        let scope = model.selectedProject ?? "Recent"
        guard model.showsLiveOnly else { return scope }
        return model.selectedProject.map { "\($0) · live" } ?? "Live"
    }

    /// Wraps an empty/error placeholder in a full-size scroll view so
    /// pull-to-refresh works even when there is no list to pull on.
    private func refreshableUnavailable<Content: View>(
        _ model: SessionListModel, @ViewBuilder content: () -> Content
    ) -> some View {
        let placeholder = content()
        return GeometryReader { proxy in
            ScrollView {
                placeholder
                    .frame(width: proxy.size.width, height: proxy.size.height)
                    // A broken model login matters most before any session
                    // exists, so the empty screen keeps the health alert too.
                    .overlay(alignment: .top) {
                        VStack(spacing: 12) {
                            if let ownerTasks, !ownerTasks.tasks.isEmpty {
                                OwnerTasksBanner(count: ownerTasks.tasks.count) { openYourTasks() }
                                    .padding(12)
                                    .background(
                                        Color(.secondarySystemBackground),
                                        in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                            }
                            if let health, !health.alerting.isEmpty {
                                HealthBanner(alerting: health.alerting) { showHealth = true }
                                    .padding(12)
                                    .background(
                                        Color(.secondarySystemBackground),
                                        in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                            }
                            // A project's first loop runs before it has rows.
                            if let loop = activeProjectLoop(model) {
                                ProjectLoopStatusLine(model: loop, standalone: true, open: loopLineAction)
                                    .buttonStyle(.plain)
                                    .padding(12)
                                    .background(
                                        Color(.secondarySystemBackground),
                                        in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                            }
                            if let card = digestCard(model) {
                                card
                                    .padding(12)
                                    .background(
                                        Color(.secondarySystemBackground),
                                        in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                            }
                        }
                        .padding()
                    }
            }
        }
        .refreshable { Analytics.action("refresh", via: .pull); await refreshAll(model) }
    }

    /// The scoped project's "Since you last looked" card while it has news.
    private func digestCard(_ model: SessionListModel) -> ProjectDigestCard? {
        guard let digest = projectDigest, let project = digest.project,
              project == model.selectedProject, !model.showsNeedsYou, !model.showsLiveOnly,
              let summary = digest.summary else { return nil }
        // The card counts as seen only when it renders on the visible home
        // list with the app active, not under a pushed screen.
        let onScreen = homeListVisible && scenePhase == .active && projectRecap == nil && recapDestination == nil
        let recap = ProjectRecap(project: project, summary: summary, since: digest.digest?.since ?? "",
                                 asOf: digest.digest?.asOf ?? "")
        return ProjectDigestCard(
            recap: recap, onScreen: onScreen,
            viewRecap: {
                Analytics.action("project.digest_recap")
                projectRecap = recap
            }, dismiss: { withAnimation { digest.dismiss() } },
            shown: { await digest.acknowledge(project: project, asOf: recap.asOf) })
    }

    /// Pull-to-refresh reloads the sessions and, alongside, the health checks.
    /// The scoped project's loop while it is active, for its status line.
    private func activeProjectLoop(_ model: SessionListModel) -> WorkLoopModel? {
        guard let projectLoop, projectLoop.state.isActive,
              projectLoop.project == model.selectedProject else { return nil }
        return projectLoop
    }

    /// The loop line's tap in the two-pane sidebar, whose own stack cannot
    /// show the loop screen; nil on a phone, where it is a plain push.
    private var loopLineAction: ((HomeDestination) -> Void)? {
        twoPane ? { show($0) } : nil
    }

    private func refreshAll(_ model: SessionListModel) async {
        Task { await health?.refresh() }
        Task { await ownerTasks?.refresh() }
        Task { await projectLoop?.refresh() }
        await model.refresh()
    }

    private func sessionList(_ model: SessionListModel) -> some View {
        ScrollViewReader { proxy in
        List {
            // Its own leading section, so it appearing or clearing is a plain
            // section insert/remove that never touches the session sections.
            if let ownerTasks, !ownerTasks.tasks.isEmpty {
                Section {
                    OwnerTasksBanner(count: ownerTasks.tasks.count) { openYourTasks() }
                }
            }
            if let health, !health.alerting.isEmpty {
                Section {
                    HealthBanner(alerting: health.alerting) { showHealth = true }
                }
            }
            // The scoped project's running loop, one tap from its screen.
            if let loop = activeProjectLoop(model) {
                Section {
                    ProjectLoopStatusLine(model: loop, open: loopLineAction)
                }
            }
            if let card = digestCard(model) {
                Section { card }
            }
            if let warning = model.partialWarning {
                Label(warning, systemImage: "exclamationmark.triangle.fill")
                    .font(.footnote)
                    .foregroundStyle(Theme.attention)
                    .accessibilityLabel("Partial results. \(warning)")
            }
            if model.showsNeedsYou, let error = needsYou?.errorMessage {
                Label(error, systemImage: "exclamationmark.triangle.fill")
                    .font(.footnote)
                    .foregroundStyle(Theme.attention)
            }
            // The daemon was unreachable: keep the rows, say so quietly.
            if let reason = model.staleReason {
                Label(SessionListModel.staleNote(lastUpdated: model.lastUpdated),
                    systemImage: "icloud.slash")
                    .font(.footnote)
                    .foregroundStyle(.secondary)
                    .accessibilityHint(reason)
            }
            ForEach(model.sections) { section in
                sessionSection(section, model: model)
            }
            // The live view is complete from the first page (the daemon pins
            // every live row), so older pages hold nothing for it; the queue
            // lists what the loaded pages hold.
            if model.hasMoreHistory && !model.showsLiveOnly && !model.showsNeedsYou {
                Button {
                    Task { await model.loadMoreHistory() }
                } label: {
                    HStack {
                        Text("Load older sessions")
                        if model.isLoadingMoreHistory { ProgressView() }
                    }
                }
                .disabled(model.isLoadingMoreHistory)
            }
        }
        .sessionListStyle(flat: twoPane)
        // Animate the optimistic (un)flag and any rollback: both land in the
        // same update that adds/removes the id from followUpUpdatingIDs.
        // Unanimated, the row snaps out from under the closing swipe action.
        .animation(.default, value: model.followUpUpdatingIDs)
        .refreshable { Analytics.action("refresh", via: .pull); await refreshAll(model) }
        // Keep the keyboard's row in view (rows carry section-scoped ids).
        .onChange(of: listCursor) { _, id in
            guard let id, let section = model.sections.first(where: {
                $0.sessions.contains { $0.sessionID == id }
            }) else { return }
            withAnimation { proxy.scrollTo(section.id + "/" + id) }
        }
        }
    }

    /// One list section. Split out of `sessionList`, along with `sessionRow`:
    /// as a single expression the List body no longer type-checks in
    /// reasonable time.
    private func sessionSection(_ section: SessionSection, model: SessionListModel) -> some View {
        Section {
            // Section-scoped row ids: a (un)flag moves a row between
            // sections, and a bare session id makes List animate that
            // as a cross-section move (rows below slide up first, then
            // the old row reappears and fades). Distinct ids make it a
            // plain delete from one section and insert into the other.
            ForEach(section.sessions.map { (section.id + "/" + $0.sessionID, $0) }, id: \.0) { _, session in
                sessionRow(session, in: section, model: model)
            }
        } header: {
            if let title = section.title {
                Label {
                    Text(title.lowercased())
                        .font(.caption.monospaced())
                } icon: {
                    if section.kind == .needsAnswer {
                        Image(systemName: "bell.badge.fill")
                            .foregroundStyle(Theme.attention)
                    } else if section.kind == .followUp {
                        Image(systemName: "flag.fill")
                            .foregroundStyle(Theme.attention)
                    } else if section.kind == .toRevisit {
                        Image(systemName: "arrowshape.turn.up.left.fill")
                            .foregroundStyle(Color.accentColor)
                    }
                }
                .textCase(nil)
            }
        }
    }

    @ViewBuilder
    private func sessionRow(
        _ session: Ycc_V1_SessionSummary, in section: SessionSection, model: SessionListModel
    ) -> some View {
        if model.showsNeedsYou, let needsYou {
            needsYouRow(session, in: section, model: model, needsYou: needsYou)
        } else {
            listRow(session, in: section, model: model)
        }
    }

    /// A "Needs you" queue row: a question to answer (in one tap when it
    /// offers options) or a reply to revisit, with Done.
    @ViewBuilder
    private func needsYouRow(
        _ session: Ycc_V1_SessionSummary, in section: SessionSection,
        model: SessionListModel, needsYou: NeedsYouModel
    ) -> some View {
        let destination = sessionDestination(session, model: model)
        let open = {
            Analytics.action("needs_you.open", attrs: ["kind": section.kind.rawValue])
            openFromList(destination)
        }
        if section.kind == .toRevisit {
            NeedsYouRevisitRow(
                session: session, project: model.displayProject(for: session),
                isUpdating: needsYou.doneUpdatingIDs.contains(session.sessionID),
                isUnread: model.isUnread(session),
                isCursor: isListCursor(session.sessionID),
                open: open,
                done: { markDone(session, model: model, needsYou: needsYou, via: .tap) })
            .swipeActions(edge: .trailing) {
                Button {
                    markDone(session, model: model, needsYou: needsYou, via: .swipe)
                } label: {
                    Label("Done", systemImage: "checkmark")
                }
                .tint(Color.accentColor)
            }
        } else {
            let state = needsYou.question(for: session)
            NeedsYouQuestionRow(
                session: session, project: model.displayProject(for: session),
                state: state,
                isCurrent: needsYou.isCurrent(session),
                isAnswering: needsYou.answeringIDs.contains(session.sessionID),
                isUnread: model.isUnread(session),
                isCursor: isListCursor(session.sessionID),
                open: open,
                answer: { index, _ in
                    // The ask these buttons were drawn for, which the
                    // daemon checks the answer against.
                    guard case .loaded(let question) = state else { return }
                    Analytics.action("needs_you.answer", attrs: ["option": String(index + 1)])
                    Task {
                        await needsYou.answer(session, project: model.project(for: session),
                                              askSeq: question.askSeq, optionIndex: index, list: model)
                    }
                })
        }
    }

    private func markDone(
        _ session: Ycc_V1_SessionSummary, model: SessionListModel,
        needsYou: NeedsYouModel, via: UsageAnalytics.Via
    ) {
        Task {
            await needsYou.markDone(session, list: model) {
                Analytics.action("needs_you.done", via: via, attrs: ["from": "queue"])
            }
        }
    }

    private func undoDone(_ receipt: NeedsYouDoneReceipt) {
        guard let model, let needsYou else { return }
        Task {
            await needsYou.undoDone(receipt, list: model) {
                Analytics.action("needs_you.undo_done", attrs: ["from": "queue"])
            }
        }
    }

    /// The asking rows whose gates the queue reads, keyed by row version.
    private var needsYouQuestionRows: [(session: Ycc_V1_SessionSummary, project: String)] {
        guard let model, model.showsNeedsYou, homeListVisible else { return [] }
        return model.needsYouQueue.filter { $0.kind == .needsAnswer }
            .flatMap(\.sessions)
            .map { ($0, model.project(for: $0)) }
    }

    /// Open on "Needs you" when a load finishes after launch or a return
    /// from a while away, if the phone-layout home list in portrait shows
    /// and the queue holds anything. Only once per such moment: a question
    /// arriving later never pulls the user off the scope they chose.
    private func applyNeedsYouDefault() {
        // Only a load that succeeded since then decides; the model's idle
        // state before its first load, or a failed reload, does not.
        guard let after = needsYouDefaultAfter, let model,
              let updated = model.lastUpdated, updated > after else { return }
        needsYouDefaultAfter = nil
        guard !twoPane, isPortrait, router.path.isEmpty, !drawerOpen, !model.showsNeedsYou else { return }
        let counts = model.needsYouCounts
        guard counts.questions + counts.toRevisit > 0 else { return }
        Analytics.action("scope.needs_you", via: .auto, attrs: ["from": "default"])
        model.selectNeedsYou()
    }

    @ViewBuilder
    private func listRow(
        _ session: Ycc_V1_SessionSummary, in section: SessionSection, model: SessionListModel
    ) -> some View {
        let destination = HomeDestination.session(
            id: session.sessionID,
            project: model.project(for: session),
            live: session.live,
            title: SessionListModel.displayTitle(for: session))
        // No row tint for needs-answer: the section header and
        // the gutter bell already carry the one attention cue.
        // Running sessions breathe instead (RunningGlow).
        let activeSessionID = router.path.last(where: { $0.screenKind == "session" })?.screenID
        SessionCell(
            isRunning: SessionListModel.lifecycleLabel(for: session) == "running",
            isFirst: session.sessionID == section.sessions.first?.sessionID,
            isLast: session.sessionID == section.sessions.last?.sessionID,
            isSelected: twoPane && activeSessionID == destination.screenID,
            isCursor: isListCursor(session.sessionID),
            flat: twoPane,
            // A drill-in pushes, as a NavigationLink would.
            open: { openFromList(destination) }
        ) {
            SessionRow(
                session: session,
                project: model.displayProject(for: session),
                showsProject: model.selectedProject == nil,
                isLoopOwned: model.isLoopSession(session),
                isUnread: model.isUnread(session))
        }
        .swipeActions(edge: .leading, allowsFullSwipe: false) {
            Button {
                setFollowUp(session, model: model, via: .swipe)
            } label: {
                Label(session.followUp ? "Unflag" : "Follow up",
                    systemImage: session.followUp ? "flag.slash" : "flag")
            }
            .tint(Theme.attention)
            .disabled(model.followUpUpdatingIDs.contains(session.sessionID))
        }
        // Acknowledging new agent output without reading it is a
        // legitimate answer to a badge, so it gets the trailing
        // (dismissive) edge.
        .swipeActions(edge: .trailing) {
            if model.isUnread(session) {
                Button {
                    Analytics.action("sessions.mark_read", via: .swipe)
                    model.markRead(session)
                } label: {
                    Label("Mark read", systemImage: "envelope.open")
                }
                .tint(.gray)
            }
        }
        .contextMenu {
            Button {
                setFollowUp(session, model: model, via: .contextMenu)
            } label: {
                Label(session.followUp ? "Remove follow-up flag" : "Flag for follow-up",
                    systemImage: session.followUp ? "flag.slash" : "flag")
            }
            .disabled(model.followUpUpdatingIDs.contains(session.sessionID))
            if model.isUnread(session) {
                Button {
                    Analytics.action("sessions.mark_read", via: .contextMenu)
                    model.markRead(session)
                } label: {
                    Label("Mark read", systemImage: "envelope.open")
                }
            }
            if !session.workstreamID.isEmpty {
                Button {
                    Analytics.action("sessions.open_workstreams", via: .contextMenu)
                    show(.workstreams(project: model.project(for: session)))
                } label: {
                    Label("Open workstreams", systemImage: "arrow.triangle.branch")
                }
            }
        }
    }

    private func setFollowUp(_ session: Ycc_V1_SessionSummary, model: SessionListModel, via: UsageAnalytics.Via) {
        Analytics.action(session.followUp ? "sessions.unflag" : "sessions.follow_up", via: via)
        Task {
            let updated = await model.setFollowUp(sessionID: session.sessionID, followUp: !session.followUp)
            if !updated, let message = model.followUpErrorMessage {
                followUpError = message
            }
        }
    }

    private func removeProject(_ project: Ycc_V1_ProjectInfo) {
        guard let model else { return }
        projectToRemove = nil
        Task {
            let removed = await model.removeProject(named: project.name)
            if !removed, !model.unauthorized {
                projectRemovalError = model.errorMessage ?? "The project could not be removed."
            }
        }
    }

    private func renameProject(_ project: Ycc_V1_ProjectInfo) {
        guard let model else { return }
        projectToRename = nil
        let newName = renameDraft.trimmingCharacters(in: .whitespacesAndNewlines)
        // Empty or unchanged: nothing to ask the daemon for.
        guard !newName.isEmpty, newName != project.name else { return }
        Task {
            let renamed = await model.renameProject(named: project.name, to: newName)
            if renamed {
                // Keep the "last viewed" chooser default pointing at the same
                // project under its new name.
                if lastViewedProject == project.name { lastViewedProject = newName }
            } else if !model.unauthorized {
                projectRenameError = model.errorMessage ?? "The project could not be renamed."
            }
        }
    }

    private func ensureLoaded() async {
        if model == nil {
            guard let client = app.client else { return }
            modelCacheGeneration = app.dataCache.generation
            model = SessionListModel(source: client, readMarks: app.readMarks, pinsDefaults: .standard)
            health = HealthModel(source: client)
            ownerTasks = OwnerTasksModel(source: client)
            projectDigest = ProjectDigestModel(source: client)
            allowance = SubscriptionAllowanceMeterModel(source: client, cache: app.dataCache)
            presetActions = PresetActionsModel(source: client, cache: app.dataCache)
            search = SessionSearchModel(source: client)
            needsYou = NeedsYouModel(source: client)
        }
        // Health and the preset actions are supplementary: never hold the
        // session list up for them.
        Task { await health?.refresh() }
        Task { await ownerTasks?.refresh() }
        Task { await presetActions?.load() }
        // A new model has never refreshed, so this always loads it; a
        // re-appearing landing view reuses a fresh list.
        await model?.refreshIfStale()
    }

    // MARK: - Deep links

    /// Consume a parked `ycc://` deep link once the landing view is loaded:
    /// a session link resolves to a live/persisted open (or a graceful alert on
    /// an unknown id); a project link sets the drawer scope (or alerts on an
    /// unknown project).
    private func consumePendingDeepLink() async {
        guard let link = app.pendingDeepLink else { return }
        app.pendingDeepLink = nil
        // The list must be loaded so resolution can consult the current sessions
        // and the registered project list: build it, or wait for a load in
        // flight (a cold-start push tap arrives during the first load).
        if model == nil {
            await ensureLoaded()
        } else {
            await model?.refreshIfStale()
        }
        switch link {
        case .session(let id, _):
            await openSession(id)
        case .project(let name, _):
            await openProject(name)
        }
    }

    /// Resolve a session id to the right project + live flag and navigate to it.
    /// Checks the already-loaded aggregate first, then scans every registered
    /// project. An id found nowhere yields a graceful alert.
    private func openSession(_ sessionID: String) async {
        guard let client = app.client else { return }
        if let match = model?.allSessions.first(where: { $0.sessionID == sessionID }) {
            show(.session(
                id: sessionID,
                project: model?.project(for: match) ?? "",
                live: match.live,
                title: SessionListModel.displayTitle(for: match)))
            return
        }
        do {
            var scanned = Set<String>()
            let projectsToScan = (model?.projects ?? []).map(\.name)
            for project in projectsToScan {
                guard scanned.insert(project).inserted else { continue }
                let sessions = try await client.listSessionHistory(project: project)
                if let match = sessions.first(where: { $0.sessionID == sessionID }) {
                    show(.session(
                        id: sessionID, project: project, live: match.live,
                        title: SessionListModel.displayTitle(for: match)))
                    return
                }
            }
            deepLinkError = "Session \(sessionID) was not found on this server."
        } catch YccError.unauthorized {
            app.handleUnauthorized()
        } catch let YccError.rpc(message) {
            deepLinkError = message
        } catch {
            deepLinkError = error.localizedDescription
        }
    }

    /// Apply a project deep link as the drawer scope if the project is registered.
    private func openProject(_ name: String) async {
        guard let model else { return }
        guard model.projects.contains(where: { $0.name == name }) else {
            deepLinkError = "Project “\(name)” is not registered on this server."
            return
        }
        model.selectedProject = name
    }

    /// Load the scoped project's "Since you last looked" card; the unscoped
    /// feed has none.
    private func loadProjectDigest() async {
        guard let digest = projectDigest else { return }
        guard let project = model?.selectedProject, !project.isEmpty else {
            digest.clear()
            return
        }
        await digest.load(project: project)
    }

    /// Load the scoped project's loop for its status line, then keep it
    /// current while the home list is on screen. Leaving the project drops it.
    private func pollProjectLoop() async {
        guard let project = model?.selectedProject, !project.isEmpty, let client = app.client else {
            projectLoop = nil
            return
        }
        if projectLoop?.project != project {
            projectLoop = WorkLoopModel(source: client, project: project, cache: app.dataCache)
        }
        guard homeListVisible, scenePhase == .active, let loop = projectLoop else { return }
        await ProjectLoopStatusLine.poll(loop)
    }
}

/// A page pushed on the two-pane sidebar's stack, over the workspace list.
enum SidebarPage: Hashable {
    /// The scoped session list.
    case sessions
}

/// What the scoped project's loop line polls for: the project, and whether
/// the home list is on screen with the app active.
private struct ProjectLoopKey: Equatable {
    let project: String?
    let polling: Bool
}

/// What the message search runs for: the scoped project and the field's text.
private struct MessageSearchKey: Equatable {
    let project: String?
    let text: String
}

/// One message search hit: the session's title and the message's age, who
/// wrote it and how many messages match, then the snippet with the matched
/// terms highlighted.
private struct MessageHitRow: View {
    let hit: Ycc_V1_SessionSearchHit

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                Text(SessionListModel.displayTitle(for: hit.session))
                    .font(.body)
                    .lineLimit(1)
                Spacer(minLength: 4)
                if let date = SessionSearchModel.date(of: hit) {
                    Text(SessionListModel.compactAge(of: date))
                        .font(.caption.monospaced())
                        .monospacedDigit()
                        .foregroundStyle(.secondary)
                        .fixedSize()
                        .accessibilityLabel(date.formatted(.relative(presentation: .named, unitsStyle: .wide)))
                }
            }
            Text(snippet)
                .font(.subheadline)
                .foregroundStyle(.secondary)
                .lineLimit(3)
            Text(meta)
                .font(.caption2.monospaced())
                .foregroundStyle(.secondary)
        }
        .padding(.vertical, 2)
        .contentShape(Rectangle())
    }

    private var meta: String {
        let who = SessionSearchModel.kindLabel(hit.kind).lowercased()
        guard hit.matchCount > 1 else { return who }
        return "\(who) · \(hit.matchCount) matching messages"
    }

    private var snippet: AttributedString {
        var out = AttributedString()
        for span in hit.snippet {
            var part = AttributedString(span.text.replacingOccurrences(of: "\n", with: " "))
            if span.match {
                part.foregroundColor = .primary
                part.backgroundColor = Color.accentColor.opacity(0.2)
                part.inlinePresentationIntent = .stronglyEmphasized
            }
            out += part
        }
        return out
    }
}

/// A pending "new session" presentation: the project chooser first when the
/// Recent feed must ask, then the composer in the chosen project. A `nil`
/// project means "no explicit choice" — the composer falls back to its own
/// remembered project. The id is fixed per request so the chooser → composer
/// step updates the presented sheet rather than replacing it.
private struct NewSessionRequest: Identifiable {
    var project: String?
    var choosingProject = false
    let id = UUID()
}

/// One showing of ⌘⇧N's capture sheet.
private struct CaptureRequest: Identifiable {
    var backlog: BacklogModel?
    let id = UUID()
}

/// One showing of the ⌘K switcher, with what it lists.
private struct GoToRequest: Identifiable {
    let sources: GoToSources
    let id = UUID()
}

private extension View {
    /// The session list's style: inset-grouped cards on a phone; flat in the
    /// narrow two-pane sidebar, where the cards' margins took about a third
    /// of the column's width from the rows' titles.
    @ViewBuilder
    func sessionListStyle(flat: Bool) -> some View {
        if flat {
            listStyle(.plain)
        } else {
            listStyle(.insetGrouped)
        }
    }
}

/// A session row laid out edge to edge in its list cell, with its own
/// disclosure chevron and, while running, the glow behind it.
///
/// Every row keeps the system cell background and draws the glow as row
/// content. Swapping a running row's
/// `.listRowBackground` in and out was unreliable on device: such rows
/// sometimes came back with no background at all (no card, no glow) after
/// the list had been hidden under a session view (0486). The row is a
/// Button that pushes the session rather than a NavigationLink, so List
/// adds no accessory chevron (which the glow would have to stop short of);
/// VoiceOver reads it as one button.
private struct SessionCell<Content: View>: View {
    var isRunning: Bool
    var isFirst: Bool
    var isLast: Bool
    /// The row's session is the two-pane detail column's screen.
    var isSelected = false
    /// The hardware keyboard's highlighted row.
    var isCursor = false
    /// The row sits in the two-pane sidebar's flat (plain) list: no
    /// disclosure chevron, since a pick opens beside the list rather than
    /// drilling in, and the selected row's marker already shows what is open.
    var flat = false
    var open: () -> Void
    @ViewBuilder var content: Content

    /// The system row's content margins (matched against the default
    /// NavigationLink row on the iOS 27 simulator); a flat row, with no
    /// chevron to balance, keeps its sides even.
    private var padding: EdgeInsets {
        EdgeInsets(top: 15, leading: 16, bottom: 15, trailing: flat ? 16 : 18)
    }

    var body: some View {
        Button(action: open) {
            HStack(spacing: 10) {
                content
                if !flat {
                    Image(systemName: "chevron.forward")
                        .font(.body.weight(.semibold))
                        .imageScale(.small)
                        .foregroundStyle(Color(.tertiaryLabel))
                        .accessibilityHidden(true)
                }
            }
            .padding(padding)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background {
                if isSelected {
                    // A full-height bar on the cell's leading edge, clear of
                    // the running glow inside it; no row tint. Only the
                    // two-pane sidebar, a flat list, selects rows.
                    Rectangle()
                        .fill(Color.accentColor)
                        .frame(width: 4)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                if isRunning { RunningGlow(isFirst: isFirst, isLast: isLast, flat: flat) }
            }
        }
        .buttonStyle(PressHighlight())
        .overlay { KeyCursorOutline(isShown: isCursor) }
        .listRowInsets(EdgeInsets())
        // A flat list's separator would run through the gap between two
        // running rows' glows, which already outline each row.
        .listRowSeparator(flat && isRunning ? .hidden : .automatic)
    }

    /// Leaves the label's own colours alone (a default-styled List button
    /// re-tints them) and draws the cell's press highlight, which List only
    /// draws for default-styled buttons, under the glow.
    private struct PressHighlight: ButtonStyle {
        func makeBody(configuration: Configuration) -> some View {
            configuration.label
                .contentShape(Rectangle())
                .background(configuration.isPressed ? Color(.systemGray4) : .clear)
        }
    }
}

/// The glow behind a running session's row: an "on" LED glow with no
/// drawn line. A thin blurred stroke centred on the outline makes the light
/// densest where a border would be; it spreads only a few points outward, so
/// it fades inside the cell instead of cutting off against neighbouring rows.
/// Wider blurred strokes, masked to the inside, carry the glow further in.
/// No fill. Swells and fades on a 3s cycle; TimelineView drives the phase so
/// the pulse survives List cell reuse, and Reduce Motion holds a steady glow.
///
/// The outline follows the cell's own shape: in an inset-grouped list only a
/// section's first row has rounded (top) corners and its last row rounded
/// (bottom) corners, concentric with the section card; other corners are square.
/// A flat list has no card to follow, so each running row glows as its own
/// rounded rectangle.
private struct RunningGlow: View {
    var isFirst: Bool
    var isLast: Bool
    var flat = false
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    /// The inset-grouped section card's corner radius (continuous): fitted to
    /// the iOS 27 simulator's rendering against UIKit continuous-corner paths.
    private static let sectionRadius: CGFloat = 26
    /// How far the glow's outline sits inside the cell.
    private static let inset: CGFloat = 6
    /// A flat row's glow corner radius.
    private static let flatRadius: CGFloat = 14

    var body: some View {
        glow.accessibilityHidden(true)
    }

    private var glow: some View {
        TimelineView(.animation(minimumInterval: 1.0 / 30, paused: reduceMotion)) { context in
            let phase = reduceMotion
                ? 0.6
                : (sin(context.date.timeIntervalSinceReferenceDate * 2 * .pi / 3) + 1) / 2
            let r = Self.sectionRadius - Self.inset
            let outline = UnevenRoundedRectangle(
                cornerRadii: flat
                    ? .init(topLeading: Self.flatRadius, bottomLeading: Self.flatRadius,
                            bottomTrailing: Self.flatRadius, topTrailing: Self.flatRadius)
                    : .init(
                        topLeading: isFirst ? r : 0, bottomLeading: isLast ? r : 0,
                        bottomTrailing: isLast ? r : 0, topTrailing: isFirst ? r : 0),
                style: .continuous)
            ZStack {
                ZStack {
                    outline.stroke(Theme.liveGlow, lineWidth: 12)
                        .blur(radius: 12)
                        .opacity(0.04 + 0.5 * phase)
                    outline.stroke(Theme.liveGlow, lineWidth: 5)
                        .blur(radius: 5)
                        .opacity(0.08 + 0.6 * phase)
                }
                .mask(outline)
                outline.stroke(Theme.liveGlow, lineWidth: 2)
                    .blur(radius: 1.5)
                    .opacity(0.18 + 0.72 * phase)
            }
            .padding(Self.inset)
        }
    }
}

/// A single session row, laid out like a mail inbox entry so it scans fast:
///
///     ▪  project  0431                           13m
///        Title of the session, wrapping to at
///        most two lines
///        ▪ running · work · via loop
///
/// The leading gutter carries the loudest attention signal (needs-answer bell,
/// else the unread square) without shifting the text column; unread also bolds
/// the title. The header says *where* (project in the unscoped feed, focus
/// tasks) and *when*; the footer is one quiet mono line of routine metadata. A
/// row with nothing to put in the header (a plain chat in a project-scoped list)
/// moves the timestamp onto the title line instead of spending a line on it.
private struct SessionRow: View {
    let session: Ycc_V1_SessionSummary
    var project = ""
    var showsProject = false
    var isLoopOwned = false
    var isUnread = false

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            indicator
                .font(.subheadline)
                .imageScale(.small)
                .frame(width: 14)
            VStack(alignment: .leading, spacing: 3) {
                if hasHeaderLead {
                    header
                    title
                } else {
                    HStack(alignment: .firstTextBaseline, spacing: 6) {
                        title
                        Spacer(minLength: 4)
                        trailingStatus
                            .font(.caption.monospaced())
                            .foregroundStyle(.secondary)
                    }
                }
                footer
            }
        }
        .padding(.vertical, 2)
    }

    @ViewBuilder
    private var indicator: some View {
        if session.live && session.waitingInput {
            Image(systemName: "bell.badge.fill")
                .foregroundStyle(Theme.attention)
                .accessibilityLabel("needs answer")
        } else if isUnread {
            Rectangle()
                .fill(Color.accentColor)
                .frame(width: 7, height: 7)
                .accessibilityLabel("unread")
        } else {
            // Zero height so it sits on the baseline without growing the row.
            Color.clear.frame(height: 0)
        }
    }

    private var visibleProject: String? {
        showsProject && !project.isEmpty ? project : nil
    }

    private var taskLabels: [String] {
        SessionListModel.taskChipLabels(for: session)
    }

    private var hasHeaderLead: Bool {
        visibleProject != nil || !taskLabels.isEmpty
    }

    /// Actively working, foreground or background — the rows whose trailing
    /// slot shows run time rather than activity age.
    private var isRunning: Bool {
        let lifecycle = SessionListModel.lifecycleLabel(for: session)
        return lifecycle == "running" || lifecycle == "background"
    }

    private var header: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            if let visibleProject {
                Text(visibleProject)
                    .foregroundStyle(.primary.opacity(0.8))
                    .lineLimit(1)
                    .accessibilityLabel("project \(visibleProject)")
            }
            if !taskLabels.isEmpty {
                Text(taskLabels.joined(separator: " "))
                    .lineLimit(1)
                    .layoutPriority(-1)
                    .accessibilityLabel(taskLabels.map(taskAccessibilityLabel).joined(separator: ", "))
            }
            Spacer(minLength: 4)
            trailingStatus
        }
        .font(.caption.monospaced())
        .foregroundStyle(.secondary)
    }

    private var title: some View {
        Text(SessionListModel.displayTitle(for: session))
            .font(isUnread ? .body.weight(.semibold) : .body)
            .foregroundStyle(.primary)
            // Titles are derived from the opening prompt, so one line
            // truncates almost every row into uselessness.
            .lineLimit(2)
    }

    /// The follow-up flag and the compact activity age, right-aligned. A
    /// running session's activity age is always ~"now", so it shows how long
    /// the session has been running instead, ticking every 30s.
    @ViewBuilder
    private var trailingStatus: some View {
        if session.followUp {
            Image(systemName: "flag.fill")
                .imageScale(.small)
                .foregroundStyle(Theme.attention)
                .accessibilityLabel("flagged for follow-up")
        }
        if isRunning, SessionListModel.sessionDuration(session) != nil {
            TimelineView(.periodic(from: .now, by: 30)) { context in
                let seconds = SessionListModel.sessionDuration(session, now: context.date) ?? 0
                Text(SessionListModel.durationText(seconds))
                    .monospacedDigit()
                    .lineLimit(1)
                    .fixedSize()
                    .accessibilityLabel("running for \(SessionListModel.durationAccessibilityText(seconds))")
            }
        } else if let date = SessionListModel.recencyDate(session) {
            Text(SessionListModel.compactAge(of: date))
                .monospacedDigit()
                .lineLimit(1)
                .fixedSize()
                .accessibilityLabel(date.formatted(.relative(presentation: .named, unitsStyle: .wide)))
        }
    }

    @ViewBuilder
    private var footer: some View {
        // The gutter bell already says "waiting"; don't repeat it in words.
        let lifecycle = SessionListModel.lifecycleLabel(for: session)
            .flatMap { $0 == "waiting" ? nil : $0 }
        let items = SessionListModel.metadataItems(for: session, isLoopOwned: isLoopOwned)
        let inWorkstream = !session.workstreamID.isEmpty
        if lifecycle != nil || !items.isEmpty || inWorkstream {
            HStack(spacing: 6) {
                if let lifecycle {
                    StatusBadge(label: lifecycle)
                }
                // The web's branch mark: this session runs in its own
                // workstream (the row's context menu opens Workstreams).
                if inWorkstream {
                    Image(systemName: "arrow.triangle.branch")
                        .imageScale(.small)
                        .accessibilityLabel("workstream session")
                }
                if !items.isEmpty {
                    Text(items.joined(separator: " · "))
                        .lineLimit(1)
                        .accessibilityLabel(items
                            .map { $0 == "via loop" ? "via work loop" : $0 == "fork" ? "forked session" : $0 }
                            .joined(separator: ", "))
                }
            }
            .font(.caption2.monospaced())
            .foregroundStyle(.secondary)
        }
    }

    private func taskAccessibilityLabel(_ label: String) -> String {
        if label.hasPrefix("+"), let count = Int(label.dropFirst()) {
            return "\(count) more tasks"
        }
        return "task \(label)"
    }
}

/// A compact lifecycle word. Routine `idle` and unknown legacy values are
/// filtered by SessionListModel before this view is created.
private struct StatusBadge: View {
    let label: String

    var body: some View {
        StatusWord(text: label, color: color, live: label == "running" || label == "background")
            .accessibilityElement(children: .ignore)
            .accessibilityLabel("session status \(label)")
    }

    private var color: Color {
        switch label {
        case "running", "background": return Theme.live
        case "waiting", "paused": return Theme.attention
        case "error": return Theme.danger
        default: return .secondary
        }
    }
}
