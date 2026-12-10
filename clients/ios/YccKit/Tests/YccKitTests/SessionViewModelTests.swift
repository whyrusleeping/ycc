import Connect
import Foundation
import XCTest
import YccProto
@testable import YccKit

/// A scripted in-memory ``SessionTranscriptSource`` for headless view-model tests.
private final class MockSource: SessionTranscriptSource, @unchecked Sendable {
    var transcript: [Ycc_V1_Event] = []
    var transcriptError: Error?
    var transcriptResults: [Result<[Ycc_V1_Event], Error>] = []
    var streams: [AsyncThrowingStream<Ycc_V1_Event, Error>] = []
    private(set) var recordedFromSeqs: [Int64] = []
    private(set) var transcriptRequestCount = 0
    private var callIndex = 0
    private let lock = NSLock()

    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] {
        let (scripted, error, events) = nextTranscriptResult()
        if let scripted { return try scripted.get() }
        if let error { throw error }
        return events
    }

    private func nextTranscriptResult() -> (Result<[Ycc_V1_Event], Error>?, Error?, [Ycc_V1_Event]) {
        lock.lock()
        defer { lock.unlock() }
        transcriptRequestCount += 1
        let scripted = transcriptResults.isEmpty ? nil : transcriptResults.removeFirst()
        return (scripted, transcriptError, transcript)
    }

    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }

    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        lock.lock()
        defer { lock.unlock() }
        recordedFromSeqs.append(fromSeq)
        let idx = min(callIndex, streams.count - 1)
        callIndex += 1
        return streams.isEmpty ? AsyncThrowingStream { $0.finish() } : streams[idx]
    }
}

private final class IndexedPendingSource: SessionTranscriptSource, @unchecked Sendable {
    let view: Ycc_V1_GetSessionViewResponse
    let detail: Ycc_V1_SessionPresentationRow
    private let lock = NSLock()
    private var _detailRequests: [String] = []
    /// Detail requests that fail before one succeeds.
    var detailFailures = 0
    var detailRequests: [String] { lock.lock(); defer { lock.unlock() }; return _detailRequests }

    init(view: Ycc_V1_GetSessionViewResponse, detail: Ycc_V1_SessionPresentationRow) {
        self.view = view
        self.detail = detail
    }

    var supportsIndexedSessionView: Bool { true }
    func getSessionView(project: String, sessionId: String) async throws -> Ycc_V1_GetSessionViewResponse {
        view
    }
    func getSessionViewDetail(project: String, sessionId: String, rowId: String) async throws -> Ycc_V1_SessionPresentationRow {
        recordDetailRequest(rowId)
        let fail: Bool = lock.withLock {
            guard detailFailures > 0 else { return false }
            detailFailures -= 1
            return true
        }
        if fail { throw YccError.rpc(message: "deadline exceeded") }
        return detail
    }
    private func recordDetailRequest(_ rowID: String) {
        lock.lock()
        _detailRequests.append(rowID)
        lock.unlock()
    }
    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] { [] }
    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }
    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        AsyncThrowingStream { $0.finish() }
    }
}

/// Earlier pages keyed by cursor; an unknown cursor fails.
private final class CursorPageSource: SessionTranscriptSource, @unchecked Sendable {
    let view: Ycc_V1_GetSessionViewResponse
    let pages: [String: Ycc_V1_GetSessionViewPageResponse]
    private let lock = NSLock()
    private var _cursors: [String] = []
    var cursors: [String] { lock.withLock { _cursors } }

    init(view: Ycc_V1_GetSessionViewResponse, pages: [String: Ycc_V1_GetSessionViewPageResponse]) {
        self.view = view
        self.pages = pages
    }
    var supportsIndexedSessionView: Bool { true }
    func getSessionView(project: String, sessionId: String) async throws -> Ycc_V1_GetSessionViewResponse { view }
    func getSessionViewPage(project: String, sessionId: String, cursor: String) async throws -> Ycc_V1_GetSessionViewPageResponse {
        lock.withLock { _cursors.append(cursor) }
        guard let page = pages[cursor] else { throw YccError.rpc(message: "deadline exceeded") }
        return page
    }
    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] { [] }
    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }
    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        AsyncThrowingStream { $0.finish() }
    }
}

private final class IndexedPageSource: SessionTranscriptSource, @unchecked Sendable {
    let view: Ycc_V1_GetSessionViewResponse
    let page: Ycc_V1_GetSessionViewPageResponse
    var holdPage = false
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Ycc_V1_GetSessionViewPageResponse, Never>?
    private var _pageRequests = 0
    var pageRequests: Int { lock.lock(); defer { lock.unlock() }; return _pageRequests }

    init(view: Ycc_V1_GetSessionViewResponse, page: Ycc_V1_GetSessionViewPageResponse) {
        self.view = view
        self.page = page
    }
    var supportsIndexedSessionView: Bool { true }
    func getSessionView(project: String, sessionId: String) async throws -> Ycc_V1_GetSessionViewResponse { view }
    func getSessionViewPage(project: String, sessionId: String, cursor: String) async throws -> Ycc_V1_GetSessionViewPageResponse {
        guard holdPage else {
            recordPageRequest()
            return page
        }
        return await withCheckedContinuation { continuation in
            lock.lock()
            self.continuation = continuation
            _pageRequests += 1
            lock.unlock()
        }
    }
    private func recordPageRequest() {
        lock.lock()
        _pageRequests += 1
        lock.unlock()
    }
    func releasePage() {
        lock.lock()
        let pending = continuation
        continuation = nil
        lock.unlock()
        pending?.resume(returning: page)
    }
    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] { [] }
    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }
    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        AsyncThrowingStream { $0.finish() }
    }
}

/// Holds its first transcript request even after task cancellation, allowing a
/// stale completion to race a replacement live subscription deterministically.
private final class SuspendedTranscriptSource: SessionTranscriptSource, @unchecked Sendable {
    private let lock = NSLock()
    private var firstContinuation: CheckedContinuation<[Ycc_V1_Event], Error>?
    private var _transcriptCalls = 0
    private var _subscribeCalls = 0
    private var _terminations = 0

    var transcriptCalls: Int { locked { _transcriptCalls } }
    var subscribeCalls: Int { locked { _subscribeCalls } }
    var terminations: Int { locked { _terminations } }

    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] {
        let call = locked { () -> Int in
            _transcriptCalls += 1
            return _transcriptCalls
        }
        guard call == 1 else { return [] }
        return try await withCheckedThrowingContinuation { continuation in
            locked { firstContinuation = continuation }
        }
    }

    func finishFirst(with events: [Ycc_V1_Event]) {
        let continuation = locked { () -> CheckedContinuation<[Ycc_V1_Event], Error>? in
            defer { firstContinuation = nil }
            return firstContinuation
        }
        continuation?.resume(returning: events)
    }

    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }

    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        locked { _subscribeCalls += 1 }
        return AsyncThrowingStream { continuation in
            continuation.onTermination = { [weak self] _ in
                guard let self else { return }
                self.locked { self._terminations += 1 }
            }
        }
    }

    @discardableResult
    private func locked<T>(_ body: () -> T) -> T {
        lock.lock()
        defer { lock.unlock() }
        return body()
    }
}

/// A fake action source recording invocations, with an injectable error to
/// exercise the toast/`failed_precondition` paths. Also conforms to
/// ``SessionTranscriptSource`` (holding no stream open) so it can back a
/// view-model on its own.
private final class MockActionSource: SessionActionSource, SessionTranscriptSource, @unchecked Sendable {
    struct Call: Equatable {
        var kind: String
        var text: String = ""
        var optionIndex: Int = -1
        var batch: [String] = []  // "idx:<n>" or "text:<s>" per answer
    }

    private let lock = NSLock()
    private var _calls: [Call] = []
    var calls: [Call] { lock.lock(); defer { lock.unlock() }; return _calls }

    /// If set, the next matching action throws this error.
    var nextError: Error?
    /// Seeded transcript, so a test can put the model into a pending-question
    /// state before exercising an action.
    var transcript: [Ycc_V1_Event] = []

    private func record(_ call: Call) throws {
        lock.lock()
        _calls.append(call)
        let err = nextError
        nextError = nil
        lock.unlock()
        if let err { throw err }
    }

    func reopenSession(project: String, sessionId: String) async throws {
        try record(Call(kind: "reopen", text: project))
    }
    func sendInput(sessionId: String, text: String, images: [MessageImage]) async throws {
        try record(Call(kind: "send", text: text, batch: images.map { $0.mediaType }))
    }
    func answerQuestion(sessionId: String, text: String, optionIndex: Int) async throws {
        try record(Call(kind: "answer", text: text, optionIndex: optionIndex))
    }
    func answerQuestions(sessionId: String, answers: [(text: String, optionIndex: Int)]) async throws {
        let batch = answers.map { $0.optionIndex >= 0 ? "idx:\($0.optionIndex)" : "text:\($0.text)" }
        try record(Call(kind: "answerBatch", batch: batch))
    }
    func interrupt(sessionId: String) async throws { try record(Call(kind: "interrupt")) }
    func resume(sessionId: String) async throws { try record(Call(kind: "resume")) }
    func rolloverContext(sessionId: String) async throws { try record(Call(kind: "rollover")) }
    func stopSession(sessionId: String) async throws { try record(Call(kind: "stop")) }

    // SessionTranscriptSource — no stream held open.
    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] {
        transcript
    }
    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }
    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        AsyncThrowingStream { $0.finish() }
    }
}

/// An indexed live source whose SubscribeSessionView stream the test drives.
private final class KeepaliveStreamSource: SessionTranscriptSource, @unchecked Sendable {
    private var _view: Ycc_V1_GetSessionViewResponse
    private let lock = NSLock()
    private var continuation: AsyncThrowingStream<Ycc_V1_SessionViewUpdate, Error>.Continuation?
    private var _subscriptions: [(fromSeq: Int64, indexGeneration: Int64)] = []

