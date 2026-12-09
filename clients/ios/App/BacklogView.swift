import SwiftUI
import YccKit
import YccProto

/// The backlog browser has two presentations over the same data:
///
/// - **Board** (default) — horizontally snapping kanban lanes in workflow order
///   (proposed → todo → in progress → in review → blocked → done), each a column
///   of cards. Empty lanes are kept so the board keeps its shape and so there is
///   always somewhere to move a card to.
/// - **List** — the compact sectioned list, for scanning a large backlog.
///
/// Tapping a card opens the task detail; the card's move menu and the long-press
/// context menu change status in place; the toolbar "+" opens quick capture and
/// its play/stop button starts or stops the project's work loop, and the
/// overflow menu holds the sort order, a link to the work loop, automatic-grooming
/// status, and the daemon's backlog-placed presets (grooming) and re-onboarding.
/// Resting work loops and groom schedules take no header space: compact status
/// pills appear only while a loop or groom is active (or has detached waiting
/// sessions), and dismissible failure strips appear only when a run failed. A
/// mid-screen `.unauthorized` failure routes back to the connect screen via
/// ``AppModel/handleUnauthorized()``.
///
/// A hardware keyboard moves an outlined cursor over the cards or rows,
/// opens and moves its task, and filters with `/` (``keyboardActions(_:)``).
struct BacklogView: View {
    @Environment(AppModel.self) private var app
    @Environment(HomeRouter.self) private var router
    @Environment(\.isTwoPaneSidebarOpen) private var sidebarBeside

    @State private var model: BacklogModel?
    @State private var loopModel: WorkLoopModel?
    @State private var lastLoopKey: LoopSnapshotKey?
    @State private var showCapture = false
    /// The capture sheet was opened from the keyboard (⌘⇧N).
    @State private var captureFromKeyboard = false
    /// The loop model the start sheet configures, while it shows; Start
    /// applies only while that project is still selected.
    @State private var pendingLoopStart: WorkLoopModel?
    @State private var showLoopStopConfirmation = false
    /// Backlog grooming and re-onboarding, placed by the daemon (ListModes).
    @State private var presetActions: PresetActionsModel?
    /// Automatic backlog grooming (GetBacklogGroom) for `groomProject`.
    @State private var groomStatus: Ycc_V1_GetBacklogGroomResponse?
    @State private var groomProject = ""
    @State private var showGroomSheet = false
    @State private var isStartingGroom = false
    @State private var groomError: String?
    /// Board vs list, remembered across launches.
    @AppStorage("backlog.presentation") private var presentation: Presentation = .board
    /// Card/row ordering, shared by both presentations and remembered across launches.
    @AppStorage("backlog.sort") private var backlogSort: BacklogSort = .newestFirst
    /// Dismissed failure-banner keys (JSON string arrays, capped to the last 50).
    @AppStorage("backlog.dismissedLoopBanners") private var dismissedLoopBannersRaw = "[]"
    @AppStorage("backlog.dismissedGroomBanners") private var dismissedGroomBannersRaw = "[]"
    /// The hardware keyboard's highlighted card or row.
    @State private var cursor = BacklogKeyCursor()
    /// The `/` filter field shows (only the keyboard opens it).
    @State private var showsFilter = false
    @FocusState private var filterFocused: Bool

    /// The project to scope the backlog to (carried from the landing view).
    private let initialProject: String

    enum Presentation: String {
        case board, list
    }

    private struct LoopSnapshotKey: Equatable {
        let project: String
        let state: WorkLoopState
        let sessionsRun: Int32
    }

    init(initialProject: String) {
        self.initialProject = initialProject
    }

