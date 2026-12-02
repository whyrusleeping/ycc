import Foundation
import XCTest
import YccProto
@testable import YccKit

/// A scripted in-memory ``BacklogSource`` for headless model tests. Records the
/// last create args so the request round-trip is testable, and can flip its
/// task list to simulate a post-create refresh.
private final class MockBacklogSource: BacklogSource, @unchecked Sendable {
    var tasks: [Ycc_V1_BacklogTaskSummary] = []
    var projects: [Ycc_V1_ProjectInfo] = []
    var listError: Error?
    var createError: Error?
    var updateError: Error?
    /// When set, replaces `tasks` on the next successful create (simulates the
    /// new row appearing after the create's implicit refresh).
    var tasksAfterCreate: [Ycc_V1_BacklogTaskSummary]?

    private(set) var createArgs: (project: String, title: String, body: String, priority: Int)?
    private(set) var updateArgs: (project: String, id: String, status: String)?
    private(set) var listCount = 0

    func listBacklog(project: String) async throws -> [Ycc_V1_BacklogTaskSummary] {
        listCount += 1
        if let listError { throw listError }
        return tasks
    }

    func listProjects() async throws -> [Ycc_V1_ProjectInfo] {
        projects
    }

    func createTask(
        project: String, title: String, body: String, priority: Int
    ) async throws -> Ycc_V1_TaskDetail {
        createArgs = (project, title, body, priority)
        if let createError { throw createError }
        if let after = tasksAfterCreate { tasks = after }
        var detail = Ycc_V1_TaskDetail()
        detail.id = "0099"
        detail.title = title
        detail.status = "todo"
        return detail
    }

    func updateTaskStatus(
        project: String, id: String, status: String
    ) async throws -> Ycc_V1_TaskDetail {
        updateArgs = (project, id, status)
        if let updateError { throw updateError }
        // Reflect the change in the list, as the daemon would on the next load.
        if let index = tasks.firstIndex(where: { $0.id == id }) {
            tasks[index].status = status
        }
        var detail = Ycc_V1_TaskDetail()
        detail.id = id
        detail.title = "Task \(id)"
        detail.status = status
        detail.priority = 3
        return detail
    }
}

private func summary(
    _ id: String, status: String, priority: Int32 = 3,
    ready: Bool = true, blockedBy: [String] = []
) -> Ycc_V1_BacklogTaskSummary {
    var s = Ycc_V1_BacklogTaskSummary()
    s.id = id
    s.title = "Task \(id)"
    s.status = status
    s.priority = priority
    s.ready = ready
    s.blockedBy = blockedBy
    return s
}

@MainActor
final class BacklogModelTests: XCTestCase {
    // MARK: - Board lanes

    func testBoardKeepsEmptyLanes() {
        // A board with lanes that vanish when empty is not a board — and an
        // empty lane is exactly the column you want to move a card into.
        let lanes = BacklogModel.board(from: [summary("0001", status: "in_progress")])
        XCTAssertEqual(lanes.count, 6)
        XCTAssertEqual(lanes.first(where: { $0.status == .inProgress })?.tasks.count, 1)
        XCTAssertEqual(lanes.first(where: { $0.status == .todo })?.tasks.count, 0)
    }

    func testBoardAppendsAnUnknownLaneOnlyWhenUsed() {
        XCTAssertNil(
            BacklogModel.board(from: [summary("0001", status: "todo")])
                .first(where: { $0.status == .unknown }))
        let withStray = BacklogModel.board(from: [summary("0002", status: "weird")])
        XCTAssertEqual(withStray.last?.status, .unknown)
        XCTAssertEqual(withStray.last?.tasks.map(\.id), ["0002"])
    }

    func testBoardGroupsTasksIntoTheirLane() {
        let lanes = BacklogModel.board(from: [
            summary("0001", status: "todo"),
            summary("0002", status: "todo"),
            summary("0003", status: "done"),
        ])
        XCTAssertEqual(lanes.first(where: { $0.status == .todo })?.tasks.map(\.id), ["0002", "0001"])
        XCTAssertEqual(lanes.first(where: { $0.status == .done })?.tasks.map(\.id), ["0003"])
    }

