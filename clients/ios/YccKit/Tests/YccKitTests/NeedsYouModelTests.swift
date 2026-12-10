import Foundation
import XCTest
import YccProto
@testable import YccKit

private actor ListGate {
    private var opened = false
    private var waiters: [CheckedContinuation<Void, Never>] = []
    func wait() async {
        if opened { return }
        await withCheckedContinuation { waiters.append($0) }
    }
    func open() {
        opened = true
        for waiter in waiters { waiter.resume() }
        waiters.removeAll()
    }
}

/// Projects' first pages, served per project (no `ListHomeSessions`).
private final class QueueListSource: SessionListSource, @unchecked Sendable {
    private let lock = NSLock()
    private var pages: [String: SessionHistoryPage]
    let projects: [Ycc_V1_ProjectInfo]

    init(pages: [String: SessionHistoryPage]) {
        self.pages = pages
        self.projects = pages.keys.sorted().map { name in
            var info = Ycc_V1_ProjectInfo()
            info.name = name
            info.path = "/work/\(name)"
            return info
        }
    }

    private var errors: [String: Error] = [:]

    func setPage(_ project: String, _ page: SessionHistoryPage) {
        lock.withLock { pages[project] = page }
    }

    func setError(_ project: String, _ error: Error?) {
        lock.withLock { errors[project] = error }
    }

    func listSessionHistory(project: String, limit: Int32, cursor: String) async throws -> SessionHistoryPage {
        let (page, error) = lock.withLock {
            (pages[project] ?? SessionHistoryPage(sessions: [], pinned: [], nextCursor: ""), errors[project])
        }
        if let error { throw error }
        return page
    }

    func listProjects() async throws -> [Ycc_V1_ProjectInfo] { projects }
    func removeProject(name: String) async throws {}
    func renameProject(name: String, to newName: String) async throws -> Ycc_V1_ProjectInfo { Ycc_V1_ProjectInfo() }
}

private final class FakeNeedsYouSource: NeedsYouSource, @unchecked Sendable {
    private let lock = NSLock()
    var questions: [String: NeedsYouQuestion] = [:]
    var questionError: Error?
    var answerError: Error?
    var questionGate: ListGate?
    var answerGate: ListGate?
    var doneError: Error?
    var doneGate: ListGate?
    var previousDoneThrough = ""
    private(set) var questionReads: [String] = []
    private(set) var answers: [(sessionID: String, optionIndex: Int, askSeq: Int64)] = []
    private(set) var doneCalls: [(project: String, sessionID: String, doneThrough: String, restore: Bool)] = []

    func pendingQuestion(project: String, sessionID: String) async throws -> NeedsYouQuestion? {
        let gate = lock.withLock {
            questionReads.append("\(project)/\(sessionID)")
            return questionGate
        }
        await gate?.wait()
        try Task.checkCancellation()
        let (error, question) = lock.withLock { (questionError, questions[sessionID]) }
        if let error { throw error }
        return question
    }

    func answerQuestion(sessionId: String, optionIndex: Int, askSeq: Int64) async throws {
        let (error, gate) = lock.withLock {
            answers.append((sessionId, optionIndex, askSeq))
            return (answerError, answerGate)
        }
        await gate?.wait()
        if let error { throw error }
    }

    func markSessionDone(
        project: String, sessionID: String, doneThrough: String, restore: Bool
    ) async throws -> Ycc_V1_MarkSessionDoneResponse {
        let (error, gate) = lock.withLock {
            doneCalls.append((project, sessionID, doneThrough, restore))
            return (doneError, doneGate)
        }
        await gate?.wait()
        if let error { throw error }
        var response = Ycc_V1_MarkSessionDoneResponse()
        response.previousDoneThrough = previousDoneThrough
        response.doneThrough = doneThrough
        return response
    }
}

@MainActor
final class NeedsYouModelTests: XCTestCase {
    private func row(
        _ id: String, lastActivity: String, live: Bool = false, waitingInput: Bool = false,
        toRevisit: Bool = false, turnEndedAt: String = "", origin: String = "user",
        humanParticipated: Bool = false
    ) -> Ycc_V1_SessionSummary {
        var s = Ycc_V1_SessionSummary()
        s.sessionID = id
        s.status = "idle"
        s.lastActivity = lastActivity
        s.live = live
        s.waitingInput = waitingInput
        s.toRevisit = toRevisit
        s.turnEndedAt = turnEndedAt
        s.origin = origin
        s.humanParticipated = humanParticipated
        return s
    }

