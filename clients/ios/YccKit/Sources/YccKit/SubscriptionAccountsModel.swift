import Foundation
import Observation
import YccProto

/// Provider-neutral subscription account management (`ListSubscriptionAccounts`,
/// `UpdateSubscriptionAccount`, `RemoveSubscriptionAccount`). ``YccClient`` is
/// the production conformer; tests use an in-memory mock.
public protocol SubscriptionAccountsSource: Sendable {
    func listSubscriptionAccounts(provider: String) async throws -> [Ycc_V1_SubscriptionAccount]
    func updateSubscriptionAccount(
        provider: String, id: String, label: String?, disabled: Bool?,
        softLimit: Double?, hardLimit: Double?, priority: Int32?
    ) async throws -> Ycc_V1_SubscriptionAccount
    func removeSubscriptionAccount(provider: String, id: String) async throws
}

/// How an account's routing state reads in the UI.
public enum SubscriptionPoolStatus: Equatable, Sendable {
    case active
    case softLimit
    case hardLimit
    case cooldown
    case authFailed
    case disabled
    case noCredentials
    case other(String)

    /// The colour family a status pill uses.
    public enum Tone: Equatable, Sendable {
        case live
        case warning
        case danger
        case muted
    }

    public init(wire: String) {
        switch wire {
        case "active": self = .active
        case "soft_limit": self = .softLimit
        case "hard_limit": self = .hardLimit
        case "cooldown": self = .cooldown
        case "auth_failed": self = .authFailed
        case "disabled": self = .disabled
        case "no_credentials": self = .noCredentials
        default: self = .other(wire)
        }
    }

    public var label: String {
        switch self {
        case .active: return "active"
        case .softLimit: return "soft cap"
        case .hardLimit: return "hard cap"
        case .cooldown: return "cooldown"
        case .authFailed: return "needs reconnect"
        case .disabled: return "disabled"
        case .noCredentials: return "no login"
        case .other(let wire): return wire.isEmpty ? "unknown" : wire.replacingOccurrences(of: "_", with: " ")
        }
    }

    public var tone: Tone {
        switch self {
        case .active: return .live
        case .softLimit, .cooldown, .noCredentials: return .warning
        case .hardLimit, .authFailed: return .danger
        case .disabled, .other: return .muted
        }
    }

    /// Whether the status is worth a badge on an allowance card: anything but
    /// an account taking sessions normally (or a daemon that reports none).
    public var isNoteworthy: Bool {
        switch self {
        case .active: return false
        case .other(let wire): return !wire.isEmpty
        default: return true
        }
    }
}

/// The 7-day soft/hard bounds: percentages of the provider's 7-day window
/// where 0 means unset.
public enum SubscriptionLimits {
    static let rangeProblem = "Limits are percentages from 0 to 100 (empty or 0 is off)."
    static let orderProblem = "The soft limit can’t be above the hard limit."

    /// Parse a limit field: empty is 0 (off); otherwise a number in 0...100,
    /// optionally followed by one "%". A comma decimal separator (what
    /// `.decimalPad` types in many locales) reads as a point.
    public static func parse(_ text: String) -> Double? {
        var trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.hasSuffix("%") {
            trimmed = String(trimmed.dropLast()).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        if trimmed.isEmpty { return text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? 0 : nil }
        guard let value = Double(trimmed.replacingOccurrences(of: ",", with: ".")),
              isValid(value) else { return nil }
        // "-0" parses to negative zero; store plain 0 (off).
        return value == 0 ? 0 : value
    }

    /// Whether a numeric limit is storable: finite and within 0...100.
    public static func isValid(_ value: Double) -> Bool {
        value.isFinite && value >= 0 && value <= 100
    }

    /// Why a pair of numeric limits cannot be stored, or nil.
    public static func problem(soft: Double, hard: Double) -> String? {
        guard isValid(soft), isValid(hard) else { return rangeProblem }
        if soft > 0 && hard > 0 && soft > hard { return orderProblem }
        return nil
    }

    /// Why a pair of limit fields cannot be saved, or nil.
    public static func problem(soft: String, hard: String) -> String? {
        guard let softValue = parse(soft), let hardValue = parse(hard) else { return rangeProblem }
        return problem(soft: softValue, hard: hardValue)
    }

    /// A field's text for a stored limit; 0 (unset) is empty.
    public static func text(_ value: Double) -> String {
        value > 0 ? formatPercent(value) : ""
    }

    /// "80", "92.5": a percentage without a trailing ".0".
    public static func formatPercent(_ value: Double) -> String {
        String(format: "%g", value)
    }

    /// "Soft 80% · Hard 95%", "Soft 80%", or "No limits".
    public static func summary(soft: Double, hard: Double) -> String {
        var parts: [String] = []
        if soft > 0 { parts.append("Soft \(formatPercent(soft))%") }
        if hard > 0 { parts.append("Hard \(formatPercent(hard))%") }
        return parts.isEmpty ? "No limits" : parts.joined(separator: " · ")
    }
}

/// Account routing priority: signed 32-bit integer where higher values are used
/// first and equal values round-robin (0 is the default).
public enum SubscriptionPriority {
    static let parseProblem = "Priority must be a whole number (empty or 0 is default; higher runs first)."

