import SwiftUI
import YccKit

@main
struct YccApp: App {
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    @Environment(\.scenePhase) private var scenePhase
    @State private var model = AppModel()

    var body: some Scene {
        WindowGroup {
            RootView()
                .environment(model)
                // ycc:// deep links: fires for both a warm-start tap
                // and a cold-start launch URL. RootView/LandingView consume the
                // parked link once connected.
                .onOpenURL { url in model.handleDeepLink(url) }
                // Pushes: hand the model to the delegate (tokens and taps
                // that arrived first are delivered then), and ask for
                // permission once a daemon is connected.
                .task { delegate.model = model }
                .task(id: model.isConnected) {
                    if model.isConnected { await PushPermission.requestAndRegister() }
                }
                .onChange(of: scenePhase) { _, phase in
                    guard phase == .active, model.isConnected else { return }
                    model.registerPushDevice()
                    Task { await PushPermission.registerIfAuthorized() }
                }
        }
    }
}
