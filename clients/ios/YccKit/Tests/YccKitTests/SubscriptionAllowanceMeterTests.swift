import Foundation
import XCTest
import YccProto
@testable import YccKit

private final class AllowanceSource: SubscriptionUsageSource, @unchecked Sendable {
    private let lock = NSLock()
    private var _accounts: [Ycc_V1_SubscriptionUsageAccount] = []
    private var _fails = false
    private var _calls: [Bool] = []

    var accounts: [Ycc_V1_SubscriptionUsageAccount] {
        get { lock.withLock { _accounts } }
        set { lock.withLock { _accounts = newValue } }
    }
    var fails: Bool {
        get { lock.withLock { _fails } }
        set { lock.withLock { _fails = newValue } }
    }
    var calls: [Bool] { lock.withLock { _calls } }

    func getSubscriptionUsage(refresh: Bool) async throws -> [Ycc_V1_SubscriptionUsageAccount] {
        let (accounts, fails) = lock.withLock { () -> ([Ycc_V1_SubscriptionUsageAccount], Bool) in
            _calls.append(refresh)
            return (_accounts, _fails)
        }
        if fails { throw YccError.rpc(message: "offline") }
        return accounts
    }
}

private final class ManualClock: @unchecked Sendable {
    private let lock = NSLock()
    private var now: TimeInterval = 100
    func read() -> TimeInterval { lock.withLock { now } }
    func advance(_ seconds: TimeInterval) { lock.withLock { now += seconds } }
}

@MainActor
final class SubscriptionAllowanceMeterTests: XCTestCase {
    private func window(_ label: String, _ used: Double) -> Ycc_V1_SubscriptionUsageWindow {
        var window = Ycc_V1_SubscriptionUsageWindow()
        window.id = label
        window.label = label
        window.usedPercent = used
        return window
    }

    private func account(
        _ id: String, status: String = "active", windows: [Ycc_V1_SubscriptionUsageWindow] = [],
        fetchedAt: Int64 = 0
    ) -> Ycc_V1_SubscriptionUsageAccount {
        var account = Ycc_V1_SubscriptionUsageAccount()
        account.provider = "anthropic"
        account.accountID = id
        account.poolStatus = status
        account.windows = windows
        account.fetchedAtUnix = fetchedAt
        return account
    }

    func testNoAccountsMeansNoMeter() {
        XCTAssertNil(SubscriptionAllowanceSummary(accounts: []))
        XCTAssertNil(SubscriptionAllowanceSummary(accounts: [account("off", status: "disabled", windows: [window("7-day", 99)])]),
                     "a disabled account's allowance is not shown")
    }

    func testNormalUsageIsQuiet() throws {
        let summary = try XCTUnwrap(SubscriptionAllowanceSummary(accounts: [
            account("default", windows: [window("5-hour window", 31), window("7-day window", 62.4)]),
        ]))
        XCTAssertEqual(summary.level, .normal)
        XCTAssertFalse(summary.needsAttention)
        XCTAssertEqual(summary.percentText, "62%")
        XCTAssertEqual(summary.fraction, 0.624, accuracy: 0.0001)
        XCTAssertEqual(summary.peakWindow, "7-day window")
        XCTAssertEqual(summary.accountCount, 1)
    }

    func testWindowAtEightyPercentWarnsAndNinetyFiveIsCritical() throws {
        let warn = try XCTUnwrap(SubscriptionAllowanceSummary(accounts: [
            account("work", windows: [window("5-hour window", 12)]),
            account("home", windows: [window("7-day window", 86)]),
        ]))
        XCTAssertEqual(warn.level, .warning)
        XCTAssertTrue(warn.needsAttention)
        XCTAssertEqual(warn.peakAccount, "Anthropic · home")
        XCTAssertEqual(warn.attentionText, "Allowance 86% · 7-day window")

        let critical = try XCTUnwrap(SubscriptionAllowanceSummary(accounts: [
            account("work", windows: [window("5-hour window", 97)]),
        ]))
        XCTAssertEqual(critical.level, .critical)

        let clamped = try XCTUnwrap(SubscriptionAllowanceSummary(accounts: [
            account("odd", windows: [window("w", 140), window("n", .nan)]),
        ]))
        XCTAssertEqual(clamped.peakPercent, 100)
    }

