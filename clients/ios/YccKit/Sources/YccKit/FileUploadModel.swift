import CryptoKit
import Foundation
import Observation
import YccProto

/// An upload failure the send-file flow can recover from by resending.
public enum FileUploadError: Error, Equatable, Sendable, LocalizedError {
    /// The connection dropped or timed out; the daemon keeps what it received.
    case connection(message: String)
    /// The daemon acknowledged less than the chunk just sent, or reports a
    /// different size than the file has; resending cannot help.
    case mismatch(message: String)
    /// FinishUpload found the bytes differ from the declared SHA-256
    /// (`data_loss`) and discarded the upload: nothing was placed.
    case checksumMismatch(message: String)

    public var errorDescription: String? {
        switch self {
        case .connection(let message), .mismatch(let message), .checksumMismatch(let message): return message
        }
    }
}

/// The daemon calls behind sending a file to a project (docs/remote-api.md,
/// "BeginUpload / UploadChunk / …"). ``YccClient`` is the production
/// conformer; tests inject fakes.
public protocol FileUploadSource: Sendable {
    func beginUpload(project: String, fileName: String, size: Int64, sha256: String) async throws -> Ycc_V1_BeginUploadResponse
    /// Returns `received`, the contiguous byte count the daemon now holds.
    func uploadChunk(project: String, uploadID: String, offset: Int64, data: Data) async throws -> Int64
    func getUpload(project: String, uploadID: String) async throws -> Ycc_V1_GetUploadResponse
    func finishUpload(project: String, uploadID: String) async throws -> Ycc_V1_FinishUploadResponse
    func cancelUpload(project: String, uploadID: String) async throws
}

/// The local file being sent, read by offset so a resume can reread any part.
public protocol UploadFileReader: Sendable {
    var fileName: String { get }
    var size: Int64 { get }
    /// Exactly `count` bytes at `offset`; a short read (the file shrank) throws.
    func read(offset: Int64, count: Int) async throws -> Data
}

/// Sends one picked file to a project in chunks: it opens and hashes the
/// file, begins an upload, sends chunks from the daemon's acknowledged
/// offset, and finishes it. A dropped connection is retried with a short
/// backoff, resuming from the offset `GetUpload` reports rather than from
/// zero; after ``maxConsecutiveFailures`` the upload stops as failed, and
/// ``start()`` resumes it. The model owns its task and reports its outcome
/// through ``onFinish`` / ``onUnauthorized``, so neither depends on a view.
@MainActor
@Observable
public final class FileUploadModel: Identifiable {
    public enum Phase: Equatable, Sendable {
        /// Opening the file (a cloud file may download first).
        case opening
        /// Reading the file to compute its SHA-256 (``hashedBytes``).
        case preparing
        case uploading
        /// The connection dropped; waiting to resend.
        case reconnecting(message: String)
        /// Every byte is sent; the daemon is verifying and placing the file.
        case finishing
        /// `path` is project-relative, e.g. `.ycc/uploads/scans.zip`.
        case done(path: String)
        /// The connection dropped while the daemon finished, and it no longer
        /// knows the upload: the file was most likely saved, under a path
        /// the app never learned. Sending again would make a second copy.
        case unconfirmed
        case failed(message: String)
        case canceled
    }

    /// The largest chunk sent, under the daemon's own limit (8 MiB): smaller
    /// chunks lose less on a drop and move the progress bar more often.
    public static let chunkBytes = 4 << 20
    /// Consecutive connection failures (about three minutes of retries)
    /// before the upload stops and waits for the user.
    public static let maxConsecutiveFailures = 40

    public let project: String
    public let fileName: String
    /// Known once the file is open.
    public private(set) var size: Int64 = 0
    public private(set) var phase: Phase = .opening
    public private(set) var hashedBytes: Int64 = 0
    /// Bytes the daemon has acknowledged.
    public private(set) var sentBytes: Int64 = 0
    public private(set) var unauthorized = false
    /// Called once, with the project-relative path, when the file is saved.
    public var onFinish: (@MainActor (String) -> Void)?
    /// Called when the daemon rejects the token.
    public var onUnauthorized: (@MainActor () -> Void)?

