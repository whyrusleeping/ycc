import Foundation
import YccProto

// The ⌘K Go-to switcher (docs/design/ios-client.md, "Hardware keyboard"): what
// it lists and how a query ranks it. Mirrors the web client's command palette
// (clients/web/src/features/palette/fuzzy.ts and items.ts).

/// A fuzzy match: its score and the matched character positions (for
/// highlighting), counted in `Character`s of the title.
public struct FuzzyMatch: Equatable, Sendable {
    public var score: Double
    public var indices: [Int]

    public init(score: Double, indices: [Int]) {
        self.score = score
        self.indices = indices
    }
}

/// A query matches text when its characters appear in order, ignoring case.
/// Scores favour matches at word starts, consecutive runs and early
/// positions, so "nses" ranks "New session" above "Unassigned sessions".
/// Space-separated query words must each match, in any order.
public enum FuzzyMatcher {
    private static let scoreMatch = 16.0
    private static let bonusBoundary = 10.0
    private static let bonusCamel = 8.0
    private static let bonusFirstChar = 12.0
    private static let bonusConsecutive = 8.0
    private static let penaltyGapStart = 3.0
    private static let penaltyGap = 1.0
    private static let penaltyLeading = 1.0
    private static let maxLeadingPenalty = 6.0

    /// The query's words (none for a blank query).
    public static func words(_ query: String) -> [String] {
        query.split(whereSeparator: \.isWhitespace).map(String.init)
    }

    /// Match one query word against text; nil when its characters do not all
    /// appear in order.
    public static func match(word: String, in text: String) -> FuzzyMatch? {
        let query = word.map { $0.lowercased() }
        let original = Array(text)
        let lowered = original.map { $0.lowercased() }
        let m = query.count, n = lowered.count
        if m == 0 { return FuzzyMatch(score: 0, indices: []) }
        if m > n { return nil }
        // Quick reject: a subsequence check.
        var cursor = 0
        for character in query {
            while cursor < n && lowered[cursor] != character { cursor += 1 }
            if cursor == n { return nil }
            cursor += 1
        }
        let negative = -Double.infinity
        // score[i][j]: the best score with query[i] matched at text[j];
        // from[i][j]: where query[i-1] matched.
        var score: [[Double]] = []
        var from: [[Int]] = []
        for i in 0..<m {
            var row = [Double](repeating: negative, count: n)
            var back = [Int](repeating: -1, count: n)
            // The best of score[i-1][k] minus the gap's cost over k <= j-2,
            // carried along j.
            var carry = negative
            var carryFrom = -1
            for j in 0..<n {
                if i > 0 && j >= 2 {
                    let opened = score[i - 1][j - 2] - penaltyGapStart
                    let extended = carry - penaltyGap
                    if opened >= extended {
                        carry = opened
                        carryFrom = j - 2
                    } else {
                        carry = extended
                    }
                }
                guard lowered[j] == query[i] else { continue }
                let bonus = scoreMatch + positionBonus(original, j)
                if i == 0 {
                    row[j] = bonus - min(Double(j) * penaltyLeading, maxLeadingPenalty)
                    continue
                }
                var best = negative
                var bestFrom = -1
                if j >= 1 && score[i - 1][j - 1] > negative {
                    best = score[i - 1][j - 1] + bonusConsecutive
                    bestFrom = j - 1
                }
                if carry > best {
                    best = carry
                    bestFrom = carryFrom
                }
                guard best > negative else { continue }
                row[j] = best + bonus
                back[j] = bestFrom
            }
            score.append(row)
            from.append(back)
        }
        var end = -1
        var best = negative
        for j in 0..<n where score[m - 1][j] > best {
            best = score[m - 1][j]
            end = j
        }
        guard end >= 0 else { return nil }
        var indices = [Int](repeating: 0, count: m)
        var j = end
        for i in stride(from: m - 1, through: 0, by: -1) {
            indices[i] = j
            j = from[i][j]
        }
        return FuzzyMatch(score: best, indices: indices)
    }

    /// Match every query word against an item's title (highlighted) or,
    /// failing that, its secondary text (project, ids, keywords) at a
    /// discount; nil when a word matches neither. Shorter titles win ties.
    public static func match(words: [String], title: String, secondary: String = "") -> FuzzyMatch? {
        var total = 0.0
        var indices = Set<Int>()
        for word in words {
            let inTitle = match(word: word, in: title)
            let inSecondary = secondary.isEmpty ? nil : match(word: word, in: secondary)
            if let inTitle, inSecondary.map({ inTitle.score >= $0.score * 0.6 }) ?? true {
                total += inTitle.score
                indices.formUnion(inTitle.indices)
            } else if let inSecondary {
                total += inSecondary.score * 0.6
            } else {
                return nil
            }
        }
        total -= Double(title.count) * 0.05
        return FuzzyMatch(score: total, indices: indices.sorted())
    }

