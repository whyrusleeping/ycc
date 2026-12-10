import Foundation
import YccProto

/// A single render row in a session transcript. Rows have a stable ``id`` so a
/// SwiftUI `List`/`ForEach` can diff cheaply as the log grows and each actor's
/// live tail is replaced in place.
public struct TranscriptRow: Identifiable, Equatable, Sendable {
    /// One picture attached to a user message. `attachmentID` is empty for
    /// legacy/missing payloads, which the view renders as a metadata fallback.
    public struct Picture: Equatable, Sendable {
        public var attachmentID: String
        public var mediaType: String
        public var filename: String

        public init(attachmentID: String = "", mediaType: String = "", filename: String = "") {
            self.attachmentID = attachmentID
            self.mediaType = mediaType
            self.filename = filename
        }
    }

    /// Delivery state of a user message. Mid-run input is first accepted into the
    /// daemon's steer queue, then delivered to the conversation at a checkpoint.
    public enum UserInputStatus: Equatable, Sendable {
        case queued
        case delivered
    }

    /// Status of a `tool_call` / `tool_result` pair.
    public enum ToolStatus: Equatable, Sendable {
        case running
        case ok
        case error
    }

    /// A `review_submitted` verdict, kept in parts so the view can lead with the
    /// verdict and set the reviewer's summary apart instead of one dense line.
    public struct Review: Equatable, Sendable {
        /// Reviewer name, with its logical model when that differs (`sol (gpt)`).
        public var reviewer: String
        public var round: Int?
        /// Upper-cased verdict: ACCEPT, REVISE, or UNKNOWN.
        public var verdict: String
        /// Finding count plus severity breakdown (`2 findings (high:1, low:1)`),
        /// empty when the event carried no count.
        public var findings: String
        /// First non-empty line of the reviewer's summary.
        public var summary: String
        public var task: String
        public var reviewedSnapshot: String

        public init(
            reviewer: String, round: Int? = nil, verdict: String, findings: String = "",
            summary: String = "", task: String = "", reviewedSnapshot: String = ""
        ) {
            self.reviewer = reviewer
            self.round = round
            self.verdict = verdict
            self.findings = findings
            self.summary = summary
            self.task = task
            self.reviewedSnapshot = reviewedSnapshot
        }

        /// The whole verdict as one line (accessibility and plain system rows).
        public var text: String {
            let round = round.map { " round \($0)" } ?? ""
            let findings = findings.isEmpty ? "" : " · \(findings)"
            let scope = reviewedSnapshot.isEmpty
                ? "" : " · reviewed snapshot \(String(reviewedSnapshot.prefix(12))) only"
            let label = "\(reviewer)\(round) — \(verdict)\(findings)\(scope)"
            return summary.isEmpty ? label : "\(label): \(summary)"
        }
    }

    /// The kind of row and its rendered payload.
    public enum Kind: Equatable, Sendable {
        /// A `user_input` message with byte-free picture references.
        case userMessage(text: String, pictures: [Picture])
        /// A completed `model_turn` bubble (`actor` names the speaking agent).
        case modelMessage(text: String)
        /// The canonical `session_idle.report`: an always-expanded, polished
        /// Markdown finish summary rather than a compact lifecycle row.
        case finalReport(text: String)
        /// A `thinking` block — collapsed by default, expandable to the text.
        case thinking(text: String)
        /// A `tool_call` (+ eventual `tool_result`) paired by id. `output` is
        /// empty until the result arrives.
        case tool(name: String, status: ToolStatus, args: String, output: String)
        /// A pending or resolved `ask_user` question.
        case question(prompt: String, options: [String], answer: String?)
        /// An unattended question and its automatic response, including every prompt in a batch.
        case assumption(questions: [SessionProjection.Question], response: String?)
        /// A compact system/lifecycle row (session_started, commit_made, …), or
        /// a generic forward-compat fallback for unknown event types.
        case system(text: String)
        /// A `commit_made` row: a compact summary plus the bare commit `sha` so
        /// the view can drill into `GetCommitDiff` on tap. `sha` may be empty
        /// when the event carried none (then it renders as a plain system row).
        case commit(text: String, sha: String)
        /// A `coordination_notice` the daemon delivered to the coordinator:
        /// a same-file overlap notice or a project notice board digest
        /// (``CoordinationFormat/variant(_:)``). Untrusted peer content.
        case coordination(text: String)
        /// The `session_forked` marker that ends a fork's copied prefix:
        /// `parent` is the session it was forked from (empty when the marker
        /// names none), which the view opens on tap.
        case forked(parent: String)
        /// Verdict and exact reviewed snapshot, with a read-only inspection action.
        case review(Review)
        /// The transient live tail: the in-progress model turn text streamed via
        /// `turn_delta`. Never persisted; replaced on each delta.
        case liveTail(text: String)
    }

    public let id: String
    public var kind: Kind
    /// The persisted seq this row came from (`0` for the transient live tail).
    public var seq: Int64
    /// Latest durable sequence that changed this stable row. For legacy rows it
    /// equals `seq`; indexed page/detail merges use it to reject stale responses.
    public var updatedSeq: Int64
    /// The actual coordinator idle/error event shown by this row, if any.
    /// An indexed row's stable position and version need not be this event's seq.
    fileprivate(set) var turnEndSeq: Int64?
    /// The actor that produced the row.
    public var actor: String
    /// Delivery state for a user message; nil for every other row kind.
    public var userInputStatus: UserInputStatus?
    /// Stable plant identity assigned to non-coordinator agents by the session
    /// projection. Empty for the coordinator, user, and daemon/system rows.
    public var actorEmoji: String
    /// RFC3339 timestamp of the source event (empty for the live tail).
    public var ts: String
    /// Optional turn_delta optimization hint. When `liveAppendBaseUTF8` matches
    /// the renderer's current UTF-8 length, append this suffix without scanning
    /// or replacing the complete snapshot. Nil for durable rows/older daemons.
    public var liveAppend: String?
    public var liveAppendBaseUTF8: Int?
    /// The indexed page abbreviated a large payload; expansion can fetch the
    /// complete independently-reducible row bundle on demand.
    public var detailAvailable: Bool
    /// A routine lifecycle notice (subagent spawned/finished, background job
    /// started/done) that belongs with the surrounding agent work, so it does
    /// not break a foldable activity run (``TranscriptBlocks``).
    public var isRoutineActivity: Bool

    public init(
        id: String, kind: Kind, seq: Int64, actor: String, ts: String,
        updatedSeq: Int64? = nil,
        userInputStatus: UserInputStatus? = nil, actorEmoji: String = "",
        liveAppend: String? = nil, liveAppendBaseUTF8: Int? = nil,
        detailAvailable: Bool = false, isRoutineActivity: Bool = false
    ) {
        self.id = id
        self.kind = kind
        self.seq = seq
        self.updatedSeq = updatedSeq ?? seq
        self.actor = actor
        self.userInputStatus = userInputStatus
        self.actorEmoji = actorEmoji
        self.ts = ts
        self.liveAppend = liveAppend
        self.liveAppendBaseUTF8 = liveAppendBaseUTF8
        self.detailAvailable = detailAvailable
        self.isRoutineActivity = isRoutineActivity
    }

    /// Whether this is an unanswered question that a later `session_forked`
    /// marker dropped: the fork no longer waits on it, so it must not offer
    /// an answer. `lastFork` is the index of the last ``Kind/forked(parent:)``
    /// row in the same collection (``lastForkIndex(_:)``), `index` this row's.
    public func isQuestionDroppedByFork(at index: Int, lastFork: Int?) -> Bool {
        guard let lastFork, index < lastFork,
              case .question(_, _, .none) = kind else { return false }
        return true
    }

