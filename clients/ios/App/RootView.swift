import SwiftUI
import YccKit

/// Switches between the connect screen and the authenticated landing view based
/// on whether ``AppModel`` holds an active client.
struct RootView: View {
    @Environment(AppModel.self) private var model
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.horizontalSizeClass) private var sizeClass
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        Group {
            if model.isConnected {
                // A deep link can switch servers without disconnecting;
                // rebuild the landing view so its models use the new client.
                LandingView()
                    .id(model.client.map { ObjectIdentifier($0) })
            } else {
                ConnectView()
                    .onAppear { UsageAnalytics.shared.setScreen("connect") }
            }
        }
        // Keeps hardware-keyboard shortcuts reachable when no text field is
        // focused (see HardwareKeyboard.swift).
        .background(KeyboardAnchor())
        // Usage analytics: send through whichever daemon is active, treat
        // each foreground as a visit, and tag dwell with the display in use.
        .reportsDisplayContext()
        .onChange(of: model.client.map { ObjectIdentifier($0) }, initial: true) { _, _ in
            Analytics.bind(model.client)
        }
        .onChange(of: scenePhase, initial: true) { _, phase in
            Analytics.scenePhaseChanged(
                phase,
                layout: sizeClass == .regular ? "regular" : "compact",
                theme: colorScheme == .dark ? "dark" : "light")
        }
    }
}