    var body: some View {
        // Dialogs and alerts are applied in a separate function: as one chain
        // with inline optional-chaining Bindings the type checker gives up.
        withDialogs(
            Group {
                if let model {
                    content(model)
                } else {
                    ProgressView()
                }
            }
            .navigationTitle("Backlog")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            if let model, model.showsProjectFilter {
                ToolbarItem(placement: .topBarLeading) {
                    projectFilter(model)
                }
            }
            if let loopModel = scopedLoopModel, app.client != nil {
                ToolbarItem(placement: .topBarTrailing) {
                    loopButton(loopModel)
                }
            }
            ToolbarItem(placement: .topBarTrailing) {
                presentationToggle
            }
            ToolbarItem(placement: .topBarTrailing) {
                moreMenu
            }
            ToolbarItem(placement: .topBarTrailing) {
                Button {
                    captureFromKeyboard = false
                    showCapture = true
                } label: {
                    Label("Capture task", systemImage: "plus")
                }
                .disabled(model == nil)
            }
        }
        )
        .task { await ensureLoaded() }
        .presetActionAlerts(presetActions, app: app)
        .task(id: workLoopTaskID) { await loadAndPollWorkLoop() }
        .task(id: groomTaskID) { await loadAndPollGroomStatus() }
        .task(id: groomTaskID) { await pollBacklog() }
        .onChange(of: model?.unauthorized ?? false) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
        .onChange(of: loopModel?.unauthorized ?? false) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
        .onChange(of: backlogSort) { _, sort in
            model?.sort = sort
        }
        .onAppear {
            // With a hardware keyboard the backlog takes focus, unless the
            // list beside it keeps it.
            let hub = KeyboardHub.shared
            if hub.hasHardwareKeyboard && !(sidebarBeside && hub.focus == .list) { hub.focus = .detail }
        }
        .keyActions(.screen, model.map(keyboardActions) ?? [])
    }

    private var loopActionErrorPresented: Binding<Bool> {
        Binding(
            get: { scopedLoopModel?.actionError != nil },
            set: { if !$0 { scopedLoopModel?.actionError = nil } })
    }

    private var loopCompletionPresented: Binding<Bool> {
        Binding(
            get: { scopedLoopModel?.completionMessage != nil },
            set: { if !$0 { scopedLoopModel?.completionMessage = nil } })
    }

    /// Capture sheet, work-loop start/stop dialogs, and result alerts.
    private func withDialogs(_ content: some View) -> some View {
        content
        .sheet(item: $pendingLoopStart) { target in
            WorkLoopStartSheet(model: target) {
                // A project switch meanwhile drops the start.
                guard target === scopedLoopModel else { return }
                Analytics.action("loop.start")
                Task { await target.start() }
            }
        }
        .workLoopStopConfirmation(
            isPresented: $showLoopStopConfirmation,
            message: WorkLoopModel.stopConfirmMessage(for: scopedLoopModel?.loop)
        ) {
            guard let loopModel = scopedLoopModel else { return }
            Task { await loopModel.stop() }
        }
        .sheet(isPresented: $showGroomSheet) {
            if let groomStatus {
                groomSheet(groomStatus, project: groomProject)
            }
        }
        .alert(
            "Couldn’t start grooming",
            isPresented: Binding(get: { groomError != nil }, set: { if !$0 { groomError = nil } }),
            presenting: groomError
        ) { _ in
            Button("OK", role: .cancel) { groomError = nil }
        } message: { message in
            Text(message)
        }
        .sheet(isPresented: $showCapture) {
            if let model {
                QuickCaptureView(model: model, focusesTitle: captureFromKeyboard)
                    .trackedFlow("quick_capture")
            }
        }
        .alert(
            "Action failed",
            isPresented: loopActionErrorPresented,
            presenting: scopedLoopModel?.actionError
        ) { _ in
            Button("OK", role: .cancel) { scopedLoopModel?.actionError = nil }
        } message: { message in
            Text(message)
        }
        .alert(
            "Work loop finished",
            isPresented: loopCompletionPresented,
            presenting: scopedLoopModel?.completionMessage
        ) { _ in
            Button("OK", role: .cancel) { scopedLoopModel?.completionMessage = nil }
        } message: { message in
            Text(message)
        }
    }

    private var presentationToggle: some View {
        Button {
            withAnimation(.snappy) {
                presentation = presentation == .board ? .list : .board
            }
        } label: {
            Label(
                presentation == .board ? "Show as list" : "Show as board",
                systemImage: presentation == .board
                    ? "list.bullet"
                    : "rectangle.split.3x1")
        }
        .disabled(model == nil)
    }

    /// Starts the scoped project's work loop, or stops it (after confirmation)
    /// while it runs; disabled while it is stopping or an action is in flight.
    @ViewBuilder
    private func loopButton(_ loopModel: WorkLoopModel) -> some View {
        let state = loopModel.state
        if state.isActive {
            Button(role: .destructive) {
                showLoopStopConfirmation = true
            } label: {
                Label(state == .stopping ? "Stopping work loop…" : "Stop work loop",
                      systemImage: "stop.circle")
            }
            .disabled(!loopModel.canStop)
        } else {
            Button {
                pendingLoopStart = loopModel
            } label: {
                Label("Start work loop", systemImage: "play.circle")
            }
            .disabled(!loopModel.canStart)
        }
    }

    /// Sort order, a link to the work loop, automatic-grooming status, and the
    /// project's preset actions (groom the backlog, onboard / re-onboard) when a
    /// single project is shown. Starting and stopping the loop sit in the
    /// toolbar (``loopButton(_:)``).
    private var moreMenu: some View {
        Menu {
            Section("Sort") {
                Picker("Sort", selection: $backlogSort) {
                    ForEach(BacklogSort.allCases) { sort in
                        Text(sort.title).tag(sort)
                    }
                }
            }
            if let model, !model.selectedProject.isEmpty, app.client != nil {
                Section("Work loop") {
                    Button {
                        router.open(.workLoop(project: model.selectedProject))
                    } label: {
                        Label("Open work loop", systemImage: "arrow.triangle.2.circlepath")
                    }
                }
                Section {
                    if let groomStatus = scopedGroomStatus {
                        if !groomStatus.groomSessionID.isEmpty {
                            Button {
                                openGroomSession(groomStatus.groomSessionID, project: groomProject, live: true)
                            } label: {
                                Label("Watch groom", systemImage: "eye")
                            }
                        }
                        Button {
                            Analytics.action("backlog.groom_details", via: .tap)
                            showGroomSheet = true
                            Task { await loadGroomStatus() }
                        } label: {
                            Label("Grooming status", systemImage: "doc.text.magnifyingglass")
                        }
                    }
                    if let presetActions {
                        presetActionButtons(
                            presetActions, project: model.selectedProject,
                            placements: [PresetPlacement.backlog, PresetPlacement.onboarding],
                            needsOnboarding: model.projects
                                .first(where: { $0.name == model.selectedProject })?.needsOnboardingStatus,
                            open: { router.open($0) })
                    }
                }
            }
        } label: {
            Label("More backlog actions", systemImage: "ellipsis.circle")
        }
        .disabled(model == nil)
    }

    private func content(_ model: BacklogModel) -> some View {
        VStack(spacing: 0) {
            if !model.selectedProject.isEmpty, app.client != nil {
                headerStatusBar(model)
                loopFailureBanner(model)
                groomFailureBanner(model)
            }
            if showsFilter {
                filterBar(model)
            }
            backlogContent(model)
        }
        .overlay(alignment: .top) { KeyFocusMarker(region: .detail) }
    }

    /// The `/` filter: narrows the board and list to tasks whose id or title
    /// contains the text. Return keeps it and goes back to the cards; Esc
    /// clears it.
    private func filterBar(_ model: BacklogModel) -> some View {
        VStack(spacing: 0) {
            HStack(spacing: 8) {
                Image(systemName: "line.3.horizontal.decrease")
                    .foregroundStyle(.secondary)
                TextField("Filter tasks", text: Binding(get: { model.filter }, set: { model.filter = $0 }))
                    .focused($filterFocused)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .submitLabel(.done)
                    .onSubmit { filterFocused = false }
                Button {
                    closeFilter(model)
                } label: {
                    Image(systemName: "xmark.circle.fill")
                        .foregroundStyle(.secondary)
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Clear filter")
            }
            .padding(.horizontal, 16)
            .padding(.vertical, 8)
            .background(Color(.systemGroupedBackground))
            Divider()
        }
    }

    private func closeFilter(_ model: BacklogModel) {
        model.filter = ""
        filterFocused = false
        showsFilter = false
    }

    @ViewBuilder
    private func backlogContent(_ model: BacklogModel) -> some View {
        if model.isLoading && model.tasks.isEmpty {
            ProgressView()
        } else if let errorMessage = model.errorMessage, model.tasks.isEmpty {
            ContentUnavailableView(
                "Couldn’t load backlog",
                systemImage: "exclamationmark.triangle",
                description: Text(errorMessage))
        } else if model.tasks.isEmpty {
            ContentUnavailableView {
                Label("Backlog is empty", systemImage: "checklist")
            } description: {
                Text("Capture a task with the + button.")
            } actions: {
                Button("Capture task") {
                    captureFromKeyboard = false
                    showCapture = true
                }
            }
        } else if presentation == .board {
            BacklogBoard(model: model, cursor: shownCursor(model))
                .alert(
                    "Couldn’t update task",
                    isPresented: updateErrorBinding(model),
                    presenting: model.updateError
                ) { _ in
                    Button("OK", role: .cancel) { model.updateError = nil }
                } message: { message in
                    Text(message)
                }
        } else {
            taskList(model)
        }
    }

    private var scopedGroomStatus: Ycc_V1_GetBacklogGroomResponse? {
        guard let model, let groomStatus,
              !model.selectedProject.isEmpty,
              groomProject == model.selectedProject else { return nil }
        return groomStatus
    }

    private var currentDecisionsTaskID: String? {
        guard let raw = scopedGroomStatus?.decisionsTaskID.trimmingCharacters(in: .whitespacesAndNewlines),
              !raw.isEmpty else { return nil }
        return raw
    }

    // MARK: - Header status pills & failure banners

    private struct LoopPillModel {
        let label: String
        let tone: HeaderPillTone
        let accessibilityLabel: String
    }

    private func loopPillModel(for model: BacklogModel) -> LoopPillModel? {
        guard let loop = scopedLoopModel?.loop else { return nil }
        let state = WorkLoopModel.state(for: loop)
        if state.isActive {
            let slots = WorkLoopModel.slotsLine(for: loop)
            let detail: String
            if state == .stopping {
                detail = "stopping…"
            } else {
                detail = slots.isEmpty ? state.title.lowercased() : slots
            }
            let tone: HeaderPillTone = switch state {
            case .running: .running
            case .waiting: .waiting
            default: .stopping
            }
            return LoopPillModel(
                label: "Loop · \(detail)",
                tone: tone,
                accessibilityLabel: "Work loop: \(WorkLoopModel.bannerLine(for: loop))")
        }
        if state == .finished, !WorkLoopModel.isFailureOutcome(loop.outcome) {
            let waiting = WorkLoopModel.outcomeWaitingCount(loop.outcome)
            if waiting > 0 {
                return LoopPillModel(
                    label: "Loop · \(waiting) waiting",
                    tone: .muted,
                    accessibilityLabel: "Work loop: \(WorkLoopModel.compactOutcome(loop.outcome))")
            }
        }
        return nil
    }

    /// Compact inline pills shown only while a work loop or automatic groom is
    /// live (or detached loop sessions are still waiting on background jobs),
    /// plus a Decisions shortcut in list view. Takes zero height at rest.
    @ViewBuilder
    private func headerStatusBar(_ model: BacklogModel) -> some View {
        let loopPill = loopPillModel(for: model)
        let runningGroomID = scopedGroomStatus.flatMap { $0.groomSessionID.isEmpty ? nil : $0.groomSessionID }
        let listDecisionsID = presentation == .list ? currentDecisionsTaskID : nil

        if loopPill != nil || runningGroomID != nil || listDecisionsID != nil {
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 8) {
                    if let loopPill {
                        Button {
                            router.open(.workLoop(project: model.selectedProject))
                        } label: {
                            HeaderStatusPill(label: loopPill.label, tone: loopPill.tone)
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel(loopPill.accessibilityLabel)
                        .accessibilityHint("Opens the work loop")
                    }
                    if let runningGroomID {
                        Button {
                            Analytics.action("backlog.watch_groom", via: .tap)
                            openGroomSession(runningGroomID, project: model.selectedProject, live: true)
                        } label: {
                            HeaderStatusPill(label: "Grooming…", tone: .running)
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel("Backlog grooming in progress")
                        .accessibilityHint("Opens the live grooming session")
                    }
                    if let listDecisionsID {
                        Button {
                            router.open(.taskDetail(
                                project: model.selectedProject,
                                taskID: listDecisionsID,
                                title: "Backlog groom: decisions needed"))
                        } label: {
                            HeaderStatusPill(label: "Decisions (\(listDecisionsID))", tone: .decisions)
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel("Backlog groom decisions needed, task \(listDecisionsID)")
                    }
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 8)
            }
            .background(Color(.systemGroupedBackground))
            Divider()
        }
    }

    /// Dismissible failure strip: shown only when the latest work loop ended in
    /// a genuine failure (not a normal drain, requested stop, or budget cap).
    @ViewBuilder
    private func loopFailureBanner(_ model: BacklogModel) -> some View {
        if let loop = scopedLoopModel?.loop,
           WorkLoopModel.state(for: loop) == .finished,
           WorkLoopModel.isFailureOutcome(loop.outcome) {
            let dismissKey = loop.loopID.isEmpty ? "\(model.selectedProject):\(loop.outcome)" : loop.loopID
            if !Self.dismissedKeys(from: dismissedLoopBannersRaw).contains(dismissKey) {
                let compact = WorkLoopModel.compactOutcome(loop.outcome)
                HStack(spacing: 10) {
                    Button {
                        router.open(.workLoop(project: model.selectedProject))
                    } label: {
                        HStack(spacing: 8) {
                            Image(systemName: "exclamationmark.triangle")
                                .font(.caption)
                                .foregroundStyle(Theme.danger)
                            Text("Work loop · \(compact)")
                                .font(.caption)
                                .foregroundStyle(.primary)
                                .lineLimit(2)
                                .multilineTextAlignment(.leading)
                            Spacer(minLength: 0)
                        }
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Work loop failed: \(compact)")
                    .accessibilityHint("Opens the work loop")

                    Button {
                        dismissedLoopBannersRaw = Self.appendingDismissedKey(
                            dismissKey, to: dismissedLoopBannersRaw)
                    } label: {
                        Image(systemName: "xmark")
                            .font(.caption.weight(.semibold))
                            .foregroundStyle(.secondary)
                            .padding(4)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Dismiss work loop failure")
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 8)
                .background(Theme.danger.opacity(0.08))
                .background(Color(.secondarySystemGroupedBackground))
                Divider()
            }
        }
    }

    // MARK: - Automatic backlog grooming

    /// Dismissible failure strip: shown only when the latest automatic groom
    /// failed (resting/due schedules stay out of the way; status and manual
    /// grooming live in the overflow menu).
    @ViewBuilder
    private func groomFailureBanner(_ model: BacklogModel) -> some View {
        if let status = scopedGroomStatus, BacklogGroomSummary.failed(status) {
            let project = model.selectedProject
            let dismissKey = status.lastGroom.sessionID.isEmpty
                ? "\(project):failed"
                : status.lastGroom.sessionID
            if !Self.dismissedKeys(from: dismissedGroomBannersRaw).contains(dismissKey) {
                let line = BacklogGroomSummary.line(status)
                HStack(spacing: 10) {
                    Button {
                        Analytics.action("backlog.groom_details", via: .tap)
                        showGroomSheet = true
                        Task { await loadGroomStatus() }
                    } label: {
                        HStack(spacing: 8) {
                            Image(systemName: "exclamationmark.triangle")
                                .font(.caption)
                                .foregroundStyle(Theme.danger)
                            Text("Backlog groom · \(line)")
                                .font(.caption)
                                .foregroundStyle(.primary)
                                .lineLimit(2)
                                .multilineTextAlignment(.leading)
                            Spacer(minLength: 0)
                        }
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Backlog grooming failed: \(line)")
                    .accessibilityHint("Shows the latest groom's report")

                    Button {
                        startGroom(project: project)
                    } label: {
                        Text(isStartingGroom ? "Starting…" : "Retry")
                            .font(.caption.weight(.semibold))
                    }
                    .disabled(isStartingGroom)

                    Button {
                        dismissedGroomBannersRaw = Self.appendingDismissedKey(
                            dismissKey, to: dismissedGroomBannersRaw)
                    } label: {
                        Image(systemName: "xmark")
                            .font(.caption.weight(.semibold))
                            .foregroundStyle(.secondary)
                            .padding(4)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Dismiss groom failure")
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 8)
                .background(Theme.danger.opacity(0.08))
                .background(Color(.secondarySystemGroupedBackground))
                Divider()
            }
        }
    }

    private static func dismissedKeys(from raw: String) -> [String] {
        guard let data = raw.data(using: .utf8),
              let decoded = try? JSONDecoder().decode([String].self, from: data) else {
            return []
        }
        return decoded
    }

    private static func appendingDismissedKey(_ key: String, to raw: String) -> String {
        var keys = dismissedKeys(from: raw).filter { $0 != key }
        keys.append(key)
        if keys.count > 50 { keys = Array(keys.suffix(50)) }
        guard let data = try? JSONEncoder().encode(keys),
              let encoded = String(data: data, encoding: .utf8) else {
            return raw
        }
        return encoded
    }

    /// "Groom now", or "Watch groom" while an automatic groom runs.
    @ViewBuilder
    private func groomActionButton(_ status: Ycc_V1_GetBacklogGroomResponse, project: String, compact: Bool) -> some View {
        if !status.groomSessionID.isEmpty {
            Button {
                showGroomSheet = false
                openGroomSession(status.groomSessionID, project: project, live: true)
            } label: {
                groomLabel("Watch groom", systemImage: "eye", compact: compact)
            }
        } else {
            Button {
                startGroom(project: project)
            } label: {
                if isStartingGroom {
                    groomLabel("Starting…", systemImage: "hourglass", compact: compact)
                } else {
                    groomLabel("Groom now", systemImage: "play", compact: compact)
                }
            }
            .disabled(isStartingGroom)
        }
    }

    /// Compact (the strip) is a short text button; the sheet keeps the icon.
    @ViewBuilder
    private func groomLabel(_ title: String, systemImage: String, compact: Bool) -> some View {
        if compact {
            Text(title).font(.caption.weight(.semibold))
        } else {
            Label(title, systemImage: systemImage)
        }
    }

    /// The latest automatic groom in full: status, what it took on, its
    /// report, the standing decisions task, and the session.
    private func groomSheet(_ status: Ycc_V1_GetBacklogGroomResponse, project: String) -> some View {
        NavigationStack {
            List {
                Section {
                    if status.autoGroom, status.hasPendingChanged,
                       !BacklogGroomSummary.isRunning(status), !BacklogGroomSummary.failed(status) {
                        LabeledContent("Next groom", value: BacklogGroomSummary.line(status))
                    }
                    if status.hasLastGroom {
                        Text(BacklogGroomSummary.lastRunLine(status))
                        let run = status.lastGroom
                        LabeledContent("Changed tasks", value: "\(run.changed)")
                        if !run.batch.isEmpty {
                            LabeledContent("Reviewed first", value: run.batch.joined(separator: ", "))
                        }
                        Button {
                            showGroomSheet = false
                            openGroomSession(
                                run.sessionID, project: project,
                                live: BacklogGroomSummary.isRunning(status))
                        } label: {
                            Label("Open groom session", systemImage: "bubble.left.and.text.bubble.right")
                        }
                    }
                    if !status.decisionsTaskID.isEmpty {
                        Button {
                            showGroomSheet = false
                            router.open(.taskDetail(
                                project: project, taskID: status.decisionsTaskID,
                                title: "Backlog groom: decisions needed"))
                        } label: {
                            Label("Decisions needed (\(status.decisionsTaskID))", systemImage: "questionmark.bubble")
                        }
                    }
                    groomActionButton(status, project: project, compact: false)
                } header: {
                    Text("Automatic grooming")
                } footer: {
                    Text(status.autoGroom
                        ? "The daemon grooms the backlog on its own when a session starts and "
                            + (status.churnThreshold > 0 ? "\(status.churnThreshold)" : "enough")
                            + " tasks have changed since the last groom, at most once a day. "
                            + "Flags it can’t settle go in one proposed task, “Backlog groom: decisions needed”."
                        : "Automatic grooming is off for this project ([backlog] auto_groom). Groom now still works.")
                }
                if status.hasLastGroom, !status.lastGroom.report.isEmpty {
                    Section("Report") {
                        MarkdownText(text: status.lastGroom.report)
                    }
                }
            }
            .navigationTitle("Backlog grooming")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("Done") { showGroomSheet = false }
                }
            }
        }
    }

    /// Re-read the backlog while it is shown, so task holders (and other
    /// sessions' status changes) stay current.
    private func pollBacklog() async {
        while !Task.isCancelled {
            do {
                try await Task.sleep(nanoseconds: coordinationPollInterval)
            } catch {
                return
            }
            await model?.refresh()
        }
    }

    private var groomTaskID: String {
        "\(model?.selectedProject ?? "")|\(app.client != nil)"
    }

    /// Load grooming status, then re-read it every 15s while an automatic
    /// groom runs so the strip follows it to its outcome.
    private func loadAndPollGroomStatus() async {
        await loadGroomStatus()
        while !Task.isCancelled, !(groomStatus?.groomSessionID.isEmpty ?? true) {
            do {
                try await Task.sleep(nanoseconds: 15_000_000_000)
            } catch {
                return
            }
            await loadGroomStatus()
        }
    }

    private func loadGroomStatus() async {
        guard let project = model?.selectedProject, !project.isEmpty, let client = app.client else {
            groomStatus = nil
            model?.decisionsTaskID = nil
            return
        }
        do {
            let status = try await client.getBacklogGroom(project: project)
            guard model?.selectedProject == project else { return }
            groomStatus = status
            groomProject = project
            let decisions = status.decisionsTaskID.trimmingCharacters(in: .whitespacesAndNewlines)
            model?.decisionsTaskID = decisions.isEmpty ? nil : decisions
        } catch YccError.unauthorized {
            app.handleUnauthorized()
        } catch {
            // Grooming status is an extra: a daemon without the RPC, or a
            // failed read, just hides the banner.
            if groomProject != project {
                groomStatus = nil
                model?.decisionsTaskID = nil
            }
        }
    }

    private func openHolder(_ holder: Ycc_V1_TaskHolder, project: String) {
        Analytics.action("coordination.open_session", attrs: ["from": "backlog"])
        router.open(.session(id: holder.sessionID, project: project, live: true, title: holder.title))
    }

    private func openGroomSession(_ id: String, project: String, live: Bool) {
        router.open(.session(id: id, project: project, live: live, title: "Groom backlog"))
    }

    private func startGroom(project: String) {
        guard !isStartingGroom, let client = app.client else { return }
        Analytics.action("backlog.groom", via: .tap)
        isStartingGroom = true
        Task {
            defer { isStartingGroom = false }
            do {
                let id = try await client.startPresetSession(
                    project: project, preset: BacklogGroomSummary.preset, mode: "pm")
                showGroomSheet = false
                openGroomSession(id, project: project, live: true)
            } catch YccError.unauthorized {
                app.handleUnauthorized()
            } catch {
                groomError = (error as? YccError)?.displayMessage ?? error.localizedDescription
            }
        }
    }

    private func updateErrorBinding(_ model: BacklogModel) -> Binding<Bool> {
        Binding(
            get: { model.updateError != nil },
            set: { if !$0 { model.updateError = nil } })
    }

    private func taskList(_ model: BacklogModel) -> some View {
        let cursorTask = shownCursor(model)?.task
        // Where the cursor's row is: a status move keeps its id but may
        // take it to an offscreen section.
        let cursorPlace = cursorTask.flatMap { id in
            model.sections.first { $0.tasks.contains { $0.id == id } }.map { "\(id)|\($0.id)" }
        }
        return ScrollViewReader { proxy in
        List {
            ForEach(model.sections) { section in
                Section(section.title) {
                    ForEach(Array(section.tasks.enumerated()), id: \.element.id) { index, task in
                        if index > 0, index == section.deferredFrom {
                            DeferredDivider()
                                .listRowSeparator(.hidden)
                        }
                        NavigationLink(value: HomeDestination.taskDetail(
                            project: model.selectedProject,
                            taskID: task.id,
                            title: task.title)
                        ) {
                            BacklogRow(
                                task: task,
                                isDecisions: isDecisionsTask(task, in: model),
                                isUpdating: model.isUpdating(task.id),
                                openHolder: { openHolder($0, project: model.selectedProject) })
                        }
                        .overlay { KeyCursorOutline(isShown: cursorTask == task.id).padding(-6) }
                        .contextMenu {
                            statusMenu(model, task: task)
                        }
                        .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                            swipeStatusButtons(model, task: task)
                        }
                    }
                }
            }
        }
        .onChange(of: cursorPlace) { _, _ in
            if let cursorTask { withAnimation(.snappy) { proxy.scrollTo(cursorTask) } }
        }
        }
        .refreshable {
            Analytics.action("refresh", via: .pull)
            async let groom: Void = loadGroomStatus()
            await model.refresh()
            await groom
        }
        .alert(
            "Couldn’t update task",
            isPresented: updateErrorBinding(model),
            presenting: model.updateError
        ) { _ in
            Button("OK", role: .cancel) { model.updateError = nil }
        } message: { message in
            Text(message)
        }
    }

    /// Quick swipe shortcuts for the most common transitions: mark done, and
    /// start (todo/proposed/blocked → in progress). The full set lives in the
    /// long-press context menu.
    @ViewBuilder
    private func swipeStatusButtons(_ model: BacklogModel, task: Ycc_V1_BacklogTaskSummary) -> some View {
        let current = TaskStatus(status: task.status)
        if current != .done {
            Button {
                Analytics.action("backlog.move", via: .swipe, attrs: ["to": TaskStatus.done.rawValue])
                Task { await model.setStatus(taskID: task.id, to: .done) }
            } label: {
                Label("Done", systemImage: "checkmark.circle.fill")
            }
            .tint(Theme.live)
        }
        if current != .inProgress, current != .done {
            Button {
                Analytics.action("backlog.move", via: .swipe, attrs: ["to": TaskStatus.inProgress.rawValue])
                Task { await model.setStatus(taskID: task.id, to: .inProgress) }
            } label: {
                Label("Start", systemImage: "play.circle.fill")
            }
            .tint(Theme.info)
        }
    }

    private func projectFilter(_ model: BacklogModel) -> some View {
        // A pick retargets this screen's route, which rebuilds the screen for
        // that project; the in-place switch is only a fallback.
        let selection = Binding(
            get: { model.selectedProject },
            set: { project in
                if !router.retargetTop(.backlog(project: initialProject), to: .backlog(project: project)) {
                    model.selectedProject = project
                }
            })
        return Menu {
            Picker("Project", selection: selection) {
                ForEach(model.projects, id: \.name) { project in
                    Text(project.name).tag(project.name)
                }
            }
        } label: {
            // The project by name, not an icon-only Label (toolbars drop a
            // Label's title): home opens Backlog straight in a likely
            // project, so which one must show, one tap from switching.
            HStack(spacing: 4) {
                Image(systemName: "folder")
                    .font(.caption)
                Text(model.selectedProject.isEmpty ? "Choose project" : model.selectedProject)
                    .font(.subheadline.monospaced().weight(.semibold))
                    .lineLimit(1)
                    .truncationMode(.middle)
                    .frame(maxWidth: 160)
                Image(systemName: "chevron.up.chevron.down")
                    .font(.system(size: 9, weight: .semibold))
                    .foregroundStyle(.secondary)
            }
            .accessibilityElement(children: .ignore)
            .accessibilityLabel("Project")
            .accessibilityValue(model.selectedProject.isEmpty ? "None chosen" : model.selectedProject)
        }
        .onChange(of: model.selectedProject) { _, _ in
            Task { await model.refresh() }
        }
    }

    private var scopedLoopModel: WorkLoopModel? {
        guard let model, let loopModel,
              !model.selectedProject.isEmpty,
              loopModel.project == model.selectedProject else { return nil }
        return loopModel
    }

    /// The project scopes the model; the polling flag restarts this task when an
    /// action moves the loop into or out of an active state.
    private var workLoopTaskID: String {
        let project = model?.selectedProject ?? ""
        let polling = scopedLoopModel?.shouldPoll == true
        let clientAvailable = app.client != nil
        return "\(project)|\(polling)|\(clientAvailable)"
    }

    /// Refresh once, then poll while active. Loop lifecycle/session changes also
    /// reload the backlog so cards track unattended progress across lanes.
    private func loadAndPollWorkLoop() async {
        guard let backlogModel = model else {
            loopModel = nil
            return
        }
        let project = backlogModel.selectedProject
        guard !project.isEmpty, let client = app.client else {
            loopModel = nil
            return
        }
        if loopModel?.project != project {
            loopModel = WorkLoopModel(source: client, project: project, cache: app.dataCache)
        }
        guard let activeLoopModel = loopModel else { return }

        // A restart right after Start/Stop already has the action's snapshot.
        await activeLoopModel.refreshIfStale()
        recordLoopSnapshot(
            activeLoopModel,
            backlogModel: backlogModel,
            project: project)

        while !Task.isCancelled, activeLoopModel.shouldPoll {
            do {
                try await Task.sleep(nanoseconds: 5_000_000_000)
            } catch {
                return
            }
            guard let currentLoopModel = loopModel,
                  currentLoopModel === activeLoopModel,
                  backlogModel.selectedProject == project else { return }

            await activeLoopModel.refresh()
            recordLoopSnapshot(
                activeLoopModel,
                backlogModel: backlogModel,
                project: project)
        }
    }

    /// Persist the last observed loop snapshot across `.task(id:)` restarts. The
    /// backlog reload runs in an unstructured task so a polling-flag transition
    /// cannot cancel the final lane update as the loop finishes.
    private func recordLoopSnapshot(
        _ loopModel: WorkLoopModel,
        backlogModel: BacklogModel,
        project: String
    ) {
        let key = LoopSnapshotKey(
            project: project,
            state: loopModel.state,
            sessionsRun: loopModel.loop?.sessionsRun ?? 0)
        let previousKey = lastLoopKey
        lastLoopKey = key

        guard let previousKey,
              previousKey.project == project,
              previousKey != key else { return }
        Task {
            guard backlogModel.selectedProject == project else { return }
            await backlogModel.refresh()
        }
    }

    // MARK: - Hardware keyboard

    /// The backlog's keys, as the web backlog has them
    /// (docs/design/ios-client.md, "Hardware keyboard").
    private func keyboardActions(_ model: BacklogModel) -> [KeyAction] {
        let board = presentation == .board
        var actions = [
            KeyAction("backlog.down", board ? "Next card in the lane" : "Next task", group: "Backlog",
                      KeyChord(.down), .key("j"), region: .detail, listLabel: "↓ J") { moveCursor(rows: 1, model) },
            KeyAction("backlog.up", board ? "Previous card in the lane" : "Previous task", group: "Backlog",
                      KeyChord(.up), .key("k"), region: .detail, listLabel: "↑ K") { moveCursor(rows: -1, model) },
        ]
        if board {
            actions += [
                KeyAction("backlog.right", "Next lane", group: "Backlog",
                          KeyChord(.right), .key("l"), region: .detail, listLabel: "→ L") { moveCursor(lanes: 1, model) },
                KeyAction("backlog.left", "Previous lane", group: "Backlog",
                          KeyChord(.left), .key("h"), region: .detail, listLabel: "← H") { moveCursor(lanes: -1, model) },
            ]
        }
        actions += [
            KeyAction("backlog.move_right", "Move the task to the next status", group: "Backlog",
                      KeyChord(.right, .shift), region: .detail) { moveCursorTask(forward: true, model) },
            KeyAction("backlog.move_left", "Move the task to the previous status", group: "Backlog",
                      KeyChord(.left, .shift), region: .detail) { moveCursorTask(forward: false, model) },
            KeyAction("backlog.open", "Open the task", group: "Backlog",
                      KeyChord(.returnKey), region: .detail) { openCursorTask(model) },
            KeyAction("backlog.filter", "Filter tasks (↩ keeps the filter, Esc clears it)", group: "Backlog",
                      .key("/"), keywords: "search find") { openFilter() },
            KeyAction("backlog.capture", "Capture a task", group: "Backlog",
                      .key("n", [.command, .shift]), keywords: "new task create add") {
                captureFromKeyboard = true
                showCapture = true
            },
        ]
        if showsFilter {
            actions.append(KeyAction("backlog.clear_filter", "Clear the filter", group: "Backlog",
                                     KeyChord(.escape), inSwitcher: false, fromTextFields: true) {
                closeFilter(model)
            })
        }
        return actions
    }

    /// The cursor where it stands on what shows now (see
    /// ``BacklogKeyCursor/settled(in:)``): moves start from it.
    private func settledCursor(_ model: BacklogModel) -> BacklogKeyCursor {
        if presentation == .board { return cursor.settled(in: model.board) }
        let ids = model.sections.flatMap { $0.tasks.map(\.id) }
        if let task = cursor.task, ids.contains(task) { return cursor }
        return BacklogKeyCursor(lane: cursor.lane, task: ids.first)
    }

    /// The cursor while the keyboard is in use and the backlog has focus.
    private func shownCursor(_ model: BacklogModel) -> BacklogKeyCursor? {
        let hub = KeyboardHub.shared
        return hub.showsFocus && hub.focus == .detail ? settledCursor(model) : nil
    }

    private func moveCursor(rows step: Int, _ model: BacklogModel) {
        let current = settledCursor(model)
        if presentation == .board {
            cursor = current.movingRows(step, in: model.board)
        } else {
            let ids = model.sections.flatMap { $0.tasks.map(\.id) }
            cursor.task = BacklogKeyCursor.step(current.task, by: step, in: ids)
        }
    }

    private func moveCursor(lanes step: Int, _ model: BacklogModel) {
        cursor = settledCursor(model).movingLanes(step, in: model.board)
    }

    private func cursorTask(_ model: BacklogModel) -> Ycc_V1_BacklogTaskSummary? {
        guard let id = settledCursor(model).task else { return nil }
        return model.tasks.first { $0.id == id }
    }

    /// ⇧← and ⇧→: the card's move menu's neighbouring statuses; the cursor
    /// goes with the card.
    private func moveCursorTask(forward: Bool, _ model: BacklogModel) {
        guard let task = cursorTask(model), !model.isUpdating(task.id) else { return }
        let status = TaskStatus(status: task.status)
        guard let target = forward ? status.nextBoardColumn : status.previousBoardColumn else { return }
        Analytics.action("backlog.move", via: .keyboard, attrs: ["to": target.rawValue])
        cursor = BacklogKeyCursor(lane: target, task: task.id)
        Task { await model.setStatus(taskID: task.id, to: target) }
    }

    /// Return: open the task, as a tap on its card does.
    private func openCursorTask(_ model: BacklogModel) {
        guard let task = cursorTask(model) else { return }
        router.path.append(.taskDetail(project: model.selectedProject, taskID: task.id, title: task.title))
    }

    private func openFilter() {
        KeyboardHub.shared.focus = .detail
        showsFilter = true
        // Once the field is on screen.
        DispatchQueue.main.async { filterFocused = true }
    }

    private func ensureLoaded() async {
        if model == nil {
            guard let client = app.client else { return }
            // Seeded from the app cache: a revisit renders the last backlog at
            // once and revalidates below.
            let backlogModel = BacklogModel(
                source: client, selectedProject: initialProject, cache: app.dataCache)
            backlogModel.sort = backlogSort
            model = backlogModel
            presetActions = PresetActionsModel(source: client, cache: app.dataCache)
        }
        Task { await presetActions?.load() }
        await model?.refresh()
    }
}

/// The long-press status changer: every selectable status, with a checkmark on
/// the row's current one. Shared by the list rows and the board cards.
@MainActor
@ViewBuilder
func statusMenu(_ model: BacklogModel, task: Ycc_V1_BacklogTaskSummary) -> some View {
    let current = TaskStatus(status: task.status)
    Section("Move to") {
        ForEach(TaskStatus.selectable) { status in
            Button {
                Analytics.action("backlog.move", via: .contextMenu, attrs: ["to": status.rawValue])
                Task { await model.setStatus(taskID: task.id, to: status) }
            } label: {
                if status == current {
                    Label(status.title, systemImage: "checkmark")
                } else {
                    Text(status.title)
                }
            }
            // Only this row's change is serialized; other rows stay editable.
            .disabled(status == current || model.isUpdating(task.id))
        }
    }
}

// MARK: - Board

/// Horizontally snapping kanban lanes in workflow order, with proposed kept
/// leftmost. The board initially focuses todo, while the previous lane's trailing
/// edge peeks in on the left as a hint that the user can swipe back.
private struct BacklogBoard: View {
    @Environment(\.isTwoPaneSidebarOpen) private var isTwoPaneSidebarOpen
    let model: BacklogModel
    /// The keyboard cursor, while it shows.
    var cursor: BacklogKeyCursor?

    @State private var containerWidth: CGFloat = 375
    @State private var focusedLane: String? = TaskStatus.todo.rawValue

    /// Wide containers (the Duo's inner display) fit two or more full lanes
    /// side by side without leaving a narrow sliver clipped against the
    /// sidebar divider; narrow screens keep the single-lane width with a
    /// leading peek to hint that `proposed` sits to the left.
    private var isWideBoard: Bool { containerWidth >= 500 }

    private var laneWidth: CGFloat {
        if isWideBoard {
            return min(max((containerWidth - 44) / 2, 240), 300)
        }
        return min(max(containerWidth * 0.82, 250), 340)
    }

    var body: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            LazyHStack(alignment: .top, spacing: 12) {
                ForEach(model.board) { lane in
                    BacklogLane(model: model, lane: lane, cursor: cursor?.lane == lane.status ? cursor : nil)
                        .frame(width: laneWidth)
                }
            }
            // Must sit directly on the layout container for `.viewAligned`
            // snapping to find the lane boundaries — hence content margins
            // rather than padding for the inset.
            .scrollTargetLayout()
        }
        .contentMargins(.leading, (isWideBoard || isTwoPaneSidebarOpen) ? 16 : 30, for: .scrollContent)
        .contentMargins(.trailing, 12, for: .scrollContent)
        .contentMargins(.vertical, 10, for: .scrollContent)
        .scrollTargetBehavior(.viewAligned)
        .scrollPosition(id: $focusedLane, anchor: .leading)
        .onChange(of: cursor?.lane) { _, lane in
            if let lane { withAnimation(.snappy) { focusedLane = lane.rawValue } }
        }
        .fadesAtHorizontalSafeArea()
        .background(Color(.systemGroupedBackground))
        .background {
            GeometryReader { geometry in
                Color.clear
                    .onAppear { containerWidth = geometry.size.width }
                    .onChange(of: geometry.size.width) { _, width in containerWidth = width }
            }
        }
    }
}