    /// The index of the last fork marker row in `rows`, if any.
    public static func lastForkIndex<C: RandomAccessCollection>(_ rows: C) -> Int?
    where C.Element == TranscriptRow, C.Index == Int {
        rows.lastIndex { if case .forked = $0.kind { return true } else { return false } }
    }

    /// Whether this row opens a run of consecutive rows from one subagent and
    /// so carries its "🌻 name" heading. Like a chat app grouping a sender's
    /// messages, later rows in the run share that single heading instead of
    /// repeating it above every tool call. Coordinator, user, and system rows
    /// never take a heading and end any run; a nil `previous` (the first
    /// mounted row) always starts one.
    public func startsActorRun(after previous: TranscriptRow?) -> Bool {
        guard !actorEmoji.isEmpty else { return false }
        guard let previous else { return true }
        return previous.actor != actor || previous.actorEmoji != actorEmoji
    }
}

/// A pure reducer that folds a session's ``Ycc_V1_Event`` stream into an ordered
/// transcript of ``TranscriptRow`` values — "the UI is a projection of the log"
/// (docs/remote-api.md "Event model").
///
/// The same reducer serves live (`Subscribe`) and persisted
/// (`GetSessionTranscript`) sources: persisted is simply "fold with no live
/// tail". It is deliberately dependency-free and `Sendable` so it can be
/// unit-tested headlessly, and it never throws — malformed or unknown payloads
/// degrade gracefully rather than crash (forward-compat).
public struct SessionProjection: Sendable, Equatable {
    /// Stable synthetic id for the coordinator's live-tail row. Subagent tails
    /// add their actor name so interleaved streams update independent SwiftUI
    /// subtrees instead of repeatedly replacing one another.
    public static let liveTailID = "live-tail"

    /// Durable rows in log order (excludes transient live tails).
    public private(set) var durableRows: [TranscriptRow] = []
    /// One transient live-tail row per actor, in first-seen order. Keeping this
    /// order stable prevents concurrent subagent streams from jumping around as
    /// their snapshots interleave.
    public private(set) var liveTails: [TranscriptRow] = []
    /// Compatibility accessor for callers interested in the most recently added
    /// tail. Rendering should use ``liveTails`` so concurrent actors stay visible.
    public var liveTail: TranscriptRow? { liveTails.last }

    /// Fixed, deliberately non-semantic identity palette. Assignment follows the
    /// first durable subagent lifecycle/output event (or live output for legacy
    /// logs) and cycles deterministically if an unusually large session exhausts
    /// the distinct plants; the textual actor label always remains visible.
    public static let subagentEmojiPalette = [
        "🌵", "🌿", "🍄", "🌻", "🌱", "🌴", "🌲", "🌳",
        "🪴", "🍀", "🎋", "🪻", "🌷", "🪷", "🌺", "🌾",
    ]
    private var subagentEmojiByActor: [String: String] = [:]
    private var nextSubagentEmojiIndex = 0
    /// Versions are retained even for unloaded indexed rows so a page captured
    /// before a live upsert/tombstone cannot later install stale content.
    private var indexedRowVersions: [String: Int64] = [:]
    private var indexedTombstoneVersions: [String: Int64] = [:]
    private var indexedPendingRows: [String: TranscriptRow] = [:]
    /// Explicitly fetched detail belongs to this open session, not a particular
    /// snapshot. Reuse it only when the server confirms the exact same version.
    private var indexedLoadedDetails: [String: TranscriptRow] = [:]
    /// A truncated pending-question state needs detail even when its old row is
    /// outside the loaded page. Separate this from openQuestionRowID, which stays
    /// set after an optimistic answer solely to fold the authoritative answer row.
    private var indexedPendingDetailRowID: String?

    /// Highest **persisted** seq folded so far — the reconnect resume cursor.
    /// Transient events (seq 0) never advance it.
    public private(set) var lastPersistedSeq: Int64 = 0
    /// The daemon index build the installed indexed rows came from
    /// (`SessionViewState.indexGeneration`); rows of another build don't merge.
    public private(set) var indexGeneration: Int64 = 0
    /// RFC3339 timestamp of the newest durable event folded so far, in the
    /// *daemon's* clock. This is what the client records as "seen up to here"
    /// for unread tracking (``SessionReadStore``): comparing daemon stamps to
    /// daemon stamps keeps a skewed phone clock out of the decision. It counts
    /// every durable event, not only the ones that produce a row, so a session
    /// whose tail is render-suppressed lifecycle noise still reads as fully seen.
    public private(set) var lastEventTimestamp: String = ""
    /// The currently-open question, if any (cleared by `question_answered`).
    public private(set) var pendingQuestion: PendingQuestion?
    /// Row id of the most recent `question_asked` row, kept even after the gate
    /// is closed optimistically (``resolvePendingQuestion(answer:)``) so the
    /// authoritative `question_answered` event can still fold its answer into
    /// the right row. Without it, an optimistic close orphaned the event and the
    /// transcript card kept reading "Waiting for an answer".
    private var openQuestionRowID: String?
    /// Retain the full batch if an unflagged ask is later marked automatic by its answer.
    private var openQuestions: [Question] = []
    /// The session's derived lifecycle phase, folded from lifecycle events.
    public private(set) var phase: Phase = .running
    /// Durable acknowledgement of a pause request, before the safe checkpoint.
    public private(set) var pauseRequested = false
    /// Qualifies an `.idle` phase: the coordinator's last report left delegated
    /// work (a subagent / background job) running that will resume it
    /// (`session_idle.awaiting_jobs`). Present as active, not finished. Cleared
    /// by the next coordinator-side phase change; subagent activity never
    /// touches it.
    public private(set) var awaitingJobs = false
    /// The logical model driving the session's coordinator — "which model is
    /// doing the work". Folded from the log itself rather than from `ListModels`,
    /// which only reports the daemon's GLOBAL role defaults and therefore lies
    /// about a session started with a per-session `coordinator_model` override.
    /// Sources, in increasing authority: `session_started`
    /// (`coordinator`), `role_config_changed` (`coordinator`), and each
    /// coordinator `model_turn` (`model_name` — the model that actually produced
    /// the turn). Empty for logs written before the field existed.
    public private(set) var coordinatorModel: String = ""
    /// Coarse prompt-size estimate from the newest completed coordinator
    /// `model_turn`. This is deliberately distinct from cumulative input/output
    /// usage: it answers how large the coordinator's active conversation context
    /// was at its latest model call. Nil for older logs that predate
    /// `context_tokens_est` and before the first completed turn.
    public private(set) var currentContextTokensEstimate: Int?
    /// False after the daemon reports that its one compact replacement also
    /// overflowed; clients should direct the user to a larger model instead of
    /// advertising another identical rollover.
    public private(set) var rolloverAvailable: Bool = true
    /// Backlog task ids the session focused (`task_focus`), distinct, in the
    /// order seen. Like the listed summary's `focus_tasks` the set only grows.
    /// Indexed state carries the whole session's list
    /// (`SessionViewState.focus_tasks`), so a claim beyond the loaded pages
    /// or after the session list was loaded still reaches the header.
    public private(set) var focusTasks: [String] = []
    public init() {}

    /// A derived, coarse lifecycle phase for chrome (banners, toolbar). Folded
    /// from lifecycle events — the event stream is the source of truth, never an
    /// optimistic client mutation.
    public enum Phase: Equatable, Sendable {
        /// The session is active (default; also after `resumed`/`user_input`/turn).
        case running
        /// Gracefully paused after `interrupted` — awaiting a steer or `Resume`.
        case paused
        /// The agent finished its work and is idle (`session_idle`).
        case idle
        /// The session errored (`session_error`), carrying the message. The
        /// `retryable` flag mirrors the daemon's classification (loop.go): a
        /// transient failure (rate limit, server/network) can be re-attempted via
        /// `Resume`, while a terminal one (auth, invalid request, context length)
        /// cannot. Defaults to `true` for generic errors that carry no flag.
        case error(String, retryable: Bool)
        /// The session was hard-stopped / ended (`session_stopped`/`session_ended`).
        case stopped
    }