    func testAccountNeedingLoginNeedsAttentionWhateverItsUsage() throws {
        let summary = try XCTUnwrap(SubscriptionAllowanceSummary(accounts: [
            account("default", windows: [window("7-day window", 10)]),
            account("work", status: "auth_failed"),
        ]))
        XCTAssertTrue(summary.needsAttention)
        XCTAssertEqual(summary.needsLogin, ["Anthropic · work"])
        XCTAssertEqual(summary.attentionText, "Anthropic · work needs login")
        XCTAssertEqual(summary.percentText, "10%")

        let two = try XCTUnwrap(SubscriptionAllowanceSummary(accounts: [
            account("a", status: "auth_failed"), account("b", status: "no_credentials"),
        ]))
        XCTAssertEqual(two.attentionText, "2 accounts need login")
        XCTAssertNil(two.peakPercent)
        XCTAssertEqual(two.percentText, "—")

        let capped = try XCTUnwrap(SubscriptionAllowanceSummary(accounts: [
            account("a", status: "hard_limit", windows: [window("7-day window", 50)]),
        ]))
        XCTAssertEqual(capped.level, .critical, "a hard-capped account takes no sessions")
    }

    func testMeterModelThrottlesReadsAndKeepsLastOnFailure() async {
        let source = AllowanceSource()
        source.accounts = [account("default", windows: [window("7-day window", 40)])]
        let clock = ManualClock()
        let model = SubscriptionAllowanceMeterModel(source: source, minInterval: 60, clock: { clock.read() })
        XCTAssertNil(model.summary)
        XCTAssertFalse(model.hasLoaded)

        await model.refreshIfStale()
        XCTAssertTrue(model.hasLoaded)
        XCTAssertEqual(model.summary?.percentText, "40%")
        XCTAssertEqual(source.calls, [false], "the meter never forces a provider refresh")

        clock.advance(30)
        await model.refreshIfStale()
        XCTAssertEqual(source.calls.count, 1, "throttled within the interval")

        clock.advance(31)
        source.fails = true
        await model.refreshIfStale()
        XCTAssertEqual(source.calls.count, 2)
        XCTAssertEqual(model.summary?.percentText, "40%", "a failure keeps what is shown")

        // A failed read retries on the next visit rather than waiting.
        source.fails = false
        source.accounts = [account("default", windows: [window("7-day window", 88)])]
        await model.refreshIfStale()
        XCTAssertEqual(source.calls.count, 3)
        XCTAssertEqual(model.summary?.level, .warning)

        // Accounts all removed: the meter goes away.
        clock.advance(61)
        source.accounts = []
        await model.refreshIfStale()
        XCTAssertNil(model.summary)
    }

    func testMeterModelAdoptsFresherUsageScreenSnapshot() async {
        let cache = AppDataCache()
        cache.store([account("default", windows: [window("7-day window", 20)], fetchedAt: 10)], for: .subscriptionUsage)
        let source = AllowanceSource()
        source.accounts = [account("default", windows: [window("7-day window", 30)], fetchedAt: 20)]
        let clock = ManualClock()
        let model = SubscriptionAllowanceMeterModel(source: source, cache: cache, minInterval: 60, clock: { clock.read() })
        XCTAssertEqual(model.summary?.percentText, "20%", "seeded from the cache")

        await model.refreshIfStale()
        XCTAssertEqual(model.summary?.percentText, "30%")

        // An older cached snapshot does not replace a fresher read…
        await model.refreshIfStale()
        XCTAssertEqual(model.summary?.percentText, "30%")
        // …but one the Usage screen just fetched does, without a request.
        cache.store([account("default", windows: [window("7-day window", 91)], fetchedAt: 30)], for: .subscriptionUsage)
        await model.refreshIfStale()
        XCTAssertEqual(model.summary?.percentText, "91%")
        XCTAssertEqual(source.calls.count, 1)
    }

    func testMeterModelSharesItsReadsWithTheUsageScreen() async {
        let cache = AppDataCache()
        cache.store([account("work", windows: [window("7 day", 94)], fetchedAt: 10)], for: .subscriptionUsage)
        let source = AllowanceSource()
        source.accounts = [account("work", status: "cooldown", windows: [window("7 day", 100)], fetchedAt: 20)]
        let clock = ManualClock()
        let model = SubscriptionAllowanceMeterModel(source: source, cache: cache, minInterval: 60, clock: { clock.read() })

        await model.refreshIfStale()
        let shared = cache.value(.subscriptionUsage, as: [Ycc_V1_SubscriptionUsageAccount].self)
        XCTAssertEqual(shared?.first?.windows.first?.usedPercent, 100, "Usage opens with the meter's newer read")

        // A fresher Usage force-refresh is not overwritten by an older read.
        cache.store([account("work", windows: [window("7 day", 3)], fetchedAt: 40)], for: .subscriptionUsage)
        clock.advance(61)
        await model.refreshIfStale()
        let kept = cache.value(.subscriptionUsage, as: [Ycc_V1_SubscriptionUsageAccount].self)
        XCTAssertEqual(kept?.first?.fetchedAtUnix, 40)

        // A read that raced a connection switch is dropped.
        cache.clear()
        clock.advance(61)
        await model.refreshIfStale()
        XCTAssertNil(cache.value(.subscriptionUsage, as: [Ycc_V1_SubscriptionUsageAccount].self))
    }
}