/// One lane: a sticky header with its status and count, over a scrolling column
/// of cards.
private struct BacklogLane: View {
    @Environment(HomeRouter.self) private var router
    let model: BacklogModel
    let lane: BacklogSection
    /// The keyboard cursor, while it shows in this lane.
    var cursor: BacklogKeyCursor?

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 6) {
                TaskStatusPill(status: lane.status)
                Text("\(lane.tasks.count)")
                    .font(.caption.weight(.semibold))
                    .monospacedDigit()
                    .foregroundStyle(.secondary)
                Spacer()
            }
            .padding(.horizontal, 2)

            if lane.tasks.isEmpty {
                emptyLane
                    .overlay { KeyCursorOutline(isShown: cursor != nil) }
            } else {
                ScrollViewReader { proxy in
                    ScrollView(.vertical, showsIndicators: false) {
                        LazyVStack(spacing: 8) {
                            ForEach(Array(lane.tasks.enumerated()), id: \.element.id) { index, task in
                                if index > 0, index == lane.deferredFrom {
                                    DeferredDivider()
                                }
                                card(task)
                                    .overlay { KeyCursorOutline(isShown: cursor?.task == task.id) }
                            }
                        }
                        .padding(.bottom, 8)
                    }
                    // Pull-to-refresh belongs on the vertical scroll: the board's
                    // outer scroll is horizontal and cannot host it.
                    .refreshable { Analytics.action("refresh", via: .pull); await model.refresh() }
                    .onChange(of: cursor?.task) { _, id in
                        if let id { withAnimation(.snappy) { proxy.scrollTo(id) } }
                    }
                }
            }
            Spacer(minLength: 0)
        }
        // Claim the full proposed height so the inner vertical ScrollView has a
        // bounded height to lay out against.
        .frame(maxHeight: .infinity, alignment: .top)
    }

    @ViewBuilder
    private func card(_ task: Ycc_V1_BacklogTaskSummary) -> some View {
        NavigationLink(value: HomeDestination.taskDetail(
            project: model.selectedProject,
            taskID: task.id,
            title: task.title)
        ) {
            BacklogCard(
                model: model,
                task: task,
                isDecisions: isDecisionsTask(task, in: model),
                isUpdating: model.isUpdating(task.id),
                openHolder: openHolder)
        }
        .buttonStyle(.plain)
        .contextMenu { statusMenu(model, task: task) }
    }

    private func openHolder(_ holder: Ycc_V1_TaskHolder) {
        Analytics.action("coordination.open_session", attrs: ["from": "backlog"])
        router.open(.session(
            id: holder.sessionID, project: model.selectedProject, live: true, title: holder.title))
    }

    private var emptyLane: some View {
        RoundedRectangle(cornerRadius: 12, style: .continuous)
            .strokeBorder(style: StrokeStyle(lineWidth: 1, dash: [5, 4]))
            .foregroundStyle(.quaternary)
            .frame(height: 84)
            .overlay {
                Text("Nothing \(lane.status.title.lowercased())")
                    .font(.caption)
                    .foregroundStyle(.tertiary)
            }
    }
}

