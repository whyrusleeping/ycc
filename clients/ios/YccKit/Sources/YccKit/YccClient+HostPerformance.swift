import YccProto

extension YccClient {
    public func getHostPerformance() async throws -> Ycc_V1_GetHostPerformanceResponse {
        let response = await generated.getHostPerformance(request: .init())
        switch response.result {
        case .success(let history):
            return history
        case .failure(let error) where error.code == .unimplemented || error.code == .notFound:
            throw YccError.rpc(message: "This daemon does not report host performance. Update the daemon to see its readings.")
        case .failure(let error):
            throw Self.map(error)
        }
    }
}
