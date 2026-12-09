import Foundation
import Observation
import YccProto

/// The data source a ``NewSessionModel`` reads from and drives. Abstracting it
/// behind a protocol lets the start/resume logic be unit-tested headlessly with
/// an in-memory mock — no network, no simulator. ``YccClient`` is the production
/// conformer. (Mirrors the ``SessionListSource`` pattern.)
public protocol NewSessionSource: Sendable {
    /// List the daemon's session modes, default mode and presets.
    func listModes() async throws -> Ycc_V1_ListModesResponse
    /// List the daemon's registered projects (drives the project picker).
    func listProjects() async throws -> [Ycc_V1_ProjectInfo]
    /// Configured logical models + the current default role assignment
    /// (`ListModels`); drives the optional model picker.
    func listModels() async throws -> Ycc_V1_ListModelsResponse
    /// Start a new session; returns its id to subscribe from seq 0.
    func startSession(_ request: Ycc_V1_StartSessionRequest) async throws -> String
    /// Re-open a persisted session on its existing log; returns its id.
    func resumeSession(project: String, sessionId: String) async throws -> String
    /// A project's backlog (`ListBacklog`); drives the workstream task picker.
    func listBacklog(project: String) async throws -> [Ycc_V1_BacklogTaskSummary]
    /// Start the session in a new workstream (`SpawnWorkstream`) with the same
    /// choices as ``startSession(_:)`` plus the applied preset and an optional backlog task.
    func spawnWorkstream(_ request: Ycc_V1_SpawnWorkstreamRequest) async throws -> Ycc_V1_WorkstreamInfo
}

extension YccClient: NewSessionSource {}

/// Client-side memory of the last-used project so a returning user gets a
/// sensible default, and of the unsent prompt so a composer closed by
/// accident (or an app iOS ended in the background) reopens with it. The mode
/// is deliberately not remembered: a new session starts in the daemon's
/// default mode (chat) unless the user picks another. Abstracted behind a
/// protocol so tests can stub it without touching `UserDefaults`.
public protocol SessionDefaultsStore: AnyObject {
    var lastProject: String? { get set }
    /// The unsent opening prompt; `nil` when there is none.
    var draftPrompt: String? { get set }
}

/// The production ``SessionDefaultsStore``: `UserDefaults`-backed.
public final class UserDefaultsSessionDefaults: SessionDefaultsStore {
    private let defaults: UserDefaults
    private static let projectKey = "ycc.newSession.project"
    private static let draftKey = "ycc.newSession.draft"

    public init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
    }

    public var lastProject: String? {
        get { defaults.string(forKey: Self.projectKey) }
        set { defaults.set(newValue, forKey: Self.projectKey) }
    }

    public var draftPrompt: String? {
        get { defaults.string(forKey: Self.draftKey) }
        set { defaults.set(newValue, forKey: Self.draftKey) }
    }
}

/// Drives the "new session" flow: loads ``ListModes`` + ``ListProjects`` +
/// ``ListModels``, holds the mode / project / model selections and the prompt
/// draft, validates, and starts the session (returning its id so the view can
/// navigate straight into the live stream). A new draft starts in the daemon's
/// default mode; the last-used project is remembered via an injectable
/// ``SessionDefaultsStore``; the model pick is a per-session override and
/// deliberately not remembered. `@MainActor` because it publishes
/// observable UI state; the source is injected so the logic is testable
/// headlessly.
@MainActor
@Observable
public final class NewSessionModel {
    /// Available modes (name/title/description) from the last successful load.
    public private(set) var modes: [Ycc_V1_Mode] = []
    /// The mode a new draft starts in: the daemon's `default_mode` when it is
    /// listed, else its first mode.
    public private(set) var defaultMode: String = ""
    /// Available presets (mode + tailored opening prompt + placement).
    public private(set) var presets: [Ycc_V1_Preset] = []
    /// Registered projects; drives the project picker.
    public private(set) var projects: [Ycc_V1_ProjectInfo] = []
    /// Configured logical models; drives the optional model picker.
    public private(set) var models: [Ycc_V1_ModelInfo] = []
    /// The daemon's configured default coordinator model, shown as the "Default"
    /// option's subtitle so the user can see what they'd get without choosing.
    public private(set) var defaultModel: String = ""
    /// True when the daemon's coordinator role still references a temporarily
    /// disabled model, requiring an enabled per-session override.
    public private(set) var defaultModelDisabled = false
    /// The default coordinator's resolved thinking level (`ListModels`), shown
    /// on the "Default" thinking choice while that model is selected.
    public private(set) var defaultThinking: ThinkingLevel?
    /// Every listed model, including disabled ones, for their thinking levels.
    private var listedModels: [Ycc_V1_ModelInfo] = []