    /// A single question within a (possibly batched) `ask_user` gate.
    public struct Question: Equatable, Sendable {
        public var prompt: String
        public var options: [String]
        public init(prompt: String, options: [String]) {
            self.prompt = prompt
            self.options = options
        }
    }

    /// A pending `ask_user` gate awaiting an answer. Carries the FULL batch so
    /// the answer sheet can render every question; the summary `prompt`/`options`
    /// drive the compact transcript row.
    public struct PendingQuestion: Equatable, Sendable {
        /// Summary prompt for the transcript row (first question, `(+N more)`).
        public var prompt: String
        /// Summary options for the transcript row (first question's options).
        public var options: [String]
        /// Every question in the batch (one entry for a single question).
        public var questions: [Question]
        /// Row id of the question row, so an answer can resolve it in place.
        public var rowID: String

        /// Whether this gate holds more than one question (answered positionally).
        public var isBatch: Bool { questions.count > 1 }

        public init(prompt: String, options: [String], questions: [Question], rowID: String) {
            self.prompt = prompt
            self.options = options
            self.questions = questions
            self.rowID = rowID
        }
    }

    /// The full ordered rows to render: durable rows followed by all live tails.
    public var rows: [TranscriptRow] { durableRows + liveTails }

    /// Drop all transient live tails. Call before re-subscribing so stale streamed
    /// output from before a disconnect doesn't linger until each actor emits its
    /// next delta or durable `model_turn`.
    public mutating func clearLiveTails() {
        liveTails.removeAll(keepingCapacity: true)
    }

    /// Compatibility alias retained for single-stream callers.
    public mutating func clearLiveTail() {
        clearLiveTails()
    }

    /// Fold a single event into the projection. Idempotent on already-seen
    /// persisted seqs, so a replay-from-seq reconnect that re-delivers events
    /// causes no duplication.
    public mutating func apply(_ event: Ycc_V1_Event) {
        // Transient events (turn_delta and friends) carry seq 0, are never
        // persisted, and must never advance the resume cursor.
        if event.transient || event.seq == 0 {
            applyTransient(event)
            return
        }

        // Skip anything at or below the cursor: a reconnect replays seq > cursor,
        // but tolerate an inclusive/overlapping replay without duplicating rows.
        if event.seq <= lastPersistedSeq {
            return
        }
        lastPersistedSeq = event.seq
        if !event.ts.isEmpty { lastEventTimestamp = event.ts }

        let data = Self.parse(event.dataJson)
        foldPhase(type: event.type, actor: event.actor, data: data)
        foldCoordinatorModel(type: event.type, actor: event.actor, data: data)
        foldCurrentContext(type: event.type, actor: event.actor, data: data)
        if event.type == "task_focus" { foldFocusTask(data["task"] as? String) }

        switch event.type {
        case "user_input":
            let text = Self.text(data)
            let pictures = (data["images"] as? [[String: Any]] ?? []).map {
                TranscriptRow.Picture(
                    attachmentID: ($0["attachment_id"] as? String) ?? "",
                    mediaType: ($0["media_type"] as? String) ?? "",
                    filename: ($0["filename"] as? String) ?? ""
                )
            }
            let status: TranscriptRow.UserInputStatus = data["queued"] as? Bool == true
                ? .queued : .delivered
            appendDurable(
                event, .userMessage(text: text, pictures: pictures), userInputStatus: status)

        case "user_input_delivered":
            applyUserInputDelivered(data)

        case "model_turn":
            // The durable turn is the source of truth for this actor only. Other
            // subagents may still be streaming concurrently and keep their tails.
            removeLiveTail(actor: event.actor)
            let text = Self.text(data)
            // Tool-use turns carry empty text — no empty bubble.
            if !text.isEmpty {
                appendDurable(event, .modelMessage(text: text))
            }

        case "thinking":
            let text = Self.text(data)
            if !text.isEmpty {
                appendDurable(event, .thinking(text: text))
            }

        case "tool_call":
            applyToolCall(event, data)

        case "tool_result":
            applyToolResult(event, data)

        case "question_asked":
            applyQuestionAsked(event, data)

        case "question_answered":
            applyQuestionAnswered(data)

        case "subagent_spawned", "subagent_finished", "review_submitted":
            // These lifecycle events are emitted by the coordinator, but their
            // payload identifies the subagent they describe. Project that actor
            // onto the row so it shares the agent's plant identity. Once the actor
            // is known, use a compact summary that does not repeat the prefix.
            let relatedActor = Self.relatedSubagentActor(type: event.type, data: data)
            let text: String?
            if relatedActor == nil {
                text = Self.systemSummary(type: event.type, data: data)
            } else {
                text = Self.subagentSystemSummary(type: event.type, data: data)
            }
            if let text {
                if event.type == "review_submitted" {
                    appendDurable(event, .review(Self.review(data)), actor: relatedActor)
                } else {
                    let failed = !Self.stringField(data, "error").isEmpty
                    appendDurable(event, .system(text: text), actor: relatedActor,
                                  isRoutineActivity: !failed)
                }
            }

        case "session_error":
            // Terminal deltas are lossy transient hints. The durable failure is
            // authoritative and retires only the failed actor's streamed tail.
            removeLiveTail(actor: event.actor)
            if let text = Self.systemSummary(type: event.type, data: data) {
                appendDurable(event, .system(text: text))
            }

        case "session_idle":
            // Session-level completion means no actor remains live, even if one
            // or more terminal transient deltas were dropped under backpressure —
            // unless the report left delegated work running, whose subagents keep
            // streaming: then only the coordinator's own tail is retired.
            if (data["awaiting_jobs"] as? Bool) == true {
                removeLiveTail(actor: event.actor)
            } else {
                clearLiveTails()
            }
            // The report is the session's canonical human-facing result. If the
            // immediately preceding model bubble is repeated as the report's
            // exact text/prefix, replace it so the same answer is not shown twice.
            let report = Self.stringField(data, "report").trimmingCharacters(in: .whitespacesAndNewlines)
            if !report.isEmpty {
                if case let .modelMessage(text)? = durableRows.last?.kind,
                   Self.report(report, startsWithTurn: text) {
                    durableRows.removeLast()
                }
                appendDurable(event, .finalReport(text: report))
            } else {
                appendDurable(event, .system(text: "Session finished"))
            }

        case "session_stopped", "session_ended":
            clearLiveTails()
            if let text = Self.systemSummary(type: event.type, data: data) {
                appendDurable(event, .system(text: text))
            }

        case "commit_made":
            // A dedicated row carrying the sha so the view can drill into the
            // commit's diff (GetCommitDiff). Falls back to a plain summary.
            if let text = Self.systemSummary(type: "commit_made", data: data) {
                let sha = (data["sha"] as? String) ?? ""
                appendDurable(event, .commit(text: text, sha: sha))
            }

        case "session_forked":
            // A fork waits for input, whatever the parent was doing (see
            // foldPhase); a question still open in the copied prefix is dropped.
            clearLiveTails()
            pendingQuestion = nil
            openQuestionRowID = nil
            openQuestions = []
            indexedPendingDetailRowID = nil
            appendDurable(event, .forked(parent: Self.stringField(data, "parent")))

        case "coordination_notice":
            // What other sessions are doing, folded to its first line.
            let text = Self.stringField(data, "text").trimmingCharacters(in: .whitespacesAndNewlines)
            if !text.isEmpty {
                appendDurable(event, .coordination(text: text))
            }

        default:
            // Lifecycle + everything else (incl. unknown future types) → a
            // compact system row. Never crash on an unrecognized type.
            if let text = Self.systemSummary(type: event.type, data: data) {
                let done = (data["status"] as? String) == "done"
                let routineJob = event.type == "job_started"
                    || ((event.type == "job_finished" || event.type == "job_claimed") && done)
                appendDurable(event, .system(text: text), isRoutineActivity: routineJob)
            }
        }
    }

