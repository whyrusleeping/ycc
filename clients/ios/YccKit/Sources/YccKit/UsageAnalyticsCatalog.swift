import Foundation

/// Everything the iOS client can record (docs/design/usage-analytics.md),
/// sent as the catalog so the report can list what was never used. Names
/// match the web client's where the feature is the same, so the report
/// compares like with like.
///
/// Kept in YccKit (not the app target) so `UsageAnalyticsCatalogTests` can
/// check it against every name the app's sources record: an uncatalogued
/// action is reported as used but never as "available", which skews the
/// never-used list.
public enum UsageAnalyticsCatalog {
    /// Form-like surfaces recorded through `trackedFlow` / `beginFlow`: each
    /// is a view and records `<flow>.open`, `.submit` and `.cancel`.
    public static let flows: [String] = [
        "new_session", "quick_capture", "add_project", "task_edit", "start_work",
        "watch_create", "watch_edit",
        "project_choice_backlog", "project_choice_new_session", "project_choice_capture", "loop_start",
    ]

    /// The shared view name of a pushed home screen, from its route kind.
    public static func viewName(screenKind: String) -> String {
        switch screenKind {
        case "workLoop": return "workloop"
        case "yourTasks": return "your_tasks"
        default: return screenKind
        }
    }

    public static let views: [String] = [
        "home", "needs_you", "session", "task", "backlog", "workloop", "workstreams", "usage", "memory", "file",
        "settings", "drawer", "connect",
        "session_settings", "session_usage", "question", "files", "diff", "anthropic_login",
        "model_editor", "tier_editor", "health", "host_performance", "watches", "watch", "activity",
        "quick_replies", "review_tiers", "history", "select_text",
        "live", "session_coordination", "palette",
        "keyboard_shortcuts", "subscription_account_editor", "your_tasks", "send_file", "push_devices",
    ] + flows

    public static let actions: [String] = [
        "composer.send", "composer.attach_image",
        "composer.quick_reply", "composer.quick_reply_undo", "composer.menu_action",
        "settings.quick_replies.save", "settings.subscription.save",
        "session.interrupt", "session.resume", "session.retry", "session.rollover", "session.settings",
        "session.activity", "session.stream_retry", "preset.start",
        "session.stop_open", "session.stop.confirm", "session.stop.cancel",
        "session.follow_up", "session.unflag",
        "session.header_opening_prompt", "session.header_task",
        "question.answer", "question.open_from_row", "question.collapse", "question.expand",
        "transcript.load_earlier", "transcript.load_detail", "transcript.jump_latest",
        "transcript.expand_activity", "transcript.fold_activity",
        "transcript.expand_row", "transcript.collapse_row",
        "transcript.fork", "transcript.open_fork_parent",
        "message.retry", "message.edit", "message.copy", "message.select_text",
        "sessions.mark_read", "sessions.mark_all_read",
        "sessions.follow_up", "sessions.unflag", "sessions.follow_up_filter", "sessions.open_workstreams",
        "sessions.open_search_hit",
        "drawer.open", "drawer.select_project", "drawer.rename_project", "drawer.remove_project",
        "drawer.disconnect",
        "sidebar.hide", "sidebar.show", "sidebar.workspaces",
        "scope.select", "scope.toggle_live", "scope.pin", "scope.unpin", "scope.needs_you",
        "needs_you.open", "needs_you.answer", "needs_you.done", "needs_you.undo_done",
        "usage.allowance_meter",
        "backlog.move", "backlog.groom", "backlog.groom_details", "backlog.watch_groom",
        "backlog.project_menu",
        "task.status", "task.start_work", "task.start_work_options", "task.delete", "task.owner_done", "task.owner_chat",
        "home.your_tasks", "your_tasks.open_task", "your_tasks.reply", "your_tasks.chat",
        "project.digest_recap", "project.digest_dismiss", "project.digest_task", "project.digest_loop",
        "loop.start", "loop.stop", "loop.resize",
        "new_session.workstream", "new_session.project_menu",
        "workstreams.preview", "workstreams.merge", "workstreams.retry", "workstreams.discard",
        "workstreams.mergeAll", "workstreams.open_session",
        "watches.pause", "watches.resume", "watches.run_now", "watches.delete",
        "watches.create", "watches.edit",
        "watches.parked", "watches.active_run", "watches.run_session", "watches.decision_session", "watches.older",
        "history.branch", "history.open_commit", "history.open_session", "history.open_task",
        "history.load_more", "history.show_head",
        "file.publish", "file.unpublish", "files.show_hidden",
        "send_file.open", "send_file.cancel", "send_file.retry", "send_file.submit", "send_file.copy_path",
        "push.open_notification", "push.allow_notifications", "push.open_settings", "push.remove_device",
        "refresh", "health.check_now",
        "coordination.post_notice", "coordination.clear_notice", "coordination.open_session",
        "settings.session_coordination",
        "palette.jump",
        "keyboard.shortcut",
    ] + flows.flatMap { flow in
        ["open", "submit", "cancel"].map { "\(flow).\($0)" }
    }
}