    private let source: FileUploadSource
    private let open: @Sendable () async throws -> UploadFileReader
    private let sleep: @Sendable (Duration) async throws -> Void
    private var file: UploadFileReader?
    private var sha256: String?
    private var uploadID: String?
    private var chunkLimit = FileUploadModel.chunkBytes
    private var failures = 0
    /// A FinishUpload request was sent and not refused: the daemon may be
    /// placing the file, so Cancel is no longer offered.
    private var finishStarted = false
    /// A FinishUpload's outcome is unknown (its connection dropped). Kept
    /// across Retry, which then only reconciles the same upload id.
    private var finishInDoubt = false
    var task: Task<Void, Never>?
    /// The last CancelUpload cleanup, for tests.
    var cleanup: Task<Void, Never>?

    /// `open` runs off the main actor when the upload starts (and again on
    /// a retry if it failed).
    public init(
        source: FileUploadSource, project: String, fileName: String,
        open: @escaping @Sendable () async throws -> UploadFileReader,
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    ) {
        self.source = source
        self.project = project
        self.fileName = fileName
        self.open = open
        self.sleep = sleep
    }

    public convenience init(
        source: FileUploadSource, project: String, file: UploadFileReader,
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    ) {
        self.init(source: source, project: project, fileName: file.fileName, open: { file }, sleep: sleep)
    }

    /// Whether work is in flight (Cancel applies; the sheet stays up).
    public var isActive: Bool {
        switch phase {
        case .opening, .preparing, .uploading, .reconnecting, .finishing: return true
        case .done, .unconfirmed, .failed, .canceled: return false
        }
    }

    /// Whether Cancel applies: not once the file may already be published.
    public var canCancel: Bool {
        (isActive || phase.isFailed) && !finishStarted
    }

    /// Fraction of the current phase done, for the progress bar.
    public var fraction: Double {
        guard size > 0 else { return 0 }
        let bytes = phase == .preparing ? hashedBytes : sentBytes
        return min(1, Double(bytes) / Double(size))
    }

    /// Start, or resume a failed upload from the daemon's received offset.
    public func start() {
        guard task == nil, isActive || phase.isFailed else { return }
        task = Task { [weak self] in
            await self?.run()
            self?.task = nil
        }
    }

    /// Stop sending and discard the daemon's partial upload. A running task
    /// cleans up itself, with any upload id it gets after this call.
    public func cancel() {
        guard canCancel else { return }
        phase = .canceled
        if let task {
            task.cancel()
            self.task = nil
        } else {
            discardRemoteUpload()
        }
    }

    func run() async {
        failures = 0
        do {
            if file == nil {
                phase = .opening
                let opened = try await open()
                file = opened
                size = opened.size
            }
            guard let file else { return }
            if sha256 == nil {
                phase = .preparing
                sha256 = try await Self.sha256(of: file) { bytes in
                    await self.setHashedBytes(bytes)
                }
            }
            try Task.checkCancellation()
            if !finishInDoubt {
                phase = .uploading
                try await sendAll(file)
                try Task.checkCancellation()
            }
            phase = .finishing
            let path = try await finish()
            phase = path.map { .done(path: $0) } ?? .unconfirmed
            if let path { onFinish?(path) }
        } catch {
            if Task.isCancelled || phase == .canceled {
                // cancel() set .canceled, but a step that ended after it may
                // have overwritten the phase.
                phase = .canceled
                discardRemoteUpload()
                return
            }
            if case YccError.unauthorized = error {
                unauthorized = true
                onUnauthorized?()
            }
            if case YccError.notFound = error {
                // The daemon dropped the upload (reaped, or a checksum
                // mismatch discarded it): a retry starts over.
                uploadID = nil
            }
            phase = .failed(message: Self.message(for: error))
        }
    }

