import Foundation
import XCTest
import YccProto
@testable import YccKit

/// A scripted in-memory ``UsageSource`` for headless model tests. Records the
/// last GetUsage args so the request round-trip is testable.
private final class MockUsageSource: UsageSource, @unchecked Sendable {
    var rows: [Ycc_V1_UsageRow] = []
    var total = Ycc_V1_UsageRow()
    var workspace = "/home/me/work"
    var budget = Ycc_V1_GetBudgetResponse()
    var subscriptionAccounts: [Ycc_V1_SubscriptionUsageAccount] = []
    var projects: [Ycc_V1_ProjectInfo] = []
    var usageError: Error?

    private(set) var usageArgs: (project: String, groupBy: [String], since: String, until: String)?
    private(set) var usageCount = 0

    func getUsage(project: String, groupBy: [String], since: String, until: String)
        async throws -> (rows: [Ycc_V1_UsageRow], total: Ycc_V1_UsageRow, workspace: String)
    {
        usageCount += 1
        usageArgs = (project, groupBy, since, until)
        if let usageError { throw usageError }
        return (rows, total, workspace)
    }

    func getSubscriptionUsage(refresh: Bool) async throws -> [Ycc_V1_SubscriptionUsageAccount] {
        subscriptionAccounts
    }

    func getBudget() async throws -> Ycc_V1_GetBudgetResponse {
        budget
    }

    func listProjects() async throws -> [Ycc_V1_ProjectInfo] {
        projects
    }
}

private func usageRow(
    task: String = "", total: Int64 = 0, cost: Double = 0
) -> Ycc_V1_UsageRow {
    var row = Ycc_V1_UsageRow()
    row.task = task
    row.total = total
    row.cost = cost
    return row
}

@MainActor
final class UsageModelTests: XCTestCase {
    // MARK: - Request mapping

    func testRefreshSendsGroupingAndProject() async {
        let source = MockUsageSource()
        let model = UsageModel(source: source, selectedProject: "proj")
        model.grouping = .model

        await model.refresh()

        XCTAssertEqual(source.usageArgs?.project, "proj")
        XCTAssertEqual(source.usageArgs?.groupBy, ["model"])
        XCTAssertEqual(source.usageArgs?.since, "")
        XCTAssertEqual(source.usageArgs?.until, "")
    }

    func testRefreshKeepsOverallScopeWithOneProject() async {
        let source = MockUsageSource()
        var project = Ycc_V1_ProjectInfo()
        project.name = "only"
        source.projects = [project]
        let model = UsageModel(source: source)

        await model.refresh()

        XCTAssertEqual(source.usageArgs?.project, "")
        XCTAssertEqual(model.selectedProject, "")
    }

    func testDateFilterRoundTripsWhenEnabled() async {
        let source = MockUsageSource()
        let model = UsageModel(source: source)
        model.filterByDate = true
        // Fixed UTC instants so the formatted output is deterministic.
        model.since = Date(timeIntervalSince1970: 1_704_067_200) // 2024-01-01
        model.until = Date(timeIntervalSince1970: 1_706_659_200) // 2024-01-31

        await model.refresh()

        XCTAssertEqual(source.usageArgs?.since, "2024-01-01")
        XCTAssertEqual(source.usageArgs?.until, "2024-01-31")
    }

    func testDateFilterOmittedWhenDisabled() async {
        let source = MockUsageSource()
        let model = UsageModel(source: source)
        model.filterByDate = false
        model.since = Date(timeIntervalSince1970: 1_704_067_200)

        await model.refresh()

        XCTAssertEqual(source.usageArgs?.since, "")
        XCTAssertEqual(source.usageArgs?.until, "")
    }

    // MARK: - Refresh state

    func testRefreshLoadsRowsTotalBudgetAndProjects() async {
        let source = MockUsageSource()
        source.rows = [usageRow(task: "0130", total: 15_400, cost: 0.081)]
        source.total = usageRow(total: 15_400, cost: 0.081)
        source.budget.sessionCost = 5
        source.projects = [ {
            var p = Ycc_V1_ProjectInfo(); p.name = "a"; return p
        }(), {
            var p = Ycc_V1_ProjectInfo(); p.name = "b"; return p
        }() ]
        let model = UsageModel(source: source)

        await model.refresh()

        XCTAssertEqual(model.rows.count, 1)
        XCTAssertTrue(model.hasUsage)
        XCTAssertEqual(model.total?.total, 15_400)
        XCTAssertEqual(model.budget?.sessionCost, 5)
        XCTAssertTrue(model.showsProjectFilter)
        XCTAssertEqual(model.workspace, "/home/me/work")
        XCTAssertNil(model.errorMessage)
    }