    /// Fold every event in order — a convenience for one-pass folds and tests.
    public mutating func apply<S: Sequence>(_ events: S) where S.Element == Ycc_V1_Event {
        for event in events {
            apply(event)
        }
    }

    // MARK: - Transient handling

    private mutating func applyTransient(_ event: Ycc_V1_Event) {
        guard event.type == "turn_delta" else {
            // Unknown transient types are ignored (broadcast-only UI hints).
            return
        }
        let data = Self.parse(event.dataJson)
        let done = (data["done"] as? Bool) ?? false
        let text = Self.text(data)
        // A terminating delta ({"text":"","done":true}) clears only its actor's
        // tail; other agents may still be producing turns in parallel.
        if done || text.isEmpty {
            removeLiveTail(actor: event.actor)
            return
        }
        let actor = Self.normalizedActor(event.actor)
        let row = TranscriptRow(
            id: Self.liveTailRowID(for: actor),
            kind: .liveTail(text: text),
            seq: 0,
            actor: actor,
            ts: event.ts,
            actorEmoji: subagentEmoji(for: actor),
            liveAppend: data["append"] as? String,
            liveAppendBaseUTF8: Self.integerField(data, "append_base_utf8")
        )
        if let index = liveTails.firstIndex(where: { $0.actor == actor }) {
            liveTails[index] = row
        } else {
            liveTails.append(row)
        }
    }

    /// Empty actors occur in a few legacy/test events; they represent the
    /// coordinator and must pair with a later explicitly-tagged coordinator turn.
    private static func normalizedActor(_ actor: String) -> String {
        actor.isEmpty ? "coordinator" : actor
    }

    private static func isSubagentActor(_ actor: String) -> Bool {
        switch normalizedActor(actor).lowercased() {
        case "coordinator", "user", "system", "daemon": return false
        default: return true
        }
    }

    private mutating func subagentEmoji(for actor: String) -> String {
        let actor = Self.normalizedActor(actor)
        guard Self.isSubagentActor(actor) else { return "" }
        if let assigned = subagentEmojiByActor[actor] { return assigned }
        let emoji = Self.subagentEmojiPalette[
            nextSubagentEmojiIndex % Self.subagentEmojiPalette.count]
        subagentEmojiByActor[actor] = emoji
        nextSubagentEmojiIndex += 1
        return emoji
    }

    /// Coordinator-authored lifecycle rows still describe one concrete subagent.
    /// Return its engine actor label so those rows share the same visual identity.
    private static func relatedSubagentActor(
        type: String, data: [String: Any]
    ) -> String? {
        let role = (data["role"] as? String) ?? (type == "review_submitted" ? "reviewer" : "")
        switch role {
        case "generic":
            guard let id = data["agent_id"] as? String, !id.isEmpty else { return nil }
            return "agent:\(id)"
        case "implementer":
            return "implementer"
        case "reviewer":
            guard let model = data["model"] as? String, !model.isEmpty else { return nil }
            return "reviewer:\(model)"
        default:
            return nil
        }
    }

    private static func subagentSystemSummary(
        type: String, data: [String: Any]
    ) -> String? {
        switch type {
        case "subagent_spawned":
            return "Spawned"
        case "subagent_finished":
            let error = (data["error"] as? String) ?? ""
            return error.isEmpty ? "Finished" : "Failed: \(firstLine(error))"
        case "review_submitted":
            return reviewSummary(data)
        default:
            return nil
        }
    }

    private static func reviewSummary(_ data: [String: Any]) -> String {
        review(data).text
    }

    private static func review(_ data: [String: Any]) -> TranscriptRow.Review {
        let reviewer = (data["reviewer"] as? String) ?? (data["model"] as? String) ?? "reviewer"
        let model = (data["logical_model"] as? String) ?? ""
        let severities = (data["findings_by_severity"] as? [String: Int]) ?? [:]
        let counts = severities.keys.sorted().map { "\($0):\(severities[$0] ?? 0)" }.joined(separator: ", ")
        let findings = integerField(data, "findings").map { n in
            let base = n == 1 ? "1 finding" : "\(n) findings"
            return counts.isEmpty ? base : "\(base) (\(counts))"
        } ?? ""
        return TranscriptRow.Review(
            reviewer: model.isEmpty || model == reviewer ? reviewer : "\(reviewer) (\(model))",
            round: integerField(data, "round"),
            verdict: ((data["verdict"] as? String) ?? "unknown").uppercased(),
            findings: findings,
            summary: firstLine((data["summary"] as? String) ?? ""),
            task: (data["task"] as? String) ?? "",
            reviewedSnapshot: (data["reviewed_snapshot_id"] as? String) ?? "")
    }

    private static func liveTailRowID(for actor: String) -> String {
        actor == "coordinator" ? Self.liveTailID : "\(Self.liveTailID):\(actor)"
    }

    private mutating func removeLiveTail(actor: String) {
        let actor = Self.normalizedActor(actor)
        liveTails.removeAll { $0.actor == actor }
    }

    // MARK: - User input delivery

    private mutating func applyUserInputDelivered(_ data: [String: Any]) {
        guard let sequence = Self.integerField(data, "seq") else { return }
        let referencedSeq = Int64(sequence)
        guard let index = durableRows.lastIndex(where: { $0.seq == referencedSeq }),
              case .userMessage = durableRows[index].kind
        else { return }
        durableRows[index].userInputStatus = .delivered
    }

    // MARK: - Tool pairing

    private mutating func applyToolCall(_ event: Ycc_V1_Event, _ data: [String: Any]) {
        let name = (data["name"] as? String) ?? "tool"
        let id = (data["id"] as? String) ?? ""
        let args = Self.stringField(data, "args")
        let rowID = id.isEmpty ? "seq-\(event.seq)" : "tool-\(id)"
        appendDurable(
            event,
            .tool(name: name, status: .running, args: args, output: ""),
            id: rowID
        )
    }

    private mutating func applyToolResult(_ event: Ycc_V1_Event, _ data: [String: Any]) {
        let id = (data["id"] as? String) ?? ""
        let name = (data["name"] as? String) ?? "tool"
        let isError = (data["error"] as? Bool) ?? false
        let output = Self.stringField(data, "result")
        let status: TranscriptRow.ToolStatus = isError ? .error : .ok
        let rowID = id.isEmpty ? "" : "tool-\(id)"

        // Pair with the earlier tool_call row when present; keep its position.
        if !rowID.isEmpty,
           let idx = durableRows.lastIndex(where: { $0.id == rowID }),
           case let .tool(callName, _, args, _) = durableRows[idx].kind {
            durableRows[idx].kind = .tool(
                name: callName.isEmpty ? name : callName,
                status: status,
                args: args,
                output: output
            )
            return
        }
        // Orphan result (no matching call) → a standalone tool row.
        appendDurable(
            event,
            .tool(name: name, status: status, args: "", output: output),
            id: rowID.isEmpty ? "seq-\(event.seq)" : rowID
        )
    }

    // MARK: - Phase folding