    /// FinishUpload, resent after a dropped connection (also across a
    /// Retry). Returns nil when a resend finds the upload gone after an
    /// earlier attempt's connection dropped: that attempt most likely placed
    /// the file. Once sent, finishing is not canceled.
    private func finish() async throws -> String? {
        guard let uploadID else { throw YccError.notFound(message: "The upload is gone.") }
        finishStarted = true
        while true {
            do {
                let finished = try await source.finishUpload(project: project, uploadID: uploadID)
                self.uploadID = nil
                finishInDoubt = false
                return finished.path
            } catch FileUploadError.connection(let message) {
                finishInDoubt = true
                try await waitToReconnect(message)
            } catch YccError.notFound where finishInDoubt {
                self.uploadID = nil
                finishInDoubt = false
                return nil
            } catch let error where Self.refusedFinish(error, inDoubt: finishInDoubt) {
                // Nothing was placed, by this attempt or an earlier one.
                finishStarted = false
                finishInDoubt = false
                throw error
            } catch YccError.unauthorized {
                // Says nothing about the file; any doubt stays.
                throw YccError.unauthorized
            } catch {
                // Any other failure (e.g. `internal`) may follow a placement:
                // Retry reconciles this upload id instead of starting over.
                finishInDoubt = true
                throw error
            }
        }
    }

    /// Errors that prove FinishUpload placed nothing: a checksum mismatch,
    /// missing bytes, or an unknown upload before any attempt was in doubt.
    static func refusedFinish(_ error: Error, inDoubt: Bool) -> Bool {
        switch error {
        case FileUploadError.checksumMismatch, YccError.failedPrecondition: return true
        case YccError.notFound: return !inDoubt
        default: return false
        }
    }

    /// Best-effort CancelUpload of the current upload, resent a few times;
    /// the daemon reaps a partial upload it never hears about after a day.
    private func discardRemoteUpload() {
        guard let uploadID else { return }
        self.uploadID = nil
        let source = source, project = project, sleep = sleep
        cleanup = Task {
            for attempt in 1...3 {
                do {
                    try await source.cancelUpload(project: project, uploadID: uploadID)
                    return
                } catch YccError.notFound {
                    return
                } catch {
                    try? await sleep(Self.backoff(attempt))
                }
            }
        }
    }

    private func setHashedBytes(_ bytes: Int64) {
        hashedBytes = bytes
    }

    /// Begin (or find) the daemon's upload and send every byte it lacks.
    private func sendAll(_ file: UploadFileReader) async throws {
        var resync = false
        if let uploadID {
            do {
                sentBytes = try await withReconnect { try await self.received(uploadID) }
            } catch YccError.notFound {
                self.uploadID = nil
            }
        }
        if uploadID == nil {
            sentBytes = 0
            let begun = try await withReconnect {
                try await self.source.beginUpload(
                    project: self.project, fileName: self.fileName, size: self.size, sha256: self.sha256 ?? "")
            }
            uploadID = begun.uploadID
            chunkLimit = begun.maxChunkBytes > 0 ? min(Self.chunkBytes, Int(begun.maxChunkBytes)) : Self.chunkBytes
        }
        guard let uploadID else { return }
        while resync || sentBytes < size {
            try Task.checkCancellation()
            do {
                if resync {
                    // Only a stored chunk resets `failures`: a daemon that
                    // answers GetUpload but never takes a chunk still fails.
                    sentBytes = try await received(uploadID)
                    resync = false
                    continue
                }
                let offset = sentBytes
                let data = try await file.read(offset: offset, count: Int(min(Int64(chunkLimit), size - offset)))
                try Task.checkCancellation()
                let received = try await source.uploadChunk(
                    project: project, uploadID: uploadID, offset: offset, data: data)
                try Task.checkCancellation()
                guard received >= offset + Int64(data.count) else {
                    throw FileUploadError.mismatch(message: "The daemon stored \(received) of \(offset + Int64(data.count)) bytes sent.")
                }
                sentBytes = received
                failures = 0
                phase = .uploading
            } catch FileUploadError.connection(let message) {
                try await waitToReconnect(message)
                resync = true
            }
        }
    }

    private func received(_ uploadID: String) async throws -> Int64 {
        let status = try await source.getUpload(project: project, uploadID: uploadID)
        guard status.size == size else {
            throw FileUploadError.mismatch(message: "The daemon expects \(status.size) bytes, but the file has \(size).")
        }
        return status.received
    }

    /// Run `operation`, resending it after a dropped connection.
    private func withReconnect<T>(_ operation: () async throws -> T) async throws -> T {
        while true {
            do {
                let value = try await operation()
                failures = 0
                return value
            } catch FileUploadError.connection(let message) {
                try await waitToReconnect(message)
            }
        }
    }

