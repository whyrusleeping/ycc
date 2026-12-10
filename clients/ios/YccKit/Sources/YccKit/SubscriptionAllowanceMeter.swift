import Foundation
import Observation
import YccProto

/// What the glanceable allowance meter (drawer header, home warning pill)
/// needs from the daemon: the provider-side subscription allowance.
public protocol SubscriptionUsageSource: Sendable {
    func getSubscriptionUsage(refresh: Bool) async throws -> [Ycc_V1_SubscriptionUsageAccount]
}

extension YccClient: SubscriptionUsageSource {}

/// The subscription allowance at a glance: the fullest window across every
/// account that takes sessions, and any account that needs a login. Nil (see
/// ``init(accounts:)``) when the daemon has no subscription accounts, so the
/// meter is simply left out.
public struct SubscriptionAllowanceSummary: Equatable, Sendable {
    public enum Level: Int, Comparable, Sendable {
        case normal, warning, critical

        public static func < (lhs: Level, rhs: Level) -> Bool { lhs.rawValue < rhs.rawValue }
    }

    /// A window at or above this share is worth a warning on home.
    public static let warnPercent: Double = 80
    public static let criticalPercent: Double = 95

    /// The highest used percentage of any window (0...100), nil when no
    /// account reported a window.
    public var peakPercent: Double?
    /// The fullest window's label ("7-day window") and account title.
    public var peakWindow: String
    public var peakAccount: String
    /// Accounts that need a (re)login before they can take sessions.
    public var needsLogin: [String]
    public var level: Level
    public var accountCount: Int

    /// Nil when there is nothing to show (no accounts, or only disabled ones).
    public init?(accounts: [Ycc_V1_SubscriptionUsageAccount]) {
        // A disabled account takes no sessions: its allowance is not the
        // user's concern right now.
        let considered = accounts.filter { $0.status != .disabled }
        guard !considered.isEmpty else { return nil }
        accountCount = considered.count
        var peak: (percent: Double, window: String, account: String)?
        var level = Level.normal
        var login: [String] = []
        for account in considered {
            switch account.status {
            case .authFailed, .noCredentials:
                login.append(account.accountTitle)
                level = max(level, .warning)
            case .hardLimit:
                level = max(level, .critical)
            case .softLimit, .cooldown:
                level = max(level, .warning)
            default:
                break
            }
            for window in account.windows {
                let used = min(max(window.usedPercent.isFinite ? window.usedPercent : 0, 0), 100)
                if used > (peak?.percent ?? -1) {
                    peak = (used, window.label, account.accountTitle)
                }
            }
        }
        if let percent = peak?.percent {
            if percent >= Self.criticalPercent {
                level = max(level, .critical)
            } else if percent >= Self.warnPercent {
                level = max(level, .warning)
            }
        }
        peakPercent = peak?.percent
        peakWindow = peak?.window ?? ""
        peakAccount = peak?.account ?? ""
        needsLogin = login
        self.level = level
    }

    /// Worth a pill on home: a window at ≥80%, a capped or cooling account,
    /// or an account that needs a login.
    public var needsAttention: Bool { level != .normal }

    /// The meter's fill, 0...1 (0 when nothing reported a window).
    public var fraction: Double { (peakPercent ?? 0) / 100 }

    /// "62%" — the fullest window — or "—" before any window is known.
    public var percentText: String {
        guard let peakPercent else { return "—" }
        return String(format: "%.0f%%", peakPercent)
    }

    /// The home pill's text: a login problem first (it blocks work outright),
    /// then the fullest window, e.g. "Allowance 86% · 7-day window".
    public var attentionText: String {
        if let first = needsLogin.first {
            return needsLogin.count == 1 ? "\(first) needs login" : "\(needsLogin.count) accounts need login"
        }
        guard peakPercent != nil else { return "Allowance limited" }
        return peakWindow.isEmpty ? "Allowance \(percentText)" : "Allowance \(percentText) · \(peakWindow)"
    }