/// A board card: id + priority, title, readiness, and a move menu. The move menu
/// is its own hit target (rather than only a long-press) so the "push this card
/// to the next lane" action is actually discoverable.
private struct BacklogCard: View {
    let model: BacklogModel
    let task: Ycc_V1_BacklogTaskSummary
    var isDecisions = false
    var isUpdating = false
    var openHolder: (Ycc_V1_TaskHolder) -> Void = { _ in }

    private var status: TaskStatus { TaskStatus(status: task.status) }
    private var holder: Ycc_V1_TaskHolder? { task.hasHeldBy ? task.heldBy : nil }
    private var deferredUntil: Date? { BacklogModel.deferredUntil(task) }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 6) {
                Text(task.id)
                    .font(.caption2.monospaced())
                    .foregroundStyle(.secondary)
                if isDecisions {
                    DecisionsTag()
                }
                Spacer(minLength: 4)
                if isUpdating {
                    ProgressView().controlSize(.mini)
                }
                PriorityBadge(priority: task.priority)
            }
            Text(task.title.isEmpty ? "(untitled)" : task.title)
                .font(.subheadline.weight(.medium))
                .foregroundStyle(deferredUntil == nil ? Color.primary : Color.secondary)
                .multilineTextAlignment(.leading)
                .lineLimit(4)
                .frame(maxWidth: .infinity, alignment: .leading)

            HStack(spacing: 6) {
                if let annotation = BacklogModel.blockedAnnotation(for: task) {
                    Label(annotation, systemImage: "lock.fill")
                        .font(.caption2)
                        .foregroundStyle(Theme.attention)
                        .lineLimit(1)
                } else if let deferredUntil {
                    Label(BacklogModel.deferredLabel(until: deferredUntil), systemImage: "clock")
                        .font(.caption2)
                        .foregroundStyle(Color.secondary)
                        .lineLimit(1)
                } else if BacklogModel.isOpenOwnerTask(assignee: task.assignee, status: task.status) {
                    Label("Your task", systemImage: "person.crop.circle")
                        .font(.caption2)
                        .foregroundStyle(Theme.attention)
                } else if task.ready, status == .todo, holder == nil {
                    // `ready` only means "dependencies done"; a proposed,
                    // blocked or in-review task is not ready to work, so the
                    // green badge is reserved for todo (work-loop eligible).
                    // A held task shows its Held badge instead.
                    Label("Ready", systemImage: "checkmark.circle")
                        .font(.caption2)
                        .foregroundStyle(Theme.live)
                }
                HeldBadge(holder: holder, open: openHolder)
                Spacer(minLength: 4)
                moveMenu
            }
        }
        .padding(10)
        .background {
            let shape = RoundedRectangle(cornerRadius: 12, style: .continuous)
            shape
                .fill(Color(.secondarySystemGroupedBackground))
                .overlay {
                    if isDecisions {
                        shape.fill(Theme.attention.opacity(0.06))
                    }
                }
        }
        .overlay(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .strokeBorder(isDecisions ? Theme.attention.opacity(0.5) : Color(.separator).opacity(0.5)))
        .opacity(isUpdating ? 0.6 : 1)
    }

    /// Quick lane movement: the workflow neighbours first (the common case),
    /// then every status for a jump.
    private var moveMenu: some View {
        Menu {
            if let next = status.nextBoardColumn {
                Button {
                    Analytics.action("backlog.move", via: .menu, attrs: ["to": next.rawValue])
                    Task { await model.setStatus(taskID: task.id, to: next) }
                } label: {
                    Label("Move to \(next.title)", systemImage: "arrow.right")
                }
            }
            if let previous = status.previousBoardColumn {
                Button {
                    Analytics.action("backlog.move", via: .menu, attrs: ["to": previous.rawValue])
                    Task { await model.setStatus(taskID: task.id, to: previous) }
                } label: {
                    Label("Move to \(previous.title)", systemImage: "arrow.left")
                }
            }
            Divider()
            statusMenu(model, task: task)
        } label: {
            Image(systemName: "arrow.left.arrow.right")
                .font(.caption2)
                .foregroundStyle(.secondary)
                .padding(4)
                .contentShape(Rectangle())
        }
        .disabled(model.isUpdating(task.id))
        .accessibilityLabel("Move task \(task.id)")
    }
}

