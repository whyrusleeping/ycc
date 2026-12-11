import Observation
import SwiftUI

/// Owns the home navigation stack's path and gives every screen a single way to
/// navigate: ``open(_:)``.
///
/// The paradigm is *hub-and-spoke*: the root Recent list is the hub, and a
/// cross-link jump (a session opening the backlog, a task opening a session,
/// the drawer opening anything) **replaces** the stack instead of pushing onto
/// it. The app's screens cross-link freely, and any push-based scheme — even
/// one that dedupes revisited screens — leaves the user tapping Back through a
/// pile of stale intermediates, each refreshing as it reappears. With replace
/// semantics a single Back always returns straight to Recent.
///
/// The one carve-out is the genuine drill-in: pushes from a list (Recent →
/// session, backlog → task) append to `path` directly — via `NavigationLink`
/// or, for Recent's rows, a plain append — without going through ``open(_:)``,
/// so Back still returns to the list being browsed. And
/// a *lateral* move to the same kind of screen (task → dependency task) swaps
/// the top in place, keeping that parent underneath.
@MainActor
@Observable
final class HomeRouter {
    var path: [HomeDestination] = []

    /// Jump to a destination: it becomes the top of the stack, with nothing
    /// under it except — for a lateral same-kind move — the current screen's
    /// parent. A single Back from any jumped-to screen lands on the root.
    ///
    /// Parameters are merged with any existing copy of the screen on the stack
    /// (see ``HomeDestination/merging(into:)``): a session reopened live must
    /// carry the flag (its screen then probes the session live), but an empty
    /// incoming title must not clobber a good one the stack already has.
    func open(_ destination: HomeDestination) {
        var merged = destination
        if let index = path.lastIndex(where: { $0.screenID == destination.screenID }) {
            merged = destination.merging(into: path[index])
        }
        if let top = path.last, top.screenKind == merged.screenKind {
            // Lateral move (task → task) or a re-open of the current screen:
            // swap the top so Back still returns to whatever sits beneath.
            // Only write when the value actually changed: another screen
            // rebuilds the view, and a re-open with new parameters (a live
            // flag, a search hit's row) is handed to the screen kept.
            if top != merged {
                path[path.count - 1] = merged
            }
            return
        }
        // Jump: the destination becomes the only screen above the root. When
        // the destination equals a prefix of the current path (e.g. backlog →
        // task, then "open backlog"), value equality makes this a plain pop —
        // the retained screen is revealed, not rebuilt.
        path = [merged]
    }

    /// Show a destination picked in the two-pane layout's sidebar: it becomes
    /// the detail column's only screen, whatever was open there, keeping any
    /// context the screen already had (see ``open(_:)``).
    func select(_ destination: HomeDestination) {
        var merged = destination
        if let existing = path.last(where: { $0.screenID == destination.screenID }) {
            merged = destination.merging(into: existing)
        }
        if path != [merged] {
            path = [merged]
        }
    }

    /// A screen's own project picker: point the top screen, when it is
    /// `from`, at `to`, so the route matches what the screen shows (and a
    /// later sidebar pick of `from` is a real change). Returns false, leaving
    /// the path alone, when the top screen is something else.
    @discardableResult
    func retargetTop(_ from: HomeDestination, to: HomeDestination) -> Bool {
        guard let top = path.last, top == from else { return false }
        if top != to { path[path.count - 1] = to }
        return true
    }

    func popToRoot() {
        path.removeAll()
    }
}

extension HomeDestination {
    /// The stable identity of the *screen* a destination shows, ignoring
    /// display parameters (`title`, `live`) that may differ between two ways of
    /// reaching the same place.
    var screenID: String {
        switch self {
        case .session(let id, _, _, _, _, _): return "session:\(id)"
        case .taskDetail(let project, let taskID, _, _): return "task:\(project):\(taskID)"
        case .backlog(let project): return "backlog:\(project)"
        case .workLoop(let project): return "workLoop:\(project)"
        case .workstreams(let project): return "workstreams:\(project)"
        case .liveSessions(let project): return "live:\(project)"
        case .watches(let project): return "watches:\(project)"
        case .watch(let project, let name): return "watch:\(project):\(name)"
        case .usage(let project): return "usage:\(project)"
        case .memory(let project): return "memory:\(project)"
        case .file(let route):
            return "file:\(route.project):\(route.sessionID):\(route.reference.path)"
        case .history(let project): return "history:\(project)"
        case .commitDiff(let project, let sha): return "diff:\(project):\(sha)"
        case .settings: return "settings"
        case .yourTasks: return "yourTasks"
        }
    }

    /// The kind of screen, ignoring which project/task/session it shows. Two
    /// destinations of the same kind are *lateral* to each other: navigating
    /// between them replaces the screen rather than resetting the stack.
    var screenKind: Substring {
        screenID.prefix(while: { $0 != ":" })
    }

    /// The identity LandingView gives the destination's screen, so a route
    /// replaced in place by another screen rebuilds it: the ``screenID``,
    /// except that Usage switches project in place (a rebuild would reset its
    /// grouping and date filter).
    var viewIdentity: String {
        if case .usage = self { return "usage" }
        return screenID
    }

    /// The project a project-wide screen shows ("" for an all-projects
    /// view), nil for a screen about one item or none.
    var projectScope: String? {
        switch self {
        case .backlog(let project), .workLoop(let project), .workstreams(let project),
             .liveSessions(let project), .watches(let project), .usage(let project),
             .memory(let project), .history(let project):
            return project
        case .session, .taskDetail, .watch, .file, .commitDiff, .settings, .yourTasks:
            return nil
        }
    }

    /// The same project-wide screen for another project, or nil for a screen
    /// about one item (a session, task, watch, file, commit) or none, and for
    /// the all-projects workstreams and usage views.
    func rescoped(to project: String) -> HomeDestination? {
        switch self {
        case .backlog: return .backlog(project: project)
        case .workLoop: return .workLoop(project: project)
        case .workstreams(let current) where !current.isEmpty: return .workstreams(project: project)
        case .liveSessions: return .liveSessions(project: project)
        case .watches: return .watches(project: project)
        case .usage(let current) where !current.isEmpty: return .usage(project: project)
        case .memory: return .memory(project: project)
        case .history: return .history(project: project)
        case .workstreams, .usage, .session, .taskDetail, .watch, .file, .commitDiff, .settings, .yourTasks:
            return nil
        }
    }

    /// The value to keep when this destination lands on `existing` (same
    /// ``screenID``) already on the stack: this destination's parameters, but
    /// never trading useful context for an empty one.
    func merging(into existing: HomeDestination) -> HomeDestination {
        guard case let .session(id, project, live, title, focusRow, tasks) = self,
              case let .session(_, oldProject, _, oldTitle, _, oldTasks) = existing else {
            return self
        }
        return .session(
            id: id,
            project: project.isEmpty ? oldProject : project,
            live: live,
            title: title.isEmpty ? oldTitle : title,
            focusRow: focusRow,
            tasks: tasks.isEmpty ? oldTasks : tasks)
    }
}
