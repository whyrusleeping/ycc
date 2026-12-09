import Foundation
import XCTest
import YccProto
@testable import YccKit

/// A scripted in-memory ``NewSessionSource`` for headless model tests. Records
/// the last start/resume arguments so the request round-trip is testable.
private final class MockNewSessionSource: NewSessionSource, @unchecked Sendable {
    var modes: [Ycc_V1_Mode] = []
    var defaultMode = ""
    var presets: [Ycc_V1_Preset] = []
    var projects: [Ycc_V1_ProjectInfo] = []
    var models = Ycc_V1_ListModelsResponse()
    var modesError: Error?
    var modelsError: Error?
    var startError: Error?
    var resumeError: Error?
    var startedSessionId = "s_new"

    private(set) var startArgs: Ycc_V1_StartSessionRequest?
    private(set) var resumeArgs: (project: String, sessionId: String)?

    func listModes() async throws -> Ycc_V1_ListModesResponse {
        if let modesError { throw modesError }
        var response = Ycc_V1_ListModesResponse()
        response.modes = modes
        response.defaultMode = defaultMode
        response.presets = presets
        return response
    }

    func listProjects() async throws -> [Ycc_V1_ProjectInfo] {
        projects
    }

    func listModels() async throws -> Ycc_V1_ListModelsResponse {
        if let modelsError { throw modelsError }
        return models
    }

    func startSession(_ request: Ycc_V1_StartSessionRequest) async throws -> String {
        startArgs = request
        if let startError { throw startError }
        return startedSessionId
    }

    func resumeSession(project: String, sessionId: String) async throws -> String {
        resumeArgs = (project, sessionId)
        if let resumeError { throw resumeError }
        return sessionId
    }

    var backlog: [String: [Ycc_V1_BacklogTaskSummary]] = [:]
    var backlogError: Error?
    var spawnError: Error?
    private(set) var backlogCalls: [String] = []
    private(set) var spawnArgs: Ycc_V1_SpawnWorkstreamRequest?

    func listBacklog(project: String) async throws -> [Ycc_V1_BacklogTaskSummary] {
        backlogCalls.append(project)
        if let backlogError { throw backlogError }
        return backlog[project] ?? []
    }

    func spawnWorkstream(_ request: Ycc_V1_SpawnWorkstreamRequest) async throws -> Ycc_V1_WorkstreamInfo {
        spawnArgs = request
        if let spawnError { throw spawnError }
        var info = Ycc_V1_WorkstreamInfo()
        info.id = "ws_1"
        info.project = request.project
        info.sessionID = "s_ws"
        return info
    }
}

/// An in-memory ``SessionDefaultsStore`` so recall/persist is testable.
private final class MockDefaults: SessionDefaultsStore {
    var lastProject: String?
    var draftPrompt: String?
}

@MainActor
final class NewSessionModelTests: XCTestCase {
    private func mode(_ name: String, description: String = "") -> Ycc_V1_Mode {
        var m = Ycc_V1_Mode()
        m.name = name
        m.title = name.capitalized
        m.description_p = description
        return m
    }

    private func project(_ name: String, needsOnboarding: Bool? = nil) -> Ycc_V1_ProjectInfo {
        var p = Ycc_V1_ProjectInfo()
        p.name = name
        p.path = "/tmp/\(name)"
        if let needsOnboarding {
            p.needsOnboarding = needsOnboarding
        }
        return p
    }

    private func preset(_ name: String, placement: String = "") -> Ycc_V1_Preset {
        var p = Ycc_V1_Preset()
        p.name = name
        p.title = name.capitalized
        p.mode = "pm"
        p.placement = placement
        return p
    }

    /// A `ListModels` response with the given logical models and default
    /// coordinator assignment.
    private func modelList(_ names: [String], coordinator: String) -> Ycc_V1_ListModelsResponse {
        var response = Ycc_V1_ListModelsResponse()
        response.models = names.map { name in
            var info = Ycc_V1_ModelInfo()
            info.name = name
            info.backend = "anthropic"
            info.model = "\(name)-latest"
            return info
        }
        response.coordinator = coordinator
        return response
    }

    // MARK: - Model picker

