import Foundation
import YccProto

/// Native push registration (`RegisterPushDevice`, `ListPushDevices`,
/// `RemovePushDevice`). ``YccClient`` is the production conformer; tests use an
/// in-memory mock.
public protocol PushDeviceSource: Sendable {
    func registerPushDevice(
        id: String, token: String, environment: String, name: String, server: String
    ) async throws -> Ycc_V1_RegisterPushDeviceResponse
    func listPushDevices() async throws -> Ycc_V1_ListPushDevicesResponse
    func removePushDevice(id: String) async throws -> Bool
}

extension YccClient: PushDeviceSource {
    public func registerPushDevice(
        id: String, token: String, environment: String, name: String, server: String
    ) async throws -> Ycc_V1_RegisterPushDeviceResponse {
        var request = Ycc_V1_RegisterPushDeviceRequest()
        request.id = id
        request.token = token
        request.environment = environment
        request.name = name
        request.server = server
        let response = await generated.registerPushDevice(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    public func listPushDevices() async throws -> Ycc_V1_ListPushDevicesResponse {
        let response = await generated.listPushDevices(request: Ycc_V1_ListPushDevicesRequest())
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    public func removePushDevice(id: String) async throws -> Bool {
        var request = Ycc_V1_RemovePushDeviceRequest()
        request.id = id
        let response = await generated.removePushDevice(request: request)
        switch response.result {
        case .success(let message): return message.removed
        case .failure(let error): throw Self.map(error)
        }
    }
}

/// The APNs environment a build's device tokens belong to.
public enum APNsEnvironment {
    public static let production = "production"
    public static let development = "development"

    /// Reads `aps-environment` from a build's embedded provisioning profile (a
    /// CMS-signed plist). Xcode development builds carry `development`; App
    /// Store and TestFlight builds have no embedded profile and use production.
    public static func from(provisioningProfile data: Data?) -> String {
        guard let data,
              let start = data.range(of: Data("<?xml".utf8)),
              let end = data.range(of: Data("</plist>".utf8), in: start.lowerBound..<data.endIndex),
              let plist = try? PropertyListSerialization.propertyList(
                  from: data.subdata(in: start.lowerBound..<end.upperBound), format: nil) as? [String: Any],
              let entitlements = plist["Entitlements"] as? [String: Any],
              let environment = entitlements["aps-environment"] as? String
        else { return production }
        return environment == development ? development : production
    }

    /// The hex form APNs and the daemon use for a device token.
    public static func hexToken(_ data: Data) -> String {
        data.map { String(format: "%02x", $0) }.joined()
    }
}

/// This app install as the daemon knows it.
public struct PushDeviceIdentity: Equatable, Sendable {
    public var id: String
    public var name: String
    public var environment: String

    public init(id: String, name: String, environment: String) {
        self.id = id
        self.name = name
        self.environment = environment
    }
}

/// Keeps this install's APNs device token registered with the active daemon.
///
/// The app feeds it the token from `didRegisterForRemoteNotifications…` and the
/// active connection; ``registerIfNeeded()`` then registers once per
/// (connection, token) pair. A failed registration is retried on the next call
/// (the app calls it again when it becomes active).
@MainActor
@Observable
public final class PushRegistrar {
    public let device: PushDeviceIdentity
    /// The hex device token, once APNs has issued one.
    public private(set) var token: String?
    /// Whether the active daemon can send APNs pushes; nil until it answered.
    public private(set) var apnsConfigured: Bool?
    public private(set) var isRegistered = false
    public private(set) var errorMessage: String?

    @ObservationIgnored private var source: PushDeviceSource?
    @ObservationIgnored private var serverKey = ""
    @ObservationIgnored private var serverName = ""
    @ObservationIgnored private var registeredKey: String?
    @ObservationIgnored private var inFlightKey: String?

    public init(device: PushDeviceIdentity) {
        self.device = device
    }

    /// Record the token APNs issued.
    public func setDeviceToken(_ data: Data) {
        token = APNsEnvironment.hexToken(data)
        refreshRegisteredState()
    }

    /// APNs refused to issue a token (no entitlement, no network).
    public func noteRegistrationFailure(_ message: String) {
        errorMessage = message
    }

    /// The daemon no longer has this install (removed in settings): the next
    /// ``registerIfNeeded()`` registers it again.
    public func forgetRegistration() {
        registeredKey = nil
        refreshRegisteredState()
    }

    /// Switch to another daemon connection (nil when disconnected). `key`
    /// identifies the connection; `name` is the app's name for it, which the
    /// daemon adds to pushed links so a tap reopens this connection.
    public func setServer(source: PushDeviceSource?, key: String, name: String) {
        self.source = source
        serverKey = source == nil ? "" : key
        serverName = name
        apnsConfigured = nil
        errorMessage = nil
        refreshRegisteredState()
    }

    /// Register the token with the active daemon unless this pair is already
    /// registered or being registered.
    public func registerIfNeeded() async {
        guard let source, let token, let key = currentKey,
              key != registeredKey, key != inFlightKey else { return }
        inFlightKey = key
        defer { if inFlightKey == key { inFlightKey = nil } }
        do {
            let response = try await source.registerPushDevice(
                id: device.id, token: token, environment: device.environment,
                name: device.name, server: serverName)
            guard currentKey == key else { return }
            registeredKey = key
            apnsConfigured = response.apnsConfigured
            errorMessage = nil
        } catch {
            guard currentKey == key, !(error is CancellationError) else { return }
            errorMessage = (error as? YccError)?.displayMessage ?? error.localizedDescription
        }
        refreshRegisteredState()
    }

    private var currentKey: String? {
        guard source != nil, let token else { return nil }
        return serverKey + "\n" + token
    }

    private func refreshRegisteredState() {
        isRegistered = currentKey != nil && currentKey == registeredKey
    }
}

/// The daemon's registered push devices for the settings screen: list and remove.
@MainActor
@Observable
public final class PushDevicesModel {
    public private(set) var devices: [Ycc_V1_PushDevice] = []
    public private(set) var apnsConfigured: Bool?
    public private(set) var hasLoaded = false
    public private(set) var isLoading = false
    public private(set) var errorMessage: String?
    public private(set) var unauthorized = false

    private let source: PushDeviceSource

    public init(source: PushDeviceSource) {
        self.source = source
    }

    public func load() async {
        isLoading = true
        defer { isLoading = false }
        do {
            let response = try await source.listPushDevices()
            devices = response.devices
            apnsConfigured = response.apnsConfigured
            errorMessage = nil
        } catch {
            handle(error)
        }
        hasLoaded = true
    }

    public func remove(id: String) async {
        do {
            _ = try await source.removePushDevice(id: id)
            devices.removeAll { $0.id == id }
            errorMessage = nil
        } catch {
            handle(error)
        }
    }

    private func handle(_ error: Error) {
        switch error {
        case YccError.unauthorized: unauthorized = true
        case let yccError as YccError: errorMessage = yccError.displayMessage
        case is CancellationError: break
        default: errorMessage = error.localizedDescription
        }
    }
}