    /// Fold a durable event into the coordinator session's derived ``phase``.
    /// While paused, ordinary output cannot prove that the coordinator resumed:
    /// concurrent subagents may continue emitting activity, and a `user_input`
    /// echo may only mean the daemon accepted a queued steer. A durable `resumed`
    /// (or another terminal/session lifecycle event) is authoritative.
    private mutating func foldPhase(type: String, actor: String, data: [String: Any]) {
        // Subagents have independent activity and failures; none of their events
        // change the coordinator session chrome.
        guard !Self.isSubagentActor(actor) else { return }

        switch type {
        case "pause_requested":
            pauseRequested = true
        case "interrupted":
            pauseRequested = false
            phase = .paused
        case "session_idle":
            phase = .idle
            awaitingJobs = (data["awaiting_jobs"] as? Bool) == true
        case "session_error":
            if (data["action"] as? String) == "switch_model" {
                rolloverAvailable = false
            }
            let msg = (data["msg"] as? String)
                ?? (data["error"] as? String)
                ?? (data["text"] as? String) ?? ""
            // Absent flag ⇒ retryable (generic/max-turns errors are worth a retry);
            // only an explicit `retryable=false` (auth, invalid request, context
            // length) suppresses the affordance.
            let retryable = (data["retryable"] as? Bool) ?? true
            phase = .error(msg, retryable: retryable)
        case "session_stopped", "session_ended":
            pauseRequested = false
            phase = .stopped
        case "pause_cancelled", "session_reopened":
            pauseRequested = false
        case "session_forked":
            pauseRequested = false
            phase = .idle
        case "role_config_changed":
            let nextCoordinator = (data["coordinator"] as? String) ?? ""
            if !nextCoordinator.isEmpty && nextCoordinator != coordinatorModel {
                rolloverAvailable = true
            }
        case "resumed", "session_started":
            pauseRequested = false
            phase = .running
        case "user_input", "user_input_delivered", "model_turn", "thinking",
             "tool_call", "tool_result", "question_asked":
            if phase != .paused { phase = .running }
        default:
            break
        }
        // Only the idle report that carried it keeps the qualifier; any later
        // coordinator phase change or fork ends it, and so does a reopen, unless
        // it records that the session is again idle waiting on background jobs
        // that survived a daemon restart.
        if type == "session_reopened" && phase == .idle {
            awaitingJobs = (data["awaiting_jobs"] as? Bool) == true
        } else if phase != .idle || type == "session_reopened" || type == "session_forked" {
            awaitingJobs = false
        }
    }

    // MARK: - Task focus folding

    private mutating func foldFocusTask(_ raw: String?) {
        let id = raw?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if !id.isEmpty, !focusTasks.contains(id) { focusTasks.append(id) }
    }

    /// Fold the `task_focus` events an indexed page carries. An earlier page's
    /// new ids go before the ones already known, keeping first-seen order.
    private mutating func foldFocusTasks(in rows: [Ycc_V1_SessionPresentationRow], earlier: Bool = false) {
        var page = SessionProjection()
        for event in rows.lazy.flatMap(\.events) where event.type == "task_focus" {
            page.foldFocusTask(Self.parse(event.dataJson)["task"] as? String)
        }
        let added = page.focusTasks.filter { !focusTasks.contains($0) }
        guard !added.isEmpty else { return }
        focusTasks = earlier ? added + focusTasks : focusTasks + added
    }

    // MARK: - Coordinator model folding

    /// Track which logical model is producing the session's top-level turns.
    /// A subagent turn (implementer/reviewer actor) must never overwrite it —
    /// the coordinator is the agent the transcript's chrome is about.
    private mutating func foldCoordinatorModel(
        type: String, actor: String, data: [String: Any]
    ) {
        switch type {
        case "session_started", "role_config_changed":
            let name = (data["coordinator"] as? String) ?? ""
            if !name.isEmpty { coordinatorModel = name }
        case "model_turn":
            guard actor.isEmpty || actor == "coordinator" else { return }
            let name = (data["model_name"] as? String) ?? ""
            if !name.isEmpty { coordinatorModel = name }
        default:
            break
        }
    }

    /// Keep context telemetry scoped to the coordinator. Implementer/reviewer
    /// turns have independent histories, so allowing their newer events to win
    /// would make the session screen report a subagent's context as the current
    /// session context. Missing telemetry never clears a previously known value.
    private mutating func foldCurrentContext(
        type: String, actor: String, data: [String: Any]
    ) {
        guard type == "model_turn", actor.isEmpty || actor == "coordinator",
              let estimate = Self.integerField(data, "context_tokens_est"),
              estimate >= 0 else { return }
        currentContextTokensEstimate = estimate
    }

    // MARK: - Questions

    private mutating func applyQuestionAsked(_ event: Ycc_V1_Event, _ data: [String: Any]) {
        let questions = Self.allQuestions(data)
        let summary = Self.summaryQuestion(questions)
        let rowID = "seq-\(event.seq)"
        let automatic = data["auto"] as? Bool == true
        appendDurable(
            event,
            automatic ? .assumption(questions: questions, response: nil)
                : .question(prompt: summary.prompt, options: summary.options, answer: nil),
            id: rowID
        )
        pendingQuestion = automatic ? nil : PendingQuestion(
            prompt: summary.prompt,
            options: summary.options,
            questions: questions,
            rowID: rowID
        )
        openQuestionRowID = rowID
        openQuestions = questions
    }

    private mutating func applyQuestionAnswered(_ data: [String: Any]) {
        foldAnswer(Self.answerText(data), automatic: data["auto"] as? Bool == true)
        pendingQuestion = nil
        openQuestionRowID = nil
        openQuestions = []
    }

    /// Close the pending-question gate optimistically, once the daemon has
    /// accepted an answer but before the `question_answered` event arrives, and
    /// resolve the transcript row with the answer text this client sent. The
    /// event stays authoritative — when it lands it overwrites the row with the
    /// daemon's canonical answer — but the card must not keep saying "waiting"
    /// while the round trip (or a stream reconnect) completes.
    public mutating func resolvePendingQuestion(answer: String) {
        foldAnswer(answer)
        pendingQuestion = nil
        indexedPendingDetailRowID = nil
    }

    /// Whether the daemon has an `ask_user` gate waiting — including a batch
    /// whose full detail is still loading. Text-only input sent now is consumed
    /// as the answer rather than recorded as a user message.
    public var awaitsAnswer: Bool {
        pendingQuestion != nil || indexedPendingDetailRowID != nil
    }

    /// Whether the daemon still considers the question on row `rowID` open —
    /// true after an optimistic ``resolvePendingQuestion(answer:)`` until the
    /// authoritative answer (or a state without the question) is folded.
    public func isQuestionOpen(rowID: String) -> Bool {
        openQuestionRowID == rowID
    }

    /// Undo an optimistic ``resolvePendingQuestion(answer:)`` after the answer
    /// RPC failed: re-open the gate and clear the row's local answer. Only
    /// applies while the daemon still considers that question open — if the
    /// authoritative `question_answered` event (or a state without the question)
    /// arrived meanwhile, the durable truth wins and nothing is restored.
    /// Returns whether the gate was re-opened.
    @discardableResult
    public mutating func restorePendingQuestion(_ question: PendingQuestion) -> Bool {
        guard pendingQuestion == nil, openQuestionRowID == question.rowID else { return false }
        pendingQuestion = question
        openQuestions = question.questions
        if let idx = durableRows.lastIndex(where: { $0.id == question.rowID }),
           case let .question(prompt, options, _) = durableRows[idx].kind {
            durableRows[idx].kind = .question(prompt: prompt, options: options, answer: nil)
        }
        return true
    }

    /// Mark the open question row answered. An empty answer still resolves the
    /// row (the gate is closed either way) but never overwrites text already
    /// folded in, so an optimistic answer survives a payload we can't parse.
    private mutating func foldAnswer(_ answer: String, automatic: Bool = false) {
        guard let rowID = pendingQuestion?.rowID ?? openQuestionRowID,
              let idx = durableRows.lastIndex(where: { $0.id == rowID }) else { return }
        switch durableRows[idx].kind {
        case let .assumption(questions, existing):
            let text = answer.isEmpty ? (existing ?? "") : answer
            durableRows[idx].kind = .assumption(questions: questions, response: text)
        case let .question(prompt, options, existing):
            let text = answer.isEmpty ? (existing ?? "") : answer
            if automatic {
                let questions = openQuestions.isEmpty
                    ? [Question(prompt: prompt, options: options)] : openQuestions
                durableRows[idx].kind = .assumption(questions: questions, response: text)
            } else {
                durableRows[idx].kind = .question(prompt: prompt, options: options, answer: text)
            }
        default:
            break
        }
    }