    func testDeferredTodoTrailsItsLaneSoonestFirst() {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        func deferred(_ id: String, hours: Double, status: String = "todo", blockedBy: [String] = []) -> Ycc_V1_BacklogTaskSummary {
            var s = summary(id, status: status, ready: false, blockedBy: blockedBy)
            s.notBeforeUnix = Int64(now.timeIntervalSince1970 + hours * 3600)
            return s
        }
        let tasks = [
            summary("0001", status: "todo"),
            deferred("0002", hours: 30),
            deferred("0003", hours: 3),
            summary("0004", status: "todo", ready: false, blockedBy: ["0099"]),
            deferred("0005", hours: 3, blockedBy: ["0099"]),
            deferred("0006", hours: -1),
            deferred("0007", hours: 3, status: "in_progress"),
        ]
        let todo = BacklogModel.board(from: tasks, now: now).first { $0.status == .todo }
        // Newest first, then deferral-only work soonest first; dependency-blocked
        // and elapsed deferrals keep their place.
        XCTAssertEqual(todo?.tasks.map(\.id), ["0006", "0005", "0004", "0001", "0003", "0002"])
        XCTAssertEqual(todo?.deferredFrom, 4)
        XCTAssertEqual(BacklogModel.sections(from: tasks, now: now).first { $0.status == .todo }?.deferredFrom, 4)
        XCTAssertNil(BacklogModel.board(from: tasks, now: now).first { $0.status == .inProgress }?.deferredFrom)
        XCTAssertNotNil(BacklogModel.deferredUntil(tasks[6], now: now))
        XCTAssertNil(BacklogModel.deferredUntil(tasks[5], now: now))
        var proposed = deferred("0008", hours: 3)
        proposed.status = "proposed"
        XCTAssertNil(BacklogModel.deferredUntil(proposed, now: now))
        XCTAssertEqual(BacklogModel.deferredLabel(until: now.addingTimeInterval(40 * 60), now: now), "Deferred · in 40m")
        XCTAssertEqual(BacklogModel.deferredLabel(until: now.addingTimeInterval(3 * 3600), now: now), "Deferred · in 3h")
        XCTAssertEqual(BacklogModel.deferredLabel(until: now.addingTimeInterval(72 * 3600), now: now), "Deferred · in 3d")
        XCTAssertEqual(BacklogModel.deferredLabel(until: now.addingTimeInterval(47.8 * 3600), now: now), "Deferred · in 2d")
    }

    // MARK: - Sectioning

    func testSectionsOrderedActiveFirstDoneLast() {
        let tasks = [
            summary("0001", status: "done"),
            summary("0002", status: "proposed"),
            summary("0003", status: "todo"),
            summary("0004", status: "in_progress"),
            summary("0005", status: "blocked"),
            summary("0006", status: "in_review"),
        ]
        let sections = BacklogModel.sections(from: tasks)
        XCTAssertEqual(
            sections.map(\.status),
            [.inProgress, .inReview, .todo, .blocked, .proposed, .done])
    }

    func testSectionsGroupTasksAndSkipEmptyStatuses() {
        let tasks = [
            summary("0001", status: "todo"),
            summary("0002", status: "todo"),
            summary("0003", status: "in_progress"),
        ]
        let sections = BacklogModel.sections(from: tasks)
        XCTAssertEqual(sections.count, 2)
        XCTAssertEqual(sections.first?.status, .inProgress)
        XCTAssertEqual(sections.last?.status, .todo)
        XCTAssertEqual(sections.last?.tasks.map(\.id), ["0002", "0001"])
    }

    func testPrioritySortPutsUnsetLastAndBreaksTiesNewestFirst() {
        let tasks = [
            summary("0002", status: "todo", priority: 0),
            summary("0004", status: "todo", priority: 2),
            summary("0001", status: "todo", priority: 1),
            summary("0005", status: "todo", priority: 2),
            summary("0003", status: "todo", priority: 0),
        ]
        XCTAssertEqual(
            BacklogModel.sorted(tasks, by: .priority).map(\.id),
            ["0001", "0005", "0004", "0003", "0002"])
    }

