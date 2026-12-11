import SwiftUI
import YccKit
import YccProto

/// The task-detail screen shows the frontmatter header (status, priority,
/// dependencies, ready/blocked,
/// dates) plus the markdown `body`, a status picker driving `UpdateTask`, and a
/// "Start work on this task" action that starts a work session (`StartSession`)
/// and navigates into its live stream; a long press on it first opens
/// ``StartWorkOptionsView`` to pick that session's role models or a separate
/// workstream. Done and proposed tasks offer no start;
/// in-review tasks explain the hand-back and offer "Continue work" instead.
/// The toolbar's more menu also deletes the task (`DeleteTask`) after a
/// confirmation, then pops back.
struct TaskDetailView: View {
    @Environment(AppModel.self) private var app
    @Environment(HomeRouter.self) private var router
    @Environment(\.dismiss) private var dismiss

    @State private var model: TaskDetailModel
    /// A start-work failure message to surface as an alert.
    @State private var startError: String?
    @State private var isStarting = false
    /// The long-press start-work settings sheet.
    @State private var showStartOptions = false
    /// Set by the long press so the button's tap action, which may still fire
    /// on release, does not also start work with the defaults.
    @State private var startLongPressed = false
    /// Work started from the settings sheet, acted on once the sheet is gone.
    @State private var startedFromOptions: StartedWork?
    /// Work started from the settings sheet whose role choice failed to apply.
    @State private var roleWarning: StartedWork?
    @State private var confirmDelete = false
    /// Inline owner-task response composer state (rendered below the task body).
    @State private var ownerNote = ""
    @State private var isCompletingOwner = false
    @State private var ownerError: String?
    @State private var focusResponseTick = 0
    @State private var didApplyInitialFocus = false
    @FocusState private var ownerNoteFocused: Bool

    private let taskID: String
    private let taskTitle: String
    private let project: String
    private let focusReply: Bool

    /// `cache` lets the screen render at once from the cached detail or the
    /// backlog row the user tapped, while `GetTask` loads in the background.
    init(
        client: YccClient, project: String, taskID: String, taskTitle: String,
        focusReply: Bool = false,
        cache: AppDataCache? = nil
    ) {
        _model = State(initialValue: TaskDetailModel(
            source: client, project: project, taskID: taskID, cache: cache))
        self.taskID = taskID
        self.taskTitle = taskTitle
        self.project = project
        self.focusReply = focusReply
    }

    /// The display title for a session opened from this task, mirroring how the
    /// session list would eventually title it.
    private var sessionTitle: String {
        taskTitle.isEmpty ? "Work on task \(taskID)" : taskTitle
    }