    /// The selected mode name (e.g. `work`/`pm`/`chat`).
    public var selectedMode: String = ""
    /// The selected registered project. Empty means no choice has been made yet.
    public var selectedProject: String = ""
    /// The coordinator model override for this session. Empty (the default) means
    /// "use the daemon's configured coordinator" — picking one here affects ONLY
    /// the session being started; the persisted role defaults are untouched.
    public var selectedModel: String = "" {
        didSet { clampThinking() }
    }
    /// The coordinator thinking level for this session only; `nil` means the
    /// model's saved level. Moves to the nearest supported level when the model
    /// changes.
    public var selectedThinking: ThinkingLevel?
    /// Per-draft spawn_agent choices. nil follows the daemon's default (enabled
    /// models not marked subagent_disabled); an empty set explicitly allows no
    /// subagent models.
    public var selectedSubagentModels: Set<String>?

    /// The models spawn_agent may use when the selection follows the daemon.
    public var defaultSubagentModels: Set<String> {
        Set(models.filter { !$0.subagentDisabled }.map(\.name))
    }

    public func allowsSubagentModel(_ name: String) -> Bool {
        (selectedSubagentModels ?? defaultSubagentModels).contains(name)
    }

    public func setSubagentModel(_ name: String, enabled: Bool) {
        guard models.contains(where: { $0.name == name }) else { return }
        var selection = selectedSubagentModels ?? defaultSubagentModels
        if enabled { selection.insert(name) } else { selection.remove(name) }
        // Even selecting every current name is a fixed list. Only the explicit
        // “Allow all enabled models” action opts back into following the catalog.
        selectedSubagentModels = selection
    }

    /// The multiline prompt composer draft. Saved as it changes, so it
    /// outlives the composer until a session starts with it.
    public var prompt: String = "" {
        didSet { defaults.draftPrompt = prompt.isEmpty ? nil : prompt }
    }
    /// Pictures attached to the opening prompt (at most
    /// ``PictureAttachments/maxCount``). They travel with `StartSession`, so the
    /// agent sees the screenshot on its FIRST turn rather than a turn later.
    public var images: [MessageImage] = []

    /// Start in a separate workstream (its own git worktree and branch, via
    /// `SpawnWorkstream`) instead of the project's shared checkout. Off for
    /// every new composer and never remembered.
    public var separateWorkstream = false
    /// Workstream only: the optional backlog task it targets ("" = none).
    public var selectedTaskID: String = ""
    /// Actionable tasks of ``workstreamTasksProject`` for the task picker,
    /// highest priority first.
    private var workstreamTasks: [Ycc_V1_BacklogTaskSummary] = []
    /// The project ``workstreamTasks`` was loaded for (`nil` before any load).
    private var workstreamTasksProject: String?
    /// The preset last applied, which travels with the start while its mode
    /// is still selected (the daemon may bind a model to it).
    private var appliedPreset: String = ""

    public private(set) var isLoading = false
    public private(set) var isStarting = false
    public private(set) var errorMessage: String?
    /// Set when a load/start failed with ``YccError/unauthorized`` — the view
    /// routes back to the connect screen via `AppModel.handleUnauthorized`.
    public private(set) var unauthorized = false

    private let source: NewSessionSource
    private let defaults: SessionDefaultsStore
    private let cache: AppDataCache?
    private let cacheGeneration: UInt64

    /// The daemon-wide composer catalog cached app-wide, so reopening the
    /// composer renders its pickers and suggestions without a spinner.
    struct Catalog {
        var modes: [Ycc_V1_Mode]
        var defaultMode: String
        var presets: [Ycc_V1_Preset]
        var models: Ycc_V1_ListModelsResponse?
    }

    /// - Parameter initialProject: when non-nil, the named project to preselect.
    ///   It takes precedence over the remembered last-used project so a new
    ///   session lands in the workspace the user is looking at.
    /// - Parameter cache: app-level cache; a cached catalog and project list
    ///   seed the composer immediately while ``load()`` revalidates.
    public init(
        source: NewSessionSource,
        defaults: SessionDefaultsStore = UserDefaultsSessionDefaults(),
        initialProject: String? = nil,
        cache: AppDataCache? = nil
    ) {
        self.source = source
        self.defaults = defaults
        self.cache = cache
        self.cacheGeneration = cache?.generation ?? 0
        // Recall the last-used project up front so the picker opens on it.
        self.selectedProject = initialProject ?? defaults.lastProject ?? ""
        self.prompt = defaults.draftPrompt ?? ""
        if let catalog = cache?.value(.newSessionCatalog, as: Catalog.self) {
            apply(catalog)
        }
        if let cachedProjects = cache?.projects {
            apply(projects: cachedProjects)
        }
    }