    func testOddIDsSortDeterministicallyWithoutCrashing() {
        let tasks = [
            summary("alpha", status: "todo"),
            summary("2", status: "todo"),
            summary("0010", status: "todo"),
            summary("beta", status: "todo"),
            summary("10", status: "todo"),
        ]
        XCTAssertEqual(
            BacklogModel.sorted(tasks, by: .oldestFirst).map(\.id),
            ["2", "0010", "10", "alpha", "beta"])
        XCTAssertEqual(
            BacklogModel.sorted(tasks, by: .newestFirst).map(\.id),
            ["beta", "alpha", "10", "0010", "2"])
    }

    func testMixedWidthAndNonNumericIDsHaveATotalOrder() {
        let tasks = [
            summary("1a", status: "todo"),
            summary("10", status: "todo"),
            summary("9", status: "todo"),
        ]
        XCTAssertEqual(
            BacklogModel.sorted(tasks, by: .oldestFirst).map(\.id),
            ["9", "10", "1a"])
        XCTAssertEqual(
            BacklogModel.sorted(tasks, by: .newestFirst).map(\.id),
            ["1a", "10", "9"])
    }

    func testUnknownStatusKeptVisible() {
        let sections = BacklogModel.sections(from: [summary("0001", status: "weird")])
        XCTAssertEqual(sections.first?.status, .unknown)
    }

    // MARK: - Ready / blocked annotation

    func testBlockedAnnotationOnlyAppearsForUnreadyActiveTasks() {
        XCTAssertNotNil(BacklogModel.blockedAnnotation(for:
            summary("0005", status: "todo", ready: false, blockedBy: ["0173"])))
        XCTAssertNil(BacklogModel.blockedAnnotation(for:
            summary("0005", status: "todo", ready: true)))
        XCTAssertNil(BacklogModel.blockedAnnotation(for:
            summary("0005", status: "done", ready: false, blockedBy: ["0173"])))
    }

    // MARK: - Refresh

    func testRefreshLoadsTasksAndProjects() async {
        let source = MockBacklogSource()
        source.tasks = [summary("0001", status: "todo")]
        source.projects = [ {
            var p = Ycc_V1_ProjectInfo(); p.name = "a"; return p
        }(), {
            var p = Ycc_V1_ProjectInfo(); p.name = "b"; return p
        }() ]
        let model = BacklogModel(source: source)

        await model.refresh()

        XCTAssertEqual(model.tasks.count, 1)
        XCTAssertTrue(model.showsProjectFilter)
        XCTAssertNil(model.errorMessage)
    }

    func testRefreshSurfacesRpcError() async {
        let source = MockBacklogSource()
        source.listError = YccError.rpc(message: "boom")
        let model = BacklogModel(source: source)
        await model.refresh()
        XCTAssertEqual(model.errorMessage, "boom")
        XCTAssertFalse(model.unauthorized)
    }

    func testRefreshSurfacesUnauthorized() async {
        let source = MockBacklogSource()
        source.listError = YccError.unauthorized
        let model = BacklogModel(source: source)
        await model.refresh()
        XCTAssertTrue(model.unauthorized)
    }

    // MARK: - Quick capture

    func testCreateRejectsBlankTitleWithoutRoundTrip() async {
        let source = MockBacklogSource()
        let model = BacklogModel(source: source)
        let ok = await model.create(title: "   ", body: "x")
        XCTAssertFalse(ok)
        XCTAssertNil(source.createArgs)
    }

    func testCreateSendsTrimmedArgsAndRefreshes() async {
        let source = MockBacklogSource()
        source.tasksAfterCreate = [summary("0099", status: "todo")]
        let model = BacklogModel(source: source, selectedProject: "proj")

        let ok = await model.create(title: "  new idea  ", body: "  details  ", priority: 1)

        XCTAssertTrue(ok)
        XCTAssertEqual(source.createArgs?.project, "proj")
        XCTAssertEqual(source.createArgs?.title, "new idea")
        XCTAssertEqual(source.createArgs?.body, "details")
        XCTAssertEqual(source.createArgs?.priority, 1)
        // Refreshed after create: the new row is present.
        XCTAssertEqual(model.tasks.map(\.id), ["0099"])
        XCTAssertNil(model.createError)
    }