    var body: some View {
        Group {
            if let task = model.task {
                detail(task)
            } else if model.isLoading {
                ProgressView()
            } else if let errorMessage = model.errorMessage {
                ContentUnavailableView(
                    "Couldn’t load task",
                    systemImage: "exclamationmark.triangle",
                    description: Text(errorMessage))
            } else {
                ProgressView()
            }
        }
        .navigationTitle(model.task.map { $0.id } ?? "Task")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItemGroup(placement: .topBarTrailing) {
                Button("Edit") { model.beginEditing() }
                    .disabled(!model.canEdit)
                moreMenu
            }
        }
        .confirmationDialog(
            "Delete task \(taskID)?", isPresented: $confirmDelete, titleVisibility: .visible
        ) {
            Button("Delete", role: .destructive) {
                Analytics.action("task.delete")
                Task {
                    if await model.delete() { dismiss() }
                }
            }
        } message: {
            Text("“\(model.task?.title ?? taskTitle)” will be removed from the backlog. Open tasks that depend on it drop the dependency.")
        }
        .sheet(isPresented: Binding(
            get: { model.isEditing },
            set: { if !$0 { model.cancelEditing() } }
        )) {
            TaskEditorView(model: model)
                .trackedFlow("task_edit")
        }
        .alert(
            "Couldn’t start work",
            isPresented: Binding(
                get: { startError != nil },
                set: { if !$0 { startError = nil } }),
            presenting: startError
        ) { _ in
            Button("OK", role: .cancel) { startError = nil }
        } message: { message in
            Text(message)
        }
        .alert(
            "Couldn’t apply role settings",
            isPresented: Binding(
                get: { roleWarning != nil },
                set: { if !$0 { roleWarning = nil } }),
            presenting: roleWarning
        ) { started in
            Button("Open session") {
                roleWarning = nil
                openStartedSession(started.sessionID)
            }
        } message: { started in
            Text("The session started, but its implementer choice was not applied: \(started.roleError ?? ""). Change it in the session’s settings.")
        }
        .sheet(isPresented: $showStartOptions, onDismiss: finishStartOptions) {
            if let client = app.client, let task = model.task {
                StartWorkOptionsView(
                    client: client, project: project, taskID: task.id,
                    prompt: Self.workPrompt(for: task),
                    onStarted: { startedFromOptions = $0 },
                    onUnauthorized: { app.handleUnauthorized() })
                .trackedFlow("start_work")
            }
        }
        .keyActions(.screen, [
            KeyAction("task.edit", "Edit the task", group: "Task", .key("e", .command)) {
                if model.canEdit { model.beginEditing() }
            },
        ])
        .task { await model.load() }
        .task { await pollHolder() }
        .onChange(of: model.unauthorized) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
    }

    /// Re-read the task while it is shown (not while editing), so whether a
    /// live session holds it stays current.
    private func pollHolder() async {
        while !Task.isCancelled {
            do {
                try await Task.sleep(nanoseconds: coordinationPollInterval)
            } catch {
                return
            }
            if !model.isEditing { await model.load() }
        }
    }

    private var hasOwnerDraft: Bool {
        !ownerNote.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    @ViewBuilder
    private func detail(_ task: Ycc_V1_TaskDetail) -> some View {
        let isOpenOwner = BacklogModel.isOpenOwnerTask(assignee: task.assignee, status: task.status)
        ScrollViewReader { proxy in
            List {
                Section {
                    Text(task.title.isEmpty ? "(untitled)" : task.title)
                        .font(.title3.weight(.semibold))
                    metadata(task)
                }
                switch model.status {
                case _ where isOpenOwner:
                    if !model.activeSessions.isEmpty {
                        Section { activeSessionButtons }
                    }
                case .inProgress where !model.activeSessions.isEmpty:
                    Section { activeSessionButtons }
                case .inReview:
                    // In review means the agent handed the task back to a person;
                    // say so, rather than offering "start" as the obvious next step.
                    Section {
                        Text("Waiting for your review. Check the notes below, the session that worked on it, and any uncommitted changes. Then set the status to Done, or continue work to finish what’s left.")
                            .font(.callout)
                            .foregroundStyle(.secondary)
                        reviewSessionButtons
                        startWorkButton(task, title: "Continue work on this task")
                    }
                case .done, .proposed:
                    // Finished, or not yet accepted: nothing to start (as on web).
                    EmptyView()
                default:
                    Section { startWorkButton(task, title: "Start work on this task") }
                }
                if let errorMessage = model.errorMessage {
                    Section {
                        Label(errorMessage, systemImage: "exclamationmark.triangle")
                            .foregroundStyle(Theme.danger)
                            .font(.callout)
                    }
                }
                if model.isPlaceholder {
                    // Header fields came from the backlog row; the body is loading.
                    Section("Details") {
                        HStack { Spacer(); ProgressView(); Spacer() }
                    }
                } else if !task.body.isEmpty {
                    Section("Details") {
                        // Task bodies live in backlog/, so relative links (sibling
                        // tasks) resolve there; code-span paths from the root.
                        MarkdownText(text: task.body, reflowsSoftBreaks: true)
                            .fileLinks(FileLinkContext(project: project, baseDirectory: "backlog"))
                    }
                }
                if isOpenOwner {
                    ownerResponseSection(task)
                }
            }
            .scrollDismissesKeyboard(.interactively)
            .refreshable { Analytics.action("refresh", via: .pull); await model.load() }
            .onChange(of: focusResponseTick) { _, tick in
                guard tick > 0 else { return }
                withAnimation {
                    proxy.scrollTo("owner-response", anchor: .bottom)
                }
                ownerNoteFocused = true
            }
            .onChange(of: model.isPlaceholder) { _, isPlaceholder in
                if focusReply, !didApplyInitialFocus, !isPlaceholder, isOpenOwner {
                    didApplyInitialFocus = true
                    focusResponseTick += 1
                }
            }
            .onAppear {
                if focusReply, !didApplyInitialFocus, !model.isPlaceholder, isOpenOwner {
                    didApplyInitialFocus = true
                    focusResponseTick += 1
                }
            }
        }
    }

    @ViewBuilder
    private func ownerResponseSection(_ task: Ycc_V1_TaskDetail) -> some View {
        Section {
            TextField("Write your answer or what you did…", text: $ownerNote, axis: .vertical)
                .lineLimit(3...10)
                .focused($ownerNoteFocused)
                .disabled(isCompletingOwner || isStarting)
                .onChange(of: ownerNote) { _, _ in
                    if ownerError != nil { ownerError = nil }
                }
            if let ownerError {
                Label(ownerError, systemImage: "exclamationmark.triangle.fill")
                    .font(.callout)
                    .foregroundStyle(Theme.danger)
            }
            HStack(spacing: 10) {
                Button {
                    Analytics.action("task.owner_done")
                    completeOwnerTask()
                } label: {
                    if isCompletingOwner {
                        ProgressView().controlSize(.small).frame(maxWidth: .infinity)
                    } else {
                        Text("Mark done")
                            .font(.subheadline.weight(.medium))
                            .frame(maxWidth: .infinity)
                    }
                }
                .buttonStyle(.borderedProminent)
                .buttonBorderShape(.roundedRectangle(radius: 10))
                .disabled(isCompletingOwner || isStarting || !hasOwnerDraft)

                Button {
                    startOwnerChat(task)
                } label: {
                    if isStarting {
                        ProgressView().controlSize(.small).frame(maxWidth: .infinity)
                    } else {
                        Label(
                            hasOwnerDraft ? "Discuss in chat" : "Chat",
                            systemImage: "bubble.left.and.bubble.right"
                        )
                        .font(.subheadline.weight(.medium))
                        .frame(maxWidth: .infinity)
                    }
                }
                .buttonStyle(.bordered)
                .buttonBorderShape(.roundedRectangle(radius: 10))
                .disabled(isCompletingOwner || isStarting)
            }
            .id("owner-response")
        } header: {
            Text("Your response")
        } footer: {
            Text("Mark done records your note as the task’s Outcome and unblocks waiting tasks. Name credentials by KEY_ENV (`ycc token set KEY_ENV`), never values.")
        }
    }

    @ViewBuilder
    private func metadata(_ task: Ycc_V1_TaskDetail) -> some View {
        HStack(spacing: 8) {
            // The pill doubles as the status changer (the toolbar menu offers
            // the same choices); the chevron marks it as tappable.
            Menu {
                statusChoices
            } label: {
                HStack(spacing: 3) {
                    TaskStatusPill(status: model.status)
                    Image(systemName: "chevron.up.chevron.down")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                }
            }
            .disabled(model.isUpdating)
            PriorityBadge(priority: task.priority)
            HeldBadge(holder: task.hasHeldBy ? task.heldBy : nil) { session in
                Analytics.action("coordination.open_session", attrs: ["from": "task"])
                router.open(.session(
                    id: session.sessionID, project: project, live: true, title: session.title))
            }
            // Plain HStack, not a Label: a list row turns a Label's icon into
            // a wide leading column and starts the row separator at its text.
            // Reserved for todo — `ready` alone only means deps are done —
            // and not shown while a live session holds the task.
            if BacklogModel.isOpenOwnerTask(assignee: task.assignee, status: task.status) {
                HStack(spacing: 3) {
                    Image(systemName: "person.crop.circle")
                    Text("Your task")
                }
                .font(.caption)
                .foregroundStyle(Theme.attention)
                .accessibilityElement(children: .combine)
            } else if task.ready, model.status == .todo, !task.hasHeldBy {
                HStack(spacing: 3) {
                    Image(systemName: "checkmark.circle")
                    Text("Ready")
                }
                .font(.caption)
                .foregroundStyle(Theme.live)
                .accessibilityElement(children: .combine)
            }
            Spacer(minLength: 0)
        }
        .alignmentGuide(.listRowSeparatorLeading) { _ in 0 }
        if let until = BacklogModel.deferredUntil(status: model.status.rawValue, notBeforeUnix: task.notBeforeUnix) {
            HStack(spacing: 3) {
                Image(systemName: "clock")
                Text("\(BacklogModel.deferredLabel(until: until)) (\(until.formatted(date: .abbreviated, time: .shortened)))")
            }
            .font(.caption)
            .foregroundStyle(Color.secondary)
            .accessibilityElement(children: .combine)
        }
        if !task.blockedBy.isEmpty, model.status != .done {
            VStack(alignment: .leading, spacing: 8) {
                ForEach(task.blockedBy, id: \.self) { blockerID in
                    Button {
                        openTask(blockerID)
                    } label: {
                        HStack(spacing: 6) {
                            Label("Blocked by \(blockerID)", systemImage: "lock.fill")
                            Spacer()
                            Image(systemName: "chevron.right")
                                .font(.caption2)
                        }
                    }
                    .buttonStyle(.plain)
                    .foregroundStyle(Theme.attention)
                    .accessibilityHint("Opens task \(blockerID)")
                }
            }
            .font(.caption)
        }
        if !task.dependsOn.isEmpty {
            taskLinks("Depends on", taskIDs: task.dependsOn)
        }
        if !task.specRefs.isEmpty {
            metaRow("Spec refs", task.specRefs.joined(separator: ", "))
        }
        if !task.created.isEmpty { metaRow("Created", task.created) }
        if !task.updated.isEmpty { metaRow("Updated", task.updated) }
    }

    private func metaRow(_ label: String, _ value: String) -> some View {
        HStack(alignment: .firstTextBaseline) {
            Text(label)
                .font(.caption)
                .foregroundStyle(.secondary)
            Spacer(minLength: 8)
            Text(value)
                .font(.caption)
                .multilineTextAlignment(.trailing)
        }
    }

    /// Render task relationships as explicit links. Routing instead of nesting a
    /// `NavigationLink` makes task-to-task hops *lateral*: the detail screen is
    /// swapped in place, so cycles never grow the stack and Back still returns
    /// to the backlog (or wherever this detail was opened from).
    private func taskLinks(_ label: String, taskIDs: [String]) -> some View {
        HStack(alignment: .firstTextBaseline) {
            Text(label)
                .font(.caption)
                .foregroundStyle(.secondary)
            Spacer(minLength: 8)
            VStack(alignment: .trailing, spacing: 8) {
                ForEach(taskIDs, id: \.self) { dependencyID in
                    Button {
                        openTask(dependencyID)
                    } label: {
                        HStack(spacing: 4) {
                            Text(dependencyID)
                            Image(systemName: "chevron.right")
                                .font(.caption2)
                        }
                    }
                    .font(.caption)
                    .accessibilityLabel("Open task \(dependencyID)")
                }
            }
        }
    }

    private func openTask(_ id: String) {
        router.open(.taskDetail(project: project, taskID: id, title: ""))
    }

    /// The selectable statuses, with a checkmark on the current one (shared by
    /// the toolbar menu and the tappable status pill).
    @ViewBuilder
    private var statusChoices: some View {
        ForEach(TaskStatus.selectable) { status in
            Button {
                Analytics.action("task.status", via: .menu, attrs: ["to": status.rawValue])
                if status == .done, let task = model.task,
                   BacklogModel.isOpenOwnerTask(assignee: task.assignee, status: task.status) {
                    // The user completes an owner task inline below its body.
                    focusResponseTick += 1
                } else {
                    Task { await model.setStatus(status) }
                }
            } label: {
                if status == model.status {
                    Label(status.title, systemImage: "checkmark")
                } else {
                    Text(status.title)
                }
            }
        }
    }

    private var moreMenu: some View {
        Menu {
            Section("Status") { statusChoices }
            Button("Delete Task", systemImage: "trash", role: .destructive) {
                confirmDelete = true
            }
        } label: {
            if model.isUpdating {
                ProgressView()
            } else {
                Label("More", systemImage: "ellipsis.circle")
            }
        }
        .disabled(model.isUpdating || model.task == nil)
    }

    @ViewBuilder
    private var activeSessionButtons: some View {
        ForEach(model.activeSessions, id: \.sessionID) { session in
            Button {
                // Routed with dedupe: if the user *came here from* that very
                // session (session → backlog → task), this pops back to it
                // instead of stacking a second copy of the same transcript.
                router.open(.session(
                    id: session.sessionID, project: project,
                    live: true, title: sessionTitle))
            } label: {
                Label(
                    model.activeSessions.count == 1
                        ? "Open active session"
                        : "Open active session · \(CoordinationFormat.shortSessionID(session.sessionID))",
                    systemImage: session.status == "paused" ? "pause.circle.fill" : "bolt.circle.fill")
            }
        }
    }

    /// Sessions that worked on an in-review task, so its outcome is one tap away.
    @ViewBuilder
    private var reviewSessionButtons: some View {
        ForEach(model.reviewSessions, id: \.sessionID) { session in
            Button {
                router.open(.session(
                    id: session.sessionID, project: project,
                    live: session.live,
                    title: SessionListModel.displayTitle(for: session)))
            } label: {
                Label(
                    "Open session · \(SessionListModel.displayTitle(for: session))",
                    systemImage: "text.bubble")
                    .lineLimit(1)
            }
        }
    }

    @ViewBuilder
    private func startWorkButton(_ task: Ycc_V1_TaskDetail, title: String) -> some View {
        // Tap starts with the default roles; long-press opens the settings
        // sheet to pick models (or a workstream) for this session first.
        Button {
            if startLongPressed {
                startLongPressed = false
                return
            }
            startWork(task)
        } label: {
            if isStarting {
                HStack { Spacer(); ProgressView(); Spacer() }
            } else {
                Label(title, systemImage: "play.circle.fill")
            }
        }
        .disabled(isStarting)
        .simultaneousGesture(LongPressGesture(minimumDuration: 0.5).onEnded { _ in
            guard !isStarting else { return }
            Analytics.action("task.start_work_options", via: .gesture)
            startLongPressed = true
            showStartOptions = true
        })
        .sensoryFeedback(.impact, trigger: showStartOptions) { _, isShown in isShown }
        .accessibilityHint("Long-press to choose models first")
        .accessibilityAction(named: "Start with settings") { showStartOptions = true }
    }

    private static func workPrompt(for task: Ycc_V1_TaskDetail) -> String {
        let titleText = task.title.isEmpty ? "" : ": \(task.title)"
        return "Work on task \(task.id)\(titleText)."
    }

    /// Navigate (or warn) only after the sheet's dismissal completes, so the
    /// push or alert is not presented while the sheet is still animating away.
    private func finishStartOptions() {
        startLongPressed = false
        guard let started = startedFromOptions else { return }
        startedFromOptions = nil
        if started.roleError != nil {
            roleWarning = started
        } else {
            openStartedSession(started.sessionID)
        }
    }

    private func openStartedSession(_ sessionID: String) {
        router.open(.session(
            id: sessionID, project: project,
            live: true, title: sessionTitle))
    }

    /// Start a work session focused on this task, then navigate into its live
    /// stream (reuses the ``LandingView`` start-and-push pattern).
    private func startWork(_ task: Ycc_V1_TaskDetail) {
        // StartSession must return the new id before we can navigate; the
        // button shows progress at once and a second tap is ignored.
        guard !isStarting, let client = app.client else { return }
        let prompt = Self.workPrompt(for: task)
        isStarting = true
        Analytics.action("task.start_work")
        Task {
            defer { isStarting = false }
            do {
                let sessionID = try await client.startSession(
                    project: project, mode: "work", prompt: prompt)
                openStartedSession(sessionID)
            } catch YccError.unauthorized {
                app.handleUnauthorized()
            } catch let YccError.rpc(message) {
                startError = message
            } catch let YccError.notFound(message) {
                startError = message
            } catch let YccError.failedPrecondition(message) {
                startError = message
            } catch {
                startError = error.localizedDescription
            }
        }
    }

    private func completeOwnerTask() {
        guard !isCompletingOwner, let client = app.client else { return }
        isCompletingOwner = true
        ownerError = nil
        let note = ownerNote
        Task {
            defer { isCompletingOwner = false }
            switch await OwnerTasksModel.complete(source: client, project: project, id: taskID, note: note) {
            case .done:
                ownerNote = ""
                ownerNoteFocused = false
                await model.load()
            case .unauthorized:
                app.handleUnauthorized()
                ownerError = YccError.unauthorized.displayMessage
            case .failed(let message):
                ownerError = message
            }
        }
    }

    private func startOwnerChat(_ task: Ycc_V1_TaskDetail) {
        guard !isStarting, let client = app.client else { return }
        let prompt = OwnerTasksModel.chatPrompt(taskID: task.id, title: task.title, draft: ownerNote)
        isStarting = true
        ownerError = nil
        Analytics.action("task.owner_chat")
        Task {
            defer { isStarting = false }
            do {
                let sessionID = try await client.startSession(
                    project: project, mode: "chat", prompt: prompt)
                ownerNote = ""
                ownerNoteFocused = false
                openStartedSession(sessionID)
            } catch YccError.unauthorized {
                app.handleUnauthorized()
            } catch let YccError.rpc(message) {
                ownerError = message
            } catch let YccError.notFound(message) {
                ownerError = message
            } catch let YccError.failedPrecondition(message) {
                ownerError = message
            } catch {
                ownerError = error.localizedDescription
            }
        }
    }
}