    private static func isSeparator(_ character: Character) -> Bool {
        character.isWhitespace || "-_/.:·,()[]#@".contains(character)
    }

    /// The bonus for matching at position i: word starts, camelCase humps,
    /// and a digit after a letter.
    private static func positionBonus(_ text: [Character], _ i: Int) -> Double {
        if i == 0 { return bonusBoundary + bonusFirstChar }
        let previous = text[i - 1], current = text[i]
        if isSeparator(previous) { return bonusBoundary }
        if previous.isASCII && previous.isLowercase && current.isASCII && current.isUppercase { return bonusCamel }
        if previous.isASCII && previous.isLetter && current.isASCII && current.isNumber { return bonusCamel }
        return 0
    }
}

/// A project screen the switcher opens by name: the home list's toolbar and
/// overflow destinations, and the session screen's.
public enum GoToScreen: String, CaseIterable, Sendable {
    case backlog, workLoop, workstreams, liveSessions, watches, usage, memory, files, history, settings

    public var title: String {
        switch self {
        case .backlog: return "Backlog"
        case .workLoop: return "Work loop"
        case .workstreams: return "Workstreams"
        case .liveSessions: return "Live sessions"
        case .watches: return "Watches"
        case .usage: return "Usage"
        case .memory: return "Memory"
        case .files: return "Files"
        case .history: return "History"
        case .settings: return "Settings"
        }
    }

    /// Other words for it, matched at a discount.
    var keywords: String {
        switch self {
        case .backlog: return "tasks board"
        case .workLoop: return "loop autopilot"
        case .workstreams: return "worktrees branches merge"
        case .liveSessions: return "coordination notices leases"
        case .watches: return "monitors schedules"
        case .usage: return "cost tokens spend"
        case .memory: return "notes learnings"
        case .files: return "browse workspace folder"
        case .history: return "commits git log"
        case .settings: return "preferences configuration"
        }
    }

    /// Shown for one project (all but Settings).
    public var isProjectScreen: Bool { self != .settings }
}

/// Where a switcher entry leads.
public enum GoToTarget: Hashable, Sendable {
    case session(id: String, project: String, live: Bool, title: String)
    /// Scope the session list to a project (nil: Recent, every project).
    case scope(String?)
    /// A screen for a project ("" for an all-projects screen or Settings).
    case screen(GoToScreen, project: String)
    /// A registered keyboard action, run by id.
    case action(String)
}

public enum GoToKind: String, Sendable {
    case session, project, screen, action

    public var label: String {
        switch self {
        case .session: return "Session"
        case .project: return "Project"
        case .screen: return "Go to"
        case .action: return "Action"
        }
    }
}

public enum GoToMarker: Sendable {
    case needsAnswer, unread
}

public struct GoToItem: Hashable, Sendable, Identifiable {
    public var id: String
    public var kind: GoToKind
    public var target: GoToTarget
    /// Shown and matched (highlighted).
    public var title: String
    /// Matched too, at a discount (project, ids, keywords); not shown.
    public var secondary: String
    /// Trailing detail, e.g. "alpha · running · 5m".
    public var detail: String
    public var marker: GoToMarker?
    /// The keyboard shortcut that does the same, e.g. "⌘B".
    public var shortcut: String?
    /// Added to the match score; also orders the empty query's list.
    public var boost: Double

    public init(
        id: String, kind: GoToKind, target: GoToTarget, title: String, secondary: String = "",
        detail: String = "", marker: GoToMarker? = nil, shortcut: String? = nil, boost: Double = 0
    ) {
        self.id = id
        self.kind = kind
        self.target = target
        self.title = title
        self.secondary = secondary
        self.detail = detail
        self.marker = marker
        self.shortcut = shortcut
        self.boost = boost
    }
}

public struct GoToResult: Identifiable, Sendable {
    public var item: GoToItem
    /// Matched title positions (Characters), empty without a query.
    public var indices: [Int]
    public var id: String { item.id }
}

/// A session row as the switcher lists it.
public struct GoToSession: Sendable {
    public var id: String
    public var project: String
    public var live: Bool
    public var title: String
    /// Matched at a discount: project, session id, task ids.
    public var keywords: String
    public var detail: String
    public var marker: GoToMarker?

