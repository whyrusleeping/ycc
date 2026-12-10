import CryptoKit
import Foundation
import XCTest
import YccProto
@testable import YccKit

/// An in-memory file.
private struct MemoryFile: UploadFileReader {
    let fileName: String
    let bytes: Data
    var size: Int64 { Int64(bytes.count) }

    func read(offset: Int64, count: Int) async throws -> Data {
        bytes.subdata(in: Int(offset)..<Int(offset) + count)
    }
}

/// A daemon double that stores chunks like `internal/upload`: `received` is
/// the contiguous prefix, and an offset past it is refused. `dropChunks`
/// makes the given UploadChunk calls (1-based) store only half their data
/// and then lose the connection.
private final class FakeUploadDaemon: FileUploadSource, @unchecked Sendable {
    private let lock = NSLock()
    var maxChunk: Int64 = 1_000
    var dropChunks: Set<Int> = []
    var dropAllChunksAfter: Int?
    var stored = Data()
    var declaredSize: Int64 = 0
    var declaredSHA = ""
    var uploadIDs: [String] = []
    var known: Set<String> = []
    var chunkOffsets: [Int64] = []
    var getUploads = 0
    var canceled: [String] = []
    var finished = false
    private var chunkCalls = 0
    var onChunk: (@Sendable () async -> Void)?
    var onBegin: (@Sendable () async -> Void)?
    /// FinishUpload places the file, then loses its response this many times.
    var dropFinishResponses = 0
    var cancelFailures = 0
    /// FinishUpload never reaches the daemon.
    var finishOffline = false
    var onFinishCall: (@Sendable () async -> Void)?

    func beginUpload(project: String, fileName: String, size: Int64, sha256: String) async throws -> Ycc_V1_BeginUploadResponse {
        await onBegin?()
        return lock.withLock {
            let id = "u\(uploadIDs.count + 1)"
            uploadIDs.append(id)
            known.insert(id)
            stored = Data()
            declaredSize = size
            declaredSHA = sha256
            var response = Ycc_V1_BeginUploadResponse()
            response.uploadID = id
            response.maxChunkBytes = maxChunk
            return response
        }
    }

    func uploadChunk(project: String, uploadID: String, offset: Int64, data: Data) async throws -> Int64 {
        await onChunk?()
        return try lock.withLock {
            guard known.contains(uploadID) else { throw YccError.notFound(message: "unknown upload") }
            chunkCalls += 1
            chunkOffsets.append(offset)
            guard offset <= Int64(stored.count) else { throw YccError.failedPrecondition(message: "gap") }
            let drop = dropChunks.contains(chunkCalls) || (dropAllChunksAfter.map { chunkCalls > $0 } ?? false)
            let kept = drop ? data.prefix(data.count / 2) : data
            stored.replaceSubrange(Int(offset)..<min(stored.count, Int(offset) + kept.count), with: kept)
            if drop { throw FileUploadError.connection(message: "network connection lost") }
            return Int64(stored.count)
        }
    }

    func getUpload(project: String, uploadID: String) async throws -> Ycc_V1_GetUploadResponse {
        try lock.withLock {
            guard known.contains(uploadID) else { throw YccError.notFound(message: "unknown upload") }
            getUploads += 1
            var response = Ycc_V1_GetUploadResponse()
            response.size = declaredSize
            response.received = Int64(stored.count)
            return response
        }
    }

    func finishUpload(project: String, uploadID: String) async throws -> Ycc_V1_FinishUploadResponse {
        await onFinishCall?()
        return try lock.withLock {
            if finishOffline { throw FileUploadError.connection(message: "offline") }
            guard known.remove(uploadID) != nil else { throw YccError.notFound(message: "unknown upload") }
            guard Int64(stored.count) == declaredSize else { throw YccError.failedPrecondition(message: "incomplete") }
            finished = true
            if dropFinishResponses > 0 {
                dropFinishResponses -= 1
                throw FileUploadError.connection(message: "network connection lost")
            }
            var response = Ycc_V1_FinishUploadResponse()
            response.path = ".ycc/uploads/scans.zip"
            response.size = declaredSize
            return response
        }
    }

    func cancelUpload(project: String, uploadID: String) async throws {
        try lock.withLock {
            if cancelFailures > 0 {
                cancelFailures -= 1
                throw FileUploadError.connection(message: "network connection lost")
            }
            canceled.append(uploadID)
            known.remove(uploadID)
        }
    }

