import SwiftUI
import YccKit
import YccProto

/// Daemon-wide settings reachable from the iOS home screen. Unlike
/// `SessionSettingsView`, these controls do not require a live session: they edit
/// persisted role assignments, model thinking, and the logical model registry.
struct GlobalSettingsView: View {
    @Environment(AppModel.self) private var app
    @State private var model: GlobalSettingsModel
    @State private var editorTarget: ModelEditorTarget?
    @State private var pendingRemoval: String?
    @State private var accounts: SubscriptionAccountsModel
    @State private var loginTarget: ClaudeLoginTarget?
    @State private var editingAccount: SubscriptionAccountEditorTarget?
    @State private var showHealth = false
    private let client: YccClient
    /// The home screen's shared health model; nil hides the Health row.
    private let health: HealthModel?
    private let cache: AppDataCache?
    /// Called after a project's session coordination changed.
    private let onProjectSettingsChange: () -> Void

    init(
        client: YccClient, cache: AppDataCache? = nil, health: HealthModel? = nil,
        onProjectSettingsChange: @escaping () -> Void = {}
    ) {
        self.client = client
        self.health = health
        self.cache = cache
        self.onProjectSettingsChange = onProjectSettingsChange
        // A revisit renders the cached registry at once and revalidates.
        _model = State(initialValue: GlobalSettingsModel(source: client, cache: cache))
        _accounts = State(initialValue: SubscriptionAccountsModel(source: client, provider: "anthropic"))
    }

