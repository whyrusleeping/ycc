import SwiftUI
import UIKit
import YccKit

/// App-side glue for ``UsageAnalytics`` (docs/design/usage-analytics.md):
/// lifecycle, the catalog of what this client can record, and modifiers for
/// presented surfaces. Names match the web client's where the feature is the
/// same, so the report compares like with like.
enum Analytics {
    static func action(_ name: String, via: UsageAnalytics.Via = .tap, attrs: [String: String] = [:]) {
        UsageAnalytics.shared.action(name, via: via, attrs: attrs)
    }

    /// An action a held key repeats (hardware-keyboard shortcuts): repeats
    /// within ``UsageAnalytics/repeatWindow`` of the last press count once.
    static func repeatableAction(_ name: String, via: UsageAnalytics.Via = .keyboard, attrs: [String: String] = [:]) {
        UsageAnalytics.shared.action(name, via: via, attrs: attrs, coalescingWithin: UsageAnalytics.repeatWindow)
    }

    /// Completes the open flow `name` (see ``View/trackedFlow(_:)``).
    static func submit(_ name: String, attrs: [String: String] = [:]) {
        UsageAnalytics.shared.submitFlow(name, attrs: attrs)
    }

    /// Route analytics through the active connection (or stop sending).
    static func bind(_ client: YccClient?) {
        if let client {
            UsageAnalytics.shared.setSender { request in await client.recordUiEvents(request) }
        } else {
            UsageAnalytics.shared.setSender(nil)
        }
    }

    static func installCatalog() {
        UsageAnalytics.shared.setCatalog(views: views, actions: actions)
    }

    /// Foreground starts a visit; background closes the current view's dwell
    /// and flushes under a background-task assertion so the send can finish.
    @MainActor
    static func scenePhaseChanged(_ phase: ScenePhase, layout: String, theme: String) {
        switch phase {
        case .active:
            UsageAnalytics.shared.enterForeground(attrs: ["layout": layout, "theme": theme, "input": "touch"])
        case .background:
            let task = UIApplication.shared.beginBackgroundTask(withName: "ycc.analytics", expirationHandler: nil)
            Task { @MainActor in
                await UsageAnalytics.shared.enterBackground()
                UIApplication.shared.endBackgroundTask(task)
            }
        default:
            break
        }
    }

    /// What this client can record: kept in YccKit so a test can check it
    /// against every name the app records.
    static var views: [String] { UsageAnalyticsCatalog.views }
    static var actions: [String] { UsageAnalyticsCatalog.actions }
}

extension HomeDestination {
    /// The shared view name for this destination (no ids).
    var analyticsView: String {
        let kind = String(screenKind)
        return kind == "workLoop" ? "workloop" : kind
    }
}

/// Tags every `view` event with the display the app is on, so the report can
/// say which iPhone Duo interfaces get used: `display` is `outer` while the
/// hinge is closed, `inner` while it is open, and `main` on a device without
/// a hinge; `orientation` follows the window's aspect. Nothing is reported
/// until the hinge has been read, so a Duo's first screen is not split into a
/// moment on `main` and the rest on `inner`; and a change is reported only
/// once it has held for a second, since closing the hinge reports the outer
/// display before the window takes its portrait size.
private struct DisplayContextReporter: ViewModifier {
    @State private var display: String?
    @State private var landscape = false

    func body(content: Content) -> some View {
        content
            .onGeometryChange(for: Bool.self) { $0.size.width > $0.size.height } action: { landscape = $0 }
            .modifier(HingeDisplayReader(display: $display))
            .task(id: DisplayContext(display: display, landscape: landscape)) {
                guard let display else { return }
                try? await Task.sleep(for: .seconds(1))
                guard !Task.isCancelled else { return }
                UsageAnalytics.shared.setDisplayContext([
                    "display": display, "orientation": landscape ? "landscape" : "portrait",
                ])
            }
    }

    private struct DisplayContext: Equatable {
        var display: String?
        var landscape: Bool
    }
}

/// Reads which display is in use from the hinge, available from iOS 27.1;
/// earlier systems have no hinged device, so they are always `main`.
private struct HingeDisplayReader: ViewModifier {
    @Binding var display: String?

    func body(content: Content) -> some View {
        if #available(iOS 27.1, *) {
            content.onHingeChange { _, context in
                // Called continuously while the hinge moves; only a change
                // of display matters.
                let next: String
                if let hinge = context.hinge {
                    next = hinge.status == .closed ? "outer" : "inner"
                } else {
                    next = "main"
                }
                if next != display { display = next }
            }
        } else {
            content.onAppear { display = "main" }
        }
    }
}

private struct TrackedSurface: ViewModifier {
    let name: String
    let flow: Bool

    func body(content: Content) -> some View {
        content
            .onAppear {
                if flow { UsageAnalytics.shared.beginFlow(name) } else { UsageAnalytics.shared.present(name) }
            }
            .onDisappear {
                if flow { UsageAnalytics.shared.endFlow(name) } else { UsageAnalytics.shared.dismiss(name) }
            }
    }
}

extension View {
    /// Report the display the app is on and its orientation to analytics
    /// (see ``DisplayContextReporter``). Apply once, at the root.
    func reportsDisplayContext() -> some View {
        modifier(DisplayContextReporter())
    }

    /// Count a sheet or pushed surface as view `name` while it is on screen.
    func trackedView(_ name: String) -> some View {
        modifier(TrackedSurface(name: name, flow: false))
    }

    /// A form-like surface: a view that also records `<name>.open`, and
    /// `<name>.cancel` when it closes without ``Analytics/submit(_:)``.
    func trackedFlow(_ name: String) -> some View {
        modifier(TrackedSurface(name: name, flow: true))
    }
}
