import Foundation
import Observation
import YccProto

/// The narrow data source for "Your tasks": open owner tasks across every
/// project (`ListOwnerTasks`) and completing one with a note
/// (`CompleteOwnerTask`).
public protocol OwnerTasksSource: Sendable {
    func listOwnerTasks() async throws -> Ycc_V1_ListOwnerTasksResponse
    func completeOwnerTask(project: String, id: String, note: String) async throws -> Ycc_V1_TaskDetail
}

extension YccClient: OwnerTasksSource {
    public func listOwnerTasks() async throws -> Ycc_V1_ListOwnerTasksResponse {
        let response = await generated.listOwnerTasks(request: Ycc_V1_ListOwnerTasksRequest())
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    public func completeOwnerTask(project: String, id: String, note: String) async throws -> Ycc_V1_TaskDetail {
        var request = Ycc_V1_CompleteOwnerTaskRequest()
        request.project = project
        request.id = id
        request.note = note
        let response = await generated.completeOwnerTask(request: request)
        switch response.result {
        case .success(let message): return message.task
        case .failure(let error): throw Self.map(error)
        }
    }
}

/// The user's open owner tasks (assignee: owner) across every project — the
/// actions only the user can take that agent work waits on — most-blocking
/// first. The home screen shows their count as "waiting on you". A failed
/// passive load (an older daemon without the RPC, a dropped connection) keeps
/// the last snapshot.
@MainActor
@Observable
public final class OwnerTasksModel {
    public private(set) var tasks: [Ycc_V1_OwnerTask] = []
    /// Projects whose backlog the daemon could not read.
    public private(set) var projectErrors: [String] = []
    /// Why the latest load failed; cleared by the next success.
    public private(set) var loadError: String?
    public private(set) var unauthorized = false

    private let source: OwnerTasksSource

    public init(source: OwnerTasksSource) {
        self.source = source
    }

    public func refresh() async {
        do {
            let response = try await source.listOwnerTasks()
            if response.tasks != tasks { tasks = response.tasks }
            projectErrors = response.errors
            loadError = nil
        } catch YccError.unauthorized {
            unauthorized = true
        } catch let error as YccError {
            loadError = error.displayMessage
        } catch {
            loadError = error.localizedDescription
        }
    }

    /// Marks `task` done with the user's note, then drops it from the list
    /// and reloads (its dependents may now be unblocked). Returns a message
    /// when it fails.
    public func complete(_ task: Ycc_V1_OwnerTask, note: String) async -> String? {
        switch await Self.complete(source: source, project: task.project, id: task.id, note: note) {
        case .done:
            tasks.removeAll { $0.project == task.project && $0.id == task.id }
            await refresh()
            return nil
        case .unauthorized:
            unauthorized = true
            return YccError.unauthorized.displayMessage
        case .failed(let message):
            return message
        }
    }

    public enum Completion: Equatable, Sendable {
        case done
        case unauthorized
        case failed(String)
    }

    /// Completes one owner task through `source`. A blank note is refused
    /// before any request.
    public static func complete(source: OwnerTasksSource, project: String, id: String, note: String) async -> Completion {
        let trimmed = note.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return .failed("Add a short note on what you did.") }
        do {
            _ = try await source.completeOwnerTask(project: project, id: id, note: trimmed)
            return .done
        } catch YccError.unauthorized {
            return .unauthorized
        } catch let error as YccError {
            return .failed(error.displayMessage)
        } catch {
            return .failed(error.localizedDescription)
        }
    }

    /// "3 tasks waiting on you"; nil when there are none.
    public static func bannerLine(count: Int) -> String? {
        guard count > 0 else { return nil }
        return "\(count) \(count == 1 ? "task" : "tasks") waiting on you"
    }

    /// "Unblocks 2 tasks"; nil when no open task waits on it.
    public static func unblocksLine(_ task: Ycc_V1_OwnerTask) -> String? {
        let n = task.unblocks.count
        guard n > 0 else { return nil }
        return "Unblocks \(n) \(n == 1 ? "task" : "tasks")"
    }

    /// Opening prompt for a `chat` session working through an owner task with
    /// an agent. Empty `draft` asks the agent to brief the user on turn 1; a
    /// non-empty `draft` carries the user's partial note into the chat.
    public static func chatPrompt(
        taskID: String,
        title: String,
        unblocks: [String] = [],
        draft: String = ""
    ) -> String {
        let cleanTitle = title.trimmingCharacters(in: .whitespacesAndNewlines)
        let titlePart = cleanTitle.isEmpty ? "" : ": \(cleanTitle)"
        let deps = unblocks
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
        let unblocksPart = deps.isEmpty ? "" : " (Unblocks: \(deps.joined(separator: ", ")).)"
        let note = draft.trimmingCharacters(in: .whitespacesAndNewlines)
        if !note.isEmpty {
            return """
            Owner task \(taskID)\(titlePart).\(unblocksPart)

            Read task \(taskID) and any tasks waiting on it, then respond to my note below. Once we settle it, record the outcome on \(taskID) (status "done" with outcome) or update the waiting tasks as we agree.

            My note:
            \(note)
            """
        }
        return """
        Let's work through owner task \(taskID)\(titlePart).\(unblocksPart)

        Read task \(taskID) and any tasks waiting on it, then briefly summarize what's needed from me and any options or open questions. Once we settle it, record the outcome on \(taskID) (status "done" with outcome) or update the waiting tasks as we agree.
        """
    }
}
