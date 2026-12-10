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

/// Changes since the baseline, grouped for display, plus the latest work loop.
public struct ProjectDigestSummary: Equatable, Sendable {
    public enum GroupKind: String, Sendable { case completed, blocked, inReview, owner }

    public struct Group: Equatable, Sendable, Identifiable {
        public let kind: GroupKind
        public let label: String
        public let tasks: [Ycc_V1_ProjectDigestTask]
        public var id: String { kind.rawValue }
    }

    /// Independent counts of changes, not counts of the deduplicated display rows.
    public let headline: String
    public let groups: [Group]
    public let loop: Ycc_V1_ProjectDigestLoop?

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
        let displayedOwnerIDs = Set(newOwner.map(\.id))
        add(.owner, "New for you", newOwner)
        add(.inReview, "In review", d.inReview.filter { !displayedOwnerIDs.contains($0.id) })
        add(.blocked, "Blocked", d.blocked.filter { !displayedOwnerIDs.contains($0.id) })
        add(.completed, "Completed", d.completed)

        var parts: [String] = []
        func count(_ n: Int, _ status: String) {
            if n > 0 { parts.append("\(n) \(n == 1 ? "task" : "tasks") \(status)") }
        }
        count(d.completed.count, "completed")
        count(d.blocked.count, "blocked")
        count(d.inReview.count, "in review")
        if !newOwner.isEmpty { parts.append("\(newOwner.count) new for you") }
        let loop = d.hasLoop ? d.loop : nil
        if parts.isEmpty, let loop {
            parts.append("Work loop \(loop.state.isEmpty ? "running" : loop.state)")
        }
        return ProjectDigestSummary(
            headline: parts.isEmpty ? "Changes" : parts.joined(separator: " · "),
            groups: groups, loop: loop)
    }

    /// Counts for the entire run (not changes since the baseline), without a label.
    public static func runTotals(_ l: Ycc_V1_ProjectDigestLoop) -> String? {
        var counts: [String] = []
        if l.sessionsRun > 0 { counts.append("\(l.sessionsRun) \(l.sessionsRun == 1 ? "session" : "sessions")") }
        if l.completed > 0 { counts.append("\(l.completed) completed") }
        if l.blocked > 0 { counts.append("\(l.blocked) blocked") }
        if l.inReview > 0 { counts.append("\(l.inReview) in review") }
        return counts.isEmpty ? nil : counts.joined(separator: ", ")
    }

    /// A short excerpt from the relevant section, never a guess about what was done.
    public static func recapNote(_ detail: Ycc_V1_TaskDetail) -> String? {
        let body = detail.body.replacingOccurrences(of: "\r\n", with: "\n")
        let blocks = MarkdownBlocks.parse(body)
        let section: String
        switch detail.status {
        case "done": section = "Outcome"
        case "blocked":
            let ids = detail.blockedBy.filter { !$0.isEmpty }
            let dependencies = ids.isEmpty ? nil : "Blocked by " + ids.joined(separator: ", ")
            let reasons = [dependencies, latestBlockedReason(in: blocks)].compactMap { $0 }
            if !reasons.isEmpty { return excerpt(reasons.joined(separator: " · ")) }
            section = "Description"
        case "in_review": section = "Description"
        default:
            guard detail.assignee == "owner" else { return nil }
            section = "Description"
        }

        var inSection = false
        for block in blocks {
            switch block {
            case .heading(let level, let text):
                inSection = level == 2 && text.caseInsensitiveCompare(section) == .orderedSame
            case .markdown(let text) where inSection:
                let paragraph = text.split(whereSeparator: \.isWhitespace).joined(separator: " ")
                // Compacted tasks can carry a separate Commit: footer under Outcome.
                guard !(section == "Outcome" && paragraph.hasPrefix("Commit:")),
                      paragraph.caseInsensitiveCompare(detail.title) != .orderedSame else { return nil }
                return excerpt(paragraph)
            default: continue
            }
        }
        return nil
    }

    /// The orchestrator appends a one-line work-log bullet with this exact marker.
    private static func latestBlockedReason(in blocks: [MarkdownBlock]) -> String? {
        var inLog = false
        var reason: String?
        for block in blocks {
            switch block {
            case .heading(let level, let text):
                inLog = level == 2 && text.caseInsensitiveCompare("Work log") == .orderedSame
            case .markdown(let text) where inLog:
                for line in text.split(whereSeparator: \.isNewline) {
                    // MarkdownBlocks normalizes list markers to bullets.
                    guard line.trimmingCharacters(in: .whitespaces).hasPrefix("• "),
                          let marker = line.range(of: ": BLOCKED — ") else { continue }
                    let value = line[marker.upperBound...].trimmingCharacters(in: .whitespaces)
                    if !value.isEmpty { reason = value }
                }
            default: continue
            }
        }
        return reason
    }

    private static func excerpt(_ text: String) -> String {
        let limit = 200
        guard text.count > limit else { return text }
        let prefix = text.prefix(limit - 1)
        let end = prefix.lastIndex(where: \.isWhitespace) ?? prefix.endIndex
        return String(prefix[..<end]) + "…"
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

    /// Advances the shared seen mark only for the card that actually became visible.
    public func acknowledge(project: String, asOf: String) async {
        guard !Task.isCancelled, self.project == project, let digest, digest.changed,
              !asOf.isEmpty, digest.asOf == asOf, acknowledged != asOf else { return }
        acknowledged = asOf
        do {
            try await source.markProjectDigestSeen(project: project, through: asOf)
        } catch {
            guard self.project == project, self.digest?.asOf == asOf, acknowledged == asOf else { return }
            acknowledged = nil
            if case YccError.unauthorized = error { unauthorized = true }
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