    func testCreateRejectsInvalidPriorityWithoutRoundTrip() async {
        let source = MockBacklogSource()
        let model = BacklogModel(source: source)

        let ok = await model.create(title: "idea", body: "", priority: 6)
        XCTAssertFalse(ok)
        XCTAssertNil(source.createArgs)
    }

    func testCreateSurfacesError() async {
        let source = MockBacklogSource()
        source.createError = YccError.rpc(message: "nope")
        let model = BacklogModel(source: source)
        let ok = await model.create(title: "x", body: "")
        XCTAssertFalse(ok)
        XCTAssertEqual(model.createError, "nope")
    }

    func testCreateSurfacesUnauthorized() async {
        let source = MockBacklogSource()
        source.createError = YccError.unauthorized
        let model = BacklogModel(source: source)
        let ok = await model.create(title: "x", body: "")
        XCTAssertFalse(ok)
        XCTAssertTrue(model.unauthorized)
    }

    // MARK: - Status change

    func testSetStatusSendsArgsAndMovesRow() async {
        let source = MockBacklogSource()
        source.tasks = [summary("0001", status: "todo")]
        let model = BacklogModel(source: source, selectedProject: "proj")
        await model.refresh()

        let ok = await model.setStatus(taskID: "0001", to: .done)

        XCTAssertTrue(ok)
        XCTAssertEqual(source.updateArgs?.project, "proj")
        XCTAssertEqual(source.updateArgs?.id, "0001")
        XCTAssertEqual(source.updateArgs?.status, "done")
        XCTAssertEqual(model.sections.map(\.status), [.done])
        XCTAssertNil(model.updateError)
        XCTAssertNil(model.updatingTaskID)
    }

    func testSetStatusNoOpWhenUnchanged() async {
        let source = MockBacklogSource()
        source.tasks = [summary("0001", status: "todo")]
        let model = BacklogModel(source: source)
        await model.refresh()

        let ok = await model.setStatus(taskID: "0001", to: .todo)

        XCTAssertTrue(ok)
        XCTAssertNil(source.updateArgs)
    }

    func testSetStatusRejectsUnknownWithoutRoundTrip() async {
        let source = MockBacklogSource()
        source.tasks = [summary("0001", status: "todo")]
        let model = BacklogModel(source: source)
        await model.refresh()

        let ok = await model.setStatus(taskID: "0001", to: .unknown)

        XCTAssertFalse(ok)
        XCTAssertNil(source.updateArgs)
    }

    func testSetStatusSurfacesUnauthorized() async {
        let source = MockBacklogSource()
        source.tasks = [summary("0001", status: "todo")]
        source.updateError = YccError.unauthorized
        let model = BacklogModel(source: source)
        await model.refresh()

        let ok = await model.setStatus(taskID: "0001", to: .done)

        XCTAssertFalse(ok)
        XCTAssertTrue(model.unauthorized)
    }

    func testNormalizeTaskIDAndPinDecisionsTaskInProposed() {
        XCTAssertEqual(BacklogModel.normalizeTaskID(" 42 "), "0042")
        XCTAssertEqual(BacklogModel.normalizeTaskID("0550"), "0550")
        XCTAssertEqual(BacklogModel.normalizeTaskID("abc"), "abc")

        let tasks = [
            summary("0500", status: "proposed", priority: 3),
            summary("0550", status: "proposed", priority: 3),
            summary("0600", status: "proposed", priority: 1),
            summary("0551", status: "todo", priority: 3),
        ]
        let lanes = BacklogModel.board(from: tasks, sort: .newestFirst, decisionsTaskID: "550")
        XCTAssertEqual(
            lanes.first(where: { $0.status == .proposed })?.tasks.map(\.id),
            ["0550", "0600", "0500"])
        let sections = BacklogModel.sections(from: tasks, sort: .priority, decisionsTaskID: "0550")
        XCTAssertEqual(
            sections.first(where: { $0.status == .proposed })?.tasks.map(\.id),
            ["0550", "0600", "0500"])
    }
}
