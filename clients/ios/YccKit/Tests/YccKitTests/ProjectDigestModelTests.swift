import Foundation
import XCTest
import YccProto
@testable import YccKit

private let since = "2026-12-10T12:00:00.000Z"

private func task(_ id: String, _ changedAt: String, status: String = "done", owner: Bool = false) -> Ycc_V1_ProjectDigestTask {
    var t = Ycc_V1_ProjectDigestTask()
    t.id = id
    t.title = "Task \(id)"
    t.status = status
    t.changedAt = changedAt
    t.owner = owner
    return t
}

private final class MockDigestSource: ProjectDigestSource, @unchecked Sendable {
    var digest = Ycc_V1_GetProjectDigestResponse()
    var requests: [String] = []
    var marks: [(project: String, through: String)] = []
    /// Runs before each reply, standing in for a slow response.
    var beforeReply: (@Sendable () async -> Void)?

    func projectDigest(project: String, since: String) async throws -> Ycc_V1_GetProjectDigestResponse {
        requests.append(since)
        let reply = digest
        await beforeReply?()
        return reply
    }

    func markProjectDigestSeen(project: String, through: String) async throws {
        marks.append((project, through))
    }
}

@MainActor
final class ProjectDigestModelTests: XCTestCase {
    func testSummaryHidesWhenNothingChanged() {
        XCTAssertNil(ProjectDigestSummary.make(nil))
        var quiet = Ycc_V1_GetProjectDigestResponse()
        quiet.since = since
        quiet.ownerTasks = [task("0009", "2026-12-01T00:00:00.000Z", status: "todo", owner: true)]
        XCTAssertNil(ProjectDigestSummary.make(quiet))
    }

    func testSummaryCountsChangesAndOnlyNewOwnerTasks() throws {
        var d = Ycc_V1_GetProjectDigestResponse()
        d.since = since
        d.changed = true
        d.completed = [task("0002", "2026-12-10T14:00:00.000Z"), task("0001", "2026-12-10T13:00:00.000Z")]
        d.blocked = [task("0003", "2026-12-10T13:00:00.000Z", status: "blocked")]
        d.ownerTasks = [
            task("0005", "2026-12-10T13:30:00.000Z", status: "todo", owner: true),
            task("0004", "2026-12-01T00:00:00.000Z", status: "todo", owner: true),
        ]
        let s = try XCTUnwrap(ProjectDigestSummary.make(d))
        XCTAssertEqual(s.headline, "2 completed · 1 blocked · 1 new for you")
        XCTAssertEqual(s.groups.map(\.kind), [.completed, .blocked, .owner])
        XCTAssertEqual(s.groups.map { $0.tasks.map(\.id) }, [["0002", "0001"], ["0003"], ["0005"]])
        XCTAssertNil(s.loop)
    }

    func testLoopOnlyChangeUsesTheLoopLine() throws {
        var loop = Ycc_V1_ProjectDigestLoop()
        loop.state = "finished"
        loop.outcome = "backlog drained"
        loop.sessionsRun = 3
        loop.completed = 2
        var d = Ycc_V1_GetProjectDigestResponse()
        d.since = since
        d.changed = true
        d.loop = loop
        let s = try XCTUnwrap(ProjectDigestSummary.make(d))
        XCTAssertEqual(s.loop, "Work loop finished: backlog drained · 3 sessions, 2 completed")
        XCTAssertEqual(s.headline, s.loop)

        var live = Ycc_V1_ProjectDigestLoop()
        live.state = "waiting"
        live.sessionsRun = 1
        XCTAssertEqual(ProjectDigestSummary.loopLine(live), "Work loop waiting · 1 session")
    }

    func testLoadNeverAcknowledgesAndRefreshesTheShownCardFromItsBaseline() async {
        let source = MockDigestSource()
        let model = ProjectDigestModel(source: source)
        source.digest.since = since
        source.digest.asOf = "2026-12-10T15:00:00.000Z"
        await model.load(project: "ycc")
        XCTAssertNil(model.summary)
        await model.acknowledge()
        XCTAssertTrue(source.marks.isEmpty, "a quiet digest is not acknowledged")

        source.digest.changed = true
        source.digest.completed = [task("0001", "2026-12-10T13:00:00.000Z")]
        await model.load(project: "ycc")
        XCTAssertEqual(model.summary?.headline, "1 completed")
        XCTAssertTrue(source.marks.isEmpty, "loading alone must not advance the mark")

        // On screen: acknowledged once per as_of.
        await model.acknowledge()
        await model.acknowledge()
        XCTAssertEqual(source.marks.map(\.through), ["2026-12-10T15:00:00.000Z"])
        XCTAssertEqual(source.marks.map(\.project), ["ycc"])

        // A reload while the card is held asks from the card's own baseline.
        source.digest.asOf = "2026-12-10T16:00:00.000Z"
        await model.load(project: "ycc")
        XCTAssertEqual(source.requests, ["", "", since])
        XCTAssertEqual(model.summary?.headline, "1 completed")

        // Another project starts afresh; dismiss hides the card.
        await model.load(project: "other")
        XCTAssertEqual(source.requests.last, "")
        model.dismiss()
        XCTAssertNil(model.summary)
    }

    func testDismissDuringARefreshKeepsTheCardHidden() async {
        let source = MockDigestSource()
        let model = ProjectDigestModel(source: source)
        source.digest.since = since
        source.digest.asOf = "2026-12-10T15:00:00.000Z"
        source.digest.changed = true
        source.digest.completed = [task("0001", "2026-12-10T13:00:00.000Z")]
        await model.load(project: "ycc")
        XCTAssertNotNil(model.summary)

        source.beforeReply = { await MainActor.run { model.dismiss() } }
        await model.load(project: "ycc")
        XCTAssertNil(model.summary, "the refresh's reply restored a dismissed card")
    }
}
