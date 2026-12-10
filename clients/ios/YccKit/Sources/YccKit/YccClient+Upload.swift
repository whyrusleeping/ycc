import Connect
import Foundation
import YccProto

/// The chunked upload RPCs (docs/remote-api.md, "BeginUpload / UploadChunk /
/// GetUpload / FinishUpload / CancelUpload"). A dropped connection surfaces as
/// ``FileUploadError/connection(message:)`` so ``FileUploadModel`` can resume
/// from the daemon's received offset; other failures keep the usual mapping.
extension YccClient: FileUploadSource {
    public func beginUpload(
        project: String, fileName: String, size: Int64, sha256: String
    ) async throws -> Ycc_V1_BeginUploadResponse {
        var request = Ycc_V1_BeginUploadRequest()
        request.project = project
        request.fileName = fileName
        request.size = size
        request.sha256 = sha256
        return try Self.uploadResult(await generated.beginUpload(request: request))
    }

    public func uploadChunk(
        project: String, uploadID: String, offset: Int64, data: Data
    ) async throws -> Int64 {
        var request = Ycc_V1_UploadChunkRequest()
        request.project = project
        request.uploadID = uploadID
        request.offset = offset
        request.data = data
        // A chunk of several MiB over a slow uplink outlasts the unary deadline.
        return try Self.uploadResult(await generatedBulk.uploadChunk(request: request)).received
    }

    public func getUpload(project: String, uploadID: String) async throws -> Ycc_V1_GetUploadResponse {
        var request = Ycc_V1_GetUploadRequest()
        request.project = project
        request.uploadID = uploadID
        return try Self.uploadResult(await generated.getUpload(request: request))
    }

    public func finishUpload(project: String, uploadID: String) async throws -> Ycc_V1_FinishUploadResponse {
        var request = Ycc_V1_FinishUploadRequest()
        request.project = project
        request.uploadID = uploadID
        // Finishing rereads the whole file to check its SHA-256.
        return try Self.uploadResult(await generatedBulk.finishUpload(request: request))
    }

    public func cancelUpload(project: String, uploadID: String) async throws {
        var request = Ycc_V1_CancelUploadRequest()
        request.project = project
        request.uploadID = uploadID
        _ = try Self.uploadResult(await generated.cancelUpload(request: request))
    }

    static func uploadResult<M>(_ response: ResponseMessage<M>) throws -> M {
        switch response.result {
        case .success(let message):
            return message
        case .failure(let error):
            throw mapUpload(error)
        }
    }

    /// Network failures, timeouts and transport cancellations (as when iOS
    /// suspends the app mid-request) are worth resending; the daemon's own
    /// refusals are not. `unknown` also covers URLSession network errors.
    static func mapUpload(_ error: ConnectError) -> Error {
        switch error.code {
        case .unknown, .unavailable, .deadlineExceeded, .aborted, .canceled:
            return FileUploadError.connection(message: error.message ?? "connection lost (\(error.code))")
        case .dataLoss:
            return FileUploadError.checksumMismatch(message: error.message ?? "checksum mismatch")
        case .unimplemented:
            return YccError.rpc(message: "This daemon cannot receive files. Update the daemon to send files to a project.")
        default:
            return map(error)
        }
    }
}