    private func page(_ sessions: [Ycc_V1_SessionSummary], pinned: [Ycc_V1_SessionSummary] = [],
                      next: String = "") -> SessionHistoryPage {
        SessionHistoryPage(sessions: sessions, pinned: pinned, nextCursor: next)
    }

    func testQueueOrdersQuestionsNewestFirstThenRevisitOldestReplyFirst() {
        let rows = [
            row("ask-old", lastActivity: "2026-12-08T09:00:00Z", live: true, waitingInput: true),
            row("ask-new", lastActivity: "2026-12-08T11:00:00Z", live: true, waitingInput: true),
            // A stopped or restarted session's question is restorable:
            // answering reopens it.
            row("ask-persisted", lastActivity: "2026-12-08T12:00:00Z", waitingInput: true),
            row("revisit-late", lastActivity: "2026-12-08T10:30:00Z", toRevisit: true,
                turnEndedAt: "2026-12-08T10:30:00.123456789Z"),
            row("revisit-early", lastActivity: "2026-12-08T13:00:00Z", toRevisit: true,
                turnEndedAt: "2026-12-08T08:00:00Z"),
            row("plain", lastActivity: "2026-12-08T14:00:00Z"),
            // A watch run joins once it asks; an unattended one that only
            // finished stays on its watch's timeline.
            row("watch-ask", lastActivity: "2026-12-08T10:00:00Z", live: true, waitingInput: true, origin: "watch"),
            row("watch-done", lastActivity: "2026-12-08T10:00:00Z", toRevisit: true,
                turnEndedAt: "2026-12-08T07:00:00Z", origin: "watch"),
        ]
        let sections = SessionListModel.needsYouSections(from: rows)
        XCTAssertEqual(sections.map(\.kind), [.needsAnswer, .toRevisit])
        XCTAssertEqual(sections.map(\.title), ["Needs answer", "To revisit"])
        XCTAssertEqual(sections[0].sessions.map(\.sessionID), ["ask-persisted", "ask-new", "watch-ask", "ask-old"])
        XCTAssertEqual(sections[1].sessions.map(\.sessionID), ["revisit-early", "revisit-late"])
        XCTAssertTrue(SessionListModel.needsYouSections(from: [row("plain", lastActivity: "")]).isEmpty)
    }

