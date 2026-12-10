import Foundation
import Observation
import YccProto

/// A live session's pending `ask_user` gate as the "Needs you" queue shows it.
public struct NeedsYouQuestion: Equatable, Sendable {
    public var questions: [SessionProjection.Question]
    /// The bounded view state abbreviated the gate and its full row could not
    /// be read: answer it in the session.
    public var truncated: Bool
    /// The gate's question_asked seq (`pending_question_seq`), which a
    /// one-tap answer names; 0 from a daemon before it.
    public var askSeq: Int64

    public init(questions: [SessionProjection.Question], truncated: Bool = false, askSeq: Int64 = 0) {
        self.questions = questions
        self.truncated = truncated
        self.askSeq = askSeq
    }

    /// The gate in a session view's state, or nil when none is pending.
    public init?(state: Ycc_V1_SessionViewState) {
        let questions = state.pendingQuestions.map {
            SessionProjection.Question(prompt: $0.prompt, options: $0.options)
        }
        guard state.pendingQuestionsTruncated || !questions.isEmpty else { return nil }
        self.init(questions: questions, truncated: state.pendingQuestionsTruncated,
                  askSeq: state.pendingQuestionSeq)
    }

    /// The options a tap can answer with: a single question offering some,
    /// whose ask the daemon can check the answer against. A batch, a
    /// free-text question, a truncated gate, or a daemon too old to name the
    /// ask opens the session instead.
    public var oneTapOptions: [String]? {
        guard !truncated, askSeq > 0, questions.count == 1, !questions[0].options.isEmpty else { return nil }
        return questions[0].options
    }

    public var prompt: String { questions.first?.prompt ?? "" }
}

/// What the "Needs you" queue reads and writes beyond the session list: each
/// asking session's pending gate (`GetSessionView`, one row, plus the gate's
/// row detail when the bounded state abbreviates it), the guarded one-tap
/// answer (`AnswerQuestion` with `expected`), and Done for a reply to revisit
/// (`MarkSessionDone`).
public protocol NeedsYouSource: Sendable {
    func pendingQuestion(project: String, sessionID: String) async throws -> NeedsYouQuestion?
    /// Answer with an option only while the ask recorded at `askSeq` is still
    /// the pending gate; the daemon refuses (failed precondition) otherwise.
    func answerQuestion(sessionId: String, optionIndex: Int, askSeq: Int64) async throws
    func markSessionDone(
        project: String, sessionID: String, doneThrough: String, restore: Bool
    ) async throws -> Ycc_V1_MarkSessionDoneResponse
}

extension YccClient: NeedsYouSource {
    public func pendingQuestion(project: String, sessionID: String) async throws -> NeedsYouQuestion? {
        var request = Ycc_V1_GetSessionViewRequest()
        request.project = project
        request.sessionID = sessionID
        // Only the state is wanted; the daemon still returns its minimum page.
        request.maxRows = 1
        request.maxBytes = 32_768
        let response = await generatedBulk.getSessionView(request: request)
        let state: Ycc_V1_SessionViewState
        switch response.result {
        case .success(let message): state = message.state
        case .failure(let error): throw Self.mapSessionTransport(error)
        }
        guard let bounded = NeedsYouQuestion(state: state) else { return nil }
        // Long prompts and options are abbreviated in the state; the gate's
        // row has them whole.
        guard bounded.truncated, !state.pendingRowID.isEmpty else { return bounded }
        let row = try await getSessionViewDetail(project: project, sessionId: sessionID, rowId: state.pendingRowID)
        var projection = SessionProjection()
        projection.apply(row.events)
        guard let full = projection.pendingQuestion?.questions, !full.isEmpty else { return bounded }
        return NeedsYouQuestion(questions: full, askSeq: bounded.askSeq)
    }

    public func answerQuestion(sessionId: String, optionIndex: Int, askSeq: Int64) async throws {
        var request = Ycc_V1_AnswerQuestionRequest()
        request.sessionID = sessionId
        request.optionIndex = Int32(optionIndex)
        request.expectedQuestionSeq = askSeq
        let response = await generatedBulk.answerQuestion(request: request)
        if case .failure(let error) = response.result { throw Self.map(error) }
    }