    public init(
        id: String, project: String, live: Bool, title: String, keywords: String = "",
        detail: String = "", marker: GoToMarker? = nil
    ) {
        self.id = id
        self.project = project
        self.live = live
        self.title = title
        self.keywords = keywords
        self.detail = detail
        self.marker = marker
    }

    /// A loaded session list row: waiting on an answer, else unread, marks it.
    @MainActor
    public init(
        _ session: Ycc_V1_SessionSummary, project: String, displayProject: String, unread: Bool,
        now: Date = Date()
    ) {
        let waiting = session.live && session.waitingInput
        let age = SessionListModel.recencyDate(session).map { SessionListModel.compactAge(of: $0, now: now) }
        self.init(
            id: session.sessionID, project: project, live: session.live,
            title: SessionListModel.displayTitle(for: session),
            keywords: ([displayProject, session.sessionID] + SessionListModel.taskIDs(for: session))
                .filter { !$0.isEmpty }.joined(separator: " "),
            detail: [displayProject, SessionListModel.lifecycleLabel(for: session), age]
                .compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: " · "),
            marker: waiting ? .needsAnswer : unread ? .unread : nil)
    }
}

/// A registered keyboard action as the switcher lists it.
public struct GoToAction: Sendable, Equatable {
    public var id: String
    public var title: String
    public var group: String
    public var keywords: String
    public var shortcut: String?

    public init(id: String, title: String, group: String, keywords: String = "", shortcut: String? = nil) {
        self.id = id
        self.title = title
        self.group = group
        self.keywords = keywords
        self.shortcut = shortcut
    }

    /// The switcher's entry for a registered action.
    public init(_ spec: KeyActionSpec) {
        self.init(
            id: spec.id, title: spec.title, group: spec.group, keywords: spec.keywords,
            shortcut: spec.listLabel ?? spec.chords.first?.label)
    }
}

/// Everything the switcher can list, gathered when it shows.
public struct GoToSources: Sendable {
    /// The loaded home list across projects, most recent first.
    public var sessions: [GoToSession]
    /// The session on screen, listed last.
    public var openSessionID: String?
    /// Registered projects, most recently active first.
    public var projects: [String]
    /// The project the open screen is about, else the list's scope: its
    /// screens are listed by their bare names.
    public var target: String?
    public var actions: [GoToAction]
    /// Shortcuts that open a screen (⌘B for the target's backlog, ⌘, for Settings).
    public var screenShortcuts: [GoToScreen: String]

    public init(
        sessions: [GoToSession] = [], openSessionID: String? = nil, projects: [String] = [],
        target: String? = nil, actions: [GoToAction] = [], screenShortcuts: [GoToScreen: String] = [:]
    ) {
        self.sessions = sessions
        self.openSessionID = openSessionID
        self.projects = projects
        self.target = target
        self.actions = actions
        self.screenShortcuts = screenShortcuts
    }
}

public enum GoToCatalog {
    /// What a query looks through: everything, or (with a leading `>` or `@`)
    /// only actions or sessions.
    public enum Mode: Sendable, Equatable {
        case all, actions, sessions
    }

    /// The empty query's list shows this many sessions: those waiting on the
    /// user first, then the most recent.
    static let defaultSessions = 6

    public static func parse(_ raw: String) -> (mode: Mode, text: String) {
        let trimmed = raw.drop(while: \.isWhitespace)
        if trimmed.hasPrefix(">") {
            return (.actions, trimmed.dropFirst().trimmingCharacters(in: .whitespaces))
        }
        if trimmed.hasPrefix("@") {
            return (.sessions, trimmed.dropFirst().trimmingCharacters(in: .whitespaces))
        }
        return (.all, raw.trimmingCharacters(in: .whitespaces))
    }

    /// Sessions in list order; one waiting on an answer is boosted, an unread
    /// one a little, and the open one sinks.
    static func sessionItems(_ sources: GoToSources) -> [GoToItem] {
        sources.sessions.map { session in
            var boost: Double = session.marker == .needsAnswer ? 3 : session.marker == .unread ? 1 : 0
            if session.id == sources.openSessionID { boost -= 4 }
            return GoToItem(
                id: "session:\(session.id)", kind: .session,
                target: .session(id: session.id, project: session.project, live: session.live, title: session.title),
                title: session.title, secondary: session.keywords, detail: session.detail,
                marker: session.marker, boost: boost)
        }
    }