    /// Parse a priority field: empty is 0 (default); otherwise a 32-bit integer.
    public static func parse(_ text: String) -> Int32? {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty { return 0 }
        return Int32(trimmed)
    }

    /// Why a priority field cannot be saved, or nil.
    public static func problem(_ text: String) -> String? {
        parse(text) == nil ? parseProblem : nil
    }

    /// A field's text for a stored priority; 0 (default) is empty.
    public static func text(_ value: Int32) -> String {
        value != 0 ? "\(value)" : ""
    }
}

extension Ycc_V1_SubscriptionAccount {
    /// The account's label, else its id.
    public var displayName: String {
        let trimmed = label.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? id : trimmed
    }

    public var status: SubscriptionPoolStatus { SubscriptionPoolStatus(wire: poolStatus) }

    /// The concise 7-day bounds summary shown in account lists.
    public var limitsSummary: String { SubscriptionLimits.summary(soft: softLimit, hard: hardLimit) }
}

/// The editable fields of one account, compared against what is stored so a
/// save sends only what changed.
public struct SubscriptionAccountDraft: Equatable, Sendable {
    public var label: String
    public var isEnabled: Bool
    public var priority: String
    public var softLimit: String
    public var hardLimit: String

    public init(
        label: String = "", isEnabled: Bool = true, priority: String = "",
        softLimit: String = "", hardLimit: String = ""
    ) {
        self.label = label
        self.isEnabled = isEnabled
        self.priority = priority
        self.softLimit = softLimit
        self.hardLimit = hardLimit
    }

    public init(_ account: Ycc_V1_SubscriptionAccount) {
        self.init(
            label: account.label, isEnabled: !account.disabled,
            priority: SubscriptionPriority.text(account.priority),
            softLimit: SubscriptionLimits.text(account.softLimit),
            hardLimit: SubscriptionLimits.text(account.hardLimit))
    }

    /// Why the priority field cannot be saved, or nil.
    public var priorityProblem: String? {
        SubscriptionPriority.problem(priority)
    }

    /// Why the limit fields cannot be saved, or nil.
    public var limitsProblem: String? {
        SubscriptionLimits.problem(soft: softLimit, hard: hardLimit)
    }

    /// Why the draft cannot be saved, or nil.
    public var problem: String? {
        priorityProblem ?? limitsProblem
    }

    /// The fields that differ from `account`; nil fields are left unchanged.
    public func changes(from account: Ycc_V1_SubscriptionAccount) -> SubscriptionAccountChange {
        var change = SubscriptionAccountChange()
        let trimmed = label.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed != account.label.trimmingCharacters(in: .whitespacesAndNewlines) { change.label = trimmed }
        if isEnabled == account.disabled { change.disabled = !isEnabled }
        if let pri = SubscriptionPriority.parse(priority), pri != account.priority { change.priority = pri }
        if let soft = SubscriptionLimits.parse(softLimit), soft != account.softLimit { change.softLimit = soft }
        if let hard = SubscriptionLimits.parse(hardLimit), hard != account.hardLimit { change.hardLimit = hard }
        return change
    }

    public func isDirty(comparedTo account: Ycc_V1_SubscriptionAccount) -> Bool {
        !changes(from: account).isEmpty
    }
}

/// A partial account update: nil fields keep their stored values.
public struct SubscriptionAccountChange: Equatable, Sendable {
    public var label: String?
    public var disabled: Bool?
    public var priority: Int32?
    public var softLimit: Double?
    public var hardLimit: Double?