    func testLoadOffersConfiguredModelsWithoutSelectingAnOverride() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.models = modelList(["claude", "gpt"], coordinator: "claude")
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertEqual(model.models.map(\.name), ["claude", "gpt"])
        XCTAssertEqual(model.selectedModel, "")

        // Without a pick, start leaves the daemon's default in charge.
        model.prompt = "go"
        _ = await model.start()
        XCTAssertEqual(source.startArgs?.coordinatorModel, "")
        XCTAssertEqual(source.startArgs?.coordinatorThinking, "")
    }

    func testSessionAndWorkstreamSendAbsentSubsetAndEmptySubagentModels() async throws {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.projects = [project("one")]
        var listed = modelList(["z", "a", "b", "disabled"], coordinator: "a")
        listed.models[3].disabled = true
        source.models = listed
        let defaults = MockDefaults()

        for workstream in [false, true] {
            let model = NewSessionModel(source: source, defaults: defaults)
            await model.load()
            model.separateWorkstream = workstream
            XCTAssertNil(model.selectedSubagentModels, "a new draft follows the daemon")

            func assertRequest(_ names: [String]?, line: UInt = #line) async throws {
                let id = await model.start()
                XCTAssertNotNil(id, line: line)
                if workstream {
                    let req = try XCTUnwrap(source.spawnArgs, line: line)
                    XCTAssertEqual(req.hasSubagentModels, names != nil, line: line)
                    XCTAssertEqual(req.subagentModels.names, names ?? [], line: line)
                } else {
                    let req = try XCTUnwrap(source.startArgs, line: line)
                    XCTAssertEqual(req.hasSubagentModels, names != nil, line: line)
                    XCTAssertEqual(req.subagentModels.names, names ?? [], line: line)
                }
            }

            try await assertRequest(nil)
            model.setSubagentModel("b", enabled: false)
            model.setSubagentModel("disabled", enabled: true)
            try await assertRequest(["a", "z"])
            model.setSubagentModel("b", enabled: true)
            try await assertRequest(["a", "b", "z"])
            model.selectedSubagentModels = nil
            try await assertRequest(nil)
            model.selectedSubagentModels = []
            try await assertRequest([])
        }
    }

    func testRefreshingCatalogNeverBroadensExplicitSubagentSelection() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.models = modelList(["fast", "deep"], coordinator: "fast")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.setSubagentModel("deep", enabled: false)
        source.modelsError = YccError.rpc(message: "offline")
        await model.load()
        XCTAssertEqual(model.selectedSubagentModels, ["fast"])
        source.modelsError = nil
        source.models.models[0].disabled = true
        await model.load()
        XCTAssertEqual(model.selectedSubagentModels, [])
    }

    func testSubagentDisabledModelIsOffByDefaultButSelectable() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.models = modelList(["fast", "deep"], coordinator: "fast")
        source.models.models[1].subagentDisabled = true
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        XCTAssertNil(model.selectedSubagentModels)
        XCTAssertTrue(model.allowsSubagentModel("fast"))
        XCTAssertFalse(model.allowsSubagentModel("deep"))
        // Opting a flagged model in starts from the default set, not every model.
        model.setSubagentModel("deep", enabled: true)
        XCTAssertEqual(model.selectedSubagentModels, ["fast", "deep"])
    }

    // MARK: - Thinking picker

    func testThinkingChoicesFollowTheCoordinatorModel() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        var listed = modelList(["claude", "gpt", "local"], coordinator: "claude")
        listed.models[1].thinkingLevels = ["low", "medium", "high", "xhigh"]
        listed.models[2].thinkingLevels = ["off", "high"]
        listed.coordinatorThinking = "high"
        source.models = listed
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()

        XCTAssertTrue(model.showsThinkingPicker)
        XCTAssertEqual(model.thinkingChoices, ThinkingLevel.allCases)
        XCTAssertEqual(model.modelDefaultThinking, .high)
        XCTAssertEqual(model.selectedThinkingTitle, "High")
        XCTAssertEqual(model.selectedAgentTitle, "claude · High")

        model.selectedThinking = .off
        model.selectedModel = "gpt"
        XCTAssertEqual(model.thinkingChoices, [.low, .medium, .high, .xhigh])
        XCTAssertEqual(model.selectedThinking, .low, "off becomes the lowest supported level")
        XCTAssertNil(model.modelDefaultThinking, "another model's saved level is unknown")
        XCTAssertEqual(model.selectedAgentTitle, "gpt · Low")
        model.selectedThinking = nil
        XCTAssertEqual(model.selectedAgentTitle, "gpt", "an unknown saved level is left out")

        model.selectedThinking = .max
        model.selectedModel = "local"
        XCTAssertEqual(model.selectedThinking, .high)

        model.prompt = "go"
        _ = await model.start()
        XCTAssertEqual(source.startArgs?.coordinatorModel, "local")
        XCTAssertEqual(source.startArgs?.coordinatorThinking, "high")
    }

    func testThinkingPickerHiddenWithoutModels() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.modelsError = YccError.rpc(message: "boom")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        XCTAssertFalse(model.showsThinkingPicker)
    }

    func testDisabledDefaultRequiresEnabledOverride() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        var listed = modelList(["claude", "gpt"], coordinator: "claude")
        listed.models[0].disabled = true
        source.models = listed
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertEqual(model.models.map(\.name), ["gpt"])
        XCTAssertTrue(model.defaultModelDisabled)
        XCTAssertTrue(model.showsModelPicker)
        XCTAssertEqual(model.selectedModelTitle, "Choose model")
        XCTAssertFalse(model.canStart)
        model.selectedModel = "gpt"
        XCTAssertTrue(model.canStart)
    }

    func testStartSendsSelectedModelAsOverride() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.models = modelList(["claude", "gpt"], coordinator: "claude")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.selectedModel = "gpt"
        model.prompt = "go"

        _ = await model.start()

        XCTAssertEqual(source.startArgs?.coordinatorModel, "gpt")
    }

    func testModelChoiceIsNotRemembered() async {
        // The pick is a per-session override, so the next composer opens back on
        // the daemon's default (unlike mode/project, which are sticky).
        let defaults = MockDefaults()
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.models = modelList(["claude", "gpt"], coordinator: "claude")
        let first = NewSessionModel(source: source, defaults: defaults)
        await first.load()
        first.selectedModel = "gpt"
        first.prompt = "go"
        _ = await first.start()

        let second = NewSessionModel(source: source, defaults: defaults)
        await second.load()
        XCTAssertEqual(second.selectedModel, "")
    }

    func testLoadDropsOverrideForRemovedModel() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.models = modelList(["claude", "gpt"], coordinator: "claude")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.selectedModel = "gpt"

        source.models = modelList(["claude", "glm"], coordinator: "claude")
        await model.load()

        XCTAssertEqual(model.selectedModel, "")
    }

    func testListModelsFailureStillAllowsStarting() async {
        // The picker is a convenience: a ListModels failure hides the chip but
        // must not block the composer.
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.modelsError = YccError.rpc(message: "boom")
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertTrue(model.models.isEmpty)
        XCTAssertFalse(model.showsModelPicker)
        XCTAssertNil(model.errorMessage)
        XCTAssertTrue(model.canStart)      // work mode, empty prompt is fine
    }

    // MARK: - Loading + defaults

    func testLoadPopulatesAndDefaultsToFirstMode() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work", description: "Do work"), mode("pm")]
        source.projects = [project("one"), project("two")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertEqual(model.modes.count, 2)
        XCTAssertEqual(model.selectedMode, "work")
        XCTAssertEqual(model.selectedModeDescription, "Do work")
        XCTAssertTrue(model.showsProjectPicker)
        XCTAssertNil(model.errorMessage)
    }

    func testLoadStartsInTheDaemonsDefaultMode() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat"), mode("work"), mode("pm")]
        source.defaultMode = "work"
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertEqual(model.defaultMode, "work")
        XCTAssertEqual(model.selectedMode, "work")
        XCTAssertTrue(model.isDefaultMode)
        model.selectedMode = "pm"
        XCTAssertFalse(model.isDefaultMode)
    }

    /// The only new-session suggestion is the onboarding-placed preset, for a
    /// project that needs onboarding; other placements live elsewhere and the
    /// preset's name plays no part.
    func testOnboardingSuggestionTracksSelectedProjectStatus() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat"), mode("pm")]
        source.defaultMode = "chat"
        source.presets = [
            preset("spec-doctor", placement: PresetPlacement.project),
            preset("first-steps", placement: PresetPlacement.onboarding),
            preset("backlog-groom", placement: PresetPlacement.backlog),
            preset("unplaced"),
        ]
        source.projects = [
            project("new", needsOnboarding: true),
            project("established", needsOnboarding: false),
        ]
        let model = NewSessionModel(
            source: source, defaults: MockDefaults(), initialProject: "established")

        await model.load()

        XCTAssertEqual(model.suggestedPresets.map(\.name), [])
        model.selectedProject = "new"
        XCTAssertEqual(model.suggestedPresets.map(\.name), ["first-steps"])

        // Applying it switches to its mode, which brings the mode chip back.
        model.apply(preset: model.suggestedPresets[0])
        XCTAssertEqual(model.selectedMode, "pm")
        XCTAssertFalse(model.isDefaultMode)
    }

    func testOnboardingSuggestionIsHiddenWithoutASelectedProject() async {
        let source = MockNewSessionSource()
        source.modes = [mode("pm")]
        source.presets = [preset("onboard", placement: PresetPlacement.onboarding)]
        source.projects = [
            project("one", needsOnboarding: true),
            project("two", needsOnboarding: true),
        ]
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertEqual(model.selectedProject, "")
        XCTAssertEqual(model.suggestedPresets.map(\.name), [])
    }

    func testOnboardingSuggestionRemainsWhenOlderDaemonOmitsStatus() async {
        let source = MockNewSessionSource()
        source.modes = [mode("pm")]
        source.presets = [preset("onboard", placement: PresetPlacement.onboarding)]
        source.projects = [project("legacy")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertEqual(model.suggestedPresets.map(\.name), ["onboard"])
    }

    func testLoadRecallsRememberedProject() async {
        let defaults = MockDefaults()
        defaults.lastProject = "two"
        let source = MockNewSessionSource()
        source.modes = [mode("chat"), mode("pm")]
        source.defaultMode = "chat"
        source.projects = [project("one"), project("two")]
        let model = NewSessionModel(source: source, defaults: defaults)

        // Recalled before load, from the defaults store.
        XCTAssertEqual(model.selectedProject, "two")

        await model.load()

        // Still honoured after load because it exists; the mode is the default.
        XCTAssertEqual(model.selectedProject, "two")
        XCTAssertEqual(model.selectedMode, "chat")
    }

    func testLoadDropsStaleRememberedProject() async {
        let defaults = MockDefaults()
        defaults.lastProject = "gone"
        let source = MockNewSessionSource()
        source.modes = [mode("work"), mode("pm")]
        source.projects = [project("one")]
        let model = NewSessionModel(source: source, defaults: defaults)

        await model.load()

        XCTAssertEqual(model.selectedMode, "work")   // no daemon default: first
        XCTAssertEqual(model.selectedProject, "one")  // sole project auto-selected
    }

    func testInitialProjectOverridesRememberedProject() async {
        // The landing screen's current filter must win over the remembered
        // last-used project, so a new session starts where the user is looking.
        let defaults = MockDefaults()
        defaults.lastProject = "two"
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.projects = [project("one"), project("two")]
        let model = NewSessionModel(
            source: source, defaults: defaults, initialProject: "one")

        XCTAssertEqual(model.selectedProject, "one")
        await model.load()
        XCTAssertEqual(model.selectedProject, "one")

        _ = await model.start()
        XCTAssertEqual(source.startArgs?.project, "one")
    }

    // MARK: - Validation

    func testCanStartRequiresModeAndPrompt() async {
        let source = MockNewSessionSource()
        source.modes = [mode("pm")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()

        XCTAssertFalse(model.canStart)          // empty prompt
        model.prompt = "   "
        XCTAssertFalse(model.canStart)          // whitespace-only prompt
        model.prompt = "do the thing"
        XCTAssertTrue(model.canStart)
        model.selectedMode = ""
        XCTAssertFalse(model.canStart)          // no mode
    }

    func testWorkModeAllowsEmptyPrompt() async {
        // Mirrors the TUI: plain "work" starts without a prompt (the agent picks
        // the next ready backlog task); other modes still require one.
        let source = MockNewSessionSource()
        source.modes = [mode("work"), mode("pm")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()

        model.selectedMode = "work"
        XCTAssertTrue(model.promptIsOptional)
        XCTAssertTrue(model.canStart)
        _ = await model.start()
        XCTAssertEqual(source.startArgs?.mode, "work")
        XCTAssertEqual(source.startArgs?.prompt, "")

        model.selectedMode = "pm"
        XCTAssertFalse(model.promptIsOptional)
        XCTAssertFalse(model.canStart)
    }

    // MARK: - Start

    func testStartSendsTrimmedRequestAndRemembersProjectNotMode() async {
        let defaults = MockDefaults()
        let source = MockNewSessionSource()
        source.modes = [mode("work"), mode("pm")]
        source.defaultMode = "work"
        source.projects = [project("one")]
        source.startedSessionId = "s_123"
        let model = NewSessionModel(source: source, defaults: defaults)
        await model.load()
        model.selectedMode = "pm"
        model.selectedProject = "one"
        model.prompt = "  build a thing  "

        let id = await model.start()

        XCTAssertEqual(id, "s_123")
        XCTAssertEqual(source.startArgs?.project, "one")
        XCTAssertEqual(source.startArgs?.mode, "pm")
        XCTAssertEqual(source.startArgs?.prompt, "build a thing")
        // The project is remembered for next time; the mode is not.
        XCTAssertEqual(defaults.lastProject, "one")
        let next = NewSessionModel(source: source, defaults: defaults)
        await next.load()
        XCTAssertEqual(next.selectedMode, "work")
        XCTAssertEqual(next.selectedProject, "one")
    }

    func testUnsentPromptSurvivesComposerUntilStarted() async {
        let defaults = MockDefaults()
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one")]
        source.startedSessionId = "s_1"
        let first = NewSessionModel(source: source, defaults: defaults)
        first.prompt = "half-typed idea"

        // A composer closed (or an app ended) mid-draft reopens with it.
        let reopened = NewSessionModel(source: source, defaults: defaults)
        XCTAssertEqual(reopened.prompt, "half-typed idea")

        // Clearing the field forgets it.
        reopened.prompt = ""
        XCTAssertNil(defaults.draftPrompt)

        // Starting the session consumes it.
        reopened.prompt = "go"
        await reopened.load()
        let id = await reopened.start()
        XCTAssertEqual(id, "s_1")
        XCTAssertNil(defaults.draftPrompt)
        XCTAssertEqual(NewSessionModel(source: source, defaults: defaults).prompt, "")
    }

    func testFailedStartKeepsDraft() async {
        let defaults = MockDefaults()
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.startError = YccError.rpc(message: "boom")
        let model = NewSessionModel(source: source, defaults: defaults)
        await model.load()
        model.prompt = "keep me"

        let id = await model.start()
        XCTAssertNil(id)
        XCTAssertEqual(defaults.draftPrompt, "keep me")
    }

    func testStartWithoutValidStateReturnsNil() async {
        let source = MockNewSessionSource()
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        // No mode, no prompt.
        let id = await model.start()
        XCTAssertNil(id)
        XCTAssertNil(source.startArgs)   // never called
    }

    // MARK: - Opening-prompt pictures (task 0257)

    /// Pictures ride along with `StartSession`, so the agent sees the screenshot
    /// on its FIRST turn instead of a turn later via SendInput.
    func testStartSendsAttachedPictures() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.prompt = "what is this?"
        model.images = [MessageImage(
            data: Data([0x89, 0x50, 0x4E, 0x47]), mediaType: "image/png", filename: "shot.png")]

        _ = await model.start()

        XCTAssertEqual(source.startArgs?.images.count, 1)
        XCTAssertEqual(source.startArgs?.images.first?.mediaType, "image/png")
        XCTAssertEqual(source.startArgs?.images.first?.filename, "shot.png")
    }

    /// A picture is itself a prompt: an attachment alone unlocks the send button
    /// even in a mode that normally demands text.
    func testPictureAloneEnablesStart() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        XCTAssertFalse(model.canStart)          // no text, no picture

        model.images = [MessageImage(data: Data([0xFF]), mediaType: "image/jpeg")]
        XCTAssertTrue(model.canStart)
    }

    func testStartSurfacesRpcError() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.startError = YccError.rpc(message: "unknown project")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.prompt = "go"

        let id = await model.start()

        XCTAssertNil(id)
        XCTAssertEqual(model.errorMessage, "unknown project")
        XCTAssertFalse(model.unauthorized)
    }

    func testStartSurfacesUnauthorized() async {
        let source = MockNewSessionSource()
        source.modes = [mode("work")]
        source.startError = YccError.unauthorized
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.prompt = "go"

        let id = await model.start()

        XCTAssertNil(id)
        XCTAssertTrue(model.unauthorized)
    }

    func testLoadSurfacesUnauthorized() async {
        let source = MockNewSessionSource()
        source.modesError = YccError.unauthorized
        let model = NewSessionModel(source: source, defaults: MockDefaults())

        await model.load()

        XCTAssertTrue(model.unauthorized)
    }

    // MARK: - Separate workstream (task 0519)

    private func task(_ id: String, _ title: String, status: String = "todo", priority: Int32 = 3, ready: Bool = true) -> Ycc_V1_BacklogTaskSummary {
        var t = Ycc_V1_BacklogTaskSummary()
        t.id = id
        t.title = title
        t.status = status
        t.priority = priority
        t.ready = ready
        return t
    }

    /// With the toggle on, the start goes through SpawnWorkstream carrying the
    /// same mode / model / preset / pictures, and returns its session id.
    func testWorkstreamStartSpawnsWithTheSameChoices() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat"), mode("pm")]
        var plan = preset("plan")
        plan.openingPrompt = "Plan the next step"
        source.presets = [plan]
        source.projects = [project("one"), project("two")]
        source.models = modelList(["fast", "smart"], coordinator: "fast")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.selectedProject = "two"
        model.apply(preset: plan)
        model.selectedModel = "smart"
        model.selectedThinking = .xhigh
        model.images = [MessageImage(data: Data([0xFF]), mediaType: "image/jpeg")]
        model.separateWorkstream = true

        let id = await model.start()

        XCTAssertEqual(id, "s_ws")
        XCTAssertNil(source.startArgs)
        XCTAssertEqual(source.spawnArgs?.project, "two")
        XCTAssertEqual(source.spawnArgs?.mode, "pm")
        XCTAssertEqual(source.spawnArgs?.prompt, "Plan the next step")
        XCTAssertEqual(source.spawnArgs?.coordinatorModel, "smart")
        XCTAssertEqual(source.spawnArgs?.coordinatorThinking, "xhigh")
        XCTAssertEqual(source.spawnArgs?.preset, "plan")
        XCTAssertEqual(source.spawnArgs?.taskID, "")
        XCTAssertEqual(source.spawnArgs?.images.count, 1)
    }

    /// With the toggle off nothing changes: StartSession, never SpawnWorkstream,
    /// and no backlog fetch.
    func testToggleOffStartsAnOrdinarySession() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.prompt = "hello"
        model.selectedTaskID = "0001"
        await model.loadWorkstreamTasks()

        let id = await model.start()

        XCTAssertEqual(id, "s_new")
        XCTAssertNil(source.spawnArgs)
        XCTAssertEqual(source.startArgs?.prompt, "hello")
        XCTAssertTrue(source.backlogCalls.isEmpty)
    }

    /// Switching to a mode the preset doesn't belong to drops the preset.
    func testWorkstreamDropsPresetAfterModeChange() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat"), mode("pm")]
        source.presets = [preset("plan")]
        source.projects = [project("one")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.apply(preset: preset("plan"))
        model.selectedMode = "chat"
        model.prompt = "just chat"
        model.separateWorkstream = true

        _ = await model.start()

        XCTAssertEqual(source.spawnArgs?.preset, "")
        XCTAssertEqual(source.spawnArgs?.mode, "chat")
    }

    /// The task picker offers the selected project's actionable tasks by
    /// priority; a chosen task stands in for an unwritten prompt.
    func testWorkstreamTaskSuppliesThePrompt() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one")]
        source.backlog["one"] = [
            task("0003", "Later", priority: 4),
            task("0002", "Blocked", ready: false),
            task("0004", "Finished", status: "done"),
            task("0001", "First", priority: 1),
            task("0005", "Proposal", status: "proposed"),
        ]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.separateWorkstream = true
        XCTAssertFalse(model.canStart)   // chat needs a prompt or a task

        await model.loadWorkstreamTasks()
        XCTAssertEqual(source.backlogCalls, ["one"])
        XCTAssertEqual(model.workstreamTaskChoices.map(\.id), ["0001", "0003"])

        model.selectedTaskID = "0003"
        XCTAssertTrue(model.canStart)
        let id = await model.start()

        XCTAssertEqual(id, "s_ws")
        XCTAssertEqual(source.spawnArgs?.taskID, "0003")
        XCTAssertEqual(source.spawnArgs?.prompt, "Work on backlog task 0003: Later")
    }

    /// A written prompt wins over the task's default prompt.
    func testWorkstreamWrittenPromptIsKeptWithATask() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one")]
        source.backlog["one"] = [task("0001", "First")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.separateWorkstream = true
        await model.loadWorkstreamTasks()
        model.selectedTaskID = "0001"
        model.prompt = "  focus on the tests  "

        _ = await model.start()

        XCTAssertEqual(source.spawnArgs?.taskID, "0001")
        XCTAssertEqual(source.spawnArgs?.prompt, "focus on the tests")
    }

    /// A workstream needs a project to branch from.
    func testWorkstreamRequiresAProject() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one"), project("two")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.prompt = "go"
        XCTAssertTrue(model.canStart)    // an ordinary session may leave it to the daemon

        model.separateWorkstream = true
        XCTAssertFalse(model.canStart)
        model.selectedProject = "one"
        XCTAssertTrue(model.canStart)
    }

    /// A task chosen for one project neither counts nor travels once the
    /// project changes, and a reload for the new project clears it, even when
    /// that project has a task with the same (project-local) id.
    func testWorkstreamTaskDoesNotFollowAProjectChange() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one"), project("two")]
        source.backlog["one"] = [task("0001", "First")]
        source.backlog["two"] = [task("0001", "Unrelated"), task("0009", "Other")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.selectedProject = "one"
        model.separateWorkstream = true
        await model.loadWorkstreamTasks()
        model.selectedTaskID = "0001"
        XCTAssertTrue(model.canStart)

        model.selectedProject = "two"
        XCTAssertNil(model.chosenWorkstreamTask)
        XCTAssertFalse(model.canStart)
        await model.loadWorkstreamTasks()
        XCTAssertEqual(model.selectedTaskID, "")
        XCTAssertNil(model.chosenWorkstreamTask)
        XCTAssertEqual(model.workstreamTaskChoices.map(\.id), ["0001", "0009"])

        model.prompt = "go"
        _ = await model.start()
        XCTAssertEqual(source.spawnArgs?.project, "two")
        XCTAssertEqual(source.spawnArgs?.taskID, "")
        XCTAssertEqual(source.spawnArgs?.prompt, "go")
    }

    /// Returning to the project a task was chosen in before the other
    /// project's tasks load keeps the choice.
    func testWorkstreamTaskSurvivesAnAbandonedProjectSwitch() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one"), project("two")]
        source.backlog["one"] = [task("0001", "First")]
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.selectedProject = "one"
        model.separateWorkstream = true
        await model.loadWorkstreamTasks()
        model.selectedTaskID = "0001"

        model.selectedProject = "two"
        model.selectedProject = "one"
        await model.loadWorkstreamTasks()

        XCTAssertEqual(model.chosenWorkstreamTask?.title, "First")
    }

    /// The task list is optional: a backlog failure leaves the picker empty
    /// and still allows a prompted start.
    func testWorkstreamBacklogFailureIsTolerated() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one")]
        source.backlogError = YccError.rpc(message: "no backlog")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.separateWorkstream = true
        model.prompt = "go"

        await model.loadWorkstreamTasks()

        XCTAssertTrue(model.workstreamTaskChoices.isEmpty)
        XCTAssertNil(model.errorMessage)
        XCTAssertTrue(model.canStart)
    }

    func testWorkstreamSpawnErrorIsSurfaced() async {
        let source = MockNewSessionSource()
        source.modes = [mode("chat")]
        source.projects = [project("one")]
        source.spawnError = YccError.failedPrecondition(message: "project one already has 4 active workstreams")
        let model = NewSessionModel(source: source, defaults: MockDefaults())
        await model.load()
        model.separateWorkstream = true
        model.prompt = "go"

        let id = await model.start()

        XCTAssertNil(id)
        XCTAssertEqual(model.errorMessage, "project one already has 4 active workstreams")
    }
}