    init(view: Ycc_V1_GetSessionViewResponse) { _view = view }

    var view: Ycc_V1_GetSessionViewResponse {
        get { lock.lock(); defer { lock.unlock() }; return _view }
        set { lock.lock(); _view = newValue; lock.unlock() }
    }
    var subscriptions: [(fromSeq: Int64, indexGeneration: Int64)] {
        lock.lock(); defer { lock.unlock() }; return _subscriptions
    }
    var isSubscribed: Bool { lock.lock(); defer { lock.unlock() }; return continuation != nil }
    /// Answers GetSessionViewDetail when set.
    var detail: (@Sendable (String) async -> Ycc_V1_SessionPresentationRow)?
    func send(_ update: Ycc_V1_SessionViewUpdate) {
        lock.lock()
        let continuation = continuation
        lock.unlock()
        continuation?.yield(update)
    }

    var supportsIndexedSessionView: Bool { true }
    func getSessionView(project: String, sessionId: String) async throws -> Ycc_V1_GetSessionViewResponse { view }
    func getSessionViewDetail(project: String, sessionId: String, rowId: String) async throws -> Ycc_V1_SessionPresentationRow {
        guard let detail else { throw YccError.notFound(message: "no detail") }
        return await detail(rowId)
    }
    func subscribeSessionView(sessionId: String, fromSeq: Int64, indexGeneration: Int64) -> AsyncThrowingStream<Ycc_V1_SessionViewUpdate, Error> {
        AsyncThrowingStream { continuation in
            lock.lock()
            self.continuation = continuation
            _subscriptions.append((fromSeq, indexGeneration))
            lock.unlock()
        }
    }
    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] { [] }
    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }
    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        AsyncThrowingStream { $0.finish() }
    }
}

/// An indexed source whose snapshots and subscriptions fail as scripted: each
/// GetSessionView pops one `snapshotErrors` entry, each SubscribeSessionView
/// pops one `subscriptionScripts` entry (updates, then an optional error);
/// with no script left a subscription stays open.
private final class ScriptedFailureSource: SessionTranscriptSource, @unchecked Sendable {
    let view: Ycc_V1_GetSessionViewResponse
    private let lock = NSLock()
    private var _snapshotErrors: [Error] = []
    private var _scripts: [(updates: [Ycc_V1_SessionViewUpdate], error: Error?)] = []
    private var _snapshots = 0
    private var _fromSeqs: [Int64] = []
    private var open: [AsyncThrowingStream<Ycc_V1_SessionViewUpdate, Error>.Continuation] = []

    init(view: Ycc_V1_GetSessionViewResponse) { self.view = view }

    var snapshotErrors: [Error] {
        get { locked { _snapshotErrors } }
        set { locked { _snapshotErrors = newValue } }
    }
    var subscriptionScripts: [(updates: [Ycc_V1_SessionViewUpdate], error: Error?)] {
        get { locked { _scripts } }
        set { locked { _scripts = newValue } }
    }
    var snapshots: Int { locked { _snapshots } }
    var fromSeqs: [Int64] { locked { _fromSeqs } }
    var isHoldingOpen: Bool { locked { !open.isEmpty } }

    var supportsIndexedSessionView: Bool { true }
    func getSessionView(project: String, sessionId: String) async throws -> Ycc_V1_GetSessionViewResponse {
        let error = locked { () -> Error? in
            _snapshots += 1
            return _snapshotErrors.isEmpty ? nil : _snapshotErrors.removeFirst()
        }
        if let error { throw error }
        return view
    }
    func subscribeSessionView(sessionId: String, fromSeq: Int64, indexGeneration: Int64) -> AsyncThrowingStream<Ycc_V1_SessionViewUpdate, Error> {
        let script = locked { () -> (updates: [Ycc_V1_SessionViewUpdate], error: Error?)? in
            _fromSeqs.append(fromSeq)
            return _scripts.isEmpty ? nil : _scripts.removeFirst()
        }
        return AsyncThrowingStream { continuation in
            guard let script else {
                self.locked { self.open.append(continuation) }
                return
            }
            for update in script.updates { continuation.yield(update) }
            continuation.finish(throwing: script.error)
        }
    }
    func getSessionTranscript(project: String, sessionId: String) async throws -> [Ycc_V1_Event] { [] }
    func getSessionAttachment(project: String, sessionId: String, attachmentId: String) async throws -> MessageImage {
        throw YccError.notFound(message: "attachment not found")
    }
    func subscribe(sessionId: String, fromSeq: Int64) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        AsyncThrowingStream { $0.finish() }
    }

    @discardableResult
    private func locked<T>(_ body: () -> T) -> T {
        lock.lock()
        defer { lock.unlock() }
        return body()
    }
}

/// Holds a detail response until the test opens it.
private final class DetailGate: @unchecked Sendable {
    private let lock = NSLock()
    private var waiter: CheckedContinuation<Void, Never>?
    private var opened = false
    var isWaiting: Bool { lock.lock(); defer { lock.unlock() }; return waiter != nil }
    func wait() async {
        await withCheckedContinuation { continuation in
            lock.lock()
            if opened { lock.unlock(); continuation.resume(); return }
            waiter = continuation
            lock.unlock()
        }
    }
    func open() {
        lock.lock()
        opened = true
        let waiter = waiter
        self.waiter = nil
        lock.unlock()
        waiter?.resume()
    }
}

private actor DelayRecorder {
    private var values: [UInt64] = []
    func record(_ value: UInt64) { values.append(value) }
    func snapshot() -> [UInt64] { values }
}

@MainActor
final class SessionViewModelTests: XCTestCase {
    private func event(_ seq: Int64, _ type: String, _ dataJson: String, actor: String = "coordinator") -> Ycc_V1_Event {
        var e = Ycc_V1_Event()
        e.seq = seq
        e.type = type
        e.dataJson = dataJson
        e.actor = actor
        return e
    }

