import Foundation
import XCTest
import YccProto
@testable import YccKit

private func owner(_ project: String, _ id: String, unblocks: [String] = []) -> Ycc_V1_OwnerTask {
    var t = Ycc_V1_OwnerTask()
    t.project = project
    t.id = id
    t.title = "Task \(id)"
    t.status = "todo"
    t.unblocks = unblocks.map { dep in
        var d = Ycc_V1_OwnerTaskDependent()
        d.id = dep
        return d
    }
    return t
}

private final class MockOwnerSource: OwnerTasksSource, @unchecked Sendable {
    var tasks: [Ycc_V1_OwnerTask] = []
    var completeError: Error?
    var completed: [(project: String, id: String, note: String)] = []

    func listOwnerTasks() async throws -> Ycc_V1_ListOwnerTasksResponse {
        var r = Ycc_V1_ListOwnerTasksResponse()
        r.tasks = tasks
        return r
    }

    func completeOwnerTask(project: String, id: String, note: String) async throws -> Ycc_V1_TaskDetail {
        if let completeError { throw completeError }
        completed.append((project, id, note))
        tasks.removeAll { $0.project == project && $0.id == id }
        var d = Ycc_V1_TaskDetail()
        d.id = id
        d.status = "done"
        return d
    }
}

@MainActor
final class OwnerTasksModelTests: XCTestCase {
    func testCompletionSendsTrimmedNoteAndDropsTheTask() async {
        let source = MockOwnerSource()
        source.tasks = [owner("beta", "0001", unblocks: ["0002", "0003"]), owner("alpha", "0001")]
        let model = OwnerTasksModel(source: source)
        await model.refresh()
        XCTAssertEqual(model.tasks.map(\.project), ["beta", "alpha"])

        let blank = await model.complete(model.tasks[0], note: "  \n")
        XCTAssertNotNil(blank)
        XCTAssertTrue(source.completed.isEmpty, "a blank note must not reach the daemon")

        let error = await model.complete(model.tasks[0], note: " Account made; key in SVC_KEY. ")
        XCTAssertNil(error)
        XCTAssertEqual(source.completed.map(\.note), ["Account made; key in SVC_KEY."])
        XCTAssertEqual(model.tasks.map(\.project), ["alpha"])
    }

    func testFailedCompletionKeepsTheTaskAndReportsWhy() async {
        let source = MockOwnerSource()
        source.tasks = [owner("beta", "0001")]
        source.completeError = YccError.failedPrecondition(message: "task 0001 is already done")
        let model = OwnerTasksModel(source: source)
        await model.refresh()

        let error = await model.complete(model.tasks[0], note: "done")
        XCTAssertEqual(error, "task 0001 is already done")
        XCTAssertEqual(model.tasks.count, 1)

        source.completeError = YccError.unauthorized
        _ = await model.complete(model.tasks[0], note: "done")
        XCTAssertTrue(model.unauthorized)
    }

    func testLines() {
        XCTAssertNil(OwnerTasksModel.bannerLine(count: 0))
        XCTAssertEqual(OwnerTasksModel.bannerLine(count: 1), "1 task waiting on you")
        XCTAssertEqual(OwnerTasksModel.bannerLine(count: 3), "3 tasks waiting on you")
        XCTAssertNil(OwnerTasksModel.unblocksLine(owner("a", "1")))
        XCTAssertEqual(OwnerTasksModel.unblocksLine(owner("a", "1", unblocks: ["2", "3"])), "Unblocks 2 tasks")
        XCTAssertTrue(BacklogModel.isOpenOwnerTask(assignee: "owner", status: "todo"))
        XCTAssertFalse(BacklogModel.isOpenOwnerTask(assignee: "owner", status: "done"))
        XCTAssertFalse(BacklogModel.isOpenOwnerTask(assignee: "", status: "todo"))
    }
}