    func testQueueSpansProjectsAndRowsHeldBehindThePagingFrontier() async {
        // Project b is truncated with a newer frontier, so the aggregate
        // Recent feed holds a's older reply back; the queue still has it.
        let source = QueueListSource(pages: [
            "a": page([row("a-revisit", lastActivity: "2026-12-01T00:00:00Z", toRevisit: true,
                           turnEndedAt: "2026-12-01T00:00:00Z")]),
            "b": page([row("b-recent", lastActivity: "2026-12-08T00:00:00Z")],
                      pinned: [row("b-ask", lastActivity: "2026-11-01T00:00:00Z", live: true, waitingInput: true)],
                      next: "b-2"),
        ])
        let list = SessionListModel(source: source, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        XCTAssertFalse(list.allSessions.contains { $0.sessionID == "a-revisit" }, "held back from Recent")
        XCTAssertEqual(list.needsYouCounts.questions, 1)
        XCTAssertEqual(list.needsYouCounts.toRevisit, 1)

        list.selectedProject = "a"
        list.selectNeedsYou()
        XCTAssertTrue(list.showsNeedsYou)
        XCTAssertNil(list.selectedProject, "the queue routes as the unscoped feed")
        XCTAssertEqual(list.sessions.map(\.sessionID), ["b-ask", "a-revisit"])
        XCTAssertEqual(list.project(for: list.sessions[1]), "a")

        // Picking any scope, Recent included, leaves the queue.
        list.selectedProject = nil
        XCTAssertFalse(list.showsNeedsYou)
        XCTAssertEqual(list.sections.map(\.kind), [.all])
    }

    func testOneTapAnswerSendsTheOptionAndDropsTheRow() async {
        let asking = row("ask", lastActivity: "2026-12-08T10:00:00Z", live: true, waitingInput: true)
        let listSource = QueueListSource(pages: ["p": page([asking])])
        let list = SessionListModel(source: listSource, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        list.selectNeedsYou()

        let source = FakeNeedsYouSource()
        source.questions["ask"] = NeedsYouQuestion(
            questions: [.init(prompt: "Ship it?", options: ["Yes", "No"])], askSeq: 7)
        let model = NeedsYouModel(source: source)
        XCTAssertEqual(model.question(for: asking), .loading)
        model.load([(asking, "p")])
        await model.settle()
        XCTAssertEqual(source.questionReads, ["p/ask"])
        guard case .loaded(let question) = model.question(for: asking) else {
            return XCTFail("question not loaded")
        }
        XCTAssertEqual(question.oneTapOptions, ["Yes", "No"])
        XCTAssertTrue(model.isCurrent(asking))

        // The same row version is not read again.
        model.load([(asking, "p")])
        await model.settle()
        XCTAssertEqual(source.questionReads.count, 1)

        // The daemon's list no longer shows the gate once answered.
        var answered = asking
        answered.waitingInput = false
        listSource.setPage("p", page([answered]))
        // A button rendered for another ask of this row does nothing.
        let otherAsk = await model.answer(asking, project: "p", askSeq: 6, optionIndex: 1, list: list)
        XCTAssertFalse(otherAsk)
        XCTAssertTrue(source.answers.isEmpty)
        let sent = await model.answer(asking, project: "p", askSeq: 7, optionIndex: 1, list: list)
        XCTAssertTrue(sent)
        XCTAssertEqual(source.answers.map(\.optionIndex), [1])
        XCTAssertEqual(source.answers.map(\.askSeq), [7], "the answer names the ask shown, which the daemon checks")
        XCTAssertEqual(source.answers.map(\.sessionID), ["ask"])
        XCTAssertTrue(list.sessions.isEmpty, "the row leaves the queue at once")
        XCTAssertEqual(list.needsYouCounts.questions, 0)
    }

    func testAnswerRefusesAStaleGateAndKeepsTheRowOnFailure() async {
        let asking = row("ask", lastActivity: "2026-12-08T10:00:00Z", live: true, waitingInput: true)
        let list = SessionListModel(
            source: QueueListSource(pages: ["p": page([asking])]), retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        let source = FakeNeedsYouSource()
        source.questions["ask"] = NeedsYouQuestion(
            questions: [.init(prompt: "Ship it?", options: ["Yes", "No"])], askSeq: 7)
        let model = NeedsYouModel(source: source)
        model.load([(asking, "p")])
        await model.settle()

        // The row moved on since the gate was read: its options may belong
        // to an earlier question, so they are shown but not sent.
        var moved = asking
        moved.lastActivity = "2026-12-08T10:05:00Z"
        XCTAssertFalse(model.isCurrent(moved))
        if case .loaded = model.question(for: moved) {} else { XCTFail("the old gate keeps showing") }
        let staleSent = await model.answer(moved, project: "p", askSeq: 7, optionIndex: 0, list: list)
        XCTAssertFalse(staleSent)
        XCTAssertTrue(source.answers.isEmpty)

        // The daemon refuses an answer to a question no longer pending, and
        // the queue reads the gate again.
        source.answerError = YccError.failedPrecondition(message: "the pending question is not the one answered")
        source.questions["ask"] = NeedsYouQuestion(questions: [.init(prompt: "Ship it now?", options: ["Yes"])], askSeq: 9)
        let sent = await model.answer(asking, project: "p", askSeq: 7, optionIndex: 0, list: list)
        XCTAssertFalse(sent)
        XCTAssertEqual(model.errorMessage, "Not answered: the question changed or was answered elsewhere.")
        await model.settle()
        if case .loaded(let reread) = model.question(for: asking) {
            XCTAssertEqual(reread.prompt, "Ship it now?")
        } else {
            XCTFail("the gate is read again")
        }
        XCTAssertTrue(list.session(sessionID: "ask")?.waitingInput ?? false, "the row stays")
        XCTAssertTrue(model.answeringIDs.isEmpty)
    }

    func testBatchesFreeTextAndUnreadableGatesOpenTheSession() async {
        let source = FakeNeedsYouSource()
        source.questions["batch"] = NeedsYouQuestion(questions: [
            .init(prompt: "One?", options: ["a"]), .init(prompt: "Two?", options: ["b"]),
        ], askSeq: 5)
        source.questions["free"] = NeedsYouQuestion(questions: [.init(prompt: "Why?", options: [])], askSeq: 6)
        let batch = row("batch", lastActivity: "1", live: true, waitingInput: true)
        let free = row("free", lastActivity: "1", live: true, waitingInput: true)
        let gone = row("gone", lastActivity: "1", live: true, waitingInput: true)
        let model = NeedsYouModel(source: source)
        model.load([(batch, "p"), (free, "p"), (gone, "p")])
        await model.settle()
        guard case .loaded(let b) = model.question(for: batch), case .loaded(let f) = model.question(for: free) else {
            return XCTFail("gates not loaded")
        }
        XCTAssertNil(b.oneTapOptions)
        XCTAssertNil(f.oneTapOptions)
        XCTAssertEqual(model.question(for: gone), .unavailable)

        var truncated = Ycc_V1_SessionViewState()
        var first = Ycc_V1_SessionViewQuestion()
        first.prompt = "One?"
        first.options = ["a"]
        truncated.pendingQuestions = [first]
        truncated.pendingQuestionsTruncated = true
        XCTAssertNil(NeedsYouQuestion(state: truncated)?.oneTapOptions, "a truncated batch is answered in the session")
        XCTAssertNil(NeedsYouQuestion(state: Ycc_V1_SessionViewState()), "no gate pending")
        // A daemon that does not name the ask cannot check a one-tap answer.
        XCTAssertNil(NeedsYouQuestion(questions: [.init(prompt: "Ship it?", options: ["Yes"])]).oneTapOptions)
        var named = Ycc_V1_SessionViewState()
        named.pendingQuestions = [first]
        named.pendingQuestionSeq = 12
        XCTAssertEqual(NeedsYouQuestion(state: named)?.oneTapOptions, ["a"])

        // Rows that leave the queue are forgotten.
        model.load([(free, "p")])
        XCTAssertEqual(model.question(for: batch), .loading)
    }

    func testDoneTakesTheRowOffAndUndoRestoresThePreviousMark() async {
        let reply = row("reply", lastActivity: "2026-12-08T10:00:00Z", toRevisit: true,
                        turnEndedAt: "2026-12-08T10:00:00.5Z")
        var settled = reply
        settled.toRevisit = false
        let listSource = QueueListSource(pages: ["p": page([reply])])
        let list = SessionListModel(source: listSource, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        list.selectNeedsYou()
        let source = FakeNeedsYouSource()
        source.previousDoneThrough = "2026-12-01T00:00:00Z"
        let model = NeedsYouModel(source: source)

        // The daemon applies the Done.
        listSource.setPage("p", page([settled]))
        let receipt = await model.markDone(reply, list: list)
        XCTAssertEqual(receipt?.previousDoneThrough, "2026-12-01T00:00:00Z")
        XCTAssertEqual(receipt?.project, "p")
        XCTAssertEqual(model.doneReceipt, receipt)
        XCTAssertNil(list.revisitSession(sessionID: "reply"))
        XCTAssertEqual(source.doneCalls.map(\.doneThrough), ["2026-12-08T10:00:00.5Z"])
        XCTAssertEqual(source.doneCalls.map(\.restore), [false])
        XCTAssertTrue(list.sessions.isEmpty)

        // While a Done is unconfirmed, a refresh that raced it and still
        // lists the reply leaves it settled.
        listSource.setPage("p", page([reply]))
        list.settleReply(sessionID: "reply", turnEndedAt: reply.turnEndedAt, project: "p")
        await list.refresh()
        XCTAssertTrue(list.sessions.isEmpty)
        // Once confirmed, a refresh started afterwards hands the decision back
        // to the daemon: here the Done was undone elsewhere, so it lists.
        list.confirmSettledReply(sessionID: "reply")
        await list.refresh()
        XCTAssertEqual(list.sessions.map(\.sessionID), ["reply"])

        list.settleReply(sessionID: "reply", turnEndedAt: reply.turnEndedAt, project: "p")
        guard let receipt else { return XCTFail("no receipt") }
        let undone = await model.undoDone(receipt, list: list)
        XCTAssertTrue(undone)
        XCTAssertEqual(source.doneCalls.last?.doneThrough, "2026-12-01T00:00:00Z")
        XCTAssertEqual(source.doneCalls.last?.restore, true)
        XCTAssertEqual(list.sessions.map(\.sessionID), ["reply"])

        // A failed Done puts the row back and says why.
        source.doneError = YccError.rpc(message: "offline")
        let failed = await model.markDone(reply, list: list)
        XCTAssertNil(failed)
        XCTAssertEqual(list.sessions.map(\.sessionID), ["reply"])
        XCTAssertEqual(model.errorMessage, "Couldn’t mark done: offline")
    }

    func testOlderUndoCannotRestoreOverANewerDoneForSameSession() async throws {
        let first = row("s", lastActivity: "1", toRevisit: true, turnEndedAt: "2026-12-08T10:00:00Z")
        var next = first
        next.turnEndedAt = "2026-12-08T10:01:00Z"
        let pages = QueueListSource(pages: ["p": page([first])])
        let list = SessionListModel(source: pages, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        let source = FakeNeedsYouSource(), model = NeedsYouModel(source: source)
        pages.setPage("p", page([next]))
        let result = await model.markDone(first, list: list)
        let old = try XCTUnwrap(result)
        await list.refresh()

        let started = expectation(description: "second Done admitted")
        let gate = ListGate()
        source.doneGate = gate
        let second = Task { await model.markDone(next, list: list) { started.fulfill() } }
        await fulfillment(of: [started], timeout: 2)
        XCTAssertNil(model.doneReceipt, "The stale Undo must disappear before the newer RPC returns")
        let undo = Task { await model.undoDone(old, list: list) { XCTFail("Stale Undo counted") } }
        await gate.open()
        let new = await second.value, restored = await undo.value
        XCTAssertNotNil(new)
        XCTAssertFalse(restored)
        XCTAssertFalse(source.doneCalls.contains(where: \.restore))
    }

    func testRevisitOnlyPinsFeedTheQueueButNotTheLists() async {
        // The daemon pins a to-revisit reply beyond the first page; the
        // lists keep to live and flagged pins, the queue takes it.
        let old = row("old-reply", lastActivity: "2026-11-01T00:00:00Z", toRevisit: true,
                      turnEndedAt: "2026-11-01T00:00:00Z")
        let source = QueueListSource(pages: [
            "p": page([row("recent", lastActivity: "2026-12-08T00:00:00Z")], pinned: [old], next: "p-2"),
        ])
        let list = SessionListModel(source: source, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        XCTAssertEqual(list.allSessions.map(\.sessionID), ["recent"])
        list.selectedProject = "p"
        XCTAssertEqual(list.sessions.map(\.sessionID), ["recent"])
        XCTAssertEqual(list.revisitSession(sessionID: "old-reply"), old)
        XCTAssertNil(list.revisitSession(sessionID: "recent"))
        XCTAssertEqual(list.activity(forProject: "p").unread, 0)
        list.selectNeedsYou()
        XCTAssertEqual(list.sessions.map(\.sessionID), ["old-reply"])

        // A Done settles that reply only: a newer one lists again.
        list.settleReply(sessionID: "old-reply", turnEndedAt: old.turnEndedAt, project: "p")
        XCTAssertTrue(list.sessions.isEmpty)
        var newer = old
        newer.turnEndedAt = "2026-12-09T00:00:00Z"
        newer.lastActivity = newer.turnEndedAt
        source.setPage("p", page([newer, row("recent", lastActivity: "2026-12-08T00:00:00Z")]))
        await list.refresh()
        XCTAssertEqual(list.sessions.map(\.sessionID), ["old-reply"])
    }

    func testACancelledReadIsNotCachedAndIsReadAgain() async {
        let asking = row("ask", lastActivity: "1", live: true, waitingInput: true)
        let source = FakeNeedsYouSource()
        source.questions["ask"] = NeedsYouQuestion(questions: [.init(prompt: "Ship it?", options: ["Yes"])], askSeq: 3)
        let gate = ListGate()
        source.questionGate = gate
        let model = NeedsYouModel(source: source)
        model.load([(asking, "p")])
        // The row leaves the queue while its read is in flight and returns
        // before that read finishes: the replacement read, for the same row
        // version, is the one that commits.
        model.load([])
        XCTAssertEqual(model.question(for: asking), .loading, "a cancelled read caches nothing")
        model.load([(asking, "p")])
        await gate.open()
        await model.settle()
        XCTAssertEqual(source.questionReads.count, 2)
        if case .loaded = model.question(for: asking) {} else { XCTFail("the replacement read committed") }

        // An unrelated row joining does not restart or drop an unchanged read.
        let other = row("other", lastActivity: "1", live: true, waitingInput: true)
        model.load([(asking, "p"), (other, "p")])
        await model.settle()
        XCTAssertEqual(source.questionReads.count, 3)
        if case .loaded = model.question(for: asking) {} else { XCTFail("kept") }
    }

    func testASlowAnswerLeavesANewerAskAlone() async {
        let asking = row("ask", lastActivity: "1", live: true, waitingInput: true)
        let listSource = QueueListSource(pages: ["p": page([asking])])
        let list = SessionListModel(source: listSource, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        list.selectNeedsYou()
        let source = FakeNeedsYouSource()
        source.questions["ask"] = NeedsYouQuestion(questions: [.init(prompt: "Ship it?", options: ["Yes"])], askSeq: 7)
        let model = NeedsYouModel(source: source)
        model.load([(asking, "p")])
        await model.settle()

        let gate = ListGate()
        source.answerGate = gate
        let answering = Task { await model.answer(asking, project: "p", askSeq: 7, optionIndex: 0, list: list) }
        while source.answers.isEmpty { await Task.yield() }
        // Meanwhile the agent asked again and the queue loaded that ask.
        var newer = asking
        newer.lastActivity = "2"
        listSource.setPage("p", page([newer]))
        await list.refresh()
        source.questions["ask"] = NeedsYouQuestion(questions: [.init(prompt: "And this?", options: ["Yes"])], askSeq: 9)
        model.load([(newer, "p")])
        await model.settle()
        await gate.open()
        let sent = await answering.value
        XCTAssertTrue(sent)
        XCTAssertEqual(list.sessions.map(\.sessionID), ["ask"], "the newer ask stays queued")
        XCTAssertTrue(list.session(sessionID: "ask")?.waitingInput ?? false)
        if case .loaded(let held) = model.question(for: newer) {
            XCTAssertEqual(held.askSeq, 9)
        } else {
            XCTFail("the newer ask's gate stays")
        }
    }

    func testAnsweringAQueueOnlyAskLeavesTheQueueEvenIfTheReloadFails() async {
        // A stopped session's question beyond the first page: pinned for the
        // queue only.
        let stopped = row("stopped", lastActivity: "2026-11-01T00:00:00Z", waitingInput: true)
        let listSource = QueueListSource(pages: [
            "p": page([row("recent", lastActivity: "2026-12-08T00:00:00Z")], pinned: [stopped], next: "p-2"),
        ])
        let list = SessionListModel(source: listSource, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        list.selectNeedsYou()
        XCTAssertEqual(list.sessions.map(\.sessionID), ["stopped"])
        XCTAssertNil(list.allSessions.first { $0.sessionID == "stopped" })
        let source = FakeNeedsYouSource()
        source.questions["stopped"] = NeedsYouQuestion(questions: [.init(prompt: "Go?", options: ["Yes"])], askSeq: 4)
        let model = NeedsYouModel(source: source)
        model.load([(stopped, "p")])
        await model.settle()
        listSource.setError("p", YccError.rpc(message: "offline"))
        let sent = await model.answer(stopped, project: "p", askSeq: 4, optionIndex: 0, list: list)
        XCTAssertTrue(sent)
        await list.refresh()
        XCTAssertTrue(list.sessions.isEmpty)
    }

    func testAFailedProjectReloadKeepsItsDoneSettled() async {
        let reply = row("reply", lastActivity: "2026-12-08T10:00:00Z", toRevisit: true,
                        turnEndedAt: "2026-12-08T10:00:00Z")
        let listSource = QueueListSource(pages: [
            "p": page([reply]), "q": page([row("other", lastActivity: "2026-12-08T09:00:00Z")]),
        ])
        let list = SessionListModel(source: listSource, retryDelays: [], partialPublishDelay: nil)
        await list.refresh()
        list.selectNeedsYou()
        list.settleReply(sessionID: "reply", turnEndedAt: reply.turnEndedAt, project: "p")
        list.confirmSettledReply(sessionID: "reply")
        // p's page fails: its old rows stay, so its Done stays settled.
        listSource.setError("p", YccError.rpc(message: "offline"))
        await list.refresh()
        XCTAssertTrue(list.sessions.isEmpty)
        // Once p reloads, its rows decide.
        listSource.setError("p", nil)
        await list.refresh()
        XCTAssertEqual(list.sessions.map(\.sessionID), ["reply"])
    }
}