    public func markSessionDone(
        project: String, sessionID: String, doneThrough: String, restore: Bool
    ) async throws -> Ycc_V1_MarkSessionDoneResponse {
        var request = Ycc_V1_MarkSessionDoneRequest()
        request.project = project
        request.sessionID = sessionID
        request.doneThrough = doneThrough
        request.restore = restore
        let response = await generated.markSessionDone(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }
}

/// A Done the queue can undo: the mark the session had before it.
public struct NeedsYouDoneReceipt: Equatable, Sendable {
    public let sessionID: String
    public let project: String
    public let title: String
    public let doneThrough: String
    public let previousDoneThrough: String
}

/// The "Needs you" queue's own state: the pending gate of each asking
/// session (read once per list row version), one-tap answers, and Done with
/// Undo for replies to revisit. The rows themselves come from
/// ``SessionListModel/needsYouQueue``.
@MainActor
@Observable
public final class NeedsYouModel {
    public enum QuestionState: Equatable, Sendable {
        case loading
        case loaded(NeedsYouQuestion)
        /// The gate could not be read (or closed meanwhile): open the session.
        case unavailable
    }

    private struct Entry: Equatable {
        /// The row's `last_activity` the gate was read for.
        var stamp: String
        var state: QuestionState
    }

    private var entries: [String: Entry] = [:]
    /// In-flight reads by session: the row version each reads, and its task.
    /// The model owns them, so a view leaving or a row list changing never
    /// cancels a read that is still wanted.
    @ObservationIgnored private var reads: [String: (stamp: String, token: Int, task: Task<Void, Never>)] = [:]
    @ObservationIgnored private var nextReadToken = 0
    public private(set) var answeringIDs: Set<String> = []
    public private(set) var doneUpdatingIDs: Set<String> = []
    /// One Undo offer shared by the queue and the open transcript.
    public private(set) var doneReceipt: NeedsYouDoneReceipt?

    public func dismissDoneReceipt() { doneReceipt = nil }
    /// Why the latest answer, Done or Undo failed; cleared by the next attempt.
    public private(set) var errorMessage: String?
    public private(set) var unauthorized = false

    private let source: NeedsYouSource

    public init(source: NeedsYouSource) {
        self.source = source
    }

    /// The gate to show for an asking row. A gate read for an older version
    /// of the row still shows (no flicker while it is re-read), but only a
    /// current one is answerable (``isCurrent(_:)``).
    public func question(for session: Ycc_V1_SessionSummary) -> QuestionState {
        entries[session.sessionID]?.state ?? .loading
    }

    /// Whether the shown gate was read for this version of the row.
    public func isCurrent(_ session: Ycc_V1_SessionSummary) -> Bool {
        entries[session.sessionID]?.stamp == session.lastActivity
    }

    public func clearError() { errorMessage = nil }

    /// Start reading the gate of every asking row whose version changed, and
    /// forget rows that left the queue. Reads run on their own; ``settle()``
    /// awaits the ones in flight.
    public func load(_ rows: [(session: Ycc_V1_SessionSummary, project: String)]) {
        let keep = Set(rows.map(\.session.sessionID))
        for id in entries.keys where !keep.contains(id) { entries.removeValue(forKey: id) }
        for (id, read) in reads where !keep.contains(id) {
            read.task.cancel()
            reads.removeValue(forKey: id)
        }
        for row in rows {
            let id = row.session.sessionID
            let stamp = row.session.lastActivity
            guard entries[id]?.stamp != stamp, reads[id]?.stamp != stamp else { continue }
            read(id: id, project: row.project, stamp: stamp)
        }
    }

    /// Wait for the reads in flight (tests).
    public func settle() async {
        while let read = reads.values.first {
            await read.task.value
        }
    }

    private func read(id: String, project: String, stamp: String) {
        reads[id]?.task.cancel()
        nextReadToken += 1
        let token = nextReadToken
        let source = source
        let task = Task { [weak self] in
            let result: Result<NeedsYouQuestion?, Error>
            do {
                result = .success(try await source.pendingQuestion(project: project, sessionID: id))
            } catch {
                result = .failure(error)
            }
            self?.finishRead(id: id, stamp: stamp, token: token, result: result)
        }
        reads[id] = (stamp, token, task)
    }

    private func finishRead(id: String, stamp: String, token: Int, result: Result<NeedsYouQuestion?, Error>) {
        // Only the row's current read commits: a cancelled or superseded one,
        // even for the same row version, leaves its replacement alone.
        guard let current = reads[id], current.token == token else { return }
        let cancelled = current.task.isCancelled
        reads.removeValue(forKey: id)
        switch result {
        case .success(let question?):
            entries[id] = Entry(stamp: stamp, state: .loaded(question))
        case .success(nil):
            entries[id] = Entry(stamp: stamp, state: .unavailable)
        case .failure(YccError.unauthorized):
            unauthorized = true
        case .failure(let error):
            // A cancelled read says nothing about the gate: the next load
            // reads it again.
            if cancelled || error is CancellationError { return }
            entries[id] = Entry(stamp: stamp, state: .unavailable)
        }
    }

