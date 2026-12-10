import Foundation
import XCTest
import YccProto
@testable import YccKit

private struct RegisterCall: Equatable {
    var id: String
    var token: String
    var environment: String
    var name: String
    var server: String
}

@MainActor
private final class MockPushDeviceSource: PushDeviceSource {
    var registerError: Error?
    var apnsConfigured = true
    var registrations: [RegisterCall] = []
    var devices: [Ycc_V1_PushDevice] = []
    var removed: [String] = []

    func registerPushDevice(
        id: String, token: String, environment: String, name: String, server: String
    ) async throws -> Ycc_V1_RegisterPushDeviceResponse {
        registrations.append(RegisterCall(id: id, token: token, environment: environment, name: name, server: server))
        if let registerError { throw registerError }
        var response = Ycc_V1_RegisterPushDeviceResponse()
        response.device.id = id
        response.apnsConfigured = apnsConfigured
        return response
    }

    func listPushDevices() async throws -> Ycc_V1_ListPushDevicesResponse {
        var response = Ycc_V1_ListPushDevicesResponse()
        response.devices = devices
        response.apnsConfigured = apnsConfigured
        return response
    }

    func removePushDevice(id: String) async throws -> Bool {
        removed.append(id)
        return true
    }
}

@MainActor
final class PushRegistrationTests: XCTestCase {
    private let identity = PushDeviceIdentity(id: "install-1", name: "iPhone", environment: "development")

    func testHexToken() {
        XCTAssertEqual(APNsEnvironment.hexToken(Data([0x00, 0x0f, 0xab, 0xff])), "000fabff")
    }

    func testEnvironmentFromProvisioningProfile() throws {
        func profile(_ environment: String?) throws -> Data {
            var entitlements: [String: Any] = ["application-identifier": "T.dev.ycc.Ycc"]
            if let environment { entitlements["aps-environment"] = environment }
            let plist = try PropertyListSerialization.data(
                fromPropertyList: ["Name": "ycc", "Entitlements": entitlements], format: .xml, options: 0)
            // A CMS envelope surrounds the plist in a real profile.
            return Data([0x30, 0x80, 0x06, 0x09]) + plist + Data([0x00, 0x00, 0xa0])
        }
        XCTAssertEqual(APNsEnvironment.from(provisioningProfile: try profile("development")), "development")
        XCTAssertEqual(APNsEnvironment.from(provisioningProfile: try profile("production")), "production")
        XCTAssertEqual(APNsEnvironment.from(provisioningProfile: try profile(nil)), "production")
        XCTAssertEqual(APNsEnvironment.from(provisioningProfile: nil), "production")
        XCTAssertEqual(APNsEnvironment.from(provisioningProfile: Data("garbage".utf8)), "production")
    }

    func testRegistersOnceTokenAndServerAreKnown() async {
        let source = MockPushDeviceSource()
        let registrar = PushRegistrar(device: identity)

        await registrar.registerIfNeeded()
        registrar.setServer(source: source, key: "profile-a", name: "home")
        await registrar.registerIfNeeded()
        XCTAssertTrue(source.registrations.isEmpty, "no token yet")

        registrar.setDeviceToken(Data([0xde, 0xad, 0xbe, 0xef]))
        await registrar.registerIfNeeded()
        XCTAssertEqual(source.registrations, [
            RegisterCall(id: "install-1", token: "deadbeef", environment: "development", name: "iPhone", server: "home"),
        ])
        XCTAssertTrue(registrar.isRegistered)
        XCTAssertEqual(registrar.apnsConfigured, true)

        // Same pair: no repeat registration.
        await registrar.registerIfNeeded()
        XCTAssertEqual(source.registrations.count, 1)

        // Removed from the daemon in settings: registers again when asked.
        registrar.forgetRegistration()
        XCTAssertFalse(registrar.isRegistered)
        await registrar.registerIfNeeded()
        XCTAssertEqual(source.registrations.count, 2)
    }

    func testReregistersOnNewTokenOrServer() async {
        let first = MockPushDeviceSource()
        let second = MockPushDeviceSource()
        second.apnsConfigured = false
        let registrar = PushRegistrar(device: identity)
        registrar.setDeviceToken(Data([0x01]))
        registrar.setServer(source: first, key: "a", name: "home")
        await registrar.registerIfNeeded()

        registrar.setDeviceToken(Data([0x02]))
        XCTAssertFalse(registrar.isRegistered)
        await registrar.registerIfNeeded()
        XCTAssertEqual(first.registrations.map(\.token), ["01", "02"])

        registrar.setServer(source: second, key: "b", name: "work")
        XCTAssertFalse(registrar.isRegistered)
        await registrar.registerIfNeeded()
        XCTAssertEqual(second.registrations.map(\.server), ["work"])
        XCTAssertEqual(registrar.apnsConfigured, false)

        registrar.setServer(source: nil, key: "", name: "")
        XCTAssertFalse(registrar.isRegistered)
        await registrar.registerIfNeeded()
        XCTAssertEqual(first.registrations.count + second.registrations.count, 3)
    }

    func testFailedRegistrationRetries() async {
        let source = MockPushDeviceSource()
        source.registerError = YccError.rpc(message: "daemon down")
        let registrar = PushRegistrar(device: identity)
        registrar.setDeviceToken(Data([0x0a]))
        registrar.setServer(source: source, key: "a", name: "home")
        await registrar.registerIfNeeded()
        XCTAssertFalse(registrar.isRegistered)
        XCTAssertNotNil(registrar.errorMessage)

        source.registerError = nil
        await registrar.registerIfNeeded()
        XCTAssertTrue(registrar.isRegistered)
        XCTAssertNil(registrar.errorMessage)
        XCTAssertEqual(source.registrations.count, 2)
    }

    func testDevicesModelListsAndRemoves() async {
        let source = MockPushDeviceSource()
        var phone = Ycc_V1_PushDevice()
        phone.id = "install-1"
        var old = Ycc_V1_PushDevice()
        old.id = "old"
        source.devices = [phone, old]
        source.apnsConfigured = false
        let model = PushDevicesModel(source: source)
        await model.load()
        XCTAssertEqual(model.devices.map(\.id), ["install-1", "old"])
        XCTAssertEqual(model.apnsConfigured, false)

        await model.remove(id: "old")
        XCTAssertEqual(source.removed, ["old"])
        XCTAssertEqual(model.devices.map(\.id), ["install-1"])
    }
}