// MARK: - List

/// A single backlog row: id + title, a priority badge, a ready/blocked
/// annotation matching ListBacklog semantics, and a spinner while a status
/// change for this row is in flight.
private struct BacklogRow: View {
    let task: Ycc_V1_BacklogTaskSummary
    var isDecisions = false
    var isUpdating = false
    var openHolder: (Ycc_V1_TaskHolder) -> Void = { _ in }

    private var holder: Ycc_V1_TaskHolder? { task.hasHeldBy ? task.heldBy : nil }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 6) {
                Text(task.id)
                    .font(.caption.monospaced())
                    .foregroundStyle(.secondary)
                if isDecisions {
                    DecisionsTag()
                }
                Text(task.title.isEmpty ? "(untitled)" : task.title)
                    .font(.headline)
                    .lineLimit(2)
                Spacer(minLength: 4)
                if isUpdating {
                    ProgressView()
                        .controlSize(.small)
                }
                PriorityBadge(priority: task.priority)
            }
            // The Held badge names its session, so it shares the second line
            // (instead of squeezing the title) and replaces Ready.
            let annotation = BacklogModel.blockedAnnotation(for: task)
            let deferredUntil = BacklogModel.deferredUntil(task)
            let owner = BacklogModel.isOpenOwnerTask(assignee: task.assignee, status: task.status)
            let ready = annotation == nil && task.ready
                && TaskStatus(status: task.status) == .todo && holder == nil && !owner
            if annotation != nil || deferredUntil != nil || ready || holder != nil || owner {
                HStack(spacing: 6) {
                    if let annotation {
                        Label(annotation, systemImage: "lock.fill")
                            .font(.caption)
                            .foregroundStyle(Theme.attention)
                    } else if let deferredUntil {
                        HStack(spacing: 3) {
                            Image(systemName: "clock")
                            Text(BacklogModel.deferredLabel(until: deferredUntil))
                        }
                        .font(.caption)
                        .foregroundStyle(Color.secondary)
                        .accessibilityElement(children: .combine)
                    } else if owner {
                        HStack(spacing: 3) {
                            Image(systemName: "person.crop.circle")
                            Text("Your task")
                        }
                        .font(.caption)
                        .foregroundStyle(Theme.attention)
                        .accessibilityElement(children: .combine)
                    } else if ready {
                        // An HStack, not a Label: list rows give a Label's icon its
                        // own wide leading column.
                        HStack(spacing: 3) {
                            Image(systemName: "checkmark.circle")
                            Text("Ready")
                        }
                        .font(.caption)
                        .foregroundStyle(Theme.live)
                        .accessibilityElement(children: .combine)
                    }
                    HeldBadge(holder: holder, open: openHolder)
                }
            }
        }
        .padding(.vertical, 2)
    }
}

