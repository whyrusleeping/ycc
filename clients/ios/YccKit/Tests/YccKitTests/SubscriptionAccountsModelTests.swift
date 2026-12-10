import Foundation
import XCTest
import YccProto
@testable import YccKit

private struct UpdateCall: Equatable {
    var provider: String
    var id: String
    var label: String?
    var disabled: Bool?
    var softLimit: Double?
    var hardLimit: Double?
    var priority: Int32?
}

@MainActor
private final class MockSubscriptionAccountsSource: SubscriptionAccountsSource {
    var accounts: [Ycc_V1_SubscriptionAccount] = []
    var listError: Error?
    var updateError: Error?
    var removeError: Error?
    var listedProviders: [String] = []
    var updates: [UpdateCall] = []
    var removed: [String] = []

    func listSubscriptionAccounts(provider: String) async throws -> [Ycc_V1_SubscriptionAccount] {
        listedProviders.append(provider)
        if let listError { throw listError }
        return accounts
    }

    func updateSubscriptionAccount(
        provider: String, id: String, label: String?, disabled: Bool?,
        softLimit: Double?, hardLimit: Double?, priority: Int32?
    ) async throws -> Ycc_V1_SubscriptionAccount {
        updates.append(UpdateCall(
            provider: provider, id: id, label: label, disabled: disabled,
            softLimit: softLimit, hardLimit: hardLimit, priority: priority))
        if let updateError { throw updateError }
        guard var account = accounts.first(where: { $0.id == id }) else {
            throw YccError.notFound(message: "no account")
        }
        if let label { account.label = label }
        if let disabled {
            account.disabled = disabled
            account.poolStatus = disabled ? "disabled" : "active"
        }
        if let softLimit { account.softLimit = softLimit }
        if let hardLimit { account.hardLimit = hardLimit }
        if let priority { account.priority = priority }
        return account
    }

    func removeSubscriptionAccount(provider: String, id: String) async throws {
        if let removeError { throw removeError }
        removed.append(id)
    }
}

private func account(
    _ id: String, label: String = "", provider: String = "anthropic",
    priority: Int32 = 0, soft: Double = 0, hard: Double = 0, disabled: Bool = false, status: String = "active"
) -> Ycc_V1_SubscriptionAccount {
    var account = Ycc_V1_SubscriptionAccount()
    account.provider = provider
    account.id = id
    account.label = label
    account.priority = priority
    account.softLimit = soft
    account.hardLimit = hard
    account.disabled = disabled
    account.poolStatus = status
    account.hasCredentials_p = true
    return account
}

@MainActor
final class SubscriptionAccountsModelTests: XCTestCase {
    // MARK: - Pure limits

    func testParseLimit() {
        XCTAssertEqual(SubscriptionLimits.parse(""), 0)
        XCTAssertEqual(SubscriptionLimits.parse("  "), 0)
        XCTAssertEqual(SubscriptionLimits.parse("0"), 0)
        XCTAssertEqual(SubscriptionLimits.parse("80"), 80)
        XCTAssertEqual(SubscriptionLimits.parse(" 92.5 "), 92.5)
        XCTAssertEqual(SubscriptionLimits.parse("95%"), 95)
        XCTAssertEqual(SubscriptionLimits.parse("100"), 100)
        XCTAssertNil(SubscriptionLimits.parse("101"))
        XCTAssertNil(SubscriptionLimits.parse("-1"))
        XCTAssertNil(SubscriptionLimits.parse("abc"))
        XCTAssertNil(SubscriptionLimits.parse("nan"))
        XCTAssertNil(SubscriptionLimits.parse("NaN"))
        XCTAssertNil(SubscriptionLimits.parse("inf"))
        XCTAssertNil(SubscriptionLimits.parse("%"))
        XCTAssertEqual(SubscriptionLimits.parse("92,5"), 92.5)
        XCTAssertEqual(SubscriptionLimits.parse("95 %"), 95)
        XCTAssertNil(SubscriptionLimits.parse("9%5"))
        XCTAssertNil(SubscriptionLimits.parse("95%%"))
        let negativeZero = SubscriptionLimits.parse("-0")
        XCTAssertEqual(negativeZero, 0)
        XCTAssertEqual(negativeZero?.sign, .plus)
    }