// MARK: - Contextual preset actions (task 0522)

private final class MockPresetSource: PresetActionSource, @unchecked Sendable {
    var presets: [Ycc_V1_Preset] = []
    var startError: Error?
    private(set) var started: (project: String, preset: String, mode: String)?

    func listModes() async throws -> Ycc_V1_ListModesResponse {
        var response = Ycc_V1_ListModesResponse()
        response.presets = presets
        return response
    }

    func startPresetSession(project: String, preset: String, mode: String) async throws -> String {
        started = (project, preset, mode)
        if let startError { throw startError }
        return "s_preset"
    }
}

@MainActor
final class PresetActionsModelTests: XCTestCase {
    private func preset(_ name: String, _ placement: String, title: String = "") -> Ycc_V1_Preset {
        var p = Ycc_V1_Preset()
        p.name = name
        p.title = title
        p.mode = "pm"
        p.placement = placement
        return p
    }

    func testPlacesPresetsByPlacementInTheRequestedOrder() async {
        let source = MockPresetSource()
        source.presets = [
            preset("onboard", PresetPlacement.onboarding),
            preset("spec-doctor", PresetPlacement.project),
            preset("memory-groom", PresetPlacement.memory),
            preset("backlog-groom", PresetPlacement.backlog),
        ]
        let model = PresetActionsModel(source: source)

        await model.load()

        XCTAssertEqual(
            model.presets(at: [PresetPlacement.onboarding, PresetPlacement.project]).map(\.name),
            ["onboard", "spec-doctor"])
        XCTAssertEqual(
            model.presets(at: [PresetPlacement.backlog, PresetPlacement.onboarding]).map(\.name),
            ["backlog-groom", "onboard"])
    }

