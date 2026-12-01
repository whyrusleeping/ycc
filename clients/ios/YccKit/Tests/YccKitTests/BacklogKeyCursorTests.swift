import XCTest
import YccProto
@testable import YccKit

@MainActor
final class BacklogKeyCursorTests: XCTestCase {
    private func task(_ id: String, _ status: String, title: String? = nil) -> Ycc_V1_BacklogTaskSummary {
        var task = Ycc_V1_BacklogTaskSummary()
        task.id = id
        task.title = title ?? "Task \(id)"
        task.status = status
        return task
    }

    /// proposed: 0009 · todo: 0003, 0002, 0001 · in progress: 0005 · the rest empty.
    private var board: [BacklogSection] {
        BacklogModel.board(from: [
            task("0009", "proposed"), task("0001", "todo"), task("0002", "todo"), task("0003", "todo"),
            task("0005", "in_progress"),
        ])
    }

    func testRowsStopAtTheEndsOfTheLane() {
        var cursor = BacklogKeyCursor(lane: .todo, task: "0003")
        cursor = cursor.movingRows(1, in: board)
        XCTAssertEqual(cursor, BacklogKeyCursor(lane: .todo, task: "0002"))
        cursor = cursor.movingRows(5, in: board)
        XCTAssertEqual(cursor.task, "0001")
        cursor = cursor.movingRows(-9, in: board)
        XCTAssertEqual(cursor.task, "0003")
    }

    func testLanesKeepTheRowClampedAndVisitEmptyLanes() {
        let cursor = BacklogKeyCursor(lane: .todo, task: "0002")
        XCTAssertEqual(cursor.movingLanes(1, in: board), BacklogKeyCursor(lane: .inProgress, task: "0005"),
                       "a shorter lane takes its last card")
        XCTAssertEqual(cursor.movingLanes(-1, in: board), BacklogKeyCursor(lane: .proposed, task: "0009"))
        XCTAssertEqual(cursor.movingLanes(-5, in: board).lane, .proposed, "stops at the first lane")
        let empty = cursor.movingLanes(2, in: board)
        XCTAssertEqual(empty, BacklogKeyCursor(lane: .inReview, task: nil))
        XCTAssertEqual(empty.movingRows(1, in: board), empty, "an empty lane has no rows")
        XCTAssertEqual(empty.movingLanes(-1, in: board).task, "0005")
    }

    func testSettledFollowsAMovedCardAndFallsBackToTheLane() {
        let moved = BacklogModel.board(from: [task("0002", "in_progress"), task("0001", "todo")])
        XCTAssertEqual(BacklogKeyCursor(lane: .todo, task: "0002").settled(in: moved),
                       BacklogKeyCursor(lane: .inProgress, task: "0002"))
        XCTAssertEqual(BacklogKeyCursor(lane: .todo, task: "0042").settled(in: moved),
                       BacklogKeyCursor(lane: .todo, task: "0001"), "a vanished card leaves the lane's first")
    }

    func testListStepStartsAtTheEnds() {
        let ids = ["a", "b", "c"]
        XCTAssertEqual(BacklogKeyCursor.step(nil, by: 1, in: ids), "a")
        XCTAssertEqual(BacklogKeyCursor.step(nil, by: -1, in: ids), "c")
        XCTAssertEqual(BacklogKeyCursor.step("b", by: 1, in: ids), "c")
        XCTAssertEqual(BacklogKeyCursor.step("c", by: 1, in: ids), "c")
        XCTAssertNil(BacklogKeyCursor.step("a", by: 1, in: []))
    }

    func testFilterMatchesTitlesAndIDs() {
        let tasks = [task("0012", "todo", title: "Hardware keyboard"), task("0120", "todo", title: "Board lanes")]
        XCTAssertEqual(BacklogModel.filtered(tasks, by: "").count, 2)
        XCTAssertEqual(BacklogModel.filtered(tasks, by: "KEYBOARD").map(\.id), ["0012"])
        XCTAssertEqual(BacklogModel.filtered(tasks, by: "board").map(\.id), ["0012", "0120"])
        XCTAssertEqual(BacklogModel.filtered(tasks, by: "#12").map(\.id), ["0012"], "an unpadded id")
        XCTAssertEqual(BacklogModel.filtered(tasks, by: "012").map(\.id), ["0012", "0120"])
    }
}
