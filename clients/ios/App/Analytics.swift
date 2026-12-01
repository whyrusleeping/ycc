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

    static let views: [String] = [
        "home", "session", "task", "backlog", "workloop", "workstreams", "usage", "memory", "file",
        "settings", "drawer", "connect", "new_session", "quick_capture", "add_project",
        "session_settings", "session_usage", "question", "files", "diff", "anthropic_login",
        "model_editor", "tier_editor", "health", "watches", "watch", "activity",
        "quick_replies", "review_tiers", "history", "select_text",
        "live", "session_coordination", "palette",
    ]

    static let actions: [String] = [
        "composer.send", "composer.attach_image",
        "composer.quick_reply", "composer.quick_reply_undo", "composer.menu_action",
        "settings.quick_replies.save",
        "session.interrupt", "session.resume", "session.retry", "session.rollover", "session.settings",
        "session.activity", "session.stream_retry", "preset.start",
        "session.stop_open", "session.stop.confirm", "session.stop.cancel",
        "session.follow_up", "session.unflag",
        "question.answer",
        "transcript.load_earlier", "transcript.load_detail", "transcript.jump_latest",
        "transcript.expand_activity", "transcript.fold_activity",
        "transcript.expand_row", "transcript.collapse_row",
        "transcript.fork", "transcript.open_fork_parent",
        "message.retry", "message.edit", "message.copy", "message.select_text",
        "sessions.mark_read", "sessions.mark_all_read",
        "sessions.follow_up", "sessions.unflag", "sessions.follow_up_filter", "sessions.open_workstreams",
        "drawer.open", "drawer.select_project", "drawer.rename_project", "drawer.remove_project",
        "drawer.disconnect",
        "scope.select", "scope.toggle_live",
        "backlog.move", "backlog.groom", "backlog.groom_details", "task.status", "task.start_work",
        "task.start_work_options",
        "loop.start", "loop.stop",
        "new_session.workstream",
        "workstreams.preview", "workstreams.merge", "workstreams.retry", "workstreams.discard",
        "workstreams.mergeAll", "workstreams.open_session",
        "watches.pause", "watches.resume", "watches.run_now", "watches.delete",
        "watches.create", "watches.edit",
        "watches.parked", "watches.active_run", "watches.run_session", "watches.decision_session", "watches.older",
        "history.branch", "history.open_commit", "history.open_session", "history.open_task",
        "history.load_more", "history.show_head",
        "refresh", "health.check_now",
        "coordination.post_notice", "coordination.clear_notice", "coordination.open_session",
        "settings.session_coordination",
        "palette.jump",
    ] + [
        "new_session", "quick_capture", "add_project", "task_edit", "start_work",
        "watch_create", "watch_edit",
        "project_choice_backlog", "project_choice_new_session", "project_choice_capture", "loop_start",
    ].flatMap { flow in
        ["open", "submit", "cancel"].map { "\(flow).\($0)" }
    }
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