    func testOnboardingActionReadsReOnboardForAnOnboardedProject() {
        let onboard = preset("onboard", PresetPlacement.onboarding, title: "Onboard this project")
        let docs = preset("spec-doctor", PresetPlacement.project, title: "Check docs against code")
        XCTAssertEqual(PresetPlacement.actionLabel(onboard, needsOnboarding: true), "Onboard this project")
        XCTAssertEqual(PresetPlacement.actionLabel(onboard, needsOnboarding: nil), "Onboard this project")
        XCTAssertEqual(PresetPlacement.actionLabel(onboard, needsOnboarding: false), "Re-onboard")
        XCTAssertEqual(PresetPlacement.actionLabel(docs, needsOnboarding: false), "Check docs against code")
        XCTAssertEqual(PresetPlacement.actionLabel(preset("bare", PresetPlacement.project), needsOnboarding: nil), "bare")
    }

    func testStartSendsPresetAndModeAndSurfacesFailure() async {
        let source = MockPresetSource()
        let docs = preset("spec-doctor", PresetPlacement.project, title: "Check docs against code")
        let model = PresetActionsModel(source: source)

        let id = await model.start(docs, project: "one")
        XCTAssertEqual(id, "s_preset")
        XCTAssertEqual(source.started?.project, "one")
        XCTAssertEqual(source.started?.preset, "spec-doctor")
        XCTAssertEqual(source.started?.mode, "pm")

        source.startError = YccError.rpc(message: "boom")
        let failed = await model.start(docs, project: "one")
        XCTAssertNil(failed)
        XCTAssertEqual(model.errorMessage, "Couldn’t start Check docs against code: boom")
        XCTAssertFalse(model.isStarting)

        source.startError = YccError.unauthorized
        _ = await model.start(docs, project: "one")
        XCTAssertTrue(model.unauthorized)
    }
}