    /// The target project's screens by bare name (from Recent, the
    /// all-projects Workstreams), then Settings.
    static func screenItems(_ sources: GoToSources) -> [GoToItem] {
        var out: [GoToItem] = []
        if let target = sources.target, !target.isEmpty {
            for screen in GoToScreen.allCases where screen.isProjectScreen {
                out.append(GoToItem(
                    id: "screen:\(screen.rawValue)", kind: .screen, target: .screen(screen, project: target),
                    title: screen.title, secondary: "\(target) \(screen.keywords)", detail: target,
                    shortcut: sources.screenShortcuts[screen], boost: 3))
            }
        } else {
            out.append(GoToItem(
                id: "screen:workstreams", kind: .screen, target: .screen(.workstreams, project: ""),
                title: GoToScreen.workstreams.title, secondary: GoToScreen.workstreams.keywords,
                detail: "All projects", boost: 3))
        }
        out.append(GoToItem(
            id: "screen:settings", kind: .screen, target: .screen(.settings, project: ""),
            title: GoToScreen.settings.title, secondary: GoToScreen.settings.keywords,
            shortcut: sources.screenShortcuts[.settings], boost: 3))
        return out
    }

    /// Recent and every project (choosing one scopes the list), each other
    /// project's screens as "project › Screen", and with a target, the
    /// all-projects Workstreams.
    static func projectItems(_ sources: GoToSources) -> [GoToItem] {
        var out = [GoToItem(
            id: "scope:", kind: .project, target: .scope(nil), title: "Recent",
            secondary: "all projects sessions feed home", detail: "All projects", boost: 2)]
        if let target = sources.target, !target.isEmpty {
            out.append(GoToItem(
                id: "screen:workstreams:all", kind: .screen, target: .screen(.workstreams, project: ""),
                title: "All workstreams", secondary: "every project \(GoToScreen.workstreams.keywords)",
                detail: "All projects"))
        }
        for project in sources.projects {
            out.append(GoToItem(
                id: "scope:\(project)", kind: .project, target: .scope(project), title: project,
                secondary: "project sessions", boost: 2))
            guard project != sources.target else { continue }
            for screen in GoToScreen.allCases where screen.isProjectScreen {
                out.append(GoToItem(
                    id: "screen:\(project):\(screen.rawValue)", kind: .screen,
                    target: .screen(screen, project: project),
                    title: "\(project) › \(screen.title)", secondary: screen.keywords, boost: -1))
            }
        }
        return out
    }

    static func actionItems(_ sources: GoToSources) -> [GoToItem] {
        sources.actions.map { action in
            GoToItem(
                id: "action:\(action.id)", kind: .action, target: .action(action.id), title: action.title,
                secondary: [action.group, action.keywords].filter { !$0.isEmpty }.joined(separator: " "),
                detail: action.group, shortcut: action.shortcut, boost: 4)
        }
    }

    /// The switcher's list for a query: ranked matches, or for an empty
    /// query the sessions waiting on the user and the most recent ones, the
    /// target's screens, then the actions.
    public static func results(_ sources: GoToSources, query: String, limit: Int = 60) -> [GoToResult] {
        let (mode, text) = parse(query)
        let sessions = mode == .actions ? [] : sessionItems(sources)
        let actions = mode == .sessions ? [] : actionItems(sources)
        if text.isEmpty {
            switch mode {
            case .sessions:
                return sessions.prefix(limit).map { GoToResult(item: $0, indices: []) }
            case .actions:
                return actions.prefix(limit).map { GoToResult(item: $0, indices: []) }
            case .all:
                let others = sessions.filter { $0.id != "session:\(sources.openSessionID ?? "")" }
                let flagged = others.filter { $0.marker != nil }
                let recent = others.filter { $0.marker == nil }
                    .prefix(max(0, defaultSessions - flagged.count))
                let list = flagged + recent + screenItems(sources) + actions
                return list.prefix(limit).map { GoToResult(item: $0, indices: []) }
            }
        }
        let pages = mode == .all ? screenItems(sources) + projectItems(sources) : []
        return rank(actions + sessions + pages, query: text, limit: limit)
    }

    /// Rank items by match score plus their boost, keeping the input order
    /// among equals.
    static func rank(_ items: [GoToItem], query: String, limit: Int) -> [GoToResult] {
        let words = FuzzyMatcher.words(query)
        var scored: [(result: GoToResult, order: Int, total: Double)] = []
        for (order, item) in items.enumerated() {
            guard let match = FuzzyMatcher.match(words: words, title: item.title, secondary: item.secondary)
            else { continue }
            scored.append((GoToResult(item: item, indices: match.indices), order, match.score + item.boost))
        }
        scored.sort { $0.total != $1.total ? $0.total > $1.total : $0.order < $1.order }
        return scored.prefix(limit).map(\.result)
    }
}