    /// The picker is useful only when there is a real choice.
    public var showsProjectPicker: Bool { projects.count > 1 }

    /// New session's only preset suggestions: the daemon's onboarding-placed
    /// presets, for a selected project that needs onboarding (or whose older
    /// daemon omitted the status). Other presets live where they apply (project
    /// overflow, backlog, memory), not here.
    public var suggestedPresets: [Ycc_V1_Preset] {
        guard let project = projects.first(where: { $0.name == selectedProject }),
              !project.hasNeedsOnboarding || project.needsOnboarding else {
            return []
        }
        return PresetPlacement.presets(presets, at: [PresetPlacement.onboarding])
    }

    /// True while the draft is in the default mode, so the composer can keep
    /// the mode choice behind an advanced affordance; a preset or explicit pick
    /// of another mode brings it into view.
    public var isDefaultMode: Bool { selectedMode == defaultMode }

    /// The model chip is worth showing only when there is something to pick
    /// between (a single configured model leaves nothing to choose).
    public var showsModelPicker: Bool {
        !models.isEmpty && (models.count > 1 || defaultModelDisabled)
    }

    /// The label for the current model choice: the picked model, or the daemon's
    /// default coordinator, or a bare prompt when unknown.
    public var selectedModelTitle: String {
        if !selectedModel.isEmpty { return selectedModel }
        if defaultModelDisabled { return "Choose model" }
        return defaultModel.isEmpty ? "Model" : defaultModel
    }

    /// The combined model + thinking chip is shown when either is choosable.
    public var showsAgentPicker: Bool { showsModelPicker || showsThinkingPicker }

    /// The combined chip's label, e.g. "claude · High": the model, plus the
    /// thinking level once it is known.
    public var selectedAgentTitle: String {
        guard showsThinkingPicker, let level = selectedThinking ?? modelDefaultThinking else {
            return selectedModelTitle
        }
        return "\(selectedModelTitle) · \(level.title)"
    }

    /// The coordinator model the session will start with.
    private var effectiveModel: String { selectedModel.isEmpty ? defaultModel : selectedModel }

    /// The levels the coordinator model supports, for the thinking chip.
    public var thinkingChoices: [ThinkingLevel] {
        ThinkingLevel.choices(
            ThinkingLevel.supported(named: effectiveModel, in: listedModels),
            including: selectedThinking)
    }

    /// The "model default" thinking level when it is known: the default
    /// coordinator's resolved level, while that model is the one selected.
    public var modelDefaultThinking: ThinkingLevel? {
        effectiveModel == defaultModel ? defaultThinking : nil
    }

    /// The thinking chip is shown once the models are known (a failed
    /// `ListModels` hides it with the model chip).
    public var showsThinkingPicker: Bool { !listedModels.isEmpty }

    /// The label for the thinking choice.
    public var selectedThinkingTitle: String {
        if let selectedThinking { return selectedThinking.title }
        return modelDefaultThinking?.title ?? "Thinking"
    }

    private func clampThinking() {
        let clamped = selectedThinking.clamped(
            to: ThinkingLevel.supported(named: effectiveModel, in: listedModels))
        if clamped != selectedThinking { selectedThinking = clamped }
    }

    /// Whether the prompt may be left empty for the selected mode. Mirrors the
    /// TUI: plain `work` mode starts without a prompt — the agent picks up the
    /// next ready backlog task itself.
    public var promptIsOptional: Bool { selectedMode == "work" }