    /// Spoken summary for the meter.
    public var accessibilityText: String {
        var parts: [String] = []
        if peakPercent != nil {
            parts.append("\(percentText) used" + (peakWindow.isEmpty ? "" : " of the \(peakWindow)"))
        }
        if !needsLogin.isEmpty { parts.append(attentionText) }
        return parts.isEmpty ? "No allowance reported" : parts.joined(separator: ", ")
    }
}

/// Feeds the glanceable allowance meter: `GetSubscriptionUsage` without
/// forcing a provider refresh (the daemon serves its cached snapshot), at
/// most once per ``minInterval``, so showing home or the drawer costs at
/// most one cheap round trip a minute. A failure keeps the last summary
/// (the meter is supplementary; Usage reports errors). The meter and the Usage
/// screen share one snapshot (``AppDataCache/Key/subscriptionUsage``): a
/// fresher one the Usage screen fetched is adopted without asking the daemon,
/// and each read the meter makes is stored there for Usage to open with.
@MainActor
@Observable
public final class SubscriptionAllowanceMeterModel {
    public private(set) var accounts: [Ycc_V1_SubscriptionUsageAccount] = []
    /// Whether any answer arrived (an empty one included).
    public private(set) var hasLoaded = false

    public var summary: SubscriptionAllowanceSummary? { SubscriptionAllowanceSummary(accounts: accounts) }

    public nonisolated static let defaultMinInterval: TimeInterval = 60

    @ObservationIgnored private let source: SubscriptionUsageSource
    @ObservationIgnored private let cache: AppDataCache?
    @ObservationIgnored private let cacheGeneration: UInt64
    @ObservationIgnored private let minInterval: TimeInterval
    @ObservationIgnored private let clock: @Sendable () -> TimeInterval
    @ObservationIgnored private var lastFetch: TimeInterval?
    @ObservationIgnored private var inFlight = false

    public init(
        source: SubscriptionUsageSource,
        cache: AppDataCache? = nil,
        minInterval: TimeInterval = SubscriptionAllowanceMeterModel.defaultMinInterval,
        clock: @escaping @Sendable () -> TimeInterval = { ProcessInfo.processInfo.systemUptime }
    ) {
        self.source = source
        self.cache = cache
        self.cacheGeneration = cache?.generation ?? 0
        self.minInterval = minInterval
        self.clock = clock
        adoptCached()
    }

    /// Show the freshest known allowance, asking the daemon unless it was
    /// asked within ``minInterval``.
    public func refreshIfStale() async {
        adoptCached()
        if let lastFetch, clock() - lastFetch < minInterval { return }
        guard !inFlight else { return }
        inFlight = true
        defer { inFlight = false }
        lastFetch = clock()
        do {
            let loaded = try await source.getSubscriptionUsage(refresh: false)
            apply(loaded)
            share(loaded)
        } catch {
            // Supplementary: keep what is shown. Retry on the next visit
            // rather than waiting out the interval.
            lastFetch = nil
        }
    }

    private func adoptCached() {
        guard let cached = cache?.value(.subscriptionUsage, as: [Ycc_V1_SubscriptionUsageAccount].self) else {
            return
        }
        if !hasLoaded || Self.newest(cached) > Self.newest(accounts) { apply(cached) }
    }

    /// Store a read for the Usage screen unless the cache already holds a
    /// fresher snapshot (a Usage force-refresh that landed while this read
    /// was in flight).
    private func share(_ loaded: [Ycc_V1_SubscriptionUsageAccount]) {
        guard let cache else { return }
        let cached = cache.value(.subscriptionUsage, as: [Ycc_V1_SubscriptionUsageAccount].self)
        if let cached, Self.newest(cached) > Self.newest(loaded) { return }
        cache.store(loaded, for: .subscriptionUsage, ifGeneration: cacheGeneration)
    }

    private func apply(_ loaded: [Ycc_V1_SubscriptionUsageAccount]) {
        hasLoaded = true
        if loaded != accounts { accounts = loaded }
    }

    private static func newest(_ accounts: [Ycc_V1_SubscriptionUsageAccount]) -> Int64 {
        accounts.map(\.fetchedAtUnix).max() ?? 0
    }
}