    // MARK: - Indexed presentation

    /// Install a daemon-reduced current state and independently reducible page.
    /// No event preceding the page is needed for row pairing or session chrome.
    public mutating func installIndexed(
        state: Ycc_V1_SessionViewState,
        rows: [Ycc_V1_SessionPresentationRow]
    ) {
        installIndexed(state: state, rows: rows, decoded: rows.map(Self.decodeIndexedRow))
    }

    /// Decoding is pure and can run off the UI executor. Detail/version state is
    /// reconciled only when the decoded snapshot is installed on the main actor.
    static func decodeIndexedRows(_ rows: [Ycc_V1_SessionPresentationRow]) throws -> [TranscriptRow?] {
        var decoded: [TranscriptRow?] = []
        decoded.reserveCapacity(rows.count)
        for (index, encoded) in rows.enumerated() {
            if index.isMultiple(of: 16) { try Task.checkCancellation() }
            decoded.append(decodeIndexedRow(encoded))
        }
        try Task.checkCancellation()
        return decoded
    }

    mutating func installIndexed(
        state: Ycc_V1_SessionViewState,
        rows: [Ycc_V1_SessionPresentationRow],
        decoded: [TranscriptRow?]
    ) {
        applyIndexedState(state)
        if state.indexGeneration != indexGeneration {
            // A rebuilt index can reuse a row id and version for different
            // content: expanded rows of the old build must not survive it.
            indexedLoadedDetails.removeAll()
            indexGeneration = state.indexGeneration
        }
        durableRows = zip(rows, decoded).compactMap { encoded, row in
            decodeIndexedRowPreservingDetail(encoded, decoded: row)
        }
        indexedRowVersions = Dictionary(uniqueKeysWithValues: durableRows.map { ($0.id, $0.updatedSeq) })
        indexedTombstoneVersions.removeAll(keepingCapacity: true)
        indexedPendingRows.removeAll(keepingCapacity: true)
        subagentEmojiByActor.removeAll(keepingCapacity: true)
        for row in durableRows where Self.isSubagentActor(row.actor) {
            subagentEmojiByActor[Self.normalizedActor(row.actor)] = row.actorEmoji
        }
        liveTails.removeAll(keepingCapacity: true)
        foldFocusTasks(in: rows)
    }

    /// Prepend an earlier page with a sequence-aware merge. Versions learned from
    /// live updates are retained even for unloaded rows, so a response captured
    /// before an upsert or deletion cannot resurrect stale content.
    public mutating func prependIndexed(
        _ rows: [Ycc_V1_SessionPresentationRow], indexedThroughSeq: Int64
    ) {
        prependIndexed(rows, indexedThroughSeq: indexedThroughSeq, decoded: rows.map(Self.decodeIndexedRow))
    }

    mutating func prependIndexed(
        _ rows: [Ycc_V1_SessionPresentationRow], indexedThroughSeq: Int64,
        decoded: [TranscriptRow?]
    ) {
        var prepended: [TranscriptRow] = []
        for (encoded, decodedRow) in zip(rows, decoded) {
            let known = indexedRowVersions[encoded.id] ?? 0
            let tombstone = indexedTombstoneVersions[encoded.id] ?? 0
            var candidate: TranscriptRow?
            if let pending = indexedPendingRows[encoded.id],
               pending.updatedSeq >= known, pending.updatedSeq > tombstone {
                // The page proves this old row is now in the requested range, but
                // its captured payload predates a live upsert. Install the buffered
                // current row rather than either stale content or no row at all.
                candidate = pending
            } else if encoded.updatedSeq <= indexedThroughSeq,
                      encoded.updatedSeq >= known, encoded.updatedSeq > tombstone {
                candidate = decodeIndexedRowPreservingDetail(encoded, decoded: decodedRow)
            }
            guard var row = candidate else { continue }
            indexedPendingRows.removeValue(forKey: row.id)
            indexedRowVersions[row.id] = row.updatedSeq
            row.actorEmoji = subagentEmoji(for: row.actor)
            if let index = durableRows.firstIndex(where: { $0.id == row.id }) {
                durableRows[index] = row
            } else {
                prepended.append(row)
            }
        }
        durableRows.insert(contentsOf: prepended, at: 0)
        foldFocusTasks(in: rows, earlier: true)
    }

    /// Apply one coalesced, gap-free indexed update. The daemon guarantees that
    /// this mutation contains every row change through the state's watermark.
    public mutating func applyIndexed(
        state: Ycc_V1_SessionViewState,
        upserts: [Ycc_V1_SessionPresentationRow],
        deletedIDs: [String]
    ) {
        guard state.indexedThroughSeq > lastPersistedSeq else { return }
        applyIndexedTailRetirement(state: state, rows: upserts)
        applyIndexedState(state)
        foldFocusTasks(in: upserts)
        if !deletedIDs.isEmpty {
            let deleted = Set(deletedIDs)
            for id in deletedIDs {
                indexedTombstoneVersions[id] = state.indexedThroughSeq
                indexedRowVersions[id] = max(indexedRowVersions[id] ?? 0, state.indexedThroughSeq)
                indexedPendingRows.removeValue(forKey: id)
                indexedLoadedDetails.removeValue(forKey: id)
            }
            durableRows.removeAll { deleted.contains($0.id) }
        }
        let newestPosition = durableRows.last?.seq ?? 0
        for encoded in upserts {
            let known = indexedRowVersions[encoded.id] ?? 0
            let tombstone = indexedTombstoneVersions[encoded.id] ?? 0
            guard encoded.updatedSeq >= known, encoded.updatedSeq > tombstone,
                  var row = decodeIndexedRowPreservingDetail(encoded) else { continue }
            indexedRowVersions[row.id] = row.updatedSeq
            indexedTombstoneVersions.removeValue(forKey: row.id)
            row.actorEmoji = subagentEmoji(for: row.actor)
            if let index = durableRows.firstIndex(where: { $0.id == row.id }) {
                indexedPendingRows.removeValue(forKey: row.id)
                durableRows[index] = row
            } else if encoded.positionSeq > newestPosition {
                indexedPendingRows.removeValue(forKey: row.id)
                durableRows.append(row)
            } else {
                indexedPendingRows[row.id] = row
            }
        }
    }

    /// Whether bounded current state requires a full pending-question row, even
    /// when that old row is not part of the loaded presentation page.
    public func needsIndexedPendingDetail(rowID: String) -> Bool {
        indexedPendingDetailRowID == rowID
    }

    /// The pending-question row whose full detail is still required, if any.
    public var pendingDetailRowID: String? { indexedPendingDetailRowID }