/// Marks where a Todo lane or section's deferred work (``BacklogSection/deferredFrom``) begins.
private struct DeferredDivider: View {
    var body: some View {
        HStack(spacing: 6) {
            Rectangle().fill(Color(.separator)).frame(height: 1)
            Text("DEFERRED")
                .font(.caption2.monospaced())
                .foregroundStyle(Color.secondary)
                .fixedSize()
            Rectangle().fill(Color(.separator)).frame(height: 1)
        }
        .padding(.vertical, 2)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("Deferred tasks")
    }
}

/// A small mono "P3" priority label. Priority is 1..5 (1 = highest); 0 renders
/// nothing. Only the top two priorities get a colour; the rest stay quiet.
struct PriorityBadge: View {
    let priority: Int32

    var body: some View {
        if priority > 0 {
            Text("P\(priority)")
                .font(.caption2.monospaced().weight(.medium))
                .foregroundStyle(color)
                .lineLimit(1)
                .fixedSize()
        }
    }

    private var color: Color {
        switch priority {
        case 1: return Theme.danger
        case 2: return Theme.attention
        default: return .secondary
        }
    }
}

@MainActor
private func isDecisionsTask(_ task: Ycc_V1_BacklogTaskSummary, in model: BacklogModel) -> Bool {
    guard TaskStatus(status: task.status) == .proposed,
          let decisionsID = model.decisionsTaskID,
          !decisionsID.isEmpty else { return false }
    return BacklogModel.normalizeTaskID(task.id) == BacklogModel.normalizeTaskID(decisionsID)
}