    /// A start is allowed once a mode is chosen, the prompt carries something
    /// (text, or a picture that speaks for itself, unless the mode makes the
    /// prompt optional), and no start is already in flight. A workstream also
    /// needs a project, and its chosen task stands in for an unwritten prompt.
    public var canStart: Bool {
        !isStarting
            && !selectedMode.isEmpty
            && (!separateWorkstream || !selectedProject.isEmpty)
            && (!defaultModelDisabled || !selectedModel.isEmpty)
            && (promptIsOptional
                || !images.isEmpty
                || chosenWorkstreamTask != nil
                || !prompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
    }

    /// The workstream task picker's choices: actionable tasks of the selected
    /// project, empty until they load (or when the backlog can't be read).
    public var workstreamTaskChoices: [Ycc_V1_BacklogTaskSummary] {
        workstreamTasksProject == selectedProject ? workstreamTasks : []
    }

    /// The task the workstream will target: the selection, if the selected
    /// project offers it.
    public var chosenWorkstreamTask: Ycc_V1_BacklogTaskSummary? {
        guard separateWorkstream, !selectedTaskID.isEmpty else { return nil }
        return workstreamTaskChoices.first { $0.id == selectedTaskID }
    }

    /// The currently-selected mode's description, if any (shown under the picker).
    public var selectedModeDescription: String? {
        modes.first { $0.name == selectedMode }?.description_p.nilIfEmpty
    }

    /// Load modes + the optional model list, plus projects when no app-level
    /// project list is cached. Selects the daemon's default mode when no valid
    /// mode is selected yet, so the picker is never empty.
    /// Unauthorized bubbles up via ``unauthorized`` for the view to handle.
    /// `refreshProjects` forces `ListProjects` (e.g. right after the user
    /// registered a new project from the composer).
    public func load(refreshProjects: Bool = false) async {
        isLoading = true
        defer { isLoading = false }
        let source = source
        let cachedProjects = refreshProjects ? nil : cache?.projects
        do {
            async let modesCall = source.listModes()
            async let projectList = Self.projects(from: source, cached: cachedProjects)
            async let modelList = source.listModels()
            let (loadedModes, loadedProjects) = try await (modesCall, projectList)
            // The model picker is a convenience: a daemon that fails ListModels
            // must not block starting a session, so its failure is tolerated and
            // simply leaves the chip hidden.
            let loadedModels = try? await modelList
            let catalog = Catalog(
                modes: loadedModes.modes, defaultMode: loadedModes.defaultMode,
                presets: loadedModes.presets, models: loadedModels)
            apply(catalog)
            apply(projects: loadedProjects)
            cache?.store(catalog, for: .newSessionCatalog, ifGeneration: cacheGeneration)
            if cachedProjects == nil {
                cache?.updateProjects(loadedProjects, ifGeneration: cacheGeneration)
            }
            errorMessage = nil
        } catch YccError.unauthorized {
            unauthorized = true
        } catch let YccError.rpc(message) {
            errorMessage = message
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    nonisolated private static func projects(
        from source: NewSessionSource, cached: [Ycc_V1_ProjectInfo]?
    ) async throws -> [Ycc_V1_ProjectInfo] {
        if let cached { return cached }
        return try await source.listProjects()
    }

    private func apply(_ catalog: Catalog) {
        modes = catalog.modes
        defaultMode = catalog.modes.contains(where: { $0.name == catalog.defaultMode })
            ? catalog.defaultMode
            : catalog.modes.first?.name ?? ""
        presets = catalog.presets
        listedModels = catalog.models?.models ?? []
        models = listedModels.filter { !$0.disabled }
        if catalog.models != nil {
            // A removed/disabled model drops out of an explicit selection;
            // never widen it (even to the default) on a refresh or RPC failure.
            selectedSubagentModels?.formIntersection(models.map(\.name))
        }
        defaultModel = catalog.models?.coordinator ?? ""
        defaultModelDisabled = listedModels.contains {
            $0.name == defaultModel && $0.disabled
        }
        let thinking = catalog.models?.coordinatorThinking ?? ""
        defaultThinking = thinking.isEmpty ? nil : ThinkingLevel.parse(thinking)
        // Never keep an override pointing at a model that is no longer
        // configured — fall back to the daemon's default.
        if !selectedModel.isEmpty, !models.contains(where: { $0.name == selectedModel }) {
            selectedModel = ""
        }
        clampThinking()
        // Keep a valid mode selected: a choice already made (a preset, or an
        // explicit pick) survives a reload; otherwise start in the default.
        if selectedMode.isEmpty || !catalog.modes.contains(where: { $0.name == selectedMode }) {
            selectedMode = defaultMode
        }
    }

    private func apply(projects loadedProjects: [Ycc_V1_ProjectInfo]) {
        projects = loadedProjects
        // Drop a remembered project that no longer exists, then select the
        // sole project automatically. Never manufacture a "Default" choice.
        if !selectedProject.isEmpty,
           !loadedProjects.contains(where: { $0.name == selectedProject }) {
            selectedProject = ""
        }
        if selectedProject.isEmpty, loadedProjects.count == 1 {
            selectedProject = loadedProjects[0].name
        }
    }

    /// Apply a preset: adopt its mode and seed the composer with its opening
    /// prompt (the user can then edit before starting).
    public func apply(preset: Ycc_V1_Preset) {
        selectedMode = preset.mode
        prompt = preset.openingPrompt
        appliedPreset = preset.name
    }

    /// The applied preset's name while its mode is still selected, else "".
    var presetForStart: String {
        presets.contains { $0.name == appliedPreset && $0.mode == selectedMode } ? appliedPreset : ""
    }

    /// Load the selected project's actionable backlog tasks for the
    /// workstream task picker. Task ids are project-local, so a selection
    /// made for another project is dropped, as is a chosen task that is no
    /// longer offered. A failure only leaves the picker empty (the task is
    /// optional), except that unauthorized still routes back to the connect
    /// screen.
    public func loadWorkstreamTasks() async {
        let project = selectedProject
        guard separateWorkstream, !project.isEmpty else { return }
        var loaded: [Ycc_V1_BacklogTaskSummary] = []
        do {
            loaded = Self.spawnableTasks(try await source.listBacklog(project: project))
        } catch YccError.unauthorized {
            unauthorized = true
            return
        } catch {
            // Optional picker: leave it empty.
        }
        guard project == selectedProject else { return }
        if workstreamTasksProject != project {
            selectedTaskID = ""
        }
        workstreamTasks = loaded
        workstreamTasksProject = project
        if !selectedTaskID.isEmpty, !workstreamTasks.contains(where: { $0.id == selectedTaskID }) {
            selectedTaskID = ""
        }
    }

    /// The tasks a workstream can usefully target: ready `todo`/`in_progress`
    /// work, highest priority first (unset priority last), then by id. Mirrors
    /// the web client's `spawnableTasks`.
    nonisolated static func spawnableTasks(_ tasks: [Ycc_V1_BacklogTaskSummary]) -> [Ycc_V1_BacklogTaskSummary] {
        tasks
            .filter { task in
                let status = task.status.lowercased()
                return task.ready && (status == "todo" || status == "in_progress")
            }
            .sorted { a, b in
                let pa = a.priority > 0 ? a.priority : 99
                let pb = b.priority > 0 ? b.priority : 99
                return pa != pb ? pa < pb : a.id < b.id
            }
    }

    /// The opening prompt for a workstream started on a task with no written
    /// prompt (the web client's `taskPrompt`).
    nonisolated static func taskPrompt(id: String, title: String) -> String {
        title.isEmpty ? "Work on backlog task \(id)" : "Work on backlog task \(id): \(title)"
    }

    /// Start the session. On success remembers the selections and returns the new
    /// session id (to `Subscribe` from seq 0). With ``separateWorkstream`` on it
    /// spawns a workstream instead and returns its session id (empty only if
    /// the daemon reported none). On failure sets ``errorMessage`` /
    /// ``unauthorized`` and returns `nil`.
    public func start() async -> String? {
        guard canStart else { return nil }
        isStarting = true
        defer { isStarting = false }
        let task = chosenWorkstreamTask
        var openingPrompt = prompt.trimmingCharacters(in: .whitespacesAndNewlines)
        if openingPrompt.isEmpty, let task {
            openingPrompt = Self.taskPrompt(id: task.id, title: task.title)
        }
        let opening = Ycc_V1_StartSessionRequest(
            project: selectedProject, mode: selectedMode, prompt: openingPrompt,
            coordinatorModel: selectedModel, coordinatorThinking: selectedThinking?.wireValue ?? "",
            images: images, subagentModels: selectedSubagentModels)
        do {
            let sessionId: String
            if separateWorkstream {
                sessionId = try await source.spawnWorkstream(
                    .init(opening: opening, preset: presetForStart, taskID: task?.id ?? "")
                ).sessionID
            } else {
                sessionId = try await source.startSession(opening)
            }
            rememberSelections()
            errorMessage = nil
            return sessionId
        } catch YccError.unauthorized {
            unauthorized = true
            return nil
        } catch let YccError.rpc(message) {
            errorMessage = message
            return nil
        } catch let YccError.notFound(message) {
            errorMessage = message
            return nil
        } catch let YccError.failedPrecondition(message) {
            errorMessage = message
            return nil
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    private func rememberSelections() {
        // The project is a sticky convenience; the mode, model and thinking deliberately
        // are NOT, so the next composer opens back on the daemon's defaults.
        defaults.lastProject = selectedProject
        // The draft went out with the session; the next composer opens empty.
        defaults.draftPrompt = nil
    }
}

private extension String {
    var nilIfEmpty: String? { isEmpty ? nil : self }
}