    /// Replace an abbreviated loaded row only if it is still the same version.
    /// A detail response racing a newer tool result must never overwrite it. A
    /// required pending-question detail may restore state without inserting its
    /// out-of-page transcript row.
    public mutating func installIndexedDetail(_ encoded: Ycc_V1_SessionPresentationRow) {
        let restoresPending = indexedPendingDetailRowID == encoded.id
        let known = indexedRowVersions[encoded.id] ?? 0
        let tombstone = indexedTombstoneVersions[encoded.id] ?? 0
        guard encoded.updatedSeq >= known, encoded.updatedSeq > tombstone,
              var row = Self.decodeIndexedRow(encoded) else { return }

        if let index = durableRows.firstIndex(where: { $0.id == row.id }) {
            guard encoded.updatedSeq >= durableRows[index].updatedSeq else { return }
            row.detailAvailable = false
            row.actorEmoji = durableRows[index].actorEmoji
            indexedLoadedDetails[row.id] = row
            indexedRowVersions[row.id] = row.updatedSeq
            durableRows[index] = row
        } else if !restoresPending {
            return
        }

        guard restoresPending else { return }
        var detailProjection = SessionProjection()
        detailProjection.apply(encoded.events)
        if let expanded = detailProjection.pendingQuestion {
            pendingQuestion = expanded
            openQuestionRowID = expanded.rowID
            openQuestions = expanded.questions
            indexedPendingDetailRowID = nil
        } else if encoded.events.contains(where: { $0.type == "question_answered" })
                    || (detailProjection.durableRows.first.map {
                        if case .assumption = $0.kind { return true }
                        return false
                    } ?? false) {
            pendingQuestion = nil
            openQuestionRowID = nil
            indexedPendingDetailRowID = nil
        }
    }

    private mutating func applyIndexedTailRetirement(
        state: Ycc_V1_SessionViewState, rows: [Ycc_V1_SessionPresentationRow]
    ) {
        if (state.phase == "idle" && !state.awaitingJobs) || state.phase == "stopped" {
            clearLiveTails()
            return
        }
        for event in rows.flatMap(\.events) {
            if event.type == "model_turn" || event.type == "session_error" {
                removeLiveTail(actor: event.actor)
            } else if event.type == "session_idle" || event.type == "session_stopped" || event.type == "session_ended" {
                clearLiveTails()
            }
        }
    }

    private mutating func applyIndexedState(_ state: Ycc_V1_SessionViewState) {
        lastPersistedSeq = state.indexedThroughSeq
        lastEventTimestamp = state.lastEventTimestamp
        coordinatorModel = state.coordinatorModel
        // The daemon's whole-session list; older daemons send none and the
        // pages' own task_focus events still contribute.
        for task in state.focusTasks { foldFocusTask(task) }
        currentContextTokensEstimate = state.hasContextTokens_p ? Int(state.contextTokens) : nil
        rolloverAvailable = state.rolloverAvailable
        pauseRequested = state.pauseRequested
        switch state.phase {
        case "paused": phase = .paused
        case "idle": phase = .idle
        case "error": phase = .error(state.errorMessage, retryable: state.errorRetryable)
        case "stopped": phase = .stopped
        default: phase = .running
        }
        awaitingJobs = phase == .idle && state.awaitingJobs
        openQuestions = []
        if state.pendingQuestionsTruncated, !state.pendingRowID.isEmpty,
           let held = pendingQuestion, held.rowID == state.pendingRowID {
            // Already expanded (from detail or the live event) and a question is
            // immutable once asked. Keep it: every state update while the gate
            // waits (e.g. each subagent event) used to clear it and refetch,
            // dismissing and re-presenting the answer sheet over and over.
            openQuestions = held.questions
            openQuestionRowID = held.rowID
            indexedPendingDetailRowID = nil
        } else if state.pendingQuestionsTruncated, !state.pendingRowID.isEmpty {
            // Do not expose an incomplete batch to AnswerQuestions. The view model
            // fetches this row's full detail, which restores all controls below.
            pendingQuestion = nil
            openQuestionRowID = state.pendingRowID
            indexedPendingDetailRowID = state.pendingRowID
        } else if !state.pendingQuestions.isEmpty, !state.pendingRowID.isEmpty {
            let questions = state.pendingQuestions.map { Question(prompt: $0.prompt, options: $0.options) }
            let summary = Self.summaryQuestion(questions)
            openQuestions = questions
            pendingQuestion = PendingQuestion(
                prompt: summary.prompt, options: summary.options,
                questions: questions, rowID: state.pendingRowID)
            openQuestionRowID = state.pendingRowID
            indexedPendingDetailRowID = nil
        } else {
            pendingQuestion = nil
            openQuestionRowID = nil
            indexedPendingDetailRowID = nil
        }
    }

    private mutating func decodeIndexedRowPreservingDetail(
        _ encoded: Ycc_V1_SessionPresentationRow, decoded: TranscriptRow? = nil
    ) -> TranscriptRow? {
        if let detail = indexedLoadedDetails[encoded.id] {
            if detail.updatedSeq == encoded.updatedSeq { return detail }
            // A new version must never inherit full text from the old version.
            indexedLoadedDetails.removeValue(forKey: encoded.id)
        }
        return decoded ?? Self.decodeIndexedRow(encoded)
    }

    /// Decode one indexed row bundle on its own, such as a
    /// `GetSessionViewDetail` response opened outside the transcript.
    public static func transcriptRow(_ encoded: Ycc_V1_SessionPresentationRow) -> TranscriptRow? {
        decodeIndexedRow(encoded)
    }

    private static func decodeIndexedRow(_ encoded: Ycc_V1_SessionPresentationRow) -> TranscriptRow? {
        var projection = SessionProjection()
        projection.apply(encoded.events)
        guard var row = projection.durableRows.first else { return nil }
        row.detailAvailable = encoded.hasDetail_p
        // The server is authoritative for stable identity/position even when a
        // malformed legacy payload made the local fallback choose another id.
        row = TranscriptRow(
            id: encoded.id, kind: row.kind, seq: encoded.positionSeq,
            actor: row.actor, ts: row.ts, updatedSeq: encoded.updatedSeq,
            userInputStatus: row.userInputStatus,
            actorEmoji: stableActorEmoji(row.actor), detailAvailable: encoded.hasDetail_p,
            isRoutineActivity: row.isRoutineActivity)
        row.turnEndSeq = projection.durableRows.lazy.compactMap(\.turnEndSeq).max()
        return row
    }

    private static func stableActorEmoji(_ actor: String) -> String {
        guard isSubagentActor(actor) else { return "" }
        var hash: UInt64 = 1469598103934665603
        for byte in actor.utf8 { hash = (hash ^ UInt64(byte)) &* 1099511628211 }
        return subagentEmojiPalette[Int(hash % UInt64(subagentEmojiPalette.count))]
    }

    // MARK: - Row helpers

    private mutating func appendDurable(
        _ event: Ycc_V1_Event,
        _ kind: TranscriptRow.Kind,
        id: String? = nil,
        actor actorOverride: String? = nil,
        userInputStatus: TranscriptRow.UserInputStatus? = nil,
        isRoutineActivity: Bool = false
    ) {
        let actor = actorOverride ?? event.actor
        var row = TranscriptRow(
            id: id ?? "seq-\(event.seq)",
            kind: kind,
            seq: event.seq,
            actor: actor,
            ts: event.ts,
            userInputStatus: userInputStatus,
            actorEmoji: subagentEmoji(for: actor),
            isRoutineActivity: isRoutineActivity
        )
        // Match the daemon's sessionTurnEnd actor/type check, not the render kind.
        if (event.actor.isEmpty || event.actor == "coordinator"),
           event.type == "session_idle" || event.type == "session_error" {
            row.turnEndSeq = event.seq
        }
        durableRows.append(row)
    }

    // MARK: - Payload parsing

    /// Parse the embedded `dataJson` string into a dictionary; `[:]` on failure.
    static func parse(_ json: String) -> [String: Any] {
        guard !json.isEmpty, let data = json.data(using: .utf8) else { return [:] }
        let obj = try? JSONSerialization.jsonObject(with: data)
        return (obj as? [String: Any]) ?? [:]
    }

    /// Read an integer JSON field without depending on Foundation's private
    /// NSNumber bridging details (JSONSerialization may bridge as Int or NSNumber).
    static func integerField(_ data: [String: Any], _ key: String) -> Int? {
        if let value = data[key] as? Int { return value }
        return (data[key] as? NSNumber)?.intValue
    }