    private func waitToReconnect(_ message: String) async throws {
        try Task.checkCancellation()
        failures += 1
        guard failures < Self.maxConsecutiveFailures else {
            throw FileUploadError.connection(message: message)
        }
        phase = .reconnecting(message: message)
        try await sleep(Self.backoff(failures))
    }

    /// 1, 2, 4, then every 5 seconds.
    static func backoff(_ failures: Int) -> Duration {
        .seconds(min(5, 1 << min(failures - 1, 3)))
    }

    /// The file's hex SHA-256, read in chunks off the main actor.
    nonisolated static func sha256(
        of file: UploadFileReader, progress: @Sendable (Int64) async -> Void
    ) async throws -> String {
        var hasher = SHA256()
        var offset: Int64 = 0
        while offset < file.size {
            try Task.checkCancellation()
            let data = try await file.read(offset: offset, count: Int(min(Int64(chunkBytes), file.size - offset)))
            hasher.update(data: data)
            offset += Int64(data.count)
            await progress(offset)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    private static func message(for error: Error) -> String {
        switch error {
        case let error as YccError: return error.displayMessage
        case FileUploadError.connection(let message):
            return "The connection dropped (\(message)). Retry to continue from where it stopped."
        default: return error.localizedDescription
        }
    }
}

private extension FileUploadModel.Phase {
    var isFailed: Bool {
        if case .failed = self { return true }
        return false
    }
}

/// The composer mention of a file sent from a session.
public enum UploadMention {
    /// `draft` with the sent file's path appended as a code span. Uploads
    /// land in the project's primary checkout, so a session working in
    /// another directory (a workstream's worktree) gets the absolute path.
    public static func append(
        to draft: String, path: String, projectRoot: String, workspace: String
    ) -> String {
        var shown = path
        if !projectRoot.isEmpty, !workspace.isEmpty, workspace != projectRoot {
            shown = (projectRoot.hasSuffix("/") ? projectRoot : projectRoot + "/") + path
        }
        let mention = "`\(shown)` "
        guard let last = draft.last else { return mention }
        return draft + (last.isWhitespace ? "" : " ") + mention
    }
}

/// A local file (e.g. from the document picker) read through a file handle.
/// It holds the URL's security scope until released, and opens the file
/// through `NSFileCoordinator`, which downloads an iCloud file first.
public final class LocalUploadFile: UploadFileReader, @unchecked Sendable {
    public let fileName: String
    public let size: Int64
    private let url: URL
    private let scoped: Bool
    private let handle: FileHandle
    private let lock = NSLock()

    /// Open `url` off the main thread (coordination may wait on a download).
    public static func open(_ url: URL) async throws -> LocalUploadFile {
        try await Task.detached { try LocalUploadFile(url: url) }.value
    }

    init(url: URL) throws {
        self.url = url
        self.fileName = url.lastPathComponent
        let scoped = url.startAccessingSecurityScopedResource()
        self.scoped = scoped
        do {
            var coordinationError: NSError?
            var opened: Result<FileHandle, Error> = .failure(CocoaError(.fileReadUnknown))
            NSFileCoordinator().coordinate(readingItemAt: url, options: [.withoutChanges], error: &coordinationError) { readable in
                opened = Result { try FileHandle(forReadingFrom: readable) }
            }
            if let coordinationError { throw coordinationError }
            let handle = try opened.get()
            self.handle = handle
            self.size = Int64(try handle.seekToEnd())
        } catch {
            if scoped { url.stopAccessingSecurityScopedResource() }
            throw error
        }
    }

    deinit {
        try? handle.close()
        if scoped { url.stopAccessingSecurityScopedResource() }
    }

    public func read(offset: Int64, count: Int) async throws -> Data {
        try lock.withLock {
            try handle.seek(toOffset: UInt64(offset))
            let data = try handle.read(upToCount: count) ?? Data()
            guard data.count == count else {
                throw CocoaError(.fileReadUnknown, userInfo: [
                    NSLocalizedDescriptionKey: "\(fileName) changed while it was being sent.",
                ])
            }
            return data
        }
    }
}
