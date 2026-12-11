import Connect
import Foundation
import YccProto

/// A thin wrapper over the generated connect-swift `Ycc_V1_SessionServiceClient`
/// that pins a base URL + bearer token and exposes typed async methods.
///
/// All requests carry the bearer token via ``AuthInterceptor`` (unary and
/// streaming alike). Binary protobuf avoids decoding and unescaping a large
/// outer JSON document around the transcript's per-event JSON payloads.
public final class YccClient: Sendable {
    /// The underlying generated service client, for RPCs not yet wrapped here.
    /// Calls through it carry the bounded ``unaryTimeout`` deadline.
    public let generated: Ycc_V1_SessionServiceClient
    /// The same service with the longer ``bulkTimeout`` deadline, for unary
    /// RPCs that legitimately run long: large transcript/file payloads over a
    /// slow link, uploads with pictures, and daemon-side mutations (merges,
    /// session start/stop/resume/rollover, answers that reopen a persisted
    /// session, model probes) that must not be cut short.
    public let generatedBulk: Ycc_V1_SessionServiceClient
    /// The same service with no deadline, for long-lived server streams.
    public let generatedStreaming: Ycc_V1_SessionServiceClient
    public let latency: LatencyDiagnostics
    private let baseURL: URL

    /// Deadline for ordinary unary calls. Without one, a request stuck on a
    /// dead pooled connection would only fail after URLSession's (now long)
    /// idle timeout. Also sent to the daemon as Connect-Timeout-Ms.
    public static let unaryTimeout: TimeInterval = 20
    /// Deadline for ``generatedBulk`` calls.
    public static let bulkTimeout: TimeInterval = 120
    /// URLSession's per-request idle timer (time allowed between data
    /// packets). The 60 s default killed quiet SubscribeSessionView streams
    /// every minute, forcing a reconnect and a full GetSessionView re-download;
    /// unary calls are bounded by their Connect deadlines instead.
    static let requestIdleTimeout: TimeInterval = 3_600
    /// Upper bound on any single task, streams included (they reconnect).
    static let resourceTimeout: TimeInterval = 24 * 3_600
    /// A live stream is considered dead after this long without any message
    /// and is failed as a transient error so the caller reconnects. The daemon
    /// sends a keepalive after ~20 s of silence, so 65 s means ~3 missed
    /// keepalives; against a daemon without keepalives this degrades to the old
    /// URLSession 60 s idle-timeout reconnect on quiet sessions.
    static let streamStallTimeout: TimeInterval = 65

    /// - Parameters:
    ///   - baseURL: The daemon base URL, e.g. `http://myhost:8790` (a tailnet
    ///     `http://` address is expected; see the ATS note in project.yml).
    ///   - token: The bearer token; attached to every request.
    public init(baseURL: URL, token: String, latency: LatencyDiagnostics = .shared) {
        self.baseURL = baseURL
        self.latency = latency
        // `host` is the scheme+authority the generated paths are appended to.
        // Strip any trailing slash so path joining stays clean.
        var host = baseURL.absoluteString
        while host.hasSuffix("/") {
            host.removeLast()
        }
        let interceptors = [
            AuthInterceptor.factory(token: token),
            LatencyInterceptor.factory(diagnostics: latency),
        ]
        // One HTTP client (one URLSession, one connection pool) shared by every
        // protocol client, so unary calls and streams reuse the same HTTP/2
        // connection instead of each paying a TCP+TLS handshake.
        // RetryGuardHTTPClient prevents a CFNetwork abort when a streaming
        // RPC's request is retransmitted (its body stream is one-shot).
        let httpClient = RetryGuardHTTPClient(configuration: Self.sessionConfiguration())
        func service(timeout: TimeInterval?) -> Ycc_V1_SessionServiceClient {
            let config = ProtocolClientConfig(
                host: host,
                networkProtocol: .connect,
                codec: ProtoCodec(),
                timeout: timeout,
                interceptors: interceptors
            )
            return Ycc_V1_SessionServiceClient(
                client: ProtocolClient(httpClient: httpClient, config: config))
        }
        self.generated = service(timeout: Self.unaryTimeout)
        self.generatedBulk = service(timeout: Self.bulkTimeout)
        self.generatedStreaming = service(timeout: nil)
    }

    static func sessionConfiguration() -> URLSessionConfiguration {
        let configuration = URLSessionConfiguration.default
        configuration.timeoutIntervalForRequest = requestIdleTimeout
        configuration.timeoutIntervalForResource = resourceTimeout
        return configuration
    }

    /// Lists the daemon's registered projects. Used by the connect screen to
    /// validate credentials: a bad token surfaces as ``YccError/unauthorized``.
    public func listProjects() async throws -> [Ycc_V1_ProjectInfo] {
        let response = await generated.listProjects(request: Ycc_V1_ListProjectsRequest())
        switch response.result {
        case .success(let message):
            return message.projects
        case .failure(let error):
            throw Self.map(error)
        }
    }

    // MARK: - Projects