/// Full-screen task editor presented from detail. Draft state lives in the
/// model, so failed saves keep every field intact and cancellation is explicit.
private struct TaskEditorView: View {
    @Bindable var model: TaskDetailModel

    var body: some View {
        NavigationStack {
            Form {
                Section("Task") {
                    TextField("Title", text: $model.draftTitle, axis: .vertical)
                    Picker("Status", selection: $model.draftStatus) {
                        ForEach(TaskStatus.selectable) { status in
                            Text(status.title).tag(status)
                        }
                    }
                    Picker("Priority", selection: $model.draftPriority) {
                        ForEach(1...5, id: \.self) { priority in
                            Text("P\(priority)").tag(priority)
                        }
                    }
                }
                Section("Relationships") {
                    TextField(
                        "Dependencies (comma or line separated)",
                        text: $model.draftDependsOn,
                        axis: .vertical)
                        .lineLimit(2...5)
                    TextField(
                        "Spec references (comma or line separated)",
                        text: $model.draftSpecRefs,
                        axis: .vertical)
                        .lineLimit(2...5)
                }
                Section("Details (Markdown)") {
                    TextEditor(text: $model.draftBody)
                        .font(.body.monospaced())
                        .frame(minHeight: 260)
                }
                if let message = model.draftValidationMessage ?? model.errorMessage {
                    Section {
                        Label(message, systemImage: "exclamationmark.triangle")
                            .foregroundStyle(Theme.danger)
                    }
                }
            }
            .navigationTitle("Edit task \(model.taskID)")
            .navigationBarTitleDisplayMode(.inline)
            .interactiveDismissDisabled(model.isUpdating)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { model.cancelEditing() }
                        .disabled(model.isUpdating)
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Save") { save() }
                    .disabled(model.isUpdating || model.draftValidationMessage != nil)
                }
            }
            .overlay {
                if model.isUpdating {
                    ProgressView("Saving…")
                        .padding()
                        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 12))
                }
            }
        }
        .keyActions(.screen, [
            KeyAction("task_edit.save", "Save", group: "Edit task", KeyChord(.returnKey, .command)) { save() },
            KeyAction("task_edit.cancel", "Cancel", group: "Edit task", KeyChord(.escape), fromTextFields: true) {
                if !model.isUpdating { model.cancelEditing() }
            },
        ])
        .keyboardShortcutHelp()
    }

    private func save() {
        guard !model.isUpdating, model.draftValidationMessage == nil else { return }
        Task {
            if await model.saveEditing() { Analytics.submit("task_edit") }
        }
    }
}

/// A coloured mono status word for a task's lifecycle status.
struct TaskStatusPill: View {
    let status: TaskStatus

    var body: some View {
        StatusWord(text: status.title, color: color, live: status == .inProgress)
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(status.title)
    }

    private var color: Color {
        switch status {
        case .inProgress: return Theme.live
        case .inReview: return Theme.info
        case .todo: return .primary
        // Blocked is stuck (danger); proposed waits on the user's acceptance.
        case .blocked: return Theme.danger
        case .proposed: return Theme.attention
        case .done: return .secondary
        case .unknown: return .secondary
        }
    }
}
