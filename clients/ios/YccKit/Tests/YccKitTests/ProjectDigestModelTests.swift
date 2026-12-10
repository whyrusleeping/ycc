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
    var beforeMarkReply: (@Sendable () async throws -> Void)?

    func projectDigest(project: String, since: String) async throws -> Ycc_V1_GetProjectDigestResponse {
        requests.append(since)
        let reply = digest
        await beforeReply?()
        return reply
    }

    func markProjectDigestSeen(project: String, through: String) async throws {
        marks.append((project, through))
        try await beforeMarkReply?()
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
        let blockedOwner = task("0005", "2026-12-10T13:30:00.000Z", status: "blocked", owner: true)
        let reviewOwner = task("0006", "2026-12-10T14:00:00.000Z", status: "in_review", owner: true)
        let oldOwner = task("0004", since, status: "blocked", owner: true)
        d.ownerTasks = [blockedOwner, oldOwner, reviewOwner]
        d.blocked = [blockedOwner, task(oldOwner.id, blockedOwner.changedAt, status: "blocked", owner: true)]
        d.inReview = [reviewOwner, task("0003", reviewOwner.changedAt, status: "in_review")]
        let s = try XCTUnwrap(ProjectDigestSummary.make(d))
        XCTAssertEqual(s.headline, "2 tasks completed · 2 tasks blocked · 2 tasks in review · 2 new for you")
        XCTAssertEqual(s.groups.map(\.kind), [.owner, .inReview, .blocked, .completed])
        XCTAssertEqual(s.groups.map(\.label), ["New for you", "In review", "Blocked", "Completed"])
        XCTAssertEqual(s.groups[0].tasks, [blockedOwner, reviewOwner])
        XCTAssertEqual(s.groups.map { $0.tasks.map(\.id) }, [["0005", "0006"], ["0003"], ["0004"], ["0002", "0001"]])
        XCTAssertNil(s.loop)
    }

    func testLoopOnlyChangeShowsStateSeparateFromRunTotals() throws {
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
        XCTAssertEqual(s.loop, loop)
        XCTAssertEqual(s.headline, "Work loop finished")
        XCTAssertTrue(s.groups.isEmpty)
        XCTAssertEqual(ProjectDigestSummary.runTotals(loop), "3 sessions, 2 completed")

        var live = Ycc_V1_ProjectDigestLoop()
        live.state = "waiting"
        XCTAssertNil(ProjectDigestSummary.runTotals(live))
        live.sessionsRun = 1
        live.blocked = 2
        live.inReview = 1
        d.loop = live
        XCTAssertEqual(ProjectDigestSummary.make(d)?.headline, "Work loop waiting")
        XCTAssertEqual(ProjectDigestSummary.runTotals(live), "1 session, 2 blocked, 1 in review")
        d.completed = [task("0001", since)]
        XCTAssertEqual(ProjectDigestSummary.make(d)?.headline, "1 task completed")
    }

    func testDoneNoteOnlyUsesTheFirstOutcomeParagraph() {
        var detail = Ycc_V1_TaskDetail()
        detail.status = "done"
        detail.assignee = "owner"
        detail.body = """
        ## Description
        Build the reports.

        ```markdown
        ## Outcome
        Example, not an outcome.
        ```
        ## Outcome expected
        This is a plan.
        """
        XCTAssertNil(ProjectDigestSummary.recapNote(detail))
        let prefix = detail.body + "\n## Outcome\n\n"
        detail.body = prefix + "## Work log\nMade an attempt."
        XCTAssertNil(ProjectDigestSummary.recapNote(detail))
        detail.body = prefix + "Commit: abc123"
        XCTAssertNil(ProjectDigestSummary.recapNote(detail))
        detail.body = prefix + "Reports now include\nthe daily totals.\n\nCommit: abc123"
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Reports now include the daily totals.")
    }

    func testActionableNotesUseDescriptionUnlessBlockersAreKnown() {
        var detail = Ycc_V1_TaskDetail()
        detail.body = "## Description\nCheck the daily totals.\n\nMore context.\n## Outcome\nOld outcome."
        detail.status = "todo"
        XCTAssertNil(ProjectDigestSummary.recapNote(detail))
        detail.assignee = "owner"
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Check the daily totals.")
        detail.assignee = ""
        detail.status = "in_review"
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Check the daily totals.")
        detail.status = "blocked"
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Check the daily totals.")
        detail.blockedBy = ["0001", "0008"]
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Blocked by 0001, 0008")
        detail.blockedBy = []
        detail.title = "Check the daily totals."
        XCTAssertNil(ProjectDigestSummary.recapNote(detail), "Don't repeat the row title")
        detail.body = "## Description\n\n## Acceptance criteria\nCheck the highlights."
        XCTAssertNil(ProjectDigestSummary.recapNote(detail))
    }

    func testBlockedNoteUsesLatestExplicitWorkLogReason() {
        var detail = Ycc_V1_TaskDetail()
        detail.status = "blocked"
        detail.body = """
        ## Description
        Reconcile the daily totals.
        ## Work log
        - 2026-12-09 review: BLOCKED — Old reason.
        - 2026-12-10 work: BLOCKED — Waiting for approval.
        - Still blocked; no further details.
        ```markdown
        - example: BLOCKED — Not a real log entry.
        ```
        ## Plan
        - example: BLOCKED — Not in the work log.
        """
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Waiting for approval.")
        detail.blockedBy = ["0007"]
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Blocked by 0007 · Waiting for approval.")
        detail.status = "in_review"
        XCTAssertEqual(ProjectDigestSummary.recapNote(detail), "Reconcile the daily totals.")
        detail.status = "blocked"
        detail.blockedBy = []
        detail.body = "## Work log\n- No longer blocked.\n- An unrelated update."
        XCTAssertNil(ProjectDigestSummary.recapNote(detail))
    }

    func testRecapNoteBoundsLongProse() throws {
        var detail = Ycc_V1_TaskDetail()
        detail.status = "done"
        detail.body = "## Outcome\n" + String(repeating: "Checked reports. ", count: 60)
        let note = try XCTUnwrap(ProjectDigestSummary.recapNote(detail))
        XCTAssertLessThanOrEqual(note.count, 200)
        XCTAssertTrue(note.hasSuffix("…"))
        XCTAssertTrue(detail.body.contains(String(note.dropLast())))
    }

    func testLoadNeverAcknowledgesAndRefreshesTheShownCardFromItsBaseline() async {
        let source = MockDigestSource()
        let model = ProjectDigestModel(source: source)
        source.digest.since = since
        let first = "2026-12-10T15:00:00.000Z"
        let second = "2026-12-10T16:00:00.000Z"
        source.digest.asOf = first
        await model.load(project: "ycc")
        XCTAssertNil(model.summary)
        await model.acknowledge(project: "ycc", asOf: first)
        XCTAssertTrue(source.marks.isEmpty, "a quiet digest is not acknowledged")

        source.digest.changed = true
        source.digest.completed = [task("0001", "2026-12-10T13:00:00.000Z")]
        await model.load(project: "ycc")
        XCTAssertEqual(model.summary?.headline, "1 task completed")
        XCTAssertTrue(source.marks.isEmpty, "loading alone must not advance the mark")

        // On screen: acknowledged once per as_of.
        await model.acknowledge(project: "ycc", asOf: first)
        await model.acknowledge(project: "ycc", asOf: first)
        XCTAssertEqual(source.marks.map(\.through), [first])
        XCTAssertEqual(source.marks.map(\.project), ["ycc"])

        // A reload while the card is held asks from the card's own baseline.
        source.digest.asOf = second
        await model.load(project: "ycc")
        XCTAssertEqual(source.requests, ["", "", since])
        XCTAssertEqual(model.summary?.headline, "1 task completed")
        await model.acknowledge(project: "ycc", asOf: second)
        await model.acknowledge(project: "ycc", asOf: first) // stale visibility callback
        XCTAssertEqual(source.marks.map(\.through), [first, second])

        // Another project can render the same stamp. An old callback isn't its mark.
        await model.load(project: "other")
        XCTAssertEqual(source.requests.last, "")
        await model.acknowledge(project: "ycc", asOf: second)
        XCTAssertEqual(source.marks.count, 2)
        model.dismiss()
        await model.acknowledge(project: "other", asOf: second)
        XCTAssertEqual(source.marks.count, 2)
        XCTAssertNil(model.summary)
    }

    func testCancelledVisibilityCallbackDoesNotMarkAndCurrentFailureCanRetry() async {
        let source = MockDigestSource()
        let model = ProjectDigestModel(source: source)
        source.digest.changed = true
        source.digest.asOf = since
        await model.load(project: "ycc")
        await Task {
            withUnsafeCurrentTask { $0?.cancel() }
            await model.acknowledge(project: "ycc", asOf: since)
        }.value
        XCTAssertTrue(source.marks.isEmpty)

        source.beforeMarkReply = { throw URLError(.timedOut) }
        await model.acknowledge(project: "ycc", asOf: since)
        source.beforeMarkReply = nil
        await model.acknowledge(project: "ycc", asOf: since)
        XCTAssertEqual(source.marks.map(\.through), [since, since])
    }

    func testFailedMarkDoesNotUndoAnotherProjectsMarkForSameStamp() async {
        let source = MockDigestSource()
        let model = ProjectDigestModel(source: source)
        source.digest.changed = true
        source.digest.asOf = since
        await model.load(project: "first")
        source.beforeMarkReply = {
            source.beforeMarkReply = nil
            await model.load(project: "second")
            await model.acknowledge(project: "second", asOf: since)
            throw URLError(.timedOut)
        }
        await model.acknowledge(project: "first", asOf: since)
        await model.acknowledge(project: "second", asOf: since)
        XCTAssertEqual(source.marks.map(\.project), ["first", "second"])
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
