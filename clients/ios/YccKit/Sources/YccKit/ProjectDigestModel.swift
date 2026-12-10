import Foundation
import Observation
import YccProto

/// The narrow data source for a project's "Since you last looked" digest
/// (`GetProjectDigest`, `MarkProjectDigestSeen`).
public protocol ProjectDigestSource: Sendable {
    /// An empty `since` uses the project's seen mark.
    func projectDigest(project: String, since: String) async throws -> Ycc_V1_GetProjectDigestResponse
    func markProjectDigestSeen(project: String, through: String) async throws
}

extension YccClient: ProjectDigestSource {
    public func projectDigest(project: String, since: String) async throws -> Ycc_V1_GetProjectDigestResponse {
        var request = Ycc_V1_GetProjectDigestRequest()
        request.project = project
        request.since = since
        let response = await generated.getProjectDigest(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.map(error)
        }
    }

    public func markProjectDigestSeen(project: String, through: String) async throws {
        var request = Ycc_V1_MarkProjectDigestSeenRequest()
        request.project = project
        request.seenThrough = through
        let response = await generated.markProjectDigestSeen(request: request)
        if case .failure(let error) = response.result { throw Self.map(error) }
    }
}

/// What a digest card shows: a headline, task groups, and the work loop's line.
/// A port of the web client's `digestSummary`.
public struct ProjectDigestSummary: Equatable, Sendable {
    public enum GroupKind: String, Sendable { case completed, blocked, inReview, owner }

    public struct Group: Equatable, Sendable, Identifiable {
        public let kind: GroupKind
        public let label: String
        public let tasks: [Ycc_V1_ProjectDigestTask]
        public var id: String { kind.rawValue }
    }

    /// "3 completed · 1 blocked · 1 new for you".
    public let headline: String
    public let groups: [Group]
    /// The loop's line, or nil when the digest carries no loop.
    public let loop: String?

    /// How many tasks a group lists before "+N more".
    public static let groupLimit = 4

    /// The card's content, or nil when nothing changed after the digest's
    /// baseline (the card is hidden). Of the open owner tasks it lists only
    /// those opened after the baseline; the "waiting on you" banner counts
    /// them all.
    public static func make(_ d: Ycc_V1_GetProjectDigestResponse?) -> ProjectDigestSummary? {
        guard let d, d.changed else { return nil }
        let since = parse(d.since)
        let newOwner = d.ownerTasks.filter { task in
            guard let since, let changed = parse(task.changedAt) else { return false }
            return changed > since
        }
        var groups: [Group] = []
        func add(_ kind: GroupKind, _ label: String, _ tasks: [Ycc_V1_ProjectDigestTask]) {
            if !tasks.isEmpty { groups.append(Group(kind: kind, label: label, tasks: tasks)) }
        }
        add(.completed, "Completed", d.completed)
        add(.blocked, "Blocked", d.blocked)
        add(.inReview, "In review", d.inReview)
        add(.owner, "New for you", newOwner)
        var parts: [String] = []
        if !d.completed.isEmpty { parts.append("\(d.completed.count) completed") }
        if !d.blocked.isEmpty { parts.append("\(d.blocked.count) blocked") }
        if !d.inReview.isEmpty { parts.append("\(d.inReview.count) in review") }
        if !newOwner.isEmpty { parts.append("\(newOwner.count) new for you") }
        let loop = d.hasLoop ? loopLine(d.loop) : nil
        if parts.isEmpty, let loop { parts.append(loop) }
        return ProjectDigestSummary(
            headline: parts.isEmpty ? "Changes" : parts.joined(separator: " · "),
            groups: groups, loop: loop)
    }

    /// "Work loop finished: <outcome> · 3 sessions, 2 completed".
    public static func loopLine(_ l: Ycc_V1_ProjectDigestLoop) -> String {
        var counts: [String] = []
        if l.sessionsRun > 0 { counts.append("\(l.sessionsRun) \(l.sessionsRun == 1 ? "session" : "sessions")") }
        if l.completed > 0 { counts.append("\(l.completed) completed") }
        if l.blocked > 0 { counts.append("\(l.blocked) blocked") }
        if l.inReview > 0 { counts.append("\(l.inReview) in review") }
        let tail = counts.isEmpty ? "" : " · " + counts.joined(separator: ", ")
        if l.state == "finished" {
            return "Work loop finished" + (l.outcome.isEmpty ? "" : ": \(l.outcome)") + tail
        }
        return "Work loop \(l.state.isEmpty ? "running" : l.state)" + tail
    }

    /// Parses a daemon RFC 3339 stamp (with or without fractional seconds).
    public static func date(_ s: String) -> Date? { parse(s) }

    static func parse(_ s: String) -> Date? {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let d = f.date(from: s) { return d }
        f.formatOptions = [.withInternetDateTime]
        return f.date(from: s)
    }
}

/// A project home's "Since you last looked" card. `load` fetches the digest
/// without acknowledging it: a card already held for the project is refreshed
/// from its own baseline, so news is never dropped before it is seen. The view
/// calls `acknowledge` once the card is actually on screen, which advances the
/// daemon's shared seen mark to the digest's `as_of`, so the next visit (here
/// or on the web) starts after it. The card stays until `dismiss` or `clear`.
/// Errors (an older daemon without the RPC, a dropped connection) keep what
/// is shown.
@MainActor
@Observable
public final class ProjectDigestModel {
    public private(set) var project: String?
    public private(set) var digest: Ycc_V1_GetProjectDigestResponse?
    public private(set) var unauthorized = false

    private let source: ProjectDigestSource
    private var generation = 0
    private var acknowledged: String?

    public init(source: ProjectDigestSource) {
        self.source = source
    }

    /// The card's content; nil hides it.
    public var summary: ProjectDigestSummary? { ProjectDigestSummary.make(digest) }

    public func load(project: String) async {
        if project != self.project { clear() }
        generation += 1
        let mine = generation
        self.project = project
        let since = summary != nil ? digest?.since ?? "" : ""
        do {
            let d = try await source.projectDigest(project: project, since: since)
            guard mine == generation else { return }
            digest = d
        } catch YccError.unauthorized {
            unauthorized = true
        } catch {
            // A convenience card: keep what is shown.
        }
    }

    /// Advances the shared seen mark to the shown digest's `as_of`.
    public func acknowledge() async {
        guard let project, let digest, digest.changed, acknowledged != digest.asOf else { return }
        acknowledged = digest.asOf
        do {
            try await source.markProjectDigestSeen(project: project, through: digest.asOf)
        } catch YccError.unauthorized {
            unauthorized = true
        } catch {
            acknowledged = nil
        }
    }

    /// Leaves the project: the card goes and a late reply is ignored.
    public func clear() {
        generation += 1
        project = nil
        digest = nil
        acknowledged = nil
    }

    /// Hides the card; a refresh already under way cannot bring it back.
    public func dismiss() {
        generation += 1
        digest = nil
    }
}