    func testNumericLimitProblems() {
        XCTAssertNil(SubscriptionLimits.problem(soft: 0, hard: 0))
        XCTAssertNil(SubscriptionLimits.problem(soft: 80, hard: 95))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: -1, hard: 0))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: .nan, hard: 0))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: 0, hard: .infinity))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: 0, hard: 101))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: 96, hard: 95))
    }

    func testLimitProblems() {
        XCTAssertNil(SubscriptionLimits.problem(soft: "", hard: ""))
        XCTAssertNil(SubscriptionLimits.problem(soft: "80", hard: "95"))
        XCTAssertNil(SubscriptionLimits.problem(soft: "90", hard: "90"))
        XCTAssertNil(SubscriptionLimits.problem(soft: "90", hard: ""))
        XCTAssertNil(SubscriptionLimits.problem(soft: "", hard: "50"))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: "96", hard: "95"))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: "120", hard: ""))
        XCTAssertNotNil(SubscriptionLimits.problem(soft: "", hard: "x"))
    }

    func testSummaryAndText() {
        XCTAssertEqual(SubscriptionLimits.summary(soft: 80, hard: 95), "Soft 80% · Hard 95%")
        XCTAssertEqual(SubscriptionLimits.summary(soft: 0, hard: 92.5), "Hard 92.5%")
        XCTAssertEqual(SubscriptionLimits.summary(soft: 0, hard: 0), "No limits")
        XCTAssertEqual(SubscriptionLimits.text(0), "")
        XCTAssertEqual(SubscriptionLimits.text(80), "80")
        XCTAssertEqual(account("work", soft: 80).limitsSummary, "Soft 80%")
        XCTAssertEqual(account("work").displayName, "work")
        XCTAssertEqual(account("work", label: "Work").displayName, "Work")
    }

    func testPoolStatusMapping() {
        XCTAssertEqual(SubscriptionPoolStatus(wire: "active").label, "active")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "soft_limit").label, "soft cap")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "hard_limit").label, "hard cap")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "cooldown").label, "cooldown")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "auth_failed").label, "needs reconnect")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "disabled").label, "disabled")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "no_credentials").label, "no login")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "new_state").label, "new state")
        XCTAssertEqual(SubscriptionPoolStatus(wire: "active").tone, .live)
        XCTAssertEqual(SubscriptionPoolStatus(wire: "hard_limit").tone, .danger)
        XCTAssertFalse(SubscriptionPoolStatus(wire: "active").isNoteworthy)
        XCTAssertTrue(SubscriptionPoolStatus(wire: "cooldown").isNoteworthy)
    }

    func testParsePriority() {
        XCTAssertEqual(SubscriptionPriority.parse(""), 0)
        XCTAssertEqual(SubscriptionPriority.parse("  "), 0)
        XCTAssertEqual(SubscriptionPriority.parse("0"), 0)
        XCTAssertEqual(SubscriptionPriority.parse("10"), 10)
        XCTAssertEqual(SubscriptionPriority.parse(" -2 "), -2)
        XCTAssertNil(SubscriptionPriority.parse("1.5"))
        XCTAssertNil(SubscriptionPriority.parse("abc"))
        XCTAssertNil(SubscriptionPriority.parse("2147483648"))
        XCTAssertEqual(SubscriptionPriority.text(0), "")
        XCTAssertEqual(SubscriptionPriority.text(10), "10")
        XCTAssertEqual(SubscriptionPriority.text(-1), "-1")
    }

    func testDraftSendsOnlyChangedFields() {
        let stored = account("work", label: "Work", priority: 10, soft: 80, hard: 95)
        var draft = SubscriptionAccountDraft(stored)
        XCTAssertEqual(draft, SubscriptionAccountDraft(label: "Work", isEnabled: true, priority: "10", softLimit: "80", hardLimit: "95"))
        XCTAssertFalse(draft.isDirty(comparedTo: stored))
        draft.softLimit = ""
        draft.priority = "-1"
        draft.label = " Work Max "
        XCTAssertEqual(draft.changes(from: stored), SubscriptionAccountChange(label: "Work Max", priority: -1, softLimit: 0))
        draft.isEnabled = false
        XCTAssertEqual(draft.changes(from: stored).disabled, true)

        // Clearing a stored label sends an explicit empty label; an
        // unchanged one sends none.
        var cleared = SubscriptionAccountDraft(stored)
        XCTAssertNil(cleared.changes(from: stored).label)
        cleared.label = ""
        XCTAssertEqual(cleared.changes(from: stored).label, "")
        XCTAssertTrue(cleared.isDirty(comparedTo: stored))
    }

    // MARK: - Model

    func testLoadListsProviderAccounts() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("default"), account("work", label: "Work"), account("default", provider: "openai")]
        let model = SubscriptionAccountsModel(source: source)
        XCTAssertFalse(model.hasLoaded)
        await model.load()
        XCTAssertEqual(source.listedProviders, ["anthropic"])
        XCTAssertEqual(model.accounts.map(\.id), ["default", "work"])
        XCTAssertTrue(model.hasLoaded)
        XCTAssertFalse(model.isLoading)
        XCTAssertNil(model.errorMessage)
    }

    func testLoadErrorAndUnauthorized() async {
        let source = MockSubscriptionAccountsSource()
        source.listError = YccError.rpc(message: "old daemon")
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        XCTAssertEqual(model.errorMessage, "old daemon")
        XCTAssertTrue(model.hasLoaded)
        XCTAssertFalse(model.unauthorized)
        source.listError = YccError.unauthorized
        await model.load()
        XCTAssertTrue(model.unauthorized)
    }

    func testSaveSendsChangesAndAdoptsResult() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("work", label: "Work", soft: 50, hard: 90)]
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        var draft = SubscriptionAccountDraft(model.accounts[0])
        draft.priority = "10"
        draft.softLimit = "80"
        draft.hardLimit = "95"
        let saved = await model.save(draft, for: "work")
        XCTAssertTrue(saved)
        XCTAssertEqual(source.updates, [UpdateCall(
            provider: "anthropic", id: "work", label: nil, disabled: nil, softLimit: 80, hardLimit: 95, priority: 10)])
        XCTAssertEqual(model.account(id: "work")?.priority, 10)
        XCTAssertEqual(model.account(id: "work")?.softLimit, 80)
        XCTAssertEqual(model.account(id: "work")?.hardLimit, 95)
        XCTAssertFalse(model.isApplying)
    }

    func testUnchangedSaveSkipsRoundTrip() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("work", soft: 50)]
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        let saved = await model.save(SubscriptionAccountDraft(model.accounts[0]), for: "work")
        XCTAssertTrue(saved)
        XCTAssertTrue(source.updates.isEmpty)
    }

    func testInvalidDraftIsRefusedLocally() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("work")]
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        let saved = await model.save(SubscriptionAccountDraft(softLimit: "96", hardLimit: "95"), for: "work")
        XCTAssertFalse(saved)
        XCTAssertNotNil(model.errorMessage)
        XCTAssertTrue(source.updates.isEmpty)
        let badPri = await model.save(SubscriptionAccountDraft(priority: "1.5"), for: "work")
        XCTAssertFalse(badPri)
        XCTAssertNotNil(model.errorMessage)
        XCTAssertTrue(source.updates.isEmpty)
        let invalid = await model.update(id: "work", SubscriptionAccountChange(softLimit: 96, hardLimit: 95))
        XCTAssertFalse(invalid)
        XCTAssertTrue(source.updates.isEmpty)
    }

    func testUpdateRejectsInvalidNumericLimitsWithoutRoundTrip() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("work", soft: 50, hard: 90)]
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        let invalid: [SubscriptionAccountChange] = [
            SubscriptionAccountChange(softLimit: -5),
            SubscriptionAccountChange(softLimit: .nan),
            SubscriptionAccountChange(hardLimit: .infinity),
            SubscriptionAccountChange(hardLimit: 150),
            SubscriptionAccountChange(softLimit: 101),
            // Only the soft limit changes, but it passes the stored hard limit.
            SubscriptionAccountChange(softLimit: 95),
            // Only the hard limit changes, but it falls below the stored soft limit.
            SubscriptionAccountChange(hardLimit: 40),
        ]
        for change in invalid {
            model.clearError()
            let ok = await model.update(id: "work", change)
            XCTAssertFalse(ok, "\(change)")
            XCTAssertNotNil(model.errorMessage, "\(change)")
        }
        XCTAssertTrue(source.updates.isEmpty)
        XCTAssertEqual(model.account(id: "work")?.softLimit, 50)

        // Clearing the stored hard limit makes any valid soft limit acceptable.
        let cleared = await model.update(id: "work", SubscriptionAccountChange(softLimit: 95, hardLimit: 0))
        XCTAssertTrue(cleared)
        XCTAssertEqual(source.updates.count, 1)
    }

    func testToggleEnabledUpdatesStatus() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("work")]
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        let ok = await model.update(id: "work", SubscriptionAccountChange(disabled: true))
        XCTAssertTrue(ok)
        XCTAssertEqual(model.account(id: "work")?.disabled, true)
        XCTAssertEqual(model.account(id: "work")?.status, .disabled)
    }

    func testUpdateFailureKeepsStoredAccount() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("work", soft: 50)]
        source.updateError = YccError.rpc(message: "soft limit must not exceed hard limit")
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        let ok = await model.update(id: "work", SubscriptionAccountChange(softLimit: 60))
        XCTAssertFalse(ok)
        XCTAssertEqual(model.errorMessage, "soft limit must not exceed hard limit")
        XCTAssertEqual(model.account(id: "work")?.softLimit, 50)
    }

    func testRemoveDropsAccount() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("default"), account("work")]
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        let removed = await model.remove(id: "work")
        XCTAssertTrue(removed)
        XCTAssertEqual(source.removed, ["work"])
        XCTAssertEqual(model.accounts.map(\.id), ["default"])
    }

    func testRemoveUnauthorized() async {
        let source = MockSubscriptionAccountsSource()
        source.accounts = [account("work")]
        source.removeError = YccError.unauthorized
        let model = SubscriptionAccountsModel(source: source)
        await model.load()
        let removed = await model.remove(id: "work")
        XCTAssertFalse(removed)
        XCTAssertTrue(model.unauthorized)
        XCTAssertEqual(model.accounts.count, 1)
    }
}
