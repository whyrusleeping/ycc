import SwiftUI
import UIKit
import UserNotifications
import YccKit
import YccProto

/// Receives the APNs device token and notification taps. YccApp attaches the
/// ``AppModel`` once it exists; a token or tap that arrives earlier (a
/// cold start from a notification) waits here until then.
@MainActor
final class AppDelegate: NSObject, UIApplicationDelegate, UNUserNotificationCenterDelegate {
    var model: AppModel? {
        didSet { deliverPending() }
    }
    private var pendingToken: Data?
    private var pendingLinks: [URL] = []

    func application(
        _ application: UIApplication,
        didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil
    ) -> Bool {
        // Must be set before launch finishes to receive a cold-start tap.
        UNUserNotificationCenter.current().delegate = self
        return true
    }

    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken deviceToken: Data) {
        pendingToken = deviceToken
        deliverPending()
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        model?.push.noteRegistrationFailure(error.localizedDescription)
    }

    /// Show pushes while the app is open too.
    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, willPresent notification: UNNotification
    ) async -> UNNotificationPresentationOptions {
        [.banner, .list, .sound]
    }

    /// A tap opens the push's `ycc://` link through the deep-link router.
    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse
    ) async {
        guard let link = response.notification.request.content.userInfo["url"] as? String,
              let url = URL(string: link) else { return }
        if response.actionIdentifier == UNNotificationDefaultActionIdentifier {
            Analytics.action("push.open_notification", via: .link)
        }
        await open(url)
    }

    private func open(_ url: URL) {
        pendingLinks.append(url)
        deliverPending()
    }

    private func deliverPending() {
        guard let model else { return }
        if let token = pendingToken {
            pendingToken = nil
            model.push.setDeviceToken(token)
            model.registerPushDevice()
        }
        for url in pendingLinks {
            model.handleDeepLink(url)
        }
        pendingLinks.removeAll()
    }
}

/// Notification permission and APNs registration.
enum PushPermission {
    /// Ask for permission (iOS prompts only the first time) and, when allowed,
    /// register with APNs; the token arrives in ``AppDelegate``.
    @MainActor
    static func requestAndRegister() async {
        let center = UNUserNotificationCenter.current()
        let granted = (try? await center.requestAuthorization(options: [.alert, .sound, .badge])) ?? false
        if granted {
            UIApplication.shared.registerForRemoteNotifications()
        }
    }

    /// Request a token when notifications are allowed: after the user
    /// enabled them in iOS Settings, or to retry a failed APNs registration.
    /// iOS answers with the current token, so repeating this is cheap.
    @MainActor
    static func registerIfAuthorized() async {
        switch await status() {
        case .authorized, .provisional, .ephemeral:
            UIApplication.shared.registerForRemoteNotifications()
        default:
            break
        }
    }

    static func status() async -> UNAuthorizationStatus {
        await UNUserNotificationCenter.current().notificationSettings().authorizationStatus
    }

    /// This install's identity for the daemon's device list.
    @MainActor
    static func deviceIdentity() -> PushDeviceIdentity {
        #if targetEnvironment(simulator)
        let environment = APNsEnvironment.development
        #else
        let profile = Bundle.main.url(forResource: "embedded", withExtension: "mobileprovision")
            .flatMap { try? Data(contentsOf: $0) }
        let environment = APNsEnvironment.from(provisioningProfile: profile)
        #endif
        let id = UIDevice.current.identifierForVendor?.uuidString ?? UUID().uuidString
        return PushDeviceIdentity(id: id, name: UIDevice.current.name, environment: environment)
    }
}

/// Settings → Notifications: this iPhone's push state and the daemon's
/// registered devices, which can be removed.
struct PushDevicesView: View {
    @Environment(AppModel.self) private var app
    @Environment(\.scenePhase) private var scenePhase
    @State private var model: PushDevicesModel
    @State private var status: UNAuthorizationStatus?

    init(client: YccClient) {
        _model = State(initialValue: PushDevicesModel(source: client))
    }

    var body: some View {
        Form {
            Section {
                LabeledContent("Permission", value: permissionLabel)
                LabeledContent("Registration", value: registrationLabel)
                if status == .denied {
                    Button("Open iOS Settings") {
                        if let url = URL(string: UIApplication.openNotificationSettingsURLString) {
                            Analytics.action("push.open_settings")
                            UIApplication.shared.open(url)
                        }
                    }
                } else if status == .notDetermined {
                    Button("Allow notifications") {
                        Analytics.action("push.allow_notifications")
                        Task {
                            await PushPermission.requestAndRegister()
                            status = await PushPermission.status()
                        }
                    }
                }
            } header: {
                Text("This iPhone")
            } footer: {
                if let message = app.push.errorMessage {
                    Text(message).foregroundStyle(Theme.danger)
                } else {
                    Text("Removing this iPhone below lasts until the app next becomes active and registers again. To stop pushes for good, turn off ycc notifications in iOS Settings.")
                }
            }
            Section {
                if model.devices.isEmpty && model.hasLoaded {
                    Text("No devices registered").foregroundStyle(.secondary)
                }
                ForEach(model.devices, id: \.id) { device in
                    deviceRow(device)
                        .swipeActions {
                            Button("Remove", role: .destructive) {
                                Analytics.action("push.remove_device", via: .swipe)
                                Task {
                                    await model.remove(id: device.id)
                                    if device.id == app.push.device.id, !model.devices.contains(where: { $0.id == device.id }) {
                                        app.push.forgetRegistration()
                                    }
                                }
                            }
                        }
                }
            } header: {
                Text("Registered devices")
            } footer: {
                if model.apnsConfigured == false {
                    Text("This daemon has no APNs key configured ([notify.apns] in ycc.toml), so it cannot push to these devices yet.")
                } else if let message = model.errorMessage {
                    Text(message).foregroundStyle(Theme.danger)
                }
            }
        }
        .navigationTitle("Notifications")
        .overlay {
            if model.isLoading && !model.hasLoaded { ProgressView() }
        }
        .task {
            status = await PushPermission.status()
            await model.load()
        }
        .refreshable {
            status = await PushPermission.status()
            await model.load()
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .active {
                Task { status = await PushPermission.status() }
            }
        }
        .onChange(of: app.push.isRegistered) { _, registered in
            if registered { Task { await model.load() } }
        }
        .onChange(of: model.unauthorized) { _, unauthorized in
            if unauthorized { app.handleUnauthorized() }
        }
    }

    private func deviceRow(_ device: Ycc_V1_PushDevice) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            HStack {
                Text(device.name.isEmpty ? device.id : device.name)
                if device.id == app.push.device.id {
                    Text("This iPhone")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            }
            Text(deviceDetail(device))
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }

    private func deviceDetail(_ device: Ycc_V1_PushDevice) -> String {
        var parts: [String] = []
        if device.environment == APNsEnvironment.development { parts.append("development") }
        if !device.server.isEmpty { parts.append("as “\(device.server)”") }
        if let date = ISO8601DateFormatter().date(from: device.registeredAt) {
            parts.append("registered \(date.formatted(.relative(presentation: .named)))")
        }
        return parts.joined(separator: " · ")
    }

    private var permissionLabel: String {
        switch status {
        case .authorized: return "Allowed"
        case .provisional, .ephemeral: return "Quiet"
        case .denied: return "Off"
        case .notDetermined: return "Not asked"
        default: return "…"
        }
    }

    private var registrationLabel: String {
        if app.push.isRegistered {
            return app.push.apnsConfigured == false ? "Registered (daemon has no APNs key)" : "Registered"
        }
        if app.push.token == nil { return "No device token" }
        return "Not registered"
    }
}