    public init(
        label: String? = nil, disabled: Bool? = nil, priority: Int32? = nil,
        softLimit: Double? = nil, hardLimit: Double? = nil
    ) {
        self.label = label
        self.disabled = disabled
        self.priority = priority
        self.softLimit = softLimit
        self.hardLimit = hardLimit
    }

    public var isEmpty: Bool {
        label == nil && disabled == nil && priority == nil && softLimit == nil && hardLimit == nil
    }
}

/// One provider's subscription accounts for the settings screen: the list with
/// live routing state, and label / enabled / 7-day bound edits and removal.
@MainActor
@Observable
public final class SubscriptionAccountsModel {
    public let provider: String
    public private(set) var accounts: [Ycc_V1_SubscriptionAccount] = []
    /// Whether a list has arrived on this screen (successfully or not).
    public private(set) var hasLoaded = false
    public private(set) var isLoading = false
    public private(set) var isApplying = false
    public private(set) var errorMessage: String?
    public private(set) var unauthorized = false

    private let source: SubscriptionAccountsSource
    /// Only the newest overlapping load may publish.
    private var loadGeneration: UInt64 = 0

    public init(source: SubscriptionAccountsSource, provider: String = "anthropic") {
        self.source = source
        self.provider = provider
    }

    public func account(id: String) -> Ycc_V1_SubscriptionAccount? {
        accounts.first { $0.id == id }
    }

    public func load() async {
        loadGeneration &+= 1
        let generation = loadGeneration
        isLoading = true
        defer { if generation == loadGeneration { isLoading = false } }
        do {
            let loaded = try await source.listSubscriptionAccounts(provider: provider)
            guard generation == loadGeneration else { return }
            accounts = loaded.filter { provider.isEmpty || $0.provider == provider }
            errorMessage = nil
            hasLoaded = true
        } catch {
            guard generation == loadGeneration else { return }
            if !(error is CancellationError) { hasLoaded = true }
            handle(error)
        }
    }

    /// Save an editor draft. Invalid drafts are refused locally; an unchanged
    /// draft succeeds without a round trip.
    public func save(_ draft: SubscriptionAccountDraft, for id: String) async -> Bool {
        if let problem = draft.problem {
            errorMessage = problem
            return false
        }
        guard let current = account(id: id) else {
            errorMessage = "This account is no longer on the daemon."
            return false
        }
        let change = draft.changes(from: current)
        if change.isEmpty { return true }
        return await update(id: id, change)
    }

    /// Apply a partial update and adopt the daemon's resulting account.
    @discardableResult
    public func update(id: String, _ change: SubscriptionAccountChange) async -> Bool {
        guard !isApplying else { return false }
        if change.softLimit != nil || change.hardLimit != nil {
            // A single changed limit is checked against the other's stored value.
            let stored = account(id: id)
            let soft = change.softLimit ?? stored?.softLimit ?? 0
            let hard = change.hardLimit ?? stored?.hardLimit ?? 0
            if let problem = SubscriptionLimits.problem(soft: soft, hard: hard) {
                errorMessage = problem
                return false
            }
        }
        isApplying = true
        defer { isApplying = false }
        do {
            let updated = try await source.updateSubscriptionAccount(
                provider: provider, id: id, label: change.label, disabled: change.disabled,
                softLimit: change.softLimit, hardLimit: change.hardLimit, priority: change.priority)
            // A newer list would otherwise overwrite this result with older state.
            loadGeneration &+= 1
            isLoading = false
            if let index = accounts.firstIndex(where: { $0.id == id }) {
                accounts[index] = updated.id.isEmpty ? accounts[index] : updated
            }
            errorMessage = nil
            return true
        } catch {
            handle(error)
            return false
        }
    }

    public func remove(id: String) async -> Bool {
        guard !isApplying else { return false }
        isApplying = true
        defer { isApplying = false }
        do {
            try await source.removeSubscriptionAccount(provider: provider, id: id)
            loadGeneration &+= 1
            isLoading = false
            accounts.removeAll { $0.id == id }
            errorMessage = nil
            return true
        } catch {
            handle(error)
            return false
        }
    }

    public func clearError() { errorMessage = nil }

    private func handle(_ error: Error) {
        switch error {
        case YccError.unauthorized: unauthorized = true
        case let yccError as YccError: errorMessage = yccError.displayMessage
        case is CancellationError: break
        default: errorMessage = error.localizedDescription
        }
    }
}