    private func stream(_ events: [Ycc_V1_Event], thenThrow error: Error? = nil) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        AsyncThrowingStream { continuation in
            for e in events { continuation.yield(e) }
            if let error {
                continuation.finish(throwing: error)
            } else {
                continuation.finish()
            }
        }
    }

    private func waitUntil(_ condition: @escaping () -> Bool, timeout: TimeInterval = 3) async {
        let deadline = Date().addingTimeInterval(timeout)
        while !condition() && Date() < deadline {
            try? await Task.sleep(nanoseconds: 5_000_000)
        }
    }

    private var sampleEvents: [Ycc_V1_Event] {
        [
            event(1, "user_input", #"{"text":"hi"}"#, actor: "user"),
            event(2, "model_turn", #"{"text":"one"}"#),
            event(3, "tool_call", #"{"id":"a","name":"ls","args":"{}"}"#),
            event(4, "tool_result", #"{"id":"a","name":"ls","result":"done"}"#),
            event(5, "model_turn", #"{"text":"two"}"#),
        ]
    }

    func testPersistedModeLoadsTranscriptOnce() async {
        let source = MockSource()
        source.transcript = sampleEvents
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .persisted)

        vm.start()
        await waitUntil { vm.state == .finished }

        XCTAssertEqual(vm.state, .finished)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 5)
        // user bubble + model + tool + model = 4 rows.
        XCTAssertEqual(vm.rows.count, 4)
        XCTAssertTrue(source.recordedFromSeqs.isEmpty, "persisted mode holds no stream open")
    }

    func testIndexedPendingDetailLoadsWhenQuestionRowIsOutsideRecentPage() async {
        var state = Ycc_V1_SessionViewState()
        state.indexedThroughSeq = 20
        state.phase = "running"
        state.pendingRowID = "seq-4"
        state.pendingQuestionsTruncated = true
        var view = Ycc_V1_GetSessionViewResponse()
        view.state = state

        var detail = Ycc_V1_SessionPresentationRow()
        detail.id = "seq-4"
        detail.positionSeq = 4
        detail.updatedSeq = 4
        detail.events = [event(
            4, "question_asked",
            #"{"questions":[{"question":"first"},{"question":"second"}]}"#)]
        let source = IndexedPendingSource(view: view, detail: detail)
        let vm = SessionViewModel(source: source, sessionID: "indexed", mode: .persisted)

        vm.start()
        await waitUntil { vm.pendingQuestion?.questions.count == 2 }

        XCTAssertEqual(source.detailRequests, ["seq-4"])
        XCTAssertEqual(vm.pendingQuestion?.questions.map(\.prompt), ["first", "second"])
        XCTAssertTrue(vm.durableRows.isEmpty, "state-only detail must not inject an out-of-page row")
    }

    func testIndexedPendingDetailRetriesAFailedFetch() async {
        var state = Ycc_V1_SessionViewState()
        state.indexedThroughSeq = 20
        state.phase = "running"
        state.pendingRowID = "seq-4"
        state.pendingQuestionsTruncated = true
        var view = Ycc_V1_GetSessionViewResponse()
        view.state = state
        var detail = Ycc_V1_SessionPresentationRow()
        detail.id = "seq-4"
        detail.positionSeq = 4
        detail.updatedSeq = 4
        detail.events = [event(4, "question_asked", #"{"question":"long?","options":["a","b"]}"#)]
        let source = IndexedPendingSource(view: view, detail: detail)
        source.detailFailures = 2
        let vm = SessionViewModel(
            source: source, sessionID: "indexed", mode: .persisted,
            backoff: .init(initial: 1_000_000, maximum: 2_000_000))

        vm.start()
        await waitUntil { vm.pendingQuestion != nil }

        // A fetch that fails (e.g. one in flight while the app was suspended)
        // must not leave the question without answer controls.
        XCTAssertEqual(source.detailRequests, ["seq-4", "seq-4", "seq-4"])
        XCTAssertEqual(vm.pendingQuestion?.prompt, "long?")
        XCTAssertNil(vm.actionError, "a retried pending detail is not an action failure")
    }

    private func indexedPageFixture() -> (Ycc_V1_GetSessionViewResponse, Ycc_V1_GetSessionViewPageResponse) {
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 20
        view.state.lastEventTimestamp = "2026-09-01T12:00:00Z"
        view.state.pendingRowID = "seq-10"
        var question = Ycc_V1_SessionViewQuestion()
        question.prompt = "Proceed?"
        view.state.pendingQuestions = [question]
        view.earlierCursor = "older"
        var recent = Ycc_V1_SessionPresentationRow()
        recent.id = "seq-10"
        recent.positionSeq = 10
        recent.updatedSeq = 10
        recent.events = [event(10, "question_asked", #"{"question":"Proceed?"}"#)]
        view.rows = [recent]

        var page = Ycc_V1_GetSessionViewPageResponse()
        page.indexedThroughSeq = 20
        var old = Ycc_V1_SessionPresentationRow()
        old.id = "seq-2"
        old.positionSeq = 2
        old.updatedSeq = 2
        old.events = [event(2, "model_turn", #"{"text":"earlier"}"#)]
        page.rows = [old]
        return (view, page)
    }

    func testIndexedPagePublishesOrderedRowsWithoutLosingQuestionOrUnreadWatermark() async {
        let (view, page) = indexedPageFixture()
        let source = IndexedPageSource(view: view, page: page)
        let vm = SessionViewModel(source: source, sessionID: "paged", mode: .persisted)
        vm.start()
        await waitUntil { vm.state == .finished }
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-10"])
        XCTAssertEqual(vm.pendingQuestion?.prompt, "Proceed?")
        XCTAssertEqual(vm.lastEventTimestamp, view.state.lastEventTimestamp)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 20)
        vm.loadEarlierRows()
        await waitUntil { vm.durableRows.count == 2 }
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2", "seq-10"])
        XCTAssertEqual(vm.pendingQuestion?.prompt, "Proceed?")
        XCTAssertEqual(vm.lastEventTimestamp, view.state.lastEventTimestamp)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 20)
    }

    func testIndexedPageResponseFromStoppedGenerationCannotPrepend() async {
        let (view, page) = indexedPageFixture()
        let source = IndexedPageSource(view: view, page: page)
        source.holdPage = true
        let vm = SessionViewModel(source: source, sessionID: "paged", mode: .persisted)
        vm.start()
        await waitUntil { vm.state == .finished }
        vm.loadEarlierRows()
        await waitUntil { source.pageRequests == 1 }
        vm.stop()
        source.releasePage()
        try? await Task.sleep(nanoseconds: 50_000_000)
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-10"])
        XCTAssertEqual(vm.projection.lastPersistedSeq, 20)
    }

    func testSeekRowLoadsEarlierPagesUntilTheRowIsInstalled() async {
        func row(_ seq: Int64) -> Ycc_V1_SessionPresentationRow {
            var r = Ycc_V1_SessionPresentationRow()
            r.id = "seq-\(seq)"
            r.positionSeq = seq
            r.updatedSeq = seq
            r.events = [event(seq, "user_input", #"{"text":"m\#(seq)"}"#, actor: "user")]
            return r
        }
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 30
        view.earlierCursor = "c20"
        view.rows = [row(30)]
        var page20 = Ycc_V1_GetSessionViewPageResponse()
        page20.indexedThroughSeq = 30
        page20.rows = [row(20)]
        page20.earlierCursor = "c10"
        var page10 = Ycc_V1_GetSessionViewPageResponse()
        page10.indexedThroughSeq = 30
        page10.rows = [row(10)]
        let source = CursorPageSource(view: view, pages: ["c20": page20, "c10": page10])
        let vm = SessionViewModel(source: source, sessionID: "seek", mode: .persisted)
        vm.start()
        await waitUntil { vm.state == .finished }

        let found = await vm.seekRow("seq-10")
        XCTAssertEqual(found, .found)
        XCTAssertEqual(vm.visibleDurableRows.map(\.id), ["seq-10", "seq-20", "seq-30"])
        XCTAssertEqual(source.cursors, ["c20", "c10"])

        let missing = await vm.seekRow("seq-99")
        XCTAssertEqual(missing, .missing, "the whole history is loaded")
        XCTAssertEqual(source.cursors.count, 2)
    }

    func testSeekRowStopsWhenAnEarlierPageFails() async {
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 30
        view.earlierCursor = "c20"
        let source = CursorPageSource(view: view, pages: [:])
        let vm = SessionViewModel(source: source, sessionID: "seek", mode: .persisted)
        vm.start()
        await waitUntil { vm.state == .finished }
        let result = await vm.seekRow("seq-10")
        XCTAssertEqual(result, .failed)
        XCTAssertNotNil(vm.actionError)
        XCTAssertEqual(source.cursors, ["c20"])
    }

    func testSeekOpeningPromptLoadsBackToTheStartAndFindsTheFirstUserMessage() async {
        func row(_ seq: Int64, _ type: String, _ json: String, actor: String) -> Ycc_V1_SessionPresentationRow {
            var r = Ycc_V1_SessionPresentationRow()
            r.id = "seq-\(seq)"
            r.positionSeq = seq
            r.updatedSeq = seq
            r.events = [event(seq, type, json, actor: actor)]
            return r
        }
        func user(_ seq: Int64) -> Ycc_V1_SessionPresentationRow {
            row(seq, "user_input", #"{"text":"m\#(seq)"}"#, actor: "user")
        }
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 30
        view.earlierCursor = "c20"
        view.rows = [user(30)]
        var page20 = Ycc_V1_GetSessionViewPageResponse()
        page20.indexedThroughSeq = 30
        page20.rows = [user(20)]
        page20.earlierCursor = "c10"
        var page10 = Ycc_V1_GetSessionViewPageResponse()
        page10.indexedThroughSeq = 30
        // A lifecycle row precedes the opening prompt.
        page10.rows = [
            row(5, "session_started", #"{"mode":"chat"}"#, actor: "daemon"),
            user(10),
        ]
        let source = CursorPageSource(view: view, pages: ["c20": page20, "c10": page10])
        let vm = SessionViewModel(source: source, sessionID: "start", mode: .persisted)
        vm.start()
        await waitUntil { vm.state == .finished }
        XCTAssertFalse(vm.hasLoadedStart)

        // A later user message is already loaded; only the start decides.
        let seek = await vm.seekOpeningPrompt()
        XCTAssertEqual(seek.result, .found)
        XCTAssertEqual(seek.rowID, "seq-10")
        XCTAssertTrue(vm.hasLoadedStart)
        XCTAssertEqual(vm.visibleDurableRows.map(\.id), ["seq-5", "seq-10", "seq-20", "seq-30"])
        XCTAssertEqual(source.cursors, ["c20", "c10"])

        let again = await vm.seekOpeningPrompt()
        XCTAssertEqual(again.rowID, "seq-10")
        XCTAssertEqual(source.cursors.count, 2, "a loaded start needs no fetch")

        let cancelled = await vm.seekOpeningPrompt(while: { false })
        XCTAssertEqual(cancelled.result, .cancelled)
        XCTAssertNil(cancelled.rowID)
    }

    func testSeekOpeningPromptFallsBackToTheFirstRowAndReportsPageFailure() async {
        var system = Ycc_V1_SessionPresentationRow()
        system.id = "seq-1"
        system.positionSeq = 1
        system.updatedSeq = 1
        system.events = [event(1, "session_started", #"{"mode":"work"}"#, actor: "daemon")]
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 1
        view.rows = [system]
        let vm = SessionViewModel(
            source: CursorPageSource(view: view, pages: [:]), sessionID: "no-prompt", mode: .persisted)
        vm.start()
        await waitUntil { vm.state == .finished }
        let seek = await vm.seekOpeningPrompt()
        XCTAssertEqual(seek.result, .found)
        XCTAssertEqual(seek.rowID, "seq-1")

        func userRow(_ seq: Int64) -> Ycc_V1_SessionPresentationRow {
            var r = Ycc_V1_SessionPresentationRow()
            r.id = "seq-\(seq)"
            r.positionSeq = seq
            r.updatedSeq = seq
            r.events = [event(seq, "user_input", #"{"text":"m\#(seq)"}"#, actor: "user")]
            return r
        }
        var paged = Ycc_V1_GetSessionViewResponse()
        paged.state.indexedThroughSeq = 30
        paged.earlierCursor = "c20"
        paged.rows = [userRow(30)]
        var page20 = Ycc_V1_GetSessionViewPageResponse()
        page20.indexedThroughSeq = 30
        page20.rows = [userRow(20)]
        page20.earlierCursor = "c10"
        // The page before it fails: nothing is installed, so nothing moves.
        let failing = CursorPageSource(view: paged, pages: ["c20": page20])
        let failingVM = SessionViewModel(source: failing, sessionID: "fail", mode: .persisted)
        failingVM.start()
        await waitUntil { failingVM.state == .finished }
        let failed = await failingVM.seekOpeningPrompt()
        XCTAssertEqual(failed.result, .failed)
        XCTAssertNil(failed.rowID)
        XCTAssertNotNil(failingVM.actionError)
        XCTAssertEqual(failing.cursors, ["c20", "c10"])
        XCTAssertEqual(failingVM.durableRows.map(\.id), ["seq-30"], "a partial history is not installed")
        XCTAssertFalse(failingVM.hasLoadedStart)
    }

    func testSeekOpeningPromptMountsTheStartOfALegacyTranscript() async {
        let source = MockSource()
        source.transcript = [event(1, "session_started", #"{"mode":"chat"}"#, actor: "daemon")]
            + (2...401).map { event(Int64($0), "user_input", #"{"text":"m\#($0)"}"#, actor: "user") }
        let vm = SessionViewModel(source: source, sessionID: "legacy", mode: .persisted)
        vm.start()
        await waitUntil { vm.state == .finished }
        XCTAssertEqual(vm.visibleDurableRows.count, 200, "only the recent page is mounted")
        let seek = await vm.seekOpeningPrompt()
        XCTAssertEqual(seek.result, .found)
        let first = vm.durableRows.first { if case .userMessage = $0.kind { return true }; return false }
        XCTAssertEqual(seek.rowID, first?.id)
        XCTAssertEqual(vm.visibleDurableRows.first?.id, first?.id, "mounted from the opening prompt")
    }

    func testRevisitRequiresTheLoadedTurnAndInactiveSession() async {
        let reply = event(4, "session_idle", #"{"report":"Finished"}"#)
        for (tail, eligible) in [
            ([Ycc_V1_Event](), true),
            ([event(5, "resumed", "{}")], false),
            ([event(5, "interrupted", "{}")], false),
            ([event(5, "question_asked", #"{"prompt":"Proceed?"}"#)], false),
            ([event(5, "session_idle", #"{"report":"Progress","awaiting_jobs":true}"#)], false),
            ([event(5, "session_forked", #"{"parent":"original"}"#)], false),
        ] {
            let source = MockSource()
            source.transcript = [reply] + tail
            let vm = SessionViewModel(source: source, sessionID: "reply", mode: .persisted)
            XCTAssertFalse(vm.showsRevisitTurn(4), "no transcript yet")
            vm.start()
            await waitUntil { vm.state == .finished }
            XCTAssertEqual(vm.showsRevisitTurn(4), eligible)
            XCTAssertFalse(vm.showsRevisitTurn(6), "list ahead of the loaded reply")
        }
    }

    func testRevisitTracksLatestIndexedTurnAcrossCoalescedReplies() async {
        func row(_ events: Ycc_V1_Event...) -> Ycc_V1_SessionPresentationRow {
            var row = Ycc_V1_SessionPresentationRow()
            row.positionSeq = events.first!.seq
            row.id = "seq-\(row.positionSeq)"
            row.updatedSeq = events.last!.seq
            row.events = events
            return row
        }
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.phase = "idle"
        view.state.indexedThroughSeq = 4
        view.rows = [row(event(4, "session_idle", #"{"report":"First"}"#))]
        let source = KeepaliveStreamSource(view: view)
        let actions = MockActionSource()
        let vm = SessionViewModel(source: source, actions: actions, sessionID: "replies",
                                  mode: .live, publishInterval: 0)
        vm.start()
        defer { vm.stop() }
        await waitUntil { source.isSubscribed && vm.hasCompletedInitialReplay }
        XCTAssertTrue(vm.showsRevisitTurn(4))

        var update = Ycc_V1_SessionViewUpdate()
        update.seq = 10
        update.state = view.state
        update.state.indexedThroughSeq = 10
        update.upsertedRows = [
            row(event(5, "model_turn", #"{"text":"Intermediate output"}"#)),
            row(event(6, "session_idle", #"{"report":"Second"}"#)),
            row(event(7, "model_turn", #"{"text":"Third"}"#), event(8, "session_idle", #"{"report":"Third"}"#)),
            row(event(9, "session_notice", #"{"text":"Unrelated notice"}"#)),
            row(event(10, "session_error", #"{"msg":"Background error"}"#, actor: "helper")),
        ]
        source.send(update)
        await waitUntil { vm.projection.lastPersistedSeq == 10 }
        XCTAssertEqual(vm.phase, .idle, "the phase stayed idle across the burst")
        XCTAssertEqual(vm.visibleFinishedTurnEndSeq, 8, "reconciliation can see the new finish despite unchanged flags")
        XCTAssertFalse(vm.showsRevisitTurn(4), "the cached summary names a historical reply")
        XCTAssertFalse(vm.showsRevisitTurn(5), "a model message isn't a turn end")
        XCTAssertFalse(vm.showsRevisitTurn(6), "the intermediate reply is already superseded")
        XCTAssertFalse(vm.showsRevisitTurn(7), "the stable row position isn't the turn end")
        XCTAssertFalse(vm.showsRevisitTurn(9), "a system notice isn't a turn end")
        XCTAssertFalse(vm.showsRevisitTurn(10), "subagent errors aren't coordinator turn ends")
        XCTAssertTrue(vm.showsRevisitTurn(8))

        actions.nextError = YccError.rpc(message: "send failed")
        await vm.send(text: "follow-up")
        XCTAssertEqual(vm.pendingUserMessages.first?.status, .failed("send failed"))
        XCTAssertTrue(vm.showsRevisitTurn(8), "a failed provisional send doesn't hide Done")
    }

    func testInitialReplayReadinessWaitsForInstalledHistory() async {
        let source = SuspendedTranscriptSource()
        let vm = SessionViewModel(source: source, sessionID: "delayed", mode: .persisted)
        XCTAssertFalse(vm.hasCompletedInitialReplay)
        vm.start()
        await waitUntil { source.transcriptCalls == 1 }
        XCTAssertFalse(vm.hasCompletedInitialReplay, "spinner-era layout is not the transcript")
        let history = (1...601).map {
            event(Int64($0), "user_input", #"{"text":"history"}"#, actor: "user")
        }
        source.finishFirst(with: history)
        await waitUntil { vm.hasCompletedInitialReplay }
        XCTAssertTrue(vm.hasCompletedInitialReplay)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 601)
        XCTAssertEqual(vm.visibleDurableRows.count, 200, "readiness and the page publish together")
        vm.loadEarlierRows()
        vm.start()
        await waitUntil { vm.state == .finished }
        XCTAssertTrue(vm.hasCompletedInitialReplay, "later loads must not recreate the scroll view")
        XCTAssertEqual(vm.visibleDurableRows.count, 400)
    }

    func testCancelledInitialLoadCannotInstallTranscriptLayout() async {
        let source = SuspendedTranscriptSource()
        let vm = SessionViewModel(source: source, sessionID: "cancelled", mode: .persisted)
        vm.start()
        await waitUntil { source.transcriptCalls == 1 }
        vm.stop()
        source.finishFirst(with: sampleEvents)
        try? await Task.sleep(nanoseconds: 20_000_000)
        XCTAssertFalse(vm.hasCompletedInitialReplay)
        XCTAssertTrue(vm.durableRows.isEmpty)
    }

    func testEmptyInitialReplayStillInstallsTranscript() async {
        let vm = SessionViewModel(source: MockSource(), sessionID: "empty", mode: .live)
        vm.start()
        await waitUntil { vm.state == .finished }
        XCTAssertTrue(vm.hasCompletedInitialReplay)
        XCTAssertTrue(vm.durableRows.isEmpty)
        vm.reconnect()
        await waitUntil { vm.state == .finished }
        XCTAssertTrue(vm.hasCompletedInitialReplay)
        vm.stop()
    }

    func testLargeReplayPagesPresentationWithoutTruncatingProjection() async {
        let source = MockSource()
        source.transcript = [event(1, "question_asked", #"{"prompt":"Proceed?","options":["yes","no"]}"#)]
        source.transcript += (2...15_000).map {
            event(Int64($0), "user_input", #"{"text":"history"}"#, actor: "user")
        }
        let vm = SessionViewModel(source: source, sessionID: "large", mode: .persisted)
        vm.start()
        await waitUntil({ vm.state == .finished }, timeout: 10)

        XCTAssertEqual(vm.state, .finished)
        XCTAssertEqual(vm.durableRows.count, 15_000)
        XCTAssertEqual(vm.visibleDurableRows.count, 200)
        XCTAssertEqual(vm.visibleDurableRows.first?.seq, 14_801)
        XCTAssertEqual(vm.visibleDurableRows.last?.seq, 15_000)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 15_000)
        XCTAssertNotNil(vm.pendingQuestion, "a hidden question must still drive the banner")
        XCTAssertEqual(vm.transcriptRevision, 1, "history must publish atomically")

        let firstPageIDs = vm.visibleDurableRows.map(\.id)
        vm.loadEarlierRows()
        XCTAssertEqual(vm.visibleDurableRows.count, 400)
        XCTAssertEqual(vm.visibleDurableRows.suffix(200).map(\.id), firstPageIDs)
        while vm.earlierRowCount > 0 { vm.loadEarlierRows() }
        vm.loadEarlierRows() // Already at the beginning.
        XCTAssertEqual(vm.visibleDurableRows.count, 15_000)
        XCTAssertEqual(vm.visibleDurableRows.first?.seq, 1)

        vm.start() // Reloading the same persisted view must retain its chosen window.
        await waitUntil({ vm.state == .finished }, timeout: 10)
        XCTAssertEqual(vm.earlierRowCount, 0)
        XCTAssertEqual(vm.durableRows.count, 15_000)
    }

    func testPagedHistoryKeepsItsAnchorAndHiddenToolPairingAcrossLiveReconnect() async {
        let source = MockSource()
        source.transcript = [event(1, "tool_call", #"{"id":"old","name":"Read","args":"{}"}"#)]
        source.transcript += (2...601).map {
            event(Int64($0), "user_input", #"{"text":"history"}"#, actor: "user")
        }
        let (events, continuation) = AsyncThrowingStream<Ycc_V1_Event, Error>.makeStream()
        source.streams = [events, AsyncThrowingStream { _ in }]
        let vm = SessionViewModel(source: source, sessionID: "large", mode: .live)
        vm.start()
        await waitUntil { vm.state == .streaming }
        XCTAssertEqual(source.recordedFromSeqs, [601])
        vm.loadEarlierRows()
        let hiddenCount = vm.earlierRowCount
        let anchor = vm.visibleDurableRows.first?.id

        let result = event(602, "tool_result", #"{"id":"old","name":"Read","result":"done"}"#)
        let message = event(603, "model_turn", #"{"text":"latest"}"#)
        continuation.yield(result)
        continuation.yield(message)
        await waitUntil { vm.projection.lastPersistedSeq == 603 }
        XCTAssertEqual(vm.earlierRowCount, hiddenCount)
        XCTAssertEqual(vm.visibleDurableRows.first?.id, anchor)
        var expected = SessionProjection()
        expected.apply(source.transcript + [result, message])
        XCTAssertEqual(vm.durableRows, expected.durableRows, "hidden calls still receive results")

        vm.reconnect()
        await waitUntil { source.recordedFromSeqs.count == 2 }
        XCTAssertEqual(source.recordedFromSeqs, [601, 603])
        XCTAssertEqual(vm.earlierRowCount, hiddenCount)
        XCTAssertEqual(vm.visibleDurableRows.first?.id, anchor)
        vm.stop()
        continuation.finish()
    }

    /// Reopening a live session whose transcript already contains an answered
    /// `ask_user` must never expose an intermediate pending-question state (the
    /// bug: the answer sheet flashed open, then dismissed, during per-event
    /// replay). The catch-up is a one-shot transcript fetch folded atomically,
    /// and the stream subscribes from the caught-up seq — so replay never comes
    /// through the stream at all.
    func testLiveStartCatchesUpAtomicallyViaTranscript() async {
        let source = MockSource()
        source.transcript = [
            event(1, "user_input", #"{"text":"hi"}"#, actor: "user"),
            event(2, "question_asked", #"{"prompt":"Proceed?","options":["yes","no"]}"#),
            event(3, "question_answered", #"{"answer":"yes"}"#),
            event(4, "model_turn", #"{"text":"done"}"#),
        ]
        // The live stream stays open and yields nothing new.
        source.streams = [AsyncThrowingStream { _ in }]
        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 1_000_000, maximum: 2_000_000)
        )

        vm.start()
        await waitUntil { source.recordedFromSeqs.count == 1 }

        // Caught up: the answered question is folded, nothing pending.
        XCTAssertNil(vm.pendingQuestion)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 4)
        // The subscribe starts AFTER the transcript — replay never streams, so
        // no per-event intermediate state was ever observable.
        XCTAssertEqual(source.recordedFromSeqs, [4])
        vm.stop()
    }

    func testLiveStartRetriesTranscriptWithoutStreamingUnboundedHistory() async {
        let source = MockSource()
        let history = (1...601).map {
            event(Int64($0), "user_input", #"{"text":"history"}"#, actor: "user")
        }
        source.transcriptResults = [
            .failure(YccError.rpc(message: "boom")),
            .failure(YccError.rpc(message: "still offline")),
            .success(history),
        ]
        source.streams = [stream([])]
        let delays = DelayRecorder()
        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 1_000_000, maximum: 2_000_000),
            sleep: { await delays.record($0) }
        )

        vm.start()
        await waitUntil { vm.state == .finished }

        XCTAssertEqual(vm.state, .finished)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 601)
        XCTAssertEqual(vm.durableRows.count, 601)
        XCTAssertEqual(vm.visibleDurableRows.count, 200)
        XCTAssertEqual(source.transcriptRequestCount, 3)
        XCTAssertEqual(source.recordedFromSeqs, [601], "never replay a failed bulk load event-by-event")
        let recordedDelays = await delays.snapshot()
        XCTAssertEqual(recordedDelays, [1_000_000, 2_000_000])
    }

    func testUnauthorizedStreamStopsAndRequestsSharedAuthenticationReset() async {
        let source = MockSource()
        source.streams = [stream([], thenThrow: YccError.unauthorized)]
        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 1_000_000, maximum: 2_000_000)
        )

        vm.start()
        await waitUntil { vm.unauthorized }

        XCTAssertTrue(vm.unauthorized)
        XCTAssertEqual(vm.state, .failed("unauthorized"))
        XCTAssertFalse(vm.isAwaitingAgentActivity)
        XCTAssertEqual(source.recordedFromSeqs, [0])
        vm.reconnect()
        try? await Task.sleep(nanoseconds: 20_000_000)
        XCTAssertEqual(source.recordedFromSeqs, [0], "rotated credentials must not reconnect forever")
    }

    func testNotFoundLiveSessionBecomesPersistedWhenHistoryExists() async {
        let source = MockSource()
        let history = sampleEvents
        source.transcriptResults = [.success(history), .success(history)]
        source.streams = [stream([], thenThrow: YccError.notFound(message: "live session not found"))]
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .live)

        vm.start()
        await waitUntil { vm.mode == .persisted && vm.state == .finished }

        XCTAssertEqual(vm.mode, .persisted)
        XCTAssertEqual(vm.state, .finished)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 5)
        XCTAssertEqual(vm.rows.count, 4)
        XCTAssertEqual(source.transcriptRequestCount, 2)
        XCTAssertEqual(source.recordedFromSeqs, [5])
    }

    func testNotFoundLiveSessionWithoutPersistedHistoryFailsWithoutRetry() async {
        let source = MockSource()
        source.transcriptResults = [.success([]), .success([])]
        source.streams = [stream([], thenThrow: YccError.notFound(message: "live session not found"))]
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .live)

        vm.start()
        await waitUntil { vm.state == .failed("session history not found") }

        XCTAssertEqual(vm.mode, .live)
        XCTAssertEqual(source.transcriptRequestCount, 2)
        XCTAssertEqual(source.recordedFromSeqs, [0])
    }

    func testRepeatedTransientFlapsResumeWithoutDuplicateRows() async {
        let source = MockSource()
        let all = sampleEvents
        source.streams = [
            stream([all[0]], thenThrow: YccError.rpc(message: "drop one")),
            stream([all[0], all[1]], thenThrow: YccError.rpc(message: "drop two")),
            stream(Array(all[1...])),
        ]
        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 1, maximum: 2),
            sleep: { _ in }
        )

        vm.start()
        await waitUntil { vm.state == .finished }

        XCTAssertEqual(source.recordedFromSeqs, [0, 1, 2])
        XCTAssertEqual(vm.projection.lastPersistedSeq, 5)
        var expected = SessionProjection()
        expected.apply(all)
        XCTAssertEqual(vm.rows, expected.rows)
    }

    func testHealthyEventResetsReconnectBackoff() async {
        let source = MockSource()
        source.streams = [
            stream([], thenThrow: YccError.rpc(message: "drop one")),
            stream([], thenThrow: YccError.rpc(message: "drop two")),
            stream([event(1, "model_turn", #"{"text":"healthy"}"#)],
                   thenThrow: YccError.rpc(message: "drop three")),
            stream([]),
        ]
        let delays = DelayRecorder()
        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 10, maximum: 40),
            sleep: { await delays.record($0) }
        )

        vm.start()
        await waitUntil { vm.state == .finished }

        let recordedDelays = await delays.snapshot()
        XCTAssertEqual(recordedDelays, [10, 20, 10])
        XCTAssertEqual(source.recordedFromSeqs, [0, 0, 0, 1])
    }

    func testCancellationStopsWithoutRetryingOrLeavingTransientPresentation() async {
        let source = MockSource()
        let cancellation = YccClient.mapSessionTransport(
            ConnectError(code: .canceled, message: "cancelled"))
        source.streams = [stream([], thenThrow: cancellation)]
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .live)

        vm.start()
        // `.idle` is also the initial state; wait for the subscription to have
        // been attempted and cancelled, not merely for the model to be untouched.
        await waitUntil { source.recordedFromSeqs == [0] && vm.state == .idle }

        XCTAssertEqual(vm.state, .idle)
        XCTAssertFalse(vm.isAwaitingAgentActivity)
        XCTAssertTrue(vm.liveTails.isEmpty)
        XCTAssertEqual(source.recordedFromSeqs, [0])
    }

    func testStaleTranscriptCannotClearReplacementStreamTask() async {
        let source = SuspendedTranscriptSource()
        let actions = MockActionSource()
        let vm = SessionViewModel(
            source: source, actions: actions, sessionID: "s1", mode: .persisted)

        vm.start()
        await waitUntil { source.transcriptCalls == 1 }
        let reopened = await vm.reopenForInteraction()
        XCTAssertTrue(reopened)
        await waitUntil { source.subscribeCalls == 1 }

        source.finishFirst(with: [event(99, "model_turn", #"{"text":"stale"}"#)])
        try? await Task.sleep(nanoseconds: 20_000_000)
        XCTAssertEqual(vm.projection.lastPersistedSeq, 0, "cancelled fetch must not overwrite the live replacement")

        vm.start()
        try? await Task.sleep(nanoseconds: 20_000_000)
        XCTAssertEqual(source.subscribeCalls, 1, "stale cleanup must not clear the replacement task handle")

        vm.stop()
        await waitUntil { source.terminations == 1 }
        XCTAssertEqual(source.terminations, 1, "stop must cancel the active replacement subscription")
    }

    func testTerminalTransportFailureDoesNotReconnectOrLeaveTransientPresentation() async {
        let source = MockSource()
        let delta = event(0, "turn_delta", #"{"text":"partial"}"#)
        let terminal = YccClient.mapSessionTransport(
            ConnectError(code: .invalidArgument, message: "cannot subscribe"))
        source.streams = [stream([delta], thenThrow: terminal)]
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .live)

        vm.start()
        await waitUntil { vm.state == .failed("cannot subscribe") }

        XCTAssertFalse(vm.isAwaitingAgentActivity)
        XCTAssertTrue(vm.liveTails.isEmpty)
        XCTAssertEqual(source.recordedFromSeqs, [0])
    }

    func testPacedLiveTailUsesSeparateRevisionAndAppendHints() async {
        let source = MockSource()
        let (updates, continuation) = AsyncThrowingStream<Ycc_V1_Event, Error>.makeStream()
        source.streams = [updates]
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .live,
                                  publishInterval: 0, pacesLiveTails: true)
        defer { vm.stop(); continuation.finish() }
        vm.start()
        continuation.yield(event(0, "turn_delta", #"{"text":"seed"}"#))
        await waitUntil { vm.liveTail != nil }
        XCTAssertEqual(vm.liveTail?.kind, .liveTail(text: "seed"))
        XCTAssertEqual(vm.liveRevealRevision, 0)

        let target = "seed" + String(repeating: "x", count: 1000)
        continuation.yield(event(0, "turn_delta", "{\"text\":\"\(target)\"}"))
        await waitUntil { vm.projection.liveTail?.kind == .liveTail(text: target) }
        let transcriptRevision = vm.transcriptRevision
        let revealRevision = vm.liveRevealRevision
        let previous = vm.liveTail
        XCTAssertNotEqual(previous?.kind, .liveTail(text: target))
        await waitUntil { vm.liveRevealRevision > revealRevision }
        XCTAssertEqual(vm.transcriptRevision, transcriptRevision,
                       "reveal frames must not trigger snapshot/replay refetch")
        guard case .liveTail(let text)? = vm.liveTail?.kind else {
            return XCTFail("expected a paced tail")
        }
        XCTAssertTrue(target.hasPrefix(text))
        XCTAssertGreaterThan(text.count, 4)
        let base = vm.liveTail?.liveAppendBaseUTF8 ?? -1
        XCTAssertGreaterThanOrEqual(base, 4)
        XCTAssertEqual(String(target.prefix(max(0, base))) + (vm.liveTail?.liveAppend ?? ""), text)
        await waitUntil { vm.liveTail?.kind == .liveTail(text: target) }
        XCTAssertEqual(vm.liveTail?.kind, .liveTail(text: target))
        XCTAssertEqual(vm.transcriptRevision, transcriptRevision)

        continuation.yield(event(1, "model_turn", "{\"text\":\"\(target)\"}"))
        await waitUntil { vm.liveTails.isEmpty }
        let finalRevision = vm.liveRevealRevision
        try? await Task.sleep(nanoseconds: 40_000_000)
        XCTAssertEqual(vm.liveRevealRevision, finalRevision)
        XCTAssertEqual(vm.durableRows.last?.kind, .modelMessage(text: target))
    }

    func testPacedTailClearsWhenReconnectReplayEndsTurn() async {
        let source = MockSource()
        let (updates, continuation) = AsyncThrowingStream<Ycc_V1_Event, Error>.makeStream()
        source.streams = [updates, AsyncThrowingStream { _ in }]
        source.transcriptResults = [
            .success([]),
            .success([event(1, "model_turn", #"{"text":"completed"}"#)])
        ]
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .live,
                                  publishInterval: 0, pacesLiveTails: true)
        defer { vm.stop(); continuation.finish() }
        vm.start()
        continuation.yield(event(0, "turn_delta", #"{"text":"partial"}"#))
        await waitUntil { vm.liveTail != nil }
        XCTAssertEqual(vm.liveTail?.kind, .liveTail(text: "partial"))

        vm.reconnect()
        await waitUntil { vm.projection.lastPersistedSeq == 1 }
        XCTAssertEqual(vm.durableRows.last?.kind, .modelMessage(text: "completed"))
        XCTAssertTrue(vm.projection.liveTails.isEmpty)
        XCTAssertTrue(vm.liveTails.isEmpty, "replay must remove the old paced mirror even after a reset")
        vm.stop()
        XCTAssertTrue(vm.liveTails.isEmpty)
    }

    func testTranscriptRevisionTracksStreamEventsWithoutComparingRows() async {
        let source = MockSource()
        var first = Ycc_V1_Event()
        first.type = "turn_delta"
        first.transient = true
        first.dataJson = #"{"text":"a"}"#
        var second = first
        second.dataJson = #"{"text":"a much longer snapshot"}"#
        source.streams = [AsyncThrowingStream { continuation in
            continuation.yield(first)
            continuation.yield(second)
        }]
        let vm = SessionViewModel(source: source, sessionID: "s1", mode: .live)

        vm.start()
        // Each streamed event is its own main-actor job, and SwiftUI runs one
        // update per observable write from a distinct job. A burst therefore
        // publishes once so the transcript never updates twice in one frame.
        await waitUntil { vm.transcriptRevision == 1 }

        XCTAssertEqual(vm.transcriptRevision, 1)
        XCTAssertEqual(vm.durableRows, [])
        guard case .liveTail(let text)? = vm.liveTail?.kind else {
            return XCTFail("expected the last live-tail snapshot")
        }
        XCTAssertEqual(text, "a much longer snapshot")
        vm.stop()
    }

    func testReconnectClearsStaleLiveTailBeforeNewEvents() async {
        let source = MockSource()
        // Stream 1: a durable user_input then a streaming turn_delta, then a drop.
        let dropStream = AsyncThrowingStream<Ycc_V1_Event, Error> { continuation in
            continuation.yield(self.event(1, "user_input", #"{"text":"hi"}"#, actor: "user"))
            var delta = Ycc_V1_Event()
            delta.seq = 0
            delta.type = "turn_delta"
            delta.actor = "implementer-1"
            delta.transient = true
            delta.dataJson = #"{"text":"partial implementation"}"#
            continuation.yield(delta)
            delta.actor = "reviewer-1"
            delta.dataJson = #"{"text":"partial review"}"#
            continuation.yield(delta)
            continuation.finish(throwing: YccError.rpc(message: "dropped"))
        }
        // Stream 2: stays open (never yields) so we can observe the state right
        // after reconnect subscribes but before any new event arrives.
        let openStream = AsyncThrowingStream<Ycc_V1_Event, Error> { _ in }
        source.streams = [dropStream, openStream]

        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 1_000_000, maximum: 2_000_000)
        )

        vm.start()
        // Wait until the reconnect has subscribed a second time.
        await waitUntil { source.recordedFromSeqs.count == 2 }

        // Every stale actor tail from before the drop must be gone even though no
        // new delta/model_turn has arrived on the reconnected stream.
        XCTAssertTrue(vm.projection.liveTails.isEmpty)
        XCTAssertEqual(vm.projection.durableRows.count, 1, "the durable user bubble survives")
        // Reconnect resumes from the last persisted seq (the user_input at 1).
        XCTAssertEqual(source.recordedFromSeqs, [0, 1])
        vm.stop()
    }

    func testStartAfterCleanFinishRestarts() async {
        let source = MockSource()
        source.streams = [
            stream([event(1, "model_turn", #"{"text":"one"}"#)]),  // clean close
            stream([event(2, "model_turn", #"{"text":"two"}"#)]),  // restart delivers more
        ]
        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 1_000_000, maximum: 2_000_000)
        )

        vm.start()
        await waitUntil { vm.state == .finished }
        XCTAssertEqual(vm.projection.lastPersistedSeq, 1)

        // A plain start() after a clean finish must not be a silent no-op.
        vm.start()
        await waitUntil { vm.projection.lastPersistedSeq == 2 }
        XCTAssertEqual(vm.projection.lastPersistedSeq, 2)
        XCTAssertEqual(source.recordedFromSeqs, [0, 1])
        vm.stop()
    }

    func testReconnectAfterCleanFinishReSubscribesFromCursor() async {
        let source = MockSource()
        let all = sampleEvents
        source.streams = [
            stream(Array(all.prefix(3))),   // clean close after seq 3
            stream(Array(all.suffix(2))),   // foreground reconnect delivers rest
        ]
        let vm = SessionViewModel(
            source: source,
            sessionID: "s1",
            mode: .live,
            backoff: .init(initial: 1_000_000, maximum: 2_000_000)
        )

        vm.start()
        await waitUntil { vm.state == .finished }
        XCTAssertEqual(vm.projection.lastPersistedSeq, 3)

        // App foregrounded → reconnect from the last persisted seq.
        vm.reconnect()
        await waitUntil { vm.projection.lastPersistedSeq == 5 }

        XCTAssertEqual(vm.projection.lastPersistedSeq, 5)
        XCTAssertEqual(source.recordedFromSeqs, [0, 3])
        vm.stop()
    }

    // MARK: - Interactive actions (task 0183)

    private func actionVM(_ actions: MockActionSource) -> SessionViewModel {
        // Pass the same object as both source and actions; it holds no stream.
        SessionViewModel(source: actions, actions: actions, sessionID: "s1", mode: .live)
    }

    func testSendPassesThroughTrimmed() async {
        let actions = MockActionSource()
        let vm = actionVM(actions)
        await vm.send(text: "  hello  ")
        XCTAssertEqual(actions.calls, [.init(kind: "send", text: "hello")])
        XCTAssertTrue(vm.isAwaitingAgentActivity)
        XCTAssertNil(vm.actionError)
    }

    func testNewLiveSessionShowsWorkingBeforeFirstEvent() {
        let actions = MockActionSource()
        let vm = actionVM(actions)

        XCTAssertFalse(vm.isAwaitingAgentActivity)
        vm.start()
        XCTAssertTrue(vm.isAwaitingAgentActivity)
        vm.stop()
    }

    func testUserEchoKeepsWorkingUntilAgentActivityArrives() async {
        // Feed events one at a time so the receipt echo can be observed before
        // the first meaningful agent event.
        let source = MockSource()
        var continuation: AsyncThrowingStream<Ycc_V1_Event, Error>.Continuation!
        let eventStream = AsyncThrowingStream<Ycc_V1_Event, Error> {
            continuation = $0
        }
        source.streams = [eventStream]
        let vm = SessionViewModel(source: source, sessionID: "s2", mode: .live)
        vm.start()
        await waitUntil { source.recordedFromSeqs.count == 1 }

        continuation.yield(
            event(1, "user_input", #"{"text":"hello"}"#, actor: "user"))
        await waitUntil { vm.projection.lastPersistedSeq == 1 }
        XCTAssertTrue(vm.isAwaitingAgentActivity, "receipt echo is not agent feedback")

        continuation.yield(
            event(2, "tool_call", #"{"id":"1","name":"Read","args":"{}"}"#))
        await waitUntil { vm.projection.lastPersistedSeq == 2 }
        XCTAssertFalse(vm.isAwaitingAgentActivity)
        continuation.finish()
        vm.stop()
    }

    func testPausedSendSteersThenContinuesAndWaitsForAuthoritativeEvents() async {
        let source = MockSource()
        source.transcript = [event(1, "interrupted", "{}")]
        var continuation: AsyncThrowingStream<Ycc_V1_Event, Error>.Continuation!
        source.streams = [AsyncThrowingStream { continuation = $0 }]
        let actions = MockActionSource()
        let vm = SessionViewModel(
            source: source, actions: actions, sessionID: "s1", mode: .live)
        vm.start()
        await waitUntil { vm.phase == .paused && source.recordedFromSeqs.count == 1 }

        // Sending into a paused session steers it and continues it: no separate
        // Resume/Continue step.
        await vm.send(text: "change course")
        XCTAssertEqual(actions.calls.first, .init(kind: "send", text: "change course"))
        XCTAssertEqual(actions.calls.map(\.kind), ["send", "resume"])
        continuation.yield(event(
            2, "user_input", #"{"text":"change course","queued":true}"#, actor: "user"))
        await waitUntil { vm.projection.lastPersistedSeq == 2 }

        XCTAssertEqual(vm.phase, .paused, "the RPC response does not replace the durable event")
        XCTAssertFalse(vm.isAwaitingAgentActivity)
        XCTAssertEqual(vm.durableRows.first { $0.seq == 2 }?.userInputStatus, .queued)

        // These stream events could equally result from another client's Resume;
        // projection state, rather than local optimistic state, remains decisive.
        continuation.yield(event(3, "resumed", "{}"))
        continuation.yield(event(
            4, "user_input_delivered", #"{"seq":2,"text":"change course"}"#, actor: "user"))
        await waitUntil { vm.projection.lastPersistedSeq == 4 }
        XCTAssertEqual(vm.phase, .running)
        XCTAssertEqual(vm.durableRows.first { $0.seq == 2 }?.userInputStatus, .delivered)
        continuation.finish()
        vm.stop()
    }

    func testSendIgnoresEmpty() async {
        let actions = MockActionSource()
        let vm = actionVM(actions)
        await vm.send(text: "   ")
        XCTAssertTrue(actions.calls.isEmpty)
    }

    func testPersistedSendDoesNotSendWhenReopenFails() async {
        let actions = MockActionSource()
        let vm = SessionViewModel(
            source: actions, actions: actions, sessionID: "s1", mode: .persisted)
        actions.nextError = YccError.notFound(message: "session log expired")

        await vm.send(text: "more work")

        XCTAssertEqual(actions.calls, [.init(kind: "reopen")])
        XCTAssertEqual(vm.mode, .persisted)
        XCTAssertEqual(vm.actionError, "session log expired")
    }

    func testSendAllowsPictureWithoutText() async {
        let actions = MockActionSource()
        let vm = actionVM(actions)
        let picture = MessageImage(data: Data([1, 2, 3]), mediaType: "image/jpeg", filename: "photo.jpg")
        await vm.send(text: "", images: [picture])
        XCTAssertEqual(actions.calls, [.init(kind: "send", batch: ["image/jpeg"])])
    }

    func testAnswerSingleViaOptionAndViaText() async {
        let actions = MockActionSource()
        let vm = actionVM(actions)
        await vm.answer(optionIndex: 2)
        await vm.answer(text: "free text")
        XCTAssertEqual(actions.calls, [
            .init(kind: "answer", text: "", optionIndex: 2),
            .init(kind: "answer", text: "free text", optionIndex: -1),
        ])
    }

    func testAnswerBatchPositionalMixedOptionAndText() async {
        let actions = MockActionSource()
        let vm = actionVM(actions)
        await vm.answerBatch([(text: "", optionIndex: 1), (text: "later", optionIndex: -1)])
        XCTAssertEqual(actions.calls, [
            .init(kind: "answerBatch", batch: ["idx:1", "text:later"]),
        ])
    }

    // MARK: - Answering closes the gate immediately

    /// Seed a live VM that is sitting on an unanswered question.
    private func askingVM(_ actions: MockActionSource) async -> SessionViewModel {
        actions.transcript = [
            event(1, "question_asked", #"{"question":"Proceed?","options":["yes","no"]}"#),
        ]
        let vm = actionVM(actions)
        vm.start()
        await waitUntil { vm.pendingQuestion != nil }
        XCTAssertNotNil(vm.pendingQuestion, "precondition: a question is pending")
        return vm
    }

    /// The gate closing is only half the job: the transcript card must stop
    /// saying "Waiting for an answer" too, without waiting for the event.
    func testAnsweringWithTextClosesTheGateAndResolvesTheRow() async {
        let actions = MockActionSource()
        let vm = await askingVM(actions)

        await vm.answer(text: "go ahead")

        XCTAssertNil(vm.pendingQuestion)
        XCTAssertEqual(answeredText(vm), "go ahead")
    }

    func testBatchAnswerClosesTheGateAndResolvesTheRow() async {
        let actions = MockActionSource()
        actions.transcript = [
            event(1, "question_asked", #"""
            {"questions":[{"question":"Which DB?","options":["pg","sqlite"]},{"question":"When?"}]}
            """#),
        ]
        let vm = actionVM(actions)
        vm.start()
        await waitUntil { vm.pendingQuestion != nil }

        await vm.answerBatch([(text: "", optionIndex: 1), (text: "friday", optionIndex: -1)])

        XCTAssertNil(vm.pendingQuestion)
        XCTAssertEqual(answeredText(vm), "sqlite; friday")
    }

    /// The answer folded into the last question row, if any.
    private func answeredText(_ vm: SessionViewModel) -> String? {
        for row in vm.durableRows.reversed() {
            if case .question(_, _, let answer) = row.kind { return answer }
        }
        return nil
    }

    func testInterruptResumeStopInvokeSource() async {
        let actions = MockActionSource()
        let vm = actionVM(actions)
        await vm.interrupt()
        await vm.resumeSession()
        await vm.stopSession()
        XCTAssertEqual(actions.calls.map(\.kind), ["interrupt", "resume", "stop"])
    }

    // The error-banner Retry maps to the Resume RPC (the daemon re-runs the failed
    // turn on the existing history), and surfaces failures under a "retry" label.
    func testRetryInvokesResume() async {
        let actions = MockActionSource()
        let vm = actionVM(actions)
        await vm.retry()
        XCTAssertEqual(actions.calls.map(\.kind), ["resume"])
        XCTAssertNil(vm.actionError)
    }

    func testKeepaliveUpdatesAreIgnoredWithoutRepublishing() async {
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 3
        view.state.phase = "running"
        var row = Ycc_V1_SessionPresentationRow()
        row.id = "seq-2"
        row.positionSeq = 2
        row.updatedSeq = 2
        row.events = [event(2, "model_turn", #"{"text":"hello"}"#)]
        view.rows = [row]
        let source = KeepaliveStreamSource(view: view)
        let vm = SessionViewModel(source: source, sessionID: "quiet", mode: .live, publishInterval: 0)
        vm.start()
        await waitUntil { source.isSubscribed && vm.state == .streaming }
        XCTAssertEqual(vm.state, .streaming)
        let revision = vm.transcriptRevision
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2"])

        let keepalive = Ycc_V1_SessionViewUpdate()
        XCTAssertTrue(keepalive.isKeepalive)
        for _ in 0..<5 { source.send(keepalive) }
        try? await Task.sleep(nanoseconds: 50_000_000)
        XCTAssertEqual(vm.transcriptRevision, revision, "keepalives must not re-render the transcript")
        XCTAssertEqual(vm.state, .streaming)

        var update = Ycc_V1_SessionViewUpdate()
        update.seq = 4
        update.state = view.state
        update.state.indexedThroughSeq = 4
        var next = Ycc_V1_SessionPresentationRow()
        next.id = "seq-4"
        next.positionSeq = 4
        next.updatedSeq = 4
        next.events = [event(4, "model_turn", #"{"text":"more"}"#)]
        update.upsertedRows = [next]
        XCTAssertFalse(update.isKeepalive)
        source.send(update)
        await waitUntil { vm.transcriptRevision != revision }
        XCTAssertEqual(vm.transcriptRevision, revision &+ 1)
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2", "seq-4"])
        vm.stop()
    }
    func testIndexRebuildReinstallsSnapshotAndResubscribes() async {
        func row(_ seq: Int64, _ text: String) -> Ycc_V1_SessionPresentationRow {
            var r = Ycc_V1_SessionPresentationRow()
            r.id = "seq-\(seq)"
            r.positionSeq = seq
            r.updatedSeq = seq
            r.events = [event(seq, "model_turn", #"{"text":"\#(text)"}"#)]
            return r
        }
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 5
        view.state.phase = "running"
        view.rows = [row(3, "three"), row(5, "five")]
        let source = KeepaliveStreamSource(view: view)
        let vm = SessionViewModel(source: source, sessionID: "rebuilt", mode: .live,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        vm.start()
        await waitUntil { source.isSubscribed && vm.state == .streaming }
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-3", "seq-5"])

        // The daemon rebuilt the index from a rewritten log: fewer rows, a
        // lower watermark, and a new generation. The old rows must all go.
        var rebuilt = Ycc_V1_GetSessionViewResponse()
        rebuilt.state.indexedThroughSeq = 4
        rebuilt.state.phase = "running"
        rebuilt.state.indexGeneration = 9
        rebuilt.rows = [row(2, "two"), row(4, "four")]
        source.view = rebuilt
        var reset = Ycc_V1_SessionViewUpdate()
        reset.indexRebuilt = true
        XCTAssertFalse(reset.isKeepalive)
        source.send(reset)
        await waitUntil { source.subscriptions.count >= 2 && vm.state == .streaming }
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2", "seq-4"])
        XCTAssertEqual(source.subscriptions.map(\.fromSeq), [5, 4])
        XCTAssertEqual(source.subscriptions.map(\.indexGeneration), [0, 9])
        vm.stop()
    }

    private func failureView() -> Ycc_V1_GetSessionViewResponse {
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 3
        view.state.phase = "running"
        var row = Ycc_V1_SessionPresentationRow()
        row.id = "seq-2"
        row.positionSeq = 2
        row.updatedSeq = 2
        row.events = [event(2, "model_turn", #"{"text":"hello"}"#)]
        view.rows = [row]
        return view
    }

    private func serverError(_ message: String) -> Error {
        YccClient.mapSessionTransport(ConnectError(code: .internalError, message: message))
    }

    func testRepeatedServerErrorFailsWithItsMessageUntilRetried() async {
        let source = ScriptedFailureSource(view: failureView())
        var progress = Ycc_V1_SessionViewUpdate()
        progress.seq = 3
        progress.state = source.view.state
        source.subscriptionScripts = [
            ([], serverError("index broken")),
            ([], serverError("index broken")),
            // A different message starts a new count…
            ([], serverError("other failure")),
            ([], serverError("index broken")),
            // …and so does a durable update; keepalives do not count as one.
            ([Ycc_V1_SessionViewUpdate(), progress], serverError("index broken")),
            ([Ycc_V1_SessionViewUpdate()], serverError("index broken")),
            ([], serverError("index broken")),
        ]
        let vm = SessionViewModel(source: source, sessionID: "broken", mode: .live,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        vm.start()
        await waitUntil { vm.state == .failed("index broken") }
        XCTAssertEqual(vm.state, .failed("index broken"))
        XCTAssertEqual(source.fromSeqs.count, 7)
        try? await Task.sleep(nanoseconds: 50_000_000)
        XCTAssertEqual(source.fromSeqs.count, 7, "a repeated server error must stop reconnecting")
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2"], "the transcript stays on screen")

        // Retry starts over: a fresh snapshot and a fresh budget.
        let snapshots = source.snapshots
        source.subscriptionScripts = [
            ([], serverError("index broken")),
            ([], serverError("index broken")),
        ]
        vm.retryConnection()
        await waitUntil { source.isHoldingOpen && vm.state == .streaming }
        XCTAssertEqual(vm.state, .streaming)
        XCTAssertEqual(source.fromSeqs.count, 10)
        XCTAssertEqual(source.snapshots, snapshots + 3)
        vm.stop()
    }

    func testRepeatedServerErrorFailsPersistedLoadAndRetryReloads() async {
        let source = ScriptedFailureSource(view: failureView())
        source.snapshotErrors = (0..<3).map { _ in serverError("index unreadable") }
        let vm = SessionViewModel(source: source, sessionID: "old", mode: .persisted,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        vm.start()
        await waitUntil { vm.state == .failed("index unreadable") }
        XCTAssertEqual(vm.state, .failed("index unreadable"))
        try? await Task.sleep(nanoseconds: 50_000_000)
        XCTAssertEqual(source.snapshots, 3)

        vm.retryConnection()
        await waitUntil { vm.state == .finished }
        XCTAssertEqual(vm.state, .finished)
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2"])
        XCTAssertEqual(source.snapshots, 4)
    }

    func testNetworkDropsAndUnavailableReconnectWithoutLimit() async {
        let source = ScriptedFailureSource(view: failureView())
        let unavailable = YccClient.mapSessionTransport(
            ConnectError(code: .unavailable, message: "daemon restarting"))
        let dropped = YccClient.mapSessionTransport(URLError(.networkConnectionLost))
        let unknown = YccClient.mapSessionTransport(
            ConnectError(code: .unknown, message: "connection reset"))
        source.subscriptionScripts = (0..<4).flatMap { _ in
            [([], unavailable), ([], dropped), ([], unknown)] as [([Ycc_V1_SessionViewUpdate], Error?)]
        }
        let vm = SessionViewModel(source: source, sessionID: "flaky", mode: .live,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        vm.start()
        await waitUntil { source.isHoldingOpen && vm.state == .streaming }
        XCTAssertEqual(vm.state, .streaming)
        XCTAssertEqual(source.fromSeqs, Array(repeating: 3, count: 13),
                       "every attempt resumes from the installed cursor")
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2"])
        vm.stop()
    }
    func testIndexRebuildDropsExpandedAndInFlightDetails() async {
        func row(_ seq: Int64, _ text: String, detail: Bool = true) -> Ycc_V1_SessionPresentationRow {
            var r = Ycc_V1_SessionPresentationRow()
            r.id = "seq-\(seq)"
            r.positionSeq = seq
            r.updatedSeq = seq
            r.hasDetail_p = detail
            r.events = [event(seq, "model_turn", #"{"text":"\#(text)"}"#)]
            return r
        }
        var view = Ycc_V1_GetSessionViewResponse()
        view.state.indexedThroughSeq = 5
        view.state.phase = "running"
        view.rows = [row(4, "four"), row(5, "five")]
        let source = KeepaliveStreamSource(view: view)
        let gate = DetailGate()
        let oldFive = row(5, "old full five", detail: false)
        let oldFour = row(4, "old full four", detail: false)
        source.detail = { id in
            if id == "seq-5" { return oldFive }
            await gate.wait()
            return oldFour
        }
        let vm = SessionViewModel(source: source, sessionID: "rebuilt-detail", mode: .live,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        let texts = { vm.durableRows.map { row -> String in
            if case .modelMessage(let text) = row.kind { return text }
            return "?"
        } }
        vm.start()
        await waitUntil { source.isSubscribed && vm.state == .streaming }
        await vm.loadDetail(rowID: "seq-5")
        XCTAssertEqual(texts(), ["four", "old full five"])
        let inFlight = Task { await vm.loadDetail(rowID: "seq-4") }
        await waitUntil { gate.isWaiting }

        // Same ids and versions, different content: nothing of the old build stays.
        var rebuilt = Ycc_V1_GetSessionViewResponse()
        rebuilt.state.indexedThroughSeq = 5
        rebuilt.state.phase = "running"
        rebuilt.state.indexGeneration = 9
        rebuilt.rows = [row(4, "rebuilt four"), row(5, "rebuilt five")]
        source.view = rebuilt
        var reset = Ycc_V1_SessionViewUpdate()
        reset.indexRebuilt = true
        source.send(reset)
        await waitUntil { source.subscriptions.count >= 2 && vm.state == .streaming }
        XCTAssertEqual(texts(), ["rebuilt four", "rebuilt five"])
        gate.open()
        await inFlight.value
        XCTAssertEqual(texts(), ["rebuilt four", "rebuilt five"])
        vm.stop()
    }
}

// MARK: - Background suspension

extension SessionViewModelTests {
    func testBackgroundSuspendStopsLiveStreamAndActiveReconnectResumes() async {
        let source = ScriptedFailureSource(view: failureView())
        let vm = SessionViewModel(source: source, sessionID: "bg-live", mode: .live,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        vm.start()
        await waitUntil { source.isHoldingOpen && vm.state == .streaming }
        XCTAssertEqual(source.snapshots, 1)

        vm.suspendForBackground()
        XCTAssertTrue(vm.isSuspendedForBackground)
        XCTAssertEqual(vm.state, .idle, "a suspended stream does not claim to stream")
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2"], "the transcript stays for the return")
        try? await Task.sleep(nanoseconds: 50_000_000)
        XCTAssertEqual(source.snapshots, 1)
        XCTAssertEqual(source.fromSeqs.count, 1, "nothing re-subscribes in the background")
        vm.suspendForBackground() // idempotent: nothing is running

        vm.reconnect()
        XCTAssertFalse(vm.isSuspendedForBackground)
        await waitUntil { source.fromSeqs.count == 2 && vm.state == .streaming }
        XCTAssertEqual(vm.state, .streaming)
        XCTAssertEqual(source.snapshots, 2)
        XCTAssertEqual(source.fromSeqs, [3, 3])
        vm.stop()
    }

    func testBackgroundSuspendStopsRetryingFailingSnapshots() async {
        let source = ScriptedFailureSource(view: failureView())
        let unavailable = YccClient.mapSessionTransport(
            ConnectError(code: .unavailable, message: "network down"))
        source.snapshotErrors = Array(repeating: unavailable, count: 10_000)
        let vm = SessionViewModel(source: source, sessionID: "bg-retry", mode: .live,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        vm.start()
        await waitUntil { source.snapshots >= 3 }
        vm.suspendForBackground()
        let attempts = source.snapshots
        try? await Task.sleep(nanoseconds: 60_000_000)
        XCTAssertLessThanOrEqual(source.snapshots, attempts + 1,
                                 "the backoff loop stops instead of retrying GetSessionView in the background")

        source.snapshotErrors = []
        vm.reconnect()
        await waitUntil { source.isHoldingOpen && vm.state == .streaming }
        XCTAssertEqual(vm.state, .streaming)
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2"])
        vm.stop()
    }

    func testBackgroundSuspendResumesInterruptedPersistedLoad() async {
        let source = ScriptedFailureSource(view: failureView())
        let unavailable = YccClient.mapSessionTransport(
            ConnectError(code: .unavailable, message: "network down"))
        source.snapshotErrors = Array(repeating: unavailable, count: 10_000)
        let vm = SessionViewModel(source: source, sessionID: "bg-persisted", mode: .persisted,
                                  backoff: .init(initial: 1_000_000, maximum: 1_000_000), publishInterval: 0)
        vm.start()
        await waitUntil { source.snapshots >= 2 }
        vm.suspendForBackground()
        let attempts = source.snapshots
        try? await Task.sleep(nanoseconds: 60_000_000)
        XCTAssertLessThanOrEqual(source.snapshots, attempts + 1)

        source.snapshotErrors = []
        vm.reconnect()
        await waitUntil { vm.state == .finished }
        XCTAssertEqual(vm.state, .finished)
        XCTAssertEqual(vm.durableRows.map(\.id), ["seq-2"])
        XCTAssertTrue(source.fromSeqs.isEmpty, "a persisted session never subscribes")

        // A finished persisted transcript has nothing to suspend, and the
        // next foregrounding fetches nothing.
        let loads = source.snapshots
        vm.suspendForBackground()
        XCTAssertFalse(vm.isSuspendedForBackground)
        vm.reconnect()
        try? await Task.sleep(nanoseconds: 20_000_000)
        XCTAssertEqual(source.snapshots, loads)
        vm.stop()
    }
}