    /// Extract a `text` string field.
    static func text(_ data: [String: Any]) -> String {
        (data["text"] as? String) ?? ""
    }

    /// Return `data[key]` as a string, JSON-encoding a non-string value so tool
    /// args/results that arrive as objects still render.
    static func stringField(_ data: [String: Any], _ key: String) -> String {
        guard let value = data[key] else { return "" }
        if let s = value as? String { return s }
        if let encoded = try? JSONSerialization.data(
            withJSONObject: value, options: [.sortedKeys]),
           let s = String(data: encoded, encoding: .utf8) {
            return s
        }
        return "\(value)"
    }

    /// Whether a finish report starts by repeating the final model message. The
    /// newline boundary avoids folding unrelated strings that only share a word
    /// prefix (for example `Done` and `Doneness improved`).
    static func report(_ report: String, startsWithTurn turn: String) -> Bool {
        let report = report.trimmingCharacters(in: .whitespacesAndNewlines)
        let turn = turn.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !turn.isEmpty else { return false }
        return report == turn || report.hasPrefix(turn + "\n")
    }

    /// Parse all questions from a single- or batch-shaped `question_asked`
    /// payload (see internal/session/interaction.go askData/askManyData). A
    /// single question has `question`/`options`; a batch has
    /// `questions: [{question, options}]`.
    static func allQuestions(_ data: [String: Any]) -> [Question] {
        if let q = data["question"] as? String, !q.isEmpty {
            return [Question(prompt: q, options: (data["options"] as? [String]) ?? [])]
        }
        if let qs = data["questions"] as? [[String: Any]], !qs.isEmpty {
            return qs.map {
                Question(
                    prompt: ($0["question"] as? String) ?? "a question was asked",
                    options: ($0["options"] as? [String]) ?? []
                )
            }
        }
        return [Question(prompt: "a question was asked", options: [])]
    }

    /// Summary prompt/options for the compact transcript row: the first
    /// question, with a `(+N more)` suffix for a batch. The row renders the
    /// prompt as Markdown, so after a multi-line prompt the suffix is its own
    /// paragraph and a closing image line stays an image.
    static func summaryQuestion(_ questions: [Question]) -> (prompt: String, options: [String]) {
        guard let first = questions.first else { return ("a question was asked", []) }
        guard questions.count > 1 else { return (first.prompt, first.options) }
        let separator = first.prompt.contains("\n") ? "\n\n" : " "
        return (first.prompt + separator + "(+\(questions.count - 1) more)", first.options)
    }

    /// Answer text from a single- or batch-shaped `question_answered` payload.
    static func answerText(_ data: [String: Any]) -> String {
        if let a = data["answer"] as? String { return a }
        if let answers = data["answers"] as? [Any] {
            let strs = answers.compactMap { $0 as? String }
            if !strs.isEmpty { return strs.joined(separator: "; ") }
        }
        return ""
    }

    /// A compact one-line summary for a lifecycle/system event, or a generic
    /// humanized fallback for an unknown type. Returns `nil` to drop noise-only
    /// events that shouldn't produce a row.
    static func systemSummary(type: String, data: [String: Any]) -> String? {
        func s(_ k: String) -> String { (data[k] as? String) ?? "" }

        switch type {
        case "session_started":
            var parts: [String] = []
            if !s("mode").isEmpty { parts.append(s("mode")) }
            // The coordinator model the session was started on (possibly a
            // per-session override), so a replayed transcript still says which
            // model did the work.
            if !s("coordinator").isEmpty { parts.append(s("coordinator")) }
            return parts.isEmpty ? "Session started" : "Session started · " + parts.joined(separator: " · ")
        case "session_idle":
            return "Session idle"
        case "session_error":
            // The daemon emits the message under "msg" (internal/engine/loop.go,
            // internal/session/session.go); tolerate "error"/"text" fallbacks.
            let msg = [s("msg"), s("error"), s("text")].first { !$0.isEmpty } ?? ""
            return msg.isEmpty ? "Session error" : "Session error: \(msg)"
        case "session_notice":
            let msg = s("msg")
            return msg.isEmpty ? "Session notice" : "Session notice: \(msg)"
        case "session_stopped":
            return "Session stopped"
        case "session_reopened":
            return "Session reopened"
        case "session_forked":
            return s("parent").isEmpty ? "Forked" : "Forked from \(s("parent"))"
        case "pause_requested":
            return "Pause requested"
        case "pause_cancelled":
            return "Pause cancelled"
        case "interrupted":
            return "Interrupted"
        case "resumed":
            return "Resumed"
        case "role_config_changed":
            var parts: [String] = []
            if !s("coordinator").isEmpty { parts.append("coordinator \(s("coordinator"))") }
            if !s("implementer").isEmpty { parts.append("implementer \(s("implementer"))") }
            if let revs = data["reviewers"] as? [String], !revs.isEmpty {
                parts.append("reviewers \(revs.joined(separator: ", "))")
            }
            return parts.isEmpty ? "Roles changed" : "Roles: " + parts.joined(separator: " · ")
        case "thinking_level_changed":
            let role = s("role")
            let to = s("to")
            let scope = role.isEmpty || role == "all" ? "all roles" : role
            return to.isEmpty ? "Thinking changed" : "Thinking (\(scope)) → \(to)"
        case "user_input_delivered", "wait_started":
            return nil
        case "commit_made":
            let sha = s("sha")
            let msg = firstLine(s("message"))
            if sha.isEmpty { return msg.isEmpty ? "Commit made" : "Committed: \(msg)" }
            return msg.isEmpty ? "Committed \(sha)" : "Committed \(sha): \(msg)"
        case "decision_made":
            let d = s("decision")
            let task = s("task")
            let base = d.isEmpty ? "Decision made" : "Decision: \(d)"
            return task.isEmpty ? base : "\(base) (task \(task))"
        case "plan_proposed":
            return "Plan proposed"
        case "review_submitted":
            return reviewSummary(data)
        case "review_tier_selected":
            let tier = s("tier")
            return tier.isEmpty ? "Review tier selected" : "Review tier: \(tier)"
        case "doc_updated":
            let task = s("task")
            let status = s("status")
            if task.isEmpty { return "Doc updated" }
            return status.isEmpty ? "Task \(task) updated" : "Task \(task) → \(status)"
        case "task_focus":
            let task = s("task")
            return task.isEmpty ? "Task focus" : "Focus: task \(task)"
        case "subagent_spawned":
            let role = s("role")
            let model = s("model")
            let base = role.isEmpty ? "Subagent spawned" : "Spawned \(role)"
            return model.isEmpty ? base : "\(base) (\(model))"
        case "subagent_finished":
            let role = s("role")
            return role.isEmpty ? "Subagent finished" : "\(role) finished"
        case "job_started":
            let label = firstLine(s("label"))
            return label.isEmpty ? "Job started" : "Job started: \(label)"
        case "job_finished":
            let label = firstLine(s("label"))
            let status = s("status")
            let base = label.isEmpty ? "Job finished" : "Job finished: \(label)"
            return status.isEmpty ? base : "\(base) [\(status)]"
        case "job_notified":
            return nil
        case "log":
            let msg = firstLine(s("msg"))
            return msg.isEmpty ? nil : msg
        default:
            // Forward-compat: unknown type → humanized name (+ any text field).
            let humanized = type.replacingOccurrences(of: "_", with: " ")
            let t = firstLine(text(data))
            return t.isEmpty ? humanized : "\(humanized): \(t)"
        }
    }

    /// First non-empty line of a (possibly multi-line) string.
    static func firstLine(_ s: String) -> String {
        for line in s.split(separator: "\n", omittingEmptySubsequences: false) {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if !trimmed.isEmpty { return trimmed }
        }
        return s.trimmingCharacters(in: .whitespaces)
    }
}