    /// Register a daemon-host workspace path as a named project with `AddProject`.
    /// `path` must be an
    /// absolute path on the DAEMON's filesystem. `name` is optional — the daemon
    /// derives it from the directory basename when empty. Returns the registered
    /// project (with its resolved name). `create` makes `path` a new git
    /// repository; a non-empty `cloneURL` (`owner/repo` or a git remote) is
    /// cloned into `path` first, and the call blocks until the clone finishes.
    public func addProject(
        path: String, name: String = "", create: Bool = false, cloneURL: String = ""
    ) async throws -> Ycc_V1_ProjectInfo {
        var request = Ycc_V1_AddProjectRequest()
        request.path = path
        request.name = name
        request.create = create
        request.cloneURL = cloneURL
        // A clone can take far longer than the ordinary unary deadline.
        let service = cloneURL.isEmpty ? generated : generatedBulk
        let response = await service.addProject(request: request)
        switch response.result {
        case .success(let message):
            return message.project
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Lists child directories on the daemon host for the add-project browser.
    /// An empty `path` resolves to the daemon user's home directory; `suggest`
    /// additionally asks for likely project paths near registered workspaces.
    public func listDir(path: String, suggest: Bool) async throws -> Ycc_V1_ListDirResponse {
        var request = Ycc_V1_ListDirRequest()
        request.path = path
        request.suggest = suggest
        let response = await generated.listDir(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// List a directory inside a project (read-only, project-confined).
    /// `path` is root-relative (empty = the root); a non-empty `sessionID`
    /// resolves against that session's live worktree when it still exists.
    /// Dotfiles are listed only with `includeHidden`.
    public func listFiles(
        project: String, sessionID: String, path: String, includeHidden: Bool
    ) async throws -> Ycc_V1_ListFilesResponse {
        var request = Ycc_V1_ListFilesRequest()
        request.project = project
        request.sessionID = sessionID
        request.path = path
        request.includeHidden = includeHidden
        let response = await generated.listFiles(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Read one file inside a project (read-only, project-confined). Text over
    /// `maxBytes` arrives truncated at a line boundary; non-image binaries carry
    /// metadata only.
    public func readFile(
        project: String, sessionID: String, path: String, maxBytes: Int64
    ) async throws -> Ycc_V1_ReadFileResponse {
        var request = Ycc_V1_ReadFileRequest()
        request.project = project
        request.sessionID = sessionID
        request.path = path
        request.maxBytes = maxBytes
        let response = await generatedBulk.readFile(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Resolve only a signed file-video path on this client's origin. Do not
    /// inherit userinfo or query parameters from the connection profile, or
    /// decode/re-encode the daemon's signature when constructing the URL.
    public func fileVideoURL(signedPath: String) -> URL? {
        guard signedPath.hasPrefix("/file-video?"),
              let media = URLComponents(string: signedPath, encodingInvalidCharacters: false),
              media.fragment == nil, let query = media.percentEncodedQuery, !query.isEmpty,
              var origin = URLComponents(url: baseURL, resolvingAgainstBaseURL: true),
              ["http", "https"].contains(origin.scheme?.lowercased()),
              let host = origin.host, !host.isEmpty else { return nil }
        origin.user = nil
        origin.password = nil
        origin.percentEncodedPath = media.percentEncodedPath
        origin.percentEncodedQuery = query
        origin.fragment = nil
        return origin.url
    }

    /// The configured share server (`target` unset when publishing isn't
    /// configured) and the unexpired publications of one file (`path`), newest
    /// first, each marked `current` when it matches the file's present contents.
    public func getPublications(
        project: String, sessionID: String, path: String
    ) async throws -> Ycc_V1_GetPublicationsResponse {
        var request = Ycc_V1_GetPublicationsRequest()
        request.project = project
        request.sessionID = sessionID
        request.path = path
        let response = await generated.getPublications(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Upload a project file's present contents to the share server and return
    /// its secret link (`reused` when identical contents were already
    /// published). Bulk deadline: the daemon allows the upload two minutes.
    public func publishFile(
        project: String, sessionID: String, path: String
    ) async throws -> Ycc_V1_PublishFileResponse {
        var request = Ycc_V1_PublishFileRequest()
        request.project = project
        request.sessionID = sessionID
        request.path = path
        let response = await generatedBulk.publishFile(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Delete a publication from the share server (its link stops working).
    public func unpublishFile(project: String, id: String) async throws {
        var request = Ycc_V1_UnpublishFileRequest()
        request.project = project
        request.id = id
        try unary(await generated.unpublishFile(request: request))
    }

    /// Deregister a project from the daemon. This only removes the registry entry;
    /// it does not delete the workspace or any files on the daemon host.
    public func removeProject(name: String) async throws {
        var request = Ycc_V1_RemoveProjectRequest()
        request.name = name
        try unary(await generated.removeProject(request: request))
    }

    /// Rename a registered project. The workspace path is unchanged — live
    /// sessions, history, and work loops follow the rename daemon-side. Fails
    /// with `.notFound` for an unknown name and `.rpc` on a name collision.
    public func renameProject(name: String, to newName: String) async throws -> Ycc_V1_ProjectInfo {
        var request = Ycc_V1_RenameProjectRequest()
        request.name = name
        request.newName = newName
        let response = await generated.renameProject(request: request)
        switch response.result {
        case .success(let message):
            return message.project
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// The replies a session offers: the daemon-wide list followed by the
    /// project's extras.
    public func getQuickReplies(project: String) async throws -> [QuickReplyChoice] {
        let message = try await quickReplies(project: project)
        return message.global.map { QuickReplyChoice(reply: $0, isGlobal: true) }
            + message.project.map { QuickReplyChoice(reply: $0, isGlobal: false) }
    }

    /// The daemon-wide quick replies (the defaults until the user edits them).
    public func getGlobalQuickReplies() async throws -> [Ycc_V1_QuickReply] {
        try await quickReplies(project: "").global
    }

    /// A project's own quick replies (its extras on top of the daemon-wide list).
    public func getProjectQuickReplies(project: String) async throws -> [Ycc_V1_QuickReply] {
        try await quickReplies(project: project).project
    }

    /// The names of the daemon's registered projects.
    public func listProjectNames() async throws -> [String] {
        try await listProjects().map(\.name)
    }

    /// Replace one quick-reply list, returning the stored (trimmed) list. Send
    /// each existing reply's `id` back so edited defaults keep it.
    public func setQuickReplies(
        _ replies: [Ycc_V1_QuickReply], scope: QuickReplyScope
    ) async throws -> [Ycc_V1_QuickReply] {
        var request = Ycc_V1_SetQuickRepliesRequest()
        switch scope {
        case .global: request.global = true
        case .project(let name): request.project = name
        }
        request.replies = replies
        let response = await generated.setQuickReplies(request: request)
        switch response.result {
        case .success(let message):
            return message.replies
        case .failure(let error):
            throw Self.map(error)
        }
    }

    private func quickReplies(project: String) async throws -> Ycc_V1_GetQuickRepliesResponse {
        var request = Ycc_V1_GetQuickRepliesRequest()
        request.project = project
        let response = await generated.getQuickReplies(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Set or manually clear a session's durable follow-up flag.
    public func setSessionFollowUp(
        project: String, sessionID: String, followUp: Bool
    ) async throws -> Ycc_V1_SetSessionFollowUpResponse {
        var request = Ycc_V1_SetSessionFollowUpRequest()
        request.project = project
        request.sessionID = sessionID
        request.followUp = followUp
        let response = await generated.setSessionFollowUp(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Advance the shared per-session read marks for sessions in one project,
    /// returning the resulting mark for each session the daemon accepted.
    public func markSessionsRead(
        project: String, marks: [Ycc_V1_SessionReadMark]
    ) async throws -> [Ycc_V1_SessionReadMark] {
        var request = Ycc_V1_MarkSessionsReadRequest()
        request.project = project
        request.marks = marks
        let response = await generated.markSessionsRead(request: request)
        switch response.result {
        case .success(let message):
            return message.marks
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Lists the daemon's session history — live and persisted, most-recent
    /// first per the daemon (docs/remote-api.md "ListSessionHistory"). `project`
    /// names the registered workspace; empty is accepted only when exactly one
    /// project exists.
    public func listSessionHistory(project: String = "") async throws -> [Ycc_V1_SessionSummary] {
        var request = Ycc_V1_ListSessionHistoryRequest()
        request.project = project
        let response = await generated.listSessionHistory(request: request)
        switch response.result {
        case .success(let message):
            return message.sessions
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Bounded history page; `pinned` contains live rows outside the first page.
    public func listSessionHistory(project: String, limit: Int32, cursor: String = "") async throws -> SessionHistoryPage {
        var request = Ycc_V1_ListSessionHistoryRequest()
        request.project = project
        request.limit = limit
        request.cursor = cursor
        let response = await generated.listSessionHistory(request: request)
        switch response.result {
        case .success(let message):
            return SessionHistoryPage(sessions: message.sessions, pinned: message.pinned, nextCursor: message.nextCursor)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// The home list's whole refresh in one round trip: registered projects
    /// plus each project's first history page and work-loop session ids. A
    /// daemon without the RPC answers `unimplemented`, which surfaces as
    /// ``HomeSessionsUnsupported`` so callers can fall back to the per-project
    /// requests. Pages also pin their rows beyond the first page that are to
    /// revisit or waiting on a question, for the "Needs you" queue; the
    /// session lists leave those out (``SessionListModel/isListedPin(_:)``).
    public func listHomeSessions(limit: Int32) async throws -> Ycc_V1_ListHomeSessionsResponse {
        var request = Ycc_V1_ListHomeSessionsRequest()
        request.limit = limit
        request.pinNeedsYou = true
        let response = await generated.listHomeSessions(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            if error.code == .unimplemented { throw HomeSessionsUnsupported() }
            throw Self.map(error)
        }
    }

    // MARK: - Work loop

    /// Start the daemon-owned unattended backlog drain for a project. The loop
    /// continues independently of this client connection.
    /// `parallel` is how many loop sessions may work at once; 0 uses the
    /// project's `[work_loop] parallel`.
    public func startWorkLoop(project: String, parallel: Int32) async throws -> Ycc_V1_WorkLoopInfo {
        var request = Ycc_V1_StartWorkLoopRequest()
        request.project = project
        request.parallel = parallel
        let response = await generatedBulk.startWorkLoop(request: request)
        switch response.result {
        case .success(let message):
            return message.loop
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Request a graceful stop: the current session finishes and no next task is
    /// picked. `nil` means the workspace has no loop snapshot.
    public func stopWorkLoop(project: String) async throws -> Ycc_V1_WorkLoopInfo? {
        var request = Ycc_V1_StopWorkLoopRequest()
        request.project = project
        let response = await generatedBulk.stopWorkLoop(request: request)
        switch response.result {
        case .success(let message):
            return message.hasLoop ? message.loop : nil
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Change how many sessions a running or waiting loop may work at once.
    /// Lowering it interrupts no session; the daemon starts no replacement
    /// until fewer than `parallel` are working. A non-empty `loopID` makes
    /// the daemon refuse the change if another loop replaced that one. `nil`
    /// means the workspace has no loop snapshot. A daemon without the RPC
    /// throws ``WorkLoopModel/resizeUnsupportedMessage``.
    public func resizeWorkLoop(project: String, loopID: String, parallel: Int32) async throws -> Ycc_V1_WorkLoopInfo? {
        var request = Ycc_V1_ResizeWorkLoopRequest()
        request.project = project
        request.loopID = loopID
        request.parallel = parallel
        let response = await generatedBulk.resizeWorkLoop(request: request)
        switch response.result {
        case .success(let message):
            return message.hasLoop ? message.loop : nil
        case .failure(let error) where error.code == .unimplemented:
            throw YccError.rpc(message: WorkLoopModel.resizeUnsupportedMessage)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Set the daemon-wide work implementation (`direct` or `delegate`); it
    /// applies from the next work session, including a loop's.
    public func setWorkImplementation(_ implementation: String) async throws {
        var request = Ycc_V1_SetWorkImplementationRequest()
        request.implementation = implementation
        let response = await generated.setWorkImplementation(request: request)
        if case .failure(let error) = response.result {
            throw Self.map(error)
        }
    }

    /// Fetch the reconnectable daemon-side loop snapshot. `nil` means no loop has
    /// ever run for this workspace.
    public func getWorkLoop(project: String) async throws -> Ycc_V1_WorkLoopInfo? {
        var request = Ycc_V1_GetWorkLoopRequest()
        request.project = project
        let response = await generated.getWorkLoop(request: request)
        switch response.result {
        case .success(let message):
            return message.hasLoop ? message.loop : nil
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// In-review tasks whose work is uncommitted in the project's workspace, for
    /// a warning before ``startWorkLoop(project:parallel:)``. `nil` from a daemon without
    /// the RPC.
    public func getWorkLoopPreflight(project: String) async throws -> Ycc_V1_GetWorkLoopPreflightResponse? {
        var request = Ycc_V1_GetWorkLoopPreflightRequest()
        request.project = project
        let response = await generated.getWorkLoopPreflight(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            if error.code == .unimplemented { return nil }
            throw Self.map(error)
        }
    }

    public var supportsIndexedSessionView: Bool { true }

    /// Rows in the first transcript page of a session open. Every row in it is
    /// downloaded over a slow link, decoded, and eagerly laid out before the
    /// transcript appears, so it is sized for about a screenful of recent
    /// history rather than a deep backlog; older rows come from
    /// ``getSessionViewPage(project:sessionId:cursor:)`` ("Load earlier",
    /// prefetched in the background once the first page is showing).
    public static let initialViewRows: Int32 = 50
    /// Byte cap for the first page, proportional to ``earlierPageBytes`` per row.
    public static let initialViewBytes: Int32 = 98_304
    /// Rows per earlier page (user-initiated, so a deeper page is worth it).
    public static let earlierPageRows: Int32 = 200
    public static let earlierPageBytes: Int32 = 393_216

    static func sessionViewRequest(project: String, sessionId: String) -> Ycc_V1_GetSessionViewRequest {
        var request = Ycc_V1_GetSessionViewRequest()
        request.project = project
        request.sessionID = sessionId
        request.maxRows = initialViewRows
        request.maxBytes = initialViewBytes
        return request
    }

    static func sessionViewPageRequest(
        project: String, sessionId: String, cursor: String,
        maxRows: Int32 = YccClient.earlierPageRows, maxBytes: Int32 = YccClient.earlierPageBytes
    ) -> Ycc_V1_GetSessionViewPageRequest {
        var request = Ycc_V1_GetSessionViewPageRequest()
        request.project = project
        request.sessionID = sessionId
        request.cursor = cursor
        request.maxRows = maxRows
        request.maxBytes = maxBytes
        return request
    }

    public func getSessionView(
        project: String = "", sessionId: String
    ) async throws -> Ycc_V1_GetSessionViewResponse {
        let request = Self.sessionViewRequest(project: project, sessionId: sessionId)
        let span = latency.begin("transcript.fetch")
        let response = await generatedBulk.getSessionView(request: request)
        span.end(events: response.message?.rows.reduce(0) { $0 + $1.events.count } ?? 0,
                 rows: response.message?.rows.count ?? 0)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.mapSessionTransport(error)
        }
    }

    public func getSessionViewPage(
        project: String = "", sessionId: String, cursor: String
    ) async throws -> Ycc_V1_GetSessionViewPageResponse {
        try await getSessionViewPage(
            project: project, sessionId: sessionId, cursor: cursor,
            maxRows: Self.earlierPageRows, maxBytes: Self.earlierPageBytes)
    }

    public func getSessionViewPage(
        project: String = "", sessionId: String, cursor: String, maxRows: Int32, maxBytes: Int32
    ) async throws -> Ycc_V1_GetSessionViewPageResponse {
        let request = Self.sessionViewPageRequest(
            project: project, sessionId: sessionId, cursor: cursor,
            maxRows: maxRows, maxBytes: maxBytes)
        let span = latency.begin("transcript.fetch")
        let response = await generatedBulk.getSessionViewPage(request: request)
        span.end(events: response.message?.rows.reduce(0) { $0 + $1.events.count } ?? 0,
                 rows: response.message?.rows.count ?? 0)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.mapSessionTransport(error)
        }
    }

    public func getSessionViewDetail(
        project: String = "", sessionId: String, rowId: String
    ) async throws -> Ycc_V1_SessionPresentationRow {
        var request = Ycc_V1_GetSessionViewDetailRequest()
        request.project = project
        request.sessionID = sessionId
        request.rowID = rowId
        let response = await generatedBulk.getSessionViewDetail(request: request)
        switch response.result {
        case .success(let message): return message.row
        case .failure(let error): throw Self.mapSessionTransport(error)
        }
    }

    /// The session's agent/job graph (`GetSessionActivity`): a flat node list,
    /// root first, linked by `parentID`. Polled while an activity view is open.
    public func getSessionActivity(
        project: String = "", sessionId: String
    ) async throws -> Ycc_V1_GetSessionActivityResponse {
        var request = Ycc_V1_GetSessionActivityRequest()
        request.project = project
        request.sessionID = sessionId
        let response = await generated.getSessionActivity(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    /// A background job's retained output (`GetJobOutput`) by absolute byte
    /// `offset`, or the newest `tailLines` when that is > 0.
    public func getJobOutput(
        project: String = "", sessionId: String, jobId: String,
        offset: Int64, limit: Int32, tailLines: Int32
    ) async throws -> Ycc_V1_GetJobOutputResponse {
        var request = Ycc_V1_GetJobOutputRequest()
        request.project = project
        request.sessionID = sessionId
        request.jobID = jobId
        request.offset = offset
        request.limit = limit
        request.tailLines = tailLines
        let response = await generated.getJobOutput(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    /// One actor's timed model turns and tool calls (`GetActivitySteps`)
    /// between two RFC 3339 instants (empty = open), plus totals per kind+name.
    public func getActivitySteps(
        project: String = "", sessionId: String, actor: String,
        since: String, until: String, limit: Int32
    ) async throws -> Ycc_V1_GetActivityStepsResponse {
        var request = Ycc_V1_GetActivityStepsRequest()
        request.project = project
        request.sessionID = sessionId
        request.actor = actor
        request.since = since
        request.until = until
        request.limit = limit
        let response = await generated.getActivitySteps(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    public func subscribeSessionView(
        sessionId: String, fromSeq: Int64, indexGeneration: Int64
    ) -> AsyncThrowingStream<Ycc_V1_SessionViewUpdate, Error> {
        let stream = generatedStreaming.subscribeSessionView()
        return AsyncThrowingStream { continuation in
            let liveness = StreamLiveness()
            let task = Task {
                var request = Ycc_V1_SubscribeSessionViewRequest()
                request.sessionID = sessionId
                request.fromSeq = fromSeq
                request.indexGeneration = indexGeneration
                do { try stream.send(request) }
                catch { continuation.finish(throwing: Self.mapSessionTransport(error)); return }
                for await result in stream.results() {
                    switch result {
                    case .headers: continue
                    case .message(let update):
                        liveness.touch()
                        continuation.yield(update)
                    case .complete(_, let error, _):
                        if let error { continuation.finish(throwing: Self.mapSessionTransport(error)) }
                        else { continuation.finish() }
                        return
                    }
                }
                continuation.finish()
            }
            let watchdog = Self.stallWatchdog(liveness: liveness, continuation: continuation)
            continuation.onTermination = { _ in
                task.cancel()
                watchdog.cancel()
                stream.cancel()
            }
        }
    }

    /// Fetch all display events, without opaque provider replay blocks the UI
    /// never uses. `project` is optional for a single-project daemon.
    public func getSessionTranscript(
        project: String = "", sessionId: String
    ) async throws -> [Ycc_V1_Event] {
        var request = Ycc_V1_GetSessionTranscriptRequest()
        request.project = project
        request.sessionID = sessionId
        request.omitProviderState = true
        let span = latency.begin("transcript.fetch")
        let response = await generatedBulk.getSessionTranscript(request: request)
        span.end(events: response.message?.events.count ?? 0)
        switch response.result {
        case .success(let message):
            return message.events
        case .failure(let error):
            throw Self.mapSessionTransport(error)
        }
    }

    /// Fetch one retained picture referenced by a user_input event. Payloads live
    /// beside the session log and are fetched lazily by transcript thumbnails.
    public func getSessionAttachment(
        project: String = "", sessionId: String, attachmentId: String
    ) async throws -> MessageImage {
        var request = Ycc_V1_GetSessionAttachmentRequest()
        request.project = project
        request.sessionID = sessionId
        request.attachmentID = attachmentId
        let response = await generatedBulk.getSessionAttachment(request: request)
        switch response.result {
        case .success(let message):
            return MessageImage(data: message.data, mediaType: message.mediaType)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Subscribe to a session's live event stream. The server replays persisted
    /// events with `seq > fromSeq` then tails live events (docs/remote-api.md
    /// "Subscribe"). A fresh subscriber passes `fromSeq: 0`; a reconnecting one
    /// passes its last **persisted** seq so only newer events replay — no gap,
    /// no duplication.
    ///
    /// The returned stream finishes when the RPC completes cleanly and throws a
    /// classified transport error on stream failure. Cancelling the consuming
    /// task (or deiniting its `for await`) cancels the underlying Connect stream.
    public func subscribe(
        sessionId: String, fromSeq: Int64
    ) -> AsyncThrowingStream<Ycc_V1_Event, Error> {
        let stream = generatedStreaming.subscribe()
        return AsyncThrowingStream { continuation in
            let liveness = StreamLiveness()
            let task = Task {
                var request = Ycc_V1_SubscribeRequest()
                request.sessionID = sessionId
                request.fromSeq = fromSeq
                do {
                    try stream.send(request)
                } catch {
                    continuation.finish(throwing: Self.mapSessionTransport(error))
                    return
                }
                for await result in stream.results() {
                    switch result {
                    case .headers:
                        continue
                    case .message(let event):
                        liveness.touch()
                        continuation.yield(event)
                    case .complete(_, let error, _):
                        if let error {
                            continuation.finish(throwing: Self.mapSessionTransport(error))
                        } else {
                            continuation.finish()
                        }
                        return
                    }
                }
                continuation.finish()
            }
            // The legacy Event stream gets no daemon keepalives, so a quiet
            // session reconnects after ~65 s — the same as the old URLSession
            // 60 s idle timeout — rather than hanging on a dead connection
            // until the new 3600 s one.
            let watchdog = Self.stallWatchdog(liveness: liveness, continuation: continuation)
            continuation.onTermination = { _ in
                task.cancel()
                watchdog.cancel()
                stream.cancel()
            }
        }
    }

    // MARK: - Starting & resuming sessions

    /// Lists the daemon's session modes and presets (`ListModes`).
    /// Modes carry a `name`/`title`/`description`; `default_mode` is the mode a
    /// new session starts in; presets start a `mode` with a tailored
    /// `opening_prompt`, and their `placement` says where clients offer them.
    public func listModes() async throws -> Ycc_V1_ListModesResponse {
        let response = await generated.listModes(request: Ycc_V1_ListModesRequest())
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Start a named preset session (e.g. `memory-groom`) without carrying its
    /// opening prompt: the daemon fills in the preset's prompt and applies any
    /// `roles.presets` model binding. Returns the new session id.
    public func startPresetSession(project: String = "", preset: String, mode: String) async throws -> String {
        var request = Ycc_V1_StartSessionRequest()
        request.project = project
        request.mode = mode
        request.preset = preset
        let response = await generatedBulk.startSession(request: request)
        switch response.result {
        case .success(let message):
            return message.sessionID
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Start a new session (`StartSession`, docs/remote-api.md "StartSession").
    /// `project` names a registered workspace; empty is accepted only when exactly
    /// one project exists. `coordinatorModel` optionally overrides the coordinator's
    /// logical model for this session only (empty = the configured default), and
    /// `coordinatorThinking` its thinking level for this session only (empty =
    /// the model's saved level). `images` attaches up to four pictures to the OPENING prompt, so a session
    /// about a screenshot does not have to burn its first turn.
    /// Returns the new session id to `Subscribe` from seq 0.
    public func startSession(
        project: String = "", mode: String, prompt: String, coordinatorModel: String = "",
        coordinatorThinking: String = "", images: [MessageImage] = []
    ) async throws -> String {
        var request = Ycc_V1_StartSessionRequest()
        request.project = project
        request.mode = mode
        request.prompt = prompt
        // Empty = use the daemon's configured coordinator; a name overrides it for
        // THIS session only (the persisted role defaults are untouched).
        request.coordinatorModel = coordinatorModel
        request.coordinatorThinking = coordinatorThinking
        request.images = images.map(Self.attachment)
        let response = await generatedBulk.startSession(request: request)
        switch response.result {
        case .success(let message):
            return message.sessionID
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Re-open a persisted session on its existing event log with `ResumeSession`.
    /// Idempotent if the session is already live. `project` is
    /// optional for a single-project daemon. Returns the session id, which is
    /// stable across the resume so the caller can `Subscribe` to the same log.
    public func resumeSession(project: String = "", sessionId: String) async throws -> String {
        var request = Ycc_V1_ResumeSessionRequest()
        request.project = project
        request.sessionID = sessionId
        let response = await generatedBulk.resumeSession(request: request)
        switch response.result {
        case .success(let message):
            return message.sessionID
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Branch a session just before its user turn `atSeq` (a `user_input` seq)
    /// with `ForkSession`. Returns the new persisted fork's id and the cut
    /// turn's text, which the caller puts in the fork's composer to edit and
    /// resend. The parent session is unchanged.
    public func forkSession(
        project: String, sessionId: String, atSeq: Int64
    ) async throws -> (sessionID: String, text: String) {
        var request = Ycc_V1_ForkSessionRequest()
        request.project = project
        request.sessionID = sessionId
        request.atSeq = atSeq
        let response = await generatedBulk.forkSession(request: request)
        switch response.result {
        case .success(let message):
            return (message.sessionID, message.text)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// ``SessionActionSource`` form of `ResumeSession`; the stable session id is
    /// intentionally discarded because an existing transcript view already owns
    /// that identity.
    public func reopenSession(project: String, sessionId: String) async throws {
        _ = try await resumeSession(project: project, sessionId: sessionId)
    }

    // MARK: - Session interactions

    /// Deliver user input to a running/idle session (`SendInput`). Steer-by-default:
    /// the daemon queues the text as a steer when the session is mid-turn.
    public func sendInput(
        sessionId: String, text: String, images: [MessageImage] = []
    ) async throws {
        var request = Ycc_V1_SendInputRequest()
        request.sessionID = sessionId
        request.text = text
        request.images = images.map(Self.attachment)
        try unary(await generatedBulk.sendInput(request: request))
    }

    /// Wire form of one picture attachment (shared by `SendInput` and
    /// `StartSession`, which validate identically daemon-side).
    private static func attachment(_ image: MessageImage) -> Ycc_V1_ImageAttachment {
        var attachment = Ycc_V1_ImageAttachment()
        attachment.data = image.data
        attachment.mediaType = image.mediaType
        attachment.filename = image.filename
        return attachment
    }

    /// Answer a single pending `ask_user` question (`AnswerQuestion`).
    /// `optionIndex >= 0` selects that suggested option; `-1` sends `text` as a
    /// free-text answer.
    public func answerQuestion(sessionId: String, text: String, optionIndex: Int) async throws {
        var request = Ycc_V1_AnswerQuestionRequest()
        request.sessionID = sessionId
        request.text = text
        request.optionIndex = Int32(optionIndex)
        try unary(await generatedBulk.answerQuestion(request: request))
    }

    /// Answer a batch `ask_user` positionally (`AnswerQuestions`): `answers[i]`
    /// answers the i-th question. Each answer's `optionIndex >= 0` selects an
    /// option; `-1` sends its `text` as free text.
    public func answerQuestions(
        sessionId: String, answers: [(text: String, optionIndex: Int)]
    ) async throws {
        var request = Ycc_V1_AnswerQuestionsRequest()
        request.sessionID = sessionId
        request.answers = answers.map {
            var a = Ycc_V1_QuestionAnswer()
            a.text = $0.text
            a.optionIndex = Int32($0.optionIndex)
            return a
        }
        try unary(await generatedBulk.answerQuestions(request: request))
    }

    /// Gracefully pause a running session to steer it (`Interrupt`).
    public func interrupt(sessionId: String) async throws {
        var request = Ycc_V1_InterruptRequest()
        request.sessionID = sessionId
        try unary(await generated.interrupt(request: request))
    }

    /// Continue a paused session (`Resume`).
    public func resume(sessionId: String) async throws {
        var request = Ycc_V1_ResumeRequest()
        request.sessionID = sessionId
        try unary(await generatedBulk.resume(request: request))
    }

    /// Select a compact, durable coordinator context at the next safe checkpoint.
    public func rolloverContext(sessionId: String) async throws {
        var request = Ycc_V1_ResumeRequest()
        request.sessionID = sessionId
        request.rollover = true
        try unary(await generatedBulk.resume(request: request))
    }

    /// Hard-terminate a session (`StopSession`) — no resume.
    public func stopSession(sessionId: String) async throws {
        var request = Ycc_V1_StopSessionRequest()
        request.sessionID = sessionId
        try unary(await generatedBulk.stopSession(request: request))
    }

    // MARK: - Backlog browser

    /// List the backlog's summary rows (`ListBacklog`). `project`
    /// names a registered workspace; empty is accepted only when exactly one
    /// project exists. Each row carries readiness
    /// (`ready`/`blockedBy`) derived from dependency status.
    public func listBacklog(project: String = "") async throws -> [Ycc_V1_BacklogTaskSummary] {
        var request = Ycc_V1_ListBacklogRequest()
        request.project = project
        let response = await generated.listBacklog(request: request)
        switch response.result {
        case .success(let message):
            return message.tasks
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Fetch one task's full detail (`GetTask`): frontmatter fields
    /// plus the markdown `body`. `project` is optional for a single-project daemon.
    public func getTask(project: String = "", id: String) async throws -> Ycc_V1_TaskDetail {
        var request = Ycc_V1_GetTaskRequest()
        request.project = project
        request.id = id
        let response = await generated.getTask(request: request)
        switch response.result {
        case .success(let message):
            return message.task
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Change a task's status (`UpdateTask` with only the optional `status` field
    /// set). Other fields are left untouched. Returns the refreshed
    /// task detail from the daemon's response.
    public func updateTaskStatus(
        project: String = "", id: String, status: String
    ) async throws -> Ycc_V1_TaskDetail {
        var request = Ycc_V1_UpdateTaskRequest()
        request.project = project
        request.id = id
        request.status = status
        return try await updateTask(request)
    }

    /// Replace all user-editable task fields from the task-detail editor. List
    /// replacement flags are set even for empty lists so clearing dependencies or
    /// spec references is distinct from leaving those fields untouched.
    public func updateTask(
        project: String = "", id: String, title: String, status: String,
        priority: Int, body: String, dependsOn: [String], specRefs: [String]
    ) async throws -> Ycc_V1_TaskDetail {
        var request = Ycc_V1_UpdateTaskRequest()
        request.project = project
        request.id = id
        request.title = title
        request.status = status
        request.priority = Int32(priority)
        request.body = body
        request.dependsOn = dependsOn
        request.replaceDependsOn = true
        request.specRefs = specRefs
        request.replaceSpecRefs = true
        return try await updateTask(request)
    }

    private func updateTask(_ request: Ycc_V1_UpdateTaskRequest) async throws -> Ycc_V1_TaskDetail {
        let response = await generated.updateTask(request: request)
        switch response.result {
        case .success(let message):
            return message.task
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Delete a backlog task (`DeleteTask`). Returns the ids of open tasks
    /// whose dependencies lost it.
    @discardableResult
    public func deleteTask(project: String = "", id: String) async throws -> [String] {
        var request = Ycc_V1_DeleteTaskRequest()
        request.project = project
        request.id = id
        let response = await generated.deleteTask(request: request)
        switch response.result {
        case .success(let message):
            return message.updatedDependents
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Add a new task to the backlog (`CreateTask`): title, P1–P5
    /// priority, and an optional markdown body (scaffolded server-side). `project`
    /// is optional for a single-project daemon. Returns the created task's detail.
    public func createTask(
        project: String = "", title: String, body: String, priority: Int = 3
    ) async throws -> Ycc_V1_TaskDetail {
        var request = Ycc_V1_CreateTaskRequest()
        request.project = project
        request.title = title
        request.body = body
        request.priority = Int32(priority)
        let response = await generated.createTask(request: request)
        switch response.result {
        case .success(let message):
            return message.task
        case .failure(let error):
            throw Self.map(error)
        }
    }

    // MARK: - Project memory

    /// Fetch the project's memory.md (`GetMemory`): the agents'
    /// advisory operational notes recorded across sessions. `content` is empty
    /// when no memory has been recorded yet (not an error); `path` is the
    /// absolute file path on the daemon host. `project` is optional for a
    /// single-project daemon.
    public func getMemory(project: String = "") async throws -> Ycc_V1_GetMemoryResponse {
        var request = Ycc_V1_GetMemoryRequest()
        request.project = project
        let response = await generated.getMemory(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// The project's daemon-scheduled backlog grooming: whether it is on, the
    /// live automatic groom, the latest run, and the standing "decisions
    /// needed" task. `project` is optional for a single-project daemon.
    public func getBacklogGroom(project: String = "") async throws -> Ycc_V1_GetBacklogGroomResponse {
        var request = Ycc_V1_GetBacklogGroomRequest()
        request.project = project
        let response = await generated.getBacklogGroom(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    // MARK: - Usage & budget

    /// Priced token-usage breakdown, grouped and filtered by `GetUsage`.
    /// `groupBy` is any of `task` | `model` | `session` | `agent` | `day`
    /// (empty => the daemon's default `task`); `since`/`until` are `YYYY-MM-DD`
    /// inclusive (empty => unbounded). Returns the per-group `rows`, the `total`
    /// row, and the resolved `workspace` path. int64 token counts arrive as
    /// `Int64` through the generated client (JSON string on the wire).
    public func getUsage(
        project: String = "", groupBy: [String], since: String = "", until: String = ""
    ) async throws -> (rows: [Ycc_V1_UsageRow], total: Ycc_V1_UsageRow, workspace: String) {
        var request = Ycc_V1_GetUsageRequest()
        request.project = project
        request.groupBy = groupBy
        request.since = since
        request.until = until
        let response = await generatedBulk.getUsage(request: request)
        switch response.result {
        case .success(let message):
            return (message.rows, message.total, message.workspace)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Provider-side allowance for configured subscription-authenticated models.
    /// This is shared account quota, separate from ycc-local token usage.
    public func getSubscriptionUsage(refresh: Bool = true) async throws -> [Ycc_V1_SubscriptionUsageAccount] {
        var request = Ycc_V1_GetSubscriptionUsageRequest()
        request.refresh = refresh
        let response = await generatedBulk.getSubscriptionUsage(request: request)
        switch response.result {
        case .success(let message):
            return message.accounts
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// The configured spend-guard caps (`GetBudget`). Every field is
    /// `0` when unset (unlimited); `sessionCost`/`loopCost` are US dollars and
    /// `sessionTokens`/`loopTokens` count total tokens.
    /// Deliver a batch of usage analytics (``UsageAnalytics``). Best-effort:
    /// failures are dropped, never surfaced.
    public func recordUiEvents(_ request: Ycc_V1_RecordUiEventsRequest) async {
        _ = await generated.recordUiEvents(request: request)
    }

    public func getBudget() async throws -> Ycc_V1_GetBudgetResponse {
        let response = await generated.getBudget(request: Ycc_V1_GetBudgetRequest())
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    // MARK: - Session settings

    /// List configured logical models plus CURRENT role assignments and each
    /// assigned model's thinking level (`ListModels`). The
    /// settings sheet seeds its pickers from this so it reflects reality.
    public func listModels() async throws -> Ycc_V1_ListModelsResponse {
        try await listModels(sessionId: "")
    }

    /// List configured models with role assignments scoped to a live session.
    public func listModels(sessionId: String) async throws -> Ycc_V1_ListModelsResponse {
        var request = Ycc_V1_ListModelsRequest()
        request.sessionID = sessionId
        let response = await generated.listModels(request: request)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Reassign per-role logical models (`SetRoleConfig`). An
    /// empty `coordinator`/`implementer` leaves that role unchanged; an empty
    /// `reviewers` list leaves reviewers unchanged. A live-session change remains
    /// local to that session; an empty `sessionId` updates the global default.
    public func setRoleConfig(
        sessionId: String, coordinator: String, implementer: String, reviewers: [String]
    ) async throws {
        var request = Ycc_V1_SetRoleConfigRequest()
        request.sessionID = sessionId
        request.coordinator = coordinator
        request.implementer = implementer
        request.reviewers = reviewers
        try unary(await generated.setRoleConfig(request: request))
    }

    /// Change a thinking/effort level (`SetThinking`). An empty
    /// `role` applies to all roles; otherwise `coordinator` | `implementer` |
    /// `reviewers`. `level` is `off` | `low` | `medium` | `high` | `xhigh` |
    /// `max`. Applies live (when `sessionId` names a session) and persists.
    public func setThinking(sessionId: String, level: String, role: String) async throws {
        var request = Ycc_V1_SetThinkingRequest()
        request.sessionID = sessionId
        request.level = level
        request.role = role
        try unary(await generated.setThinking(request: request))
    }

    /// Return the complete editable record for one logical model.
    public func getModelConfig(name: String) async throws -> Ycc_V1_ModelConfig {
        var request = Ycc_V1_GetModelConfigRequest()
        request.name = name
        let response = await generated.getModelConfig(request: request)
        switch response.result {
        case .success(let message): return message.model
        case .failure(let error): throw Self.map(error)
        }
    }

    /// Add or replace a logical model. Model registry mutations are always persisted
    /// by the daemon; `persist` remains true for compatibility with older daemons.
    public func upsertModel(_ model: Ycc_V1_ModelConfig) async throws {
        var request = Ycc_V1_UpsertModelRequest()
        request.model = model
        request.persist = true
        try unary(await generated.upsertModel(request: request))
    }

    /// Remove a logical model. The daemon rejects models still assigned to a role.
    public func removeModel(name: String) async throws {
        var request = Ycc_V1_RemoveModelRequest()
        request.name = name
        request.persist = true
        try unary(await generated.removeModel(request: request))
    }

    /// Discover model ids from a provider connection (or receive curated fallback ids).
    public func discoverModels(
        backend: String, baseURL: String, keyEnv: String
    ) async throws -> Ycc_V1_DiscoverModelsResponse {
        var request = Ycc_V1_DiscoverModelsRequest()
        request.backend = backend
        request.baseURL = baseURL
        request.keyEnv = keyEnv
        let response = await generatedBulk.discoverModels(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    /// Run one small inference request against an unsaved model draft. The
    /// daemon resolves the credential and returns provider failures as diagnostic
    /// response data, keeping provider auth distinct from daemon authentication.
    public func testModel(_ model: Ycc_V1_ModelConfig) async throws -> Ycc_V1_TestModelResponse {
        var request = Ycc_V1_TestModelRequest()
        request.model = model
        let response = await generatedBulk.testModel(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    // MARK: - Review tiers

    /// List the effective review tiers (built-ins overlaid with configured
    /// entries) plus the effective default tier name.
    public func listReviewTiers() async throws -> Ycc_V1_ListReviewTiersResponse {
        let response = await generated.listReviewTiers(request: Ycc_V1_ListReviewTiersRequest())
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    /// Add or replace a configured review tier; the daemon validates it like
    /// config load and persists to ycc.toml.
    public func upsertReviewTier(_ tier: Ycc_V1_ReviewTierInfo) async throws {
        var request = Ycc_V1_UpsertReviewTierRequest()
        request.tier = tier
        try unary(await generated.upsertReviewTier(request: request))
    }

    /// Remove a configured review tier entry. A built-in name reverts to its
    /// built-in behaviour; the daemon rejects removing the default custom tier.
    public func removeReviewTier(name: String) async throws {
        var request = Ycc_V1_RemoveReviewTierRequest()
        request.name = name
        try unary(await generated.removeReviewTier(request: request))
    }

    /// Set `reviews.default` (empty clears back to standard); persisted.
    public func setReviewDefault(name: String) async throws {
        var request = Ycc_V1_SetReviewDefaultRequest()
        request.name = name
        try unary(await generated.setReviewDefault(request: request))
    }

    // MARK: - Workstreams & commit diff

    /// List a project's workstreams (`ListWorkstreams`). `project`
    /// is optional: empty returns all workstreams across projects. Each
    /// ``Ycc_V1_WorkstreamInfo`` carries its lifecycle `status`, live
    /// `sessionStatus`, and `commitCount`.
    public func listWorkstreams(project: String = "") async throws -> [Ycc_V1_WorkstreamInfo] {
        var request = Ycc_V1_ListWorkstreamsRequest()
        request.project = project
        let response = await generated.listWorkstreams(request: request)
        switch response.result {
        case .success(let message):
            return message.workstreams
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Trial-merge a workstream's branch into its base WITHOUT mutating anything
    /// (`PreviewMerge`). Returns whether the merge is `clean`,
    /// the `conflicts` paths otherwise, and the integrated `diff` preview when
    /// clean.
    public func previewMerge(
        workstreamId: String
    ) async throws -> (clean: Bool, conflicts: [String], diff: String) {
        var request = Ycc_V1_PreviewMergeRequest()
        request.workstreamID = workstreamId
        let response = await generatedBulk.previewMerge(request: request)
        switch response.result {
        case .success(let message):
            return (message.clean, message.conflicts, message.diff)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Integrate a workstream's branch back to base with `MergeWorkstream`.
    /// Under interactive a clean trial merge returns
    /// `needsAccept` + the integrated `diff` (nothing mutated) until `accept:
    /// true`; a conflict returns the `conflicts` paths with base untouched. A
    /// merged result carries the merge `commit` sha.
    public func mergeWorkstream(
        workstreamId: String, accept: Bool
    ) async throws -> (merged: Bool, commit: String, needsAccept: Bool, diff: String, conflicts: [String]) {
        var request = Ycc_V1_MergeWorkstreamRequest()
        request.workstreamID = workstreamId
        request.accept = accept
        let response = await generatedBulk.mergeWorkstream(request: request)
        switch response.result {
        case .success(let message):
            return (message.merged, message.commit, message.needsAccept, message.diff, message.conflicts)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Abandon a workstream without merging (`DiscardWorkstream`): it
    /// stops the session, cleans up the worktree + branch, and marks the registry
    /// entry discarded.
    public func discardWorkstream(workstreamId: String) async throws {
        var request = Ycc_V1_DiscardWorkstreamRequest()
        request.workstreamID = workstreamId
        try unary(await generatedBulk.discardWorkstream(request: request))
    }

    /// Re-queue a ready or needs-attention workstream for automatic integration.
    public func retryIntegration(workstreamId: String) async throws -> Ycc_V1_WorkstreamInfo {
        var request = Ycc_V1_RetryIntegrationRequest()
        request.workstreamID = workstreamId
        let response = await generatedBulk.retryIntegration(request: request)
        switch response.result {
        case .success(let message):
            return message.workstream
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Fetch a commit's `git show` diff (`GetCommitDiff`). `sha` is a
    /// bare hex commit sha (from a `commit_made` event); `project` is optional for
    /// a single-project daemon. The daemon caps the payload — `truncated` reports
    /// when the cap was hit so the client can render a truncation notice.
    public func getCommitDiff(
        project: String = "", sha: String
    ) async throws -> (diff: String, truncated: Bool) {
        var request = Ycc_V1_GetCommitDiffRequest()
        request.project = project
        request.sha = sha
        let response = await generatedBulk.getCommitDiff(request: request)
        switch response.result {
        case .success(let message):
            return (message.diff, message.truncated)
        case .failure(let error):
            throw Self.map(error)
        }
    }

    /// Inspect the current session-scoped uncommitted tree without staging files.
    public func getWorkingChanges(
        project: String = "", session: String, task: String = "", knownSnapshot: String = ""
    ) async throws -> Ycc_V1_GetWorkingChangesResponse {
        var request = Ycc_V1_GetWorkingChangesRequest()
        request.project = project
        request.sessionID = session
        request.taskID = task
        request.knownSnapshotID = knownSnapshot
        let response = await generatedBulk.getWorkingChanges(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    /// With a long URLSession idle timeout a silently dead connection would
    /// otherwise look like a quiet stream: after ``streamStallTimeout`` without
    /// any message (keepalives included), fail the stream as transient so the
    /// caller reconnects on a fresh connection.
    private static func stallWatchdog<Element>(
        liveness: StreamLiveness,
        continuation: AsyncThrowingStream<Element, Error>.Continuation
    ) -> Task<Void, Never> {
        Task {
            let stall = streamStallTimeout
            while !Task.isCancelled {
                do { try await Task.sleep(nanoseconds: 10_000_000_000) } catch { return }
                if liveness.isStalled(after: stall) {
                    continuation.finish(throwing: YccError.rpc(message: "live stream stalled"))
                    return
                }
            }
        }
    }

    /// Discard a unary response's payload, mapping any failure to ``YccError``.
    private func unary<M>(_ response: ResponseMessage<M>) throws {
        if case .failure(let error) = response.result {
            throw Self.map(error)
        }
    }

    /// Maps a connect-swift `ConnectError` into the UI-facing ``YccError``.
    static func map(_ error: ConnectError) -> YccError {
        switch error.code {
        case .unauthenticated, .permissionDenied:
            return .unauthorized
        case .notFound:
            return .notFound(message: error.message ?? "not found")
        case .failedPrecondition:
            return .failedPrecondition(message: error.message ?? "precondition failed")
        default:
            return .rpc(message: error.message ?? "request failed (\(error.code))")
        }
    }

    /// Preserve the retry semantics needed by transcript loading/subscription.
    /// The rest of the client intentionally keeps the coarser UI-facing `map`.
    static func mapSessionTransport(_ error: ConnectError) -> Error {
        switch error.code {
        case .canceled:
            return CancellationError()
        // `unknown` also covers network failures and broken bodies.
        case .unavailable, .deadlineExceeded, .resourceExhausted, .aborted, .unknown:
            return YccError.rpc(message: sessionTransportMessage(error))
        case .internalError:
            return SessionTransportError.server(message: sessionTransportMessage(error))
        case .unauthenticated, .permissionDenied, .notFound, .failedPrecondition:
            return map(error)
        case .ok, .invalidArgument, .alreadyExists, .outOfRange, .unimplemented,
             .dataLoss:
            return SessionTransportError.terminal(
                message: sessionTransportMessage(error))
        }
    }

    /// Preserve cancellation when a transport surfaces it without a Connect code;
    /// other untyped stream errors remain transient network failures.
    static func mapSessionTransport(_ error: Error) -> Error {
        if error is CancellationError {
            return error
        }
        if let urlError = error as? URLError, urlError.code == .cancelled {
            return CancellationError()
        }
        if let connect = error as? ConnectError {
            return mapSessionTransport(connect)
        }
        return YccError.rpc(message: error.localizedDescription)
    }

    private static func sessionTransportMessage(_ error: ConnectError) -> String {
        error.message ?? "request failed (\(error.code))"
    }
}

/// Tracks when a server stream last delivered a message (armed from stream
/// start), so a silently dead connection can be detected.
final class StreamLiveness: @unchecked Sendable {
    private let lock = NSLock()
    private var lastMessage: TimeInterval
    private let now: @Sendable () -> TimeInterval

    init(now: @escaping @Sendable () -> TimeInterval = { ProcessInfo.processInfo.systemUptime }) {
        self.now = now
        self.lastMessage = now()
    }

    func touch() {
        let time = now()
        lock.lock()
        lastMessage = time
        lock.unlock()
    }

    func isStalled(after timeout: TimeInterval) -> Bool {
        let time = now()
        lock.lock()
        defer { lock.unlock() }
        return time - lastMessage > timeout
    }
}