    var body: some View {
        Form {
            if let message = model.errorMessage {
                Section {
                    Label(message, systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(Theme.danger)
                        .font(.callout)
                }
            }
            if let health {
                healthSection(health)
            }
            Section {
                NavigationLink {
                    HostPerformanceView()
                        .trackedView("host_performance")
                } label: {
                    Label("Host performance", systemImage: "chart.xyaxis.line")
                }
            }
            ClaudeSubscriptionsSection(
                model: accounts,
                onEdit: { editingAccount = SubscriptionAccountEditorTarget(account: $0) },
                onLogin: { loginTarget = $0 })
            rolesSection
            thinkingSection
            reviewTiersSection
            quickRepliesSection
            notificationsSection
            modelsSection
            coordinationSection
        }
        .navigationTitle("Settings")
        .overlay {
            if model.isLoading && model.models.isEmpty { ProgressView() }
        }
        .disabled(model.isApplying)
        .task { await model.load() }
        .task { await accounts.load() }
        .refreshable {
            Analytics.action("refresh", via: .pull)
            async let settings: Void = model.load()
            async let subscriptions: Void = accounts.load()
            _ = await (settings, subscriptions)
        }
        .sheet(item: $loginTarget) { target in
            NavigationStack {
                AnthropicLoginView(
                    client: client, accountID: target.accountID, displayLabel: target.displayLabel,
                    addAccount: target.addAccount, onConnected: accountsChanged)
            }
            .trackedView("anthropic_login")
        }
        .sheet(item: $editingAccount) { target in
            NavigationStack {
                SubscriptionAccountEditorView(
                    model: accounts, client: client, account: target.account, onChanged: accountsChanged)
            }
            .trackedView("subscription_account_editor")
        }
        .sheet(isPresented: $showHealth) {
            if let health {
                HealthSheet(model: health)
                    .trackedView("health")
            }
        }
        .sheet(item: $editorTarget) { target in
            NavigationStack {
                ModelEditorView(
                    settings: model,
                    sourceName: target.sourceName,
                    duplicatesSource: target.duplicate,
                    isModal: true)
            }
            .trackedView("model_editor")
        }
        .alert(
            "Remove model?",
            isPresented: Binding(
                get: { pendingRemoval != nil },
                set: { if !$0 { pendingRemoval = nil } }),
            presenting: pendingRemoval
        ) { name in
            Button("Remove", role: .destructive) {
                Task { _ = await model.removeModel(name: name) }
            }
            Button("Cancel", role: .cancel) {}
        } message: { name in
            Text("Remove “\(name)” from the daemon? Models assigned to a role or review tier cannot be removed.")
        }
        .onChange(of: model.unauthorized) { _, unauthorized in
            if unauthorized { app.handleUnauthorized() }
        }
        .onChange(of: accounts.unauthorized) { _, unauthorized in
            if unauthorized { app.handleUnauthorized() }
        }
    }

    /// An account was added, reconnected, edited, or removed: reload the list
    /// and the health checks that report on subscription logins.
    private func accountsChanged() {
        Task {
            await accounts.load()
            await health?.refresh()
        }
    }

    private func healthSection(_ health: HealthModel) -> some View {
        let alerting = health.alerting.count
        return Section {
            Button {
                showHealth = true
            } label: {
                HStack {
                    Label("Health", systemImage: "stethoscope")
                    Spacer()
                    if alerting > 0 {
                        Text(alerting == 1 ? "1 problem" : "\(alerting) problems")
                            .foregroundStyle(health.alerting.contains { HealthModel.severity(of: $0) == .fail }
                                ? Theme.danger : Theme.attention)
                    } else if !health.checks.isEmpty {
                        Text("No problems").foregroundStyle(Color(.secondaryLabel))
                    }
                }
            }
        } footer: {
            Text("Periodic checks of model logins, web search, and disk space on the daemon host.")
        }
    }

    private func roleModels(including assigned: [String]) -> [Ycc_V1_ModelInfo] {
        model.models.filter { !$0.disabled || assigned.contains($0.name) }
    }

    @ViewBuilder
    private func modelChoice(_ info: Ycc_V1_ModelInfo) -> some View {
        if info.disabled {
            Text("\(info.name) (disabled)").foregroundStyle(.secondary)
        } else {
            Text(info.name)
        }
    }

    private var rolesSection: some View {
        Section {
            if model.enabledModels.isEmpty {
                Text("Enable a model below before assigning roles.")
                    .foregroundStyle(.secondary)
            } else {
                // Bound through user-pick methods rather than `onChange`: load()
                // seeds these values, and an observer would re-send them.
                Picker("Coordinator", selection: Binding(
                    get: { model.coordinator },
                    set: { _ = model.chooseCoordinator($0) }
                )) {
                    ForEach(roleModels(including: [model.coordinator]), id: \.name) { info in
                        modelChoice(info).tag(info.name)
                    }
                }

                Picker("Implementer", selection: Binding(
                    get: { model.implementer },
                    set: { _ = model.chooseImplementer($0) }
                )) {
                    ForEach(roleModels(including: [model.implementer]), id: \.name) { info in
                        modelChoice(info).tag(info.name)
                    }
                }
            }
        } header: {
            Text("Default agent roles")
        } footer: {
            Text("Used by new sessions. Changes also become the daemon’s persistent defaults. Reviewers are configured in Review tiers below.")
        }
    }

    private var thinkingSection: some View {
        Section {
            // Optimistic: the picker shows the new level at once; only the
            // control whose change is in flight is disabled.
            ThinkingLevelPicker(
                title: "Coordinator",
                selection: model.coordinatorThinking,
                levels: model.thinkingLevels(for: .coordinator),
                onSelect: { level in Task { await model.setThinking(level, for: .coordinator) } })
                .disabled(model.isApplyingThinking(.coordinator))
            ThinkingLevelPicker(
                title: "Implementer",
                selection: model.implementerThinking,
                levels: model.thinkingLevels(for: .implementer),
                onSelect: { level in Task { await model.setThinking(level, for: .implementer) } })
                .disabled(model.isApplyingThinking(.implementer))
        } header: {
            Text("Default thinking")
        } footer: {
            Text("Levels attach to each role's current model — changing a role updates that model's config, and roles sharing a model share its level. Each picker offers the levels its model supports. Per-reviewer overrides live in review tiers below.")
        }
    }

    private var reviewTiersSection: some View {
        Section {
            NavigationLink {
                ReviewTiersView(client: client)
                    .trackedView("review_tiers")
            } label: {
                Label("Review tiers", systemImage: "checklist")
            }
        } footer: {
            Text("Named review line-ups the coordinator picks per change — each reviewer slot with its own model, focus, and thinking level.")
        }
    }

    private var quickRepliesSection: some View {
        Section {
            NavigationLink {
                QuickRepliesSettingsView(client: client)
                    .trackedView("quick_replies")
            } label: {
                Label("Quick replies", systemImage: "text.bubble")
            }
        } footer: {
            Text("Canned messages for the session swipe-in menu, for every session or one project’s.")
        }
    }

    private var notificationsSection: some View {
        Section {
            NavigationLink {
                PushDevicesView(client: client)
                    .trackedView("push_devices")
            } label: {
                Label("Notifications", systemImage: "bell.badge")
            }
        } footer: {
            Text("Pushes from this daemon to this iPhone, and the devices registered for them.")
        }
    }

    private var coordinationSection: some View {
        Section {
            NavigationLink {
                CoordinationSettingsView(client: client, cache: cache, onChange: onProjectSettingsChange)
                    .trackedView("session_coordination")
            } label: {
                Label("Session coordination", systemImage: "person.2.wave.2")
            }
        } header: {
            Text("Experimental")
        } footer: {
            Text("Per project: lets agents see the project’s other live sessions and their uncommitted files, and post notices to each other.")
        }
    }

    private var modelsSection: some View {
        Section {
            ForEach(model.models, id: \.name) { info in
                NavigationLink {
                    ModelEditorView(settings: model, sourceName: info.name)
                } label: {
                    VStack(alignment: .leading, spacing: 3) {
                        HStack {
                            Text(info.name)
                            if info.disabled {
                                Text("Disabled")
                                    .font(.caption2.weight(.semibold))
                                    .foregroundStyle(.secondary)
                            }
                        }
                        Text("\(info.backend) · \(info.model)")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
                .swipeActions(edge: .leading) {
                    Button {
                        editorTarget = ModelEditorTarget(sourceName: info.name, duplicate: true)
                    } label: {
                        Label("Duplicate", systemImage: "plus.square.on.square")
                    }
                    .tint(Theme.info)
                }
                .swipeActions(edge: .trailing) {
                    Button(role: .destructive) { pendingRemoval = info.name } label: {
                        Label("Remove", systemImage: "trash")
                    }
                }
                .contextMenu {
                    Button {
                        editorTarget = ModelEditorTarget(sourceName: info.name, duplicate: true)
                    } label: {
                        Label("Duplicate", systemImage: "plus.square.on.square")
                    }
                    Button(role: .destructive) { pendingRemoval = info.name } label: {
                        Label("Remove", systemImage: "trash")
                    }
                }
            }
            Button {
                editorTarget = ModelEditorTarget(sourceName: nil, duplicate: false)
            } label: {
                Label("Add model", systemImage: "plus")
            }
        } header: {
            Text("Model backends")
        } footer: {
            Text("Each logical model combines a provider connection, credentials reference, and model id. Disable one temporarily without losing its configuration.")
        }
    }
}

private struct ModelEditorTarget: Identifiable {
    let sourceName: String?
    let duplicate: Bool
    var id: String { "\(sourceName ?? "new")-\(duplicate)" }
}

/// Add/edit/duplicate form for a `[models.X]` record. Secrets remain daemon-side:
/// the app only edits the environment-variable name used to resolve an API key.
private struct ModelEditorView: View {
    @Environment(\.dismiss) private var dismiss
    let settings: GlobalSettingsModel
    let sourceName: String?
    let duplicatesSource: Bool
    /// Presented as a sheet: it shows Cancel. Pushed, the back button leaves,
    /// and Cancel only replaces it to confirm discarding unsaved edits.
    let isModal: Bool

    @State private var isLoading = false
    /// The draft as loaded from the daemon; nil until a source model loads.
    @State private var loadedDraft: ModelEditorDraft?
    @State private var confirmDiscard = false
    @State private var name = ""
    @State private var isEnabled = true
    @State private var offersSubagents = true
    @State private var backend = "anthropic"
    @State private var auth = "api-key"
    @State private var baseURL = ""
    @State private var modelID = ""
    @State private var keyEnv = ""
    @State private var thinking = ""
    @State private var effort = ""
    @State private var thinkingDisplay = ""
    /// The `thinking_levels` override; nil = the backend's default levels.
    @State private var thinkingLevels: [ThinkingLevel]?
    /// Whether the loaded model had a `thinking_levels` override.
    @State private var loadedOverride = false
    @State private var notes = ""
    @State private var priceInput = ""
    @State private var priceOutput = ""
    @State private var priceCacheRead = ""
    @State private var priceCacheWrite = ""
    @State private var discovery: Ycc_V1_DiscoverModelsResponse?
    @State private var modelTestTask: Task<Void, Never>?

    init(
        settings: GlobalSettingsModel, sourceName: String? = nil,
        duplicatesSource: Bool = false, isModal: Bool = false
    ) {
        self.settings = settings
        self.sourceName = sourceName
        self.duplicatesSource = duplicatesSource
        self.isModal = isModal
    }

    var body: some View {
        Form {
            if let message = settings.errorMessage {
                Section {
                    Label(message, systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(Theme.danger)
                }
            }
            Section {
                Toggle("Enabled", isOn: $isEnabled)
                Toggle("Offer to subagents", isOn: $offersSubagents)
            } header: {
                Text("Availability")
            } footer: {
                Text("When off, agents can't start subagents on this model unless a session's subagent selection includes it. You can still start sessions with it and assign it to roles.")
            }

            Section("Identity") {
                TextField("Logical name", text: $name)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    // UpsertModel has no old-name field: an apparent rename would
                    // create a second model and leave the source behind.
                    .disabled(sourceName != nil && !duplicatesSource)
                Picker("Backend", selection: $backend) {
                    Text("Anthropic").tag("anthropic")
                    Text("OpenAI").tag("openai")
                    Text("OpenAI-compatible").tag("openai-compatible")
                    Text("GLM").tag("glm")
                    Text("Gemini").tag("gemini")
                    Text("Ollama").tag("ollama")
                }
                Picker("Authentication", selection: $auth) {
                    Text("API key").tag("api-key")
                    Text("OAuth / subscription").tag("oauth")
                    Text("None / provider default").tag("")
                }
                TextField("Base URL (optional)", text: $baseURL)
                    .textInputAutocapitalization(.never)
                    .keyboardType(.URL)
                TextField("API key environment variable", text: $keyEnv)
                    .textInputAutocapitalization(.characters)
                    .autocorrectionDisabled()
            }

            Section {
                TextField(
                    "When agents should pick this model, e.g. fast and cheap for read-only searches",
                    text: $notes, axis: .vertical)
                    .lineLimit(2...5)
            } header: {
                Text("Description for agents")
            } footer: {
                Text("Shown to agents choosing a subagent model.")
            }

            Section {
                TextField("Model id", text: $modelID)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                Button {
                    Task {
                        discovery = await settings.discoverModels(
                            backend: backend, baseURL: baseURL, keyEnv: keyEnv)
                    }
                } label: {
                    Label("Discover models", systemImage: "arrow.triangle.2.circlepath")
                }
                .disabled(settings.isApplying || settings.isTestingModel || isLoading)
                if let discovery {
                    if !discovery.note.isEmpty {
                        Text(discovery.note).font(.caption).foregroundStyle(.secondary)
                    }
                    ForEach(discovery.modelIds, id: \.self) { id in
                        Button(id) { modelID = id }
                    }
                }
            } header: {
                Text("Model")
            } footer: {
                Text("Discovery queries the provider when possible and otherwise offers curated defaults.")
            }

            Section("Reasoning") {
                Picker("Thinking", selection: $thinking) {
                    Text("Provider default").tag("")
                    Text("Adaptive").tag("adaptive")
                    Text("Off").tag("off")
                }
                Picker("Effort", selection: $effort) {
                    Text("Provider default").tag("")
                    ForEach(ThinkingLevel.allCases.filter { $0 != .off }) {
                        Text($0.title).tag($0.wireValue)
                    }
                }
                Picker("Display", selection: $thinkingDisplay) {
                    Text("Provider default").tag("")
                    Text("Summarized").tag("summarized")
                    Text("Omitted").tag("omitted")
                }
            }

            thinkingLevelsSection

            Section {
                Button {
                    modelTestTask = Task { await settings.testModel(draftConfig()) }
                } label: {
                    if settings.isTestingModel {
                        HStack {
                            ProgressView()
                            Text("Testing model…")
                        }
                    } else {
                        Label("Test model", systemImage: "bolt.horizontal.circle")
                    }
                }
                .disabled(!canSubmit || settings.isApplying || settings.isTestingModel || isLoading)

                if let result = settings.modelTestResult {
                    Label {
                        VStack(alignment: .leading, spacing: 3) {
                            Text(result.message)
                            if result.durationMS > 0 {
                                Text("Completed in \(result.durationMS) ms")
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                            }
                        }
                    } icon: {
                        Image(systemName: result.success ? "checkmark.circle.fill" : "xmark.octagon.fill")
                    }
                    .foregroundStyle(result.success ? Theme.live : Theme.danger)
                    .symbolRenderingMode(.monochrome)
                }
            } header: {
                Text("Connection test")
            } footer: {
                Text("Tests these unsaved settings without saving them. Sends one small inference request that your provider may bill for.")
            }

            Section {
                priceField("Input", text: $priceInput)
                priceField("Output", text: $priceOutput)
                priceField("Cache read", text: $priceCacheRead)
                priceField("Cache write", text: $priceCacheWrite)
            } header: {
                Text("Pricing ($ / million tokens)")
            } footer: {
                Text("Leave blank to use built-in pricing when available, or to treat the model as unpriced.")
            }
        }
        .navigationTitle(editorTitle)
        .navigationBarTitleDisplayMode(.inline)
        // Pushed with unsaved edits, leaving asks first; hiding the back
        // button also turns off the swipe-back gesture.
        .navigationBarBackButtonHidden(!isModal && isDirty)
        .toolbar {
            if isModal {
                ToolbarItem(placement: .cancellationAction) { Button("Cancel") { dismiss() } }
            } else if isDirty {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { confirmDiscard = true }
                }
            }
            ToolbarItem(placement: .confirmationAction) {
                Button("Save") { Task { await save() } }
                    .disabled(!canSubmit || settings.isApplying || settings.isTestingModel || isLoading)
            }
        }
        .overlay { if isLoading { ProgressView() } }
        .confirmationDialog("Discard unsaved changes?", isPresented: $confirmDiscard, titleVisibility: .visible) {
            Button("Discard Changes", role: .destructive) { dismiss() }
            Button("Keep Editing", role: .cancel) {}
        }
        .task {
            settings.clearModelTestResult()
            await loadSource()
        }
        .onChange(of: probeFingerprint) { _, _ in
            modelTestTask?.cancel()
            modelTestTask = nil
            settings.clearModelTestResult()
        }
        .onDisappear {
            modelTestTask?.cancel()
            modelTestTask = nil
            settings.clearModelTestResult()
        }
    }

    /// The `thinking_levels` override: which levels thinking pickers offer
    /// for this model. Off keeps the backend's default list.
    private var thinkingLevelsSection: some View {
        Section {
            Toggle("Custom levels", isOn: Binding(
                get: { thinkingLevels != nil },
                set: { custom in thinkingLevels = custom ? currentLevels : nil }))
            if let levels = thinkingLevels {
                ForEach(ThinkingLevel.allCases) { level in
                    Toggle(level.title, isOn: Binding(
                        get: { levels.contains(level) },
                        set: { on in
                            // Keep at least one: an empty override means "backend default".
                            if on {
                                thinkingLevels = ThinkingLevel.allCases.filter { $0 == level || levels.contains($0) }
                            } else if levels.count > 1 {
                                thinkingLevels = levels.filter { $0 != level }
                            }
                        }))
                    .disabled(levels == [level])
                }
            }
        } header: {
            Text("Thinking levels")
        } footer: {
            Text(thinkingLevels == nil
                ? "Thinking pickers offer this backend’s default levels\(currentLevelsNote)."
                : "Thinking pickers offer only these levels; another level picked for this model moves to the nearest one.")
        }
    }

    /// The levels the daemon reports for the saved model (its override or the
    /// backend default), or every level for a new model.
    private var currentLevels: [ThinkingLevel] {
        guard let sourceName, let info = settings.models.first(where: { $0.name == sourceName }) else {
            return ThinkingLevel.allCases
        }
        return ThinkingLevel.supported(by: info)
    }

    /// The backend default list, when known: the saved model's reported
    /// levels while it had no override and its backend is unchanged.
    private var currentLevelsNote: String {
        guard let sourceName, !loadedOverride,
              let info = settings.models.first(where: { $0.name == sourceName }),
              !info.thinkingLevels.isEmpty, info.backend == backend else { return "" }
        return ": " + ThinkingLevel.supported(by: info).map(\.title).joined(separator: ", ")
    }

    private var draft: ModelEditorDraft {
        ModelEditorDraft(
            name: name, isEnabled: isEnabled, offersSubagents: offersSubagents, backend: backend, auth: auth,
            baseURL: baseURL, modelID: modelID, keyEnv: keyEnv,
            thinking: thinking, effort: effort, thinkingDisplay: thinkingDisplay,
            thinkingLevels: thinkingLevels, notes: notes,
            priceInput: priceInput, priceOutput: priceOutput,
            priceCacheRead: priceCacheRead, priceCacheWrite: priceCacheWrite)
    }

    private var canSubmit: Bool { draft.canSubmit }
    private var isDirty: Bool { loadedDraft.map { $0 != draft } ?? false }
    private var probeFingerprint: String { draft.probeFingerprint }

    private var editorTitle: String {
        if duplicatesSource { return "Duplicate model" }
        return sourceName == nil ? "Add model" : "Edit model"
    }

    @ViewBuilder
    private func priceField(_ title: String, text: Binding<String>) -> some View {
        TextField(title, text: text)
            .keyboardType(.decimalPad)
    }

    private func loadSource() async {
        guard let sourceName else { return }
        isLoading = true
        defer { isLoading = false }
        guard let config = await settings.getModelConfig(name: sourceName) else { return }
        name = duplicatesSource ? "\(config.name)-copy" : config.name
        isEnabled = !config.disabled
        offersSubagents = !config.subagentDisabled
        backend = config.backend
        auth = config.auth
        baseURL = config.baseURL
        modelID = config.model
        keyEnv = config.keyEnv
        thinking = config.thinking
        effort = config.effort
        thinkingDisplay = config.thinkingDisplay
        thinkingLevels = config.hasThinkingLevels
            ? ThinkingLevel.allCases.filter { config.thinkingLevels.levels.contains($0.wireValue) }
            : nil
        if thinkingLevels?.isEmpty == true { thinkingLevels = nil }
        loadedOverride = thinkingLevels != nil
        notes = config.notes
        if config.hasPriceInput { priceInput = String(config.priceInput) }
        if config.hasPriceOutput { priceOutput = String(config.priceOutput) }
        if config.hasPriceCacheRead { priceCacheRead = String(config.priceCacheRead) }
        if config.hasPriceCacheWrite { priceCacheWrite = String(config.priceCacheWrite) }
        loadedDraft = draft
    }

    private func draftConfig() -> Ycc_V1_ModelConfig {
        draft.modelConfig()
    }

    private func save() async {
        if await settings.saveModel(draftConfig()) { dismiss() }
    }
}