    func testRefreshSurfacesRpcError() async {
        let source = MockUsageSource()
        source.usageError = YccError.rpc(message: "boom")
        let model = UsageModel(source: source)
        await model.refresh()
        XCTAssertEqual(model.errorMessage, "boom")
        XCTAssertFalse(model.unauthorized)
    }

    func testRefreshSurfacesUnauthorized() async {
        let source = MockUsageSource()
        source.usageError = YccError.unauthorized
        let model = UsageModel(source: source)
        await model.refresh()
        XCTAssertTrue(model.unauthorized)
    }

    // MARK: - Subscription accounts

    private func usageAccount(
        provider: String = "anthropic", id: String, label: String = "",
        soft: Double = 0, hard: Double = 0, status: String = "active"
    ) -> Ycc_V1_SubscriptionUsageAccount {
        var account = Ycc_V1_SubscriptionUsageAccount()
        account.provider = provider
        account.accountID = id
        account.label = label
        account.softLimit = soft
        account.hardLimit = hard
        account.poolStatus = status
        return account
    }

    private func window(id: String, seconds: Int64 = 0) -> Ycc_V1_SubscriptionUsageWindow {
        var window = Ycc_V1_SubscriptionUsageWindow()
        window.id = id
        window.windowSeconds = seconds
        return window
    }

    func testMultipleAccountsOfOneProviderKeepDistinctIdentities() async {
        let source = MockUsageSource()
        source.subscriptionAccounts = [
            usageAccount(id: "default"), usageAccount(id: "work", label: "Work"),
            usageAccount(provider: "openai", id: ""),
        ]
        let model = UsageModel(source: source)
        await model.refresh()
        XCTAssertEqual(
            model.subscriptionAccounts.map(\.accountIdentity),
            ["anthropic:default", "anthropic:work", "openai:default"])
    }

    func testAccountTitles() {
        XCTAssertEqual(usageAccount(id: "default").accountTitle, "Anthropic")
        XCTAssertEqual(usageAccount(id: "").accountTitle, "Anthropic")
        XCTAssertEqual(usageAccount(id: "work").accountTitle, "Anthropic · work")
        XCTAssertEqual(usageAccount(id: "work", label: " Work ").accountTitle, "Anthropic · Work")
        XCTAssertEqual(usageAccount(id: "default", label: "Personal").accountTitle, "Anthropic · Personal")
        XCTAssertEqual(usageAccount(provider: "openai", id: "default").accountTitle, "OpenAI")
    }

    func testPoolBadgeOnlyForNoteworthyStates() {
        XCTAssertNil(usageAccount(id: "a").poolBadge)
        XCTAssertNil(usageAccount(id: "a", status: "").poolBadge)
        XCTAssertEqual(usageAccount(id: "a", status: "soft_limit").poolBadge, .softLimit)
        XCTAssertEqual(usageAccount(id: "a", status: "hard_limit").poolBadge?.label, "hard cap")
        XCTAssertEqual(usageAccount(id: "a", status: "auth_failed").poolBadge?.tone, .danger)
        XCTAssertEqual(usageAccount(id: "a", status: "no_credentials").poolBadge?.label, "no login")
    }

    func testSevenDayWindowDetection() {
        XCTAssertTrue(UsageModel.isSevenDayWindow(window(id: "seven_day")))
        XCTAssertTrue(UsageModel.isSevenDayWindow(window(id: "seven_day_opus")))
        XCTAssertTrue(UsageModel.isSevenDayWindow(window(id: "weekly", seconds: 7 * 86_400)))
        XCTAssertFalse(UsageModel.isSevenDayWindow(window(id: "five_hour", seconds: 5 * 3600)))
    }

    func testCapMarksOnlyOnSevenDayWindowsWithBounds() {
        let bounded = usageAccount(id: "work", soft: 80, hard: 95)
        XCTAssertEqual(
            bounded.capMarks(for: window(id: "seven_day")),
            SubscriptionCapMarks(soft: 0.8, hard: 0.95, legend: "Soft 80% · Hard 95%"))
        XCTAssertNil(bounded.capMarks(for: window(id: "five_hour", seconds: 18_000)))
        XCTAssertNil(usageAccount(id: "a").capMarks(for: window(id: "seven_day")))
        let hardOnly = usageAccount(id: "a", hard: 150).capMarks(for: window(id: "seven_day"))
        XCTAssertEqual(hardOnly, SubscriptionCapMarks(soft: 0, hard: 1, legend: "Hard 100%"))
    }
}