private enum HeaderPillTone {
    case running
    case waiting
    case stopping
    case muted
    case decisions

    var dotColor: Color? {
        switch self {
        case .running: return Theme.liveGlow
        case .waiting: return Theme.attention
        case .stopping: return .secondary
        case .muted, .decisions: return nil
        }
    }

    var textColor: Color {
        switch self {
        case .running: return Theme.live
        case .waiting, .decisions: return Theme.attention
        case .stopping, .muted: return .secondary
        }
    }

    var borderColor: Color {
        switch self {
        case .running: return Theme.live.opacity(0.45)
        case .waiting, .decisions: return Theme.attention.opacity(0.5)
        case .stopping, .muted: return Color(.separator)
        }
    }
}

/// Compact mono capsule cue for active loop / grooming / decisions status,
/// mirroring the web backlog header's `.header-status-pill`.
private struct HeaderStatusPill: View {
    let label: String
    let tone: HeaderPillTone

    var body: some View {
        HStack(spacing: 5) {
            if let dotColor = tone.dotColor {
                Circle()
                    .fill(dotColor)
                    .frame(width: 6, height: 6)
                    .accessibilityHidden(true)
            }
            Text(label)
                .font(.caption2.monospaced().weight(.medium))
                .foregroundStyle(tone.textColor)
                .lineLimit(1)
        }
        .padding(.horizontal, 9)
        .padding(.vertical, 4)
        .background(Color(.secondarySystemGroupedBackground), in: Capsule())
        .overlay(Capsule().strokeBorder(tone.borderColor))
        .fixedSize()
    }
}

/// Small mono "Decisions" tag on the standing backlog-groom decisions task
/// pinned at the top of Proposed.
private struct DecisionsTag: View {
    var body: some View {
        Text("Decisions")
            .font(.caption2.monospaced().weight(.medium))
            .foregroundStyle(Theme.attention)
            .padding(.horizontal, 5)
            .padding(.vertical, 1)
            .overlay(
                RoundedRectangle(cornerRadius: 4, style: .continuous)
                    .strokeBorder(Theme.attention.opacity(0.45)))
            .lineLimit(1)
            .fixedSize()
    }
}