    /// Answer a row's single question with one of its options. The daemon
    /// takes it only while that question is still the pending one. On success
    /// the row leaves the queue at once and the list reloads; on failure it
    /// stays, ``errorMessage`` says why, and its gate is read again.
    @discardableResult
    public func answer(
        _ session: Ycc_V1_SessionSummary, project: String, askSeq: Int64, optionIndex: Int,
        list: SessionListModel
    ) async -> Bool {
        let id = session.sessionID
        // The ask the button showed must still be the one held for this row.
        guard !answeringIDs.contains(id), isCurrent(session),
              case .loaded(let question)? = entries[id]?.state, question.askSeq == askSeq,
              let options = question.oneTapOptions, options.indices.contains(optionIndex)
        else { return false }
        answeringIDs.insert(id)
        defer { answeringIDs.remove(id) }
        errorMessage = nil
        do {
            try await source.answerQuestion(sessionId: id, optionIndex: optionIndex, askSeq: askSeq)
            // Only the answered ask: a newer one read meanwhile stays.
            if case .loaded(let held)? = entries[id]?.state, held.askSeq == askSeq {
                entries.removeValue(forKey: id)
            }
            list.markAnswered(sessionID: id, atLastActivity: session.lastActivity)
            Task { await list.refresh() }
            return true
        } catch YccError.unauthorized {
            unauthorized = true
            return false
        } catch {
            if case YccError.failedPrecondition = error {
                errorMessage = "Not answered: the question changed or was answered elsewhere."
            } else {
                errorMessage = "Couldn’t answer: " + ((error as? YccError)?.displayMessage ?? error.localizedDescription)
            }
            // Show what is pending now, unless the row moved on meanwhile
            // (its newer version is read already).
            if entries[id]?.stamp == session.lastActivity,
               reads[id] == nil || reads[id]?.stamp == session.lastActivity {
                entries[id] = nil
                read(id: id, project: project, stamp: session.lastActivity)
            }
            Task { await list.refresh() }
            return false
        }
    }

    /// Done for a reply to revisit: off the queue at once, back on failure.
    /// Returns what Undo needs.
    public func markDone(
        _ session: Ycc_V1_SessionSummary, list: SessionListModel, onAttempt: () -> Void = {}
    ) async -> NeedsYouDoneReceipt? {
        let id = session.sessionID
        guard !doneUpdatingIDs.contains(id), !session.turnEndedAt.isEmpty,
              list.revisitSession(sessionID: id)?.turnEndedAt == session.turnEndedAt else { return nil }
        doneUpdatingIDs.insert(id)
        defer { doneUpdatingIDs.remove(id) }
        // Restoring a prior turn's mark must not race the newer Done.
        if doneReceipt?.sessionID == id { dismissDoneReceipt() }
        onAttempt()
        errorMessage = nil
        let project = list.project(for: session)
        list.settleReply(sessionID: id, turnEndedAt: session.turnEndedAt, project: project)
        do {
            let response = try await source.markSessionDone(
                project: project, sessionID: id, doneThrough: session.turnEndedAt, restore: false)
            list.confirmSettledReply(sessionID: id)
            Task { await list.refresh() }
            let receipt = NeedsYouDoneReceipt(
                sessionID: id, project: project,
                title: SessionListModel.displayTitle(for: session), doneThrough: session.turnEndedAt,
                previousDoneThrough: response.previousDoneThrough)
            doneReceipt = receipt
            return receipt
        } catch YccError.unauthorized {
            list.unsettleReply(sessionID: id)
            unauthorized = true
            return nil
        } catch {
            list.unsettleReply(sessionID: id)
            errorMessage = "Couldn’t mark done: " + ((error as? YccError)?.displayMessage ?? error.localizedDescription)
            return nil
        }
    }

    /// Undo a Done: put the previous mark back and the reply on the queue.
    @discardableResult
    public func undoDone(
        _ receipt: NeedsYouDoneReceipt, list: SessionListModel, onAttempt: () -> Void = {}
    ) async -> Bool {
        guard doneReceipt == receipt, doneUpdatingIDs.insert(receipt.sessionID).inserted else { return false }
        defer { doneUpdatingIDs.remove(receipt.sessionID) }
        dismissDoneReceipt()
        onAttempt()
        errorMessage = nil
        do {
            _ = try await source.markSessionDone(
                project: receipt.project, sessionID: receipt.sessionID,
                doneThrough: receipt.previousDoneThrough, restore: true)
            list.unsettleReply(sessionID: receipt.sessionID)
            Task { await list.refresh() }
            return true
        } catch YccError.unauthorized {
            unauthorized = true
            return false
        } catch {
            errorMessage = "Couldn’t undo: " + ((error as? YccError)?.displayMessage ?? error.localizedDescription)
            return false
        }
    }
}