    func forget(_ uploadID: String) {
        _ = lock.withLock { known.remove(uploadID) }
    }
}

/// Records backoff waits instead of sleeping.
private final class SleepLog: @unchecked Sendable {
    private let lock = NSLock()
    private(set) var waits: [Duration] = []
    func sleep(_ duration: Duration) async throws {
        lock.withLock { waits.append(duration) }
    }
}

private func sample(_ count: Int) -> Data {
    Data((0..<count).map { UInt8(truncatingIfNeeded: $0 &* 31 &+ 7) })
}

private func hex(_ data: Data) -> String {
    SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
}

@MainActor
final class FileUploadModelTests: XCTestCase {
    func testSendsChunksUnderTheDaemonLimitAndFinishes() async {
        let daemon = FakeUploadDaemon()
        let bytes = sample(3_500)
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes))
        await model.run()
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(daemon.stored, bytes)
        XCTAssertEqual(daemon.declaredSHA, hex(bytes), "the daemon verifies the digest")
        XCTAssertEqual(daemon.chunkOffsets, [0, 1_000, 2_000, 3_000])
        XCTAssertEqual(model.sentBytes, 3_500)
        XCTAssertEqual(model.hashedBytes, 3_500)
        XCTAssertFalse(model.isActive)
    }

    func testChunksAreCappedBelowALargerDaemonLimit() async {
        let daemon = FakeUploadDaemon()
        daemon.maxChunk = 8 << 20
        let bytes = sample(FileUploadModel.chunkBytes + 10)
        let model = FileUploadModel(source: daemon, project: "", file: MemoryFile(fileName: "a.bin", bytes: bytes))
        await model.run()
        XCTAssertEqual(daemon.chunkOffsets, [0, Int64(FileUploadModel.chunkBytes)])
        XCTAssertEqual(daemon.stored, bytes)
    }

    func testDroppedConnectionResumesFromTheAcknowledgedOffset() async {
        let daemon = FakeUploadDaemon()
        daemon.dropChunks = [2, 4]
        let bytes = sample(3_500)
        let sleeps = SleepLog()
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes),
            sleep: { try await sleeps.sleep($0) })
        await model.run()
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(daemon.stored, bytes)
        XCTAssertEqual(daemon.uploadIDs, ["u1"], "resumed, not begun again")
        // Chunk 2 stored 500 of its bytes before dropping; the resend starts
        // there (from GetUpload), never back at zero; likewise chunk 4's.
        XCTAssertEqual(daemon.chunkOffsets, [0, 1_000, 1_500, 2_500, 3_000])
        XCTAssertEqual(daemon.getUploads, 2)
        XCTAssertEqual(sleeps.waits, [.seconds(1), .seconds(1)], "a success resets the backoff")
    }

    func testStopsAfterRepeatedFailuresAndResumesOnStart() async {
        let daemon = FakeUploadDaemon()
        daemon.dropAllChunksAfter = 1
        let bytes = sample(3_000)
        let sleeps = SleepLog()
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes),
            sleep: { try await sleeps.sleep($0) })
        await model.run()
        guard case .failed = model.phase else { return XCTFail("expected failure, got \(model.phase)") }
        XCTAssertEqual(sleeps.waits.count, FileUploadModel.maxConsecutiveFailures - 1)
        XCTAssertEqual(sleeps.waits.prefix(5), [.seconds(1), .seconds(2), .seconds(4), .seconds(5), .seconds(5)])
        let stalledAt = Int64(daemon.stored.count)
        XCTAssertGreaterThan(stalledAt, 1_000, "each dropped chunk still stored half")

        // The network is back: resume picks up the daemon's offset.
        daemon.dropAllChunksAfter = nil
        let before = daemon.chunkOffsets.count
        await model.run()
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(daemon.stored, bytes)
        XCTAssertEqual(daemon.uploadIDs, ["u1"])
        XCTAssertEqual(daemon.chunkOffsets[before], stalledAt)
    }

    func testRetryStartsOverWhenTheDaemonForgotTheUpload() async {
        let daemon = FakeUploadDaemon()
        daemon.dropAllChunksAfter = 1
        let bytes = sample(2_500)
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes),
            sleep: { _ in })
        await model.run()
        guard case .failed = model.phase else { return XCTFail("expected failure") }
        daemon.forget("u1") // reaped after a day
        daemon.dropAllChunksAfter = nil
        await model.run()
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(daemon.uploadIDs, ["u1", "u2"])
        XCTAssertEqual(daemon.stored, bytes)
    }

    func testRefusalFailsWithoutRetrying() async {
        let daemon = FakeUploadDaemon()
        daemon.maxChunk = 0
        let sleeps = SleepLog()
        final class Refusing: FileUploadSource, @unchecked Sendable {
            let inner: FakeUploadDaemon
            init(_ inner: FakeUploadDaemon) { self.inner = inner }
            func beginUpload(project: String, fileName: String, size: Int64, sha256: String) async throws -> Ycc_V1_BeginUploadResponse {
                throw YccError.rpc(message: "not enough free space")
            }
            func uploadChunk(project: String, uploadID: String, offset: Int64, data: Data) async throws -> Int64 { 0 }
            func getUpload(project: String, uploadID: String) async throws -> Ycc_V1_GetUploadResponse { .init() }
            func finishUpload(project: String, uploadID: String) async throws -> Ycc_V1_FinishUploadResponse { .init() }
            func cancelUpload(project: String, uploadID: String) async throws {}
        }
        let model = FileUploadModel(
            source: Refusing(daemon), project: "robots", file: MemoryFile(fileName: "a", bytes: sample(10)),
            sleep: { try await sleeps.sleep($0) })
        await model.run()
        XCTAssertEqual(model.phase, .failed(message: "not enough free space"))
        XCTAssertTrue(sleeps.waits.isEmpty)
    }

    func testCancelStopsSendingAndDiscardsThePartialUpload() async {
        let daemon = FakeUploadDaemon()
        let bytes = sample(5_000)
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes))
        daemon.onChunk = { [weak model, daemon] in
            if daemon.chunkOffsets.count == 2 { await MainActor.run { model?.cancel() } }
        }
        model.start()
        await model.task?.value
        await model.cleanup?.value
        XCTAssertEqual(model.phase, .canceled)
        XCTAssertEqual(daemon.canceled, ["u1"])
        XCTAssertFalse(daemon.finished)
        XCTAssertLessThan(daemon.chunkOffsets.count, 5)
    }

    func testLostFinishResponseIsUnconfirmedNotResent() async {
        let daemon = FakeUploadDaemon()
        daemon.dropFinishResponses = 1
        let bytes = sample(2_000)
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes),
            sleep: { _ in })
        var finished: [String] = []
        model.onFinish = { finished.append($0) }
        await model.run()
        XCTAssertEqual(model.phase, .unconfirmed)
        XCTAssertTrue(daemon.finished)
        XCTAssertEqual(daemon.uploadIDs, ["u1"], "nothing is sent again")
        XCTAssertTrue(finished.isEmpty)
        model.start()
        XCTAssertNil(model.task, "an unconfirmed upload is not retried")
    }

    func testRetryAfterAnOutageDuringFinishOnlyReconciles() async {
        let daemon = FakeUploadDaemon()
        daemon.dropFinishResponses = 1
        let bytes = sample(2_000)
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes),
            sleep: { _ in })
        daemon.onFinishCall = { [daemon] in
            // After the first (placed, response lost) finish, the network stays down.
            if daemon.finished { daemon.finishOffline = true }
        }
        await model.run()
        guard case .failed = model.phase else { return XCTFail("expected failure, got \(model.phase)") }
        XCTAssertFalse(model.canCancel, "the file may already be placed")
        model.cancel()
        guard case .failed = model.phase else { return XCTFail("cancel must not apply") }

        daemon.onFinishCall = nil
        daemon.finishOffline = false
        let chunks = daemon.chunkOffsets.count
        await model.run() // Retry
        XCTAssertEqual(model.phase, .unconfirmed)
        XCTAssertEqual(daemon.uploadIDs, ["u1"], "no second upload")
        XCTAssertEqual(daemon.chunkOffsets.count, chunks, "nothing resent")
        XCTAssertTrue(daemon.canceled.isEmpty)
    }

    func testRefusalAfterADroppedFinishClearsTheDoubt() async {
        let daemon = FakeUploadDaemon()
        final class Calls: @unchecked Sendable { var n = 0 }
        let calls = Calls()
        final class Refusing: FileUploadSource, @unchecked Sendable {
            let inner: FakeUploadDaemon
            let calls: Calls
            init(_ inner: FakeUploadDaemon, _ calls: Calls) { self.inner = inner; self.calls = calls }
            func beginUpload(project: String, fileName: String, size: Int64, sha256: String) async throws -> Ycc_V1_BeginUploadResponse {
                try await inner.beginUpload(project: project, fileName: fileName, size: size, sha256: sha256)
            }
            func uploadChunk(project: String, uploadID: String, offset: Int64, data: Data) async throws -> Int64 {
                try await inner.uploadChunk(project: project, uploadID: uploadID, offset: offset, data: data)
            }
            func getUpload(project: String, uploadID: String) async throws -> Ycc_V1_GetUploadResponse {
                try await inner.getUpload(project: project, uploadID: uploadID)
            }
            func finishUpload(project: String, uploadID: String) async throws -> Ycc_V1_FinishUploadResponse {
                calls.n += 1
                if calls.n == 1 { throw FileUploadError.connection(message: "lost") }
                if calls.n == 2 {
                    // A checksum mismatch: the daemon discards the upload.
                    inner.forget(uploadID)
                    throw FileUploadError.checksumMismatch(message: "sha256 mismatch")
                }
                return try await inner.finishUpload(project: project, uploadID: uploadID)
            }
            func cancelUpload(project: String, uploadID: String) async throws {
                try await inner.cancelUpload(project: project, uploadID: uploadID)
            }
        }
        let bytes = sample(1_200)
        let model = FileUploadModel(
            source: Refusing(daemon, calls), project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: bytes),
            sleep: { _ in })
        await model.run()
        XCTAssertEqual(model.phase, .failed(message: "sha256 mismatch"))
        XCTAssertTrue(model.canCancel, "nothing was placed")
        await model.run() // Retry starts over rather than claiming the file was saved
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(daemon.uploadIDs, ["u1", "u2"])
        XCTAssertEqual(daemon.stored, bytes)
    }

    func testGenericErrorAfterADroppedFinishStaysInDoubt() async {
        let daemon = FakeUploadDaemon()
        daemon.dropFinishResponses = 1
        final class Flaky: FileUploadSource, @unchecked Sendable {
            let inner: FakeUploadDaemon
            var finishCalls = 0
            init(_ inner: FakeUploadDaemon) { self.inner = inner }
            func beginUpload(project: String, fileName: String, size: Int64, sha256: String) async throws -> Ycc_V1_BeginUploadResponse {
                try await inner.beginUpload(project: project, fileName: fileName, size: size, sha256: sha256)
            }
            func uploadChunk(project: String, uploadID: String, offset: Int64, data: Data) async throws -> Int64 {
                try await inner.uploadChunk(project: project, uploadID: uploadID, offset: offset, data: data)
            }
            func getUpload(project: String, uploadID: String) async throws -> Ycc_V1_GetUploadResponse {
                try await inner.getUpload(project: project, uploadID: uploadID)
            }
            func finishUpload(project: String, uploadID: String) async throws -> Ycc_V1_FinishUploadResponse {
                finishCalls += 1
                // The resend hits a storage hiccup (`internal`).
                if finishCalls == 2 { throw YccError.rpc(message: "internal error") }
                return try await inner.finishUpload(project: project, uploadID: uploadID)
            }
            func cancelUpload(project: String, uploadID: String) async throws {
                try await inner.cancelUpload(project: project, uploadID: uploadID)
            }
        }
        let model = FileUploadModel(
            source: Flaky(daemon), project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: sample(1_200)),
            sleep: { _ in })
        await model.run()
        XCTAssertEqual(model.phase, .failed(message: "internal error"))
        XCTAssertFalse(model.canCancel)
        await model.run() // Retry
        XCTAssertEqual(model.phase, .unconfirmed)
        XCTAssertEqual(daemon.uploadIDs, ["u1"], "no second upload")
    }

    func testCancelIsNotOfferedOnceFinishIsSent() async {
        let daemon = FakeUploadDaemon()
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: sample(1_500)))
        var finished: [String] = []
        model.onFinish = { finished.append($0) }
        final class Seen: @unchecked Sendable { var canCancel: Bool? }
        let seen = Seen()
        daemon.onFinishCall = { [weak model] in
            await MainActor.run {
                seen.canCancel = model?.canCancel
                model?.cancel()
            }
        }
        model.start()
        await model.task?.value
        XCTAssertEqual(seen.canCancel, false)
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(finished, [".ycc/uploads/scans.zip"])
        XCTAssertTrue(daemon.canceled.isEmpty)
    }

    func testFinishIsReportedOnce() async {
        let daemon = FakeUploadDaemon()
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: sample(0)))
        var finished: [String] = []
        model.onFinish = { finished.append($0) }
        await model.run()
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(finished, [".ycc/uploads/scans.zip"], "an empty file still finishes")
    }

    func testCancelDuringBeginDiscardsTheReturnedUpload() async {
        let daemon = FakeUploadDaemon()
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: sample(3_000)))
        daemon.onBegin = { [weak model] in await MainActor.run { model?.cancel() } }
        model.start()
        await model.task?.value
        await model.cleanup?.value
        XCTAssertEqual(model.phase, .canceled)
        XCTAssertEqual(daemon.canceled, ["u1"])
        XCTAssertTrue(daemon.chunkOffsets.isEmpty)
    }

    func testCancelAfterFailureRetriesTheDiscard() async {
        let daemon = FakeUploadDaemon()
        daemon.dropAllChunksAfter = 0
        let sleeps = SleepLog()
        let model = FileUploadModel(
            source: daemon, project: "robots", file: MemoryFile(fileName: "scans.zip", bytes: sample(3_000)),
            sleep: { try await sleeps.sleep($0) })
        await model.run()
        guard case .failed = model.phase else { return XCTFail("expected failure") }
        daemon.cancelFailures = 1
        model.cancel()
        await model.cleanup?.value
        XCTAssertEqual(model.phase, .canceled)
        XCTAssertEqual(daemon.canceled, ["u1"], "resent after the first CancelUpload failed")
    }

    func testOpenFailureFailsAndRetryReopens() async {
        let daemon = FakeUploadDaemon()
        final class Opener: @unchecked Sendable {
            var attempts = 0
        }
        let opener = Opener()
        let bytes = sample(1_500)
        let model = FileUploadModel(source: daemon, project: "robots", fileName: "scans.zip", open: {
            opener.attempts += 1
            if opener.attempts == 1 { throw CocoaError(.fileReadNoPermission) }
            return MemoryFile(fileName: "scans.zip", bytes: bytes)
        })
        XCTAssertEqual(model.phase, .opening)
        await model.run()
        guard case .failed = model.phase else { return XCTFail("expected failure, got \(model.phase)") }
        XCTAssertTrue(daemon.uploadIDs.isEmpty)
        await model.run()
        XCTAssertEqual(model.phase, .done(path: ".ycc/uploads/scans.zip"))
        XCTAssertEqual(model.size, 1_500)
        XCTAssertEqual(daemon.stored, bytes)
    }

    func testMentionUsesTheAbsolutePathOutsideThePrimaryCheckout() {
        let path = ".ycc/uploads/scans.zip"
        XCTAssertEqual(UploadMention.append(to: "", path: path, projectRoot: "/w/robots", workspace: "/w/robots"),
                       "`.ycc/uploads/scans.zip` ")
        XCTAssertEqual(UploadMention.append(to: "Unpack", path: path, projectRoot: "/w/robots", workspace: ""),
                       "Unpack `.ycc/uploads/scans.zip` ")
        XCTAssertEqual(UploadMention.append(to: "Unpack\n", path: path, projectRoot: "/w/robots",
                                            workspace: "/w/robots/.ycc/worktrees/ws1"),
                       "Unpack\n`/w/robots/.ycc/uploads/scans.zip` ")
    }

    func testLocalFileReadsByOffset() async throws {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("upload-\(UUID().uuidString).bin")
        let bytes = sample(10_000)
        try bytes.write(to: url)
        defer { try? FileManager.default.removeItem(at: url) }
        let file = try await LocalUploadFile.open(url)
        XCTAssertEqual(file.size, 10_000)
        XCTAssertEqual(file.fileName, url.lastPathComponent)
        let middle = try await file.read(offset: 4_000, count: 3_000)
        XCTAssertEqual(middle, bytes.subdata(in: 4_000..<7_000))
        do {
            _ = try await file.read(offset: 9_000, count: 2_000)
            XCTFail("a short read throws")
        } catch {}
        let digest = try await FileUploadModel.sha256(of: file) { _ in }
        XCTAssertEqual(digest, hex(bytes))
    }
}
