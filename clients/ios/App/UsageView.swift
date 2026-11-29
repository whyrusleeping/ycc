import SwiftUI
import YccKit
import YccProto

/// The usage & budget screen shows a priced token-usage breakdown grouped by a
/// chosen dimension
/// with an optional date-range filter, plus the configured spend-guard caps.
/// Rows show token classes, cost, and a badge for unpriced/partial pricing; a
/// pinned totals row summarises the breakdown. A mid-screen `.unauthorized`
/// failure routes back to the connect screen via ``AppModel/handleUnauthorized()``.
struct UsageView: View {
    @Environment(AppModel.self) private var app
    @Environment(HomeRouter.self) private var router

    @State private var model: UsageModel?

    /// The route's project scope; empty opens the all-projects rollup. The
    /// screen keeps its identity across a project change (see
    /// ``HomeDestination/viewIdentity``) and switches the model in place, so
    /// the grouping and date filter survive it.
    private let initialProject: String

    init(initialProject: String) {
        self.initialProject = initialProject
    }

    var body: some View {
        Group {
            if let model {
                content(model)
            } else {
                ProgressView()
            }
        }
        .navigationTitle("Usage")
        .toolbar {
            if let model, model.showsProjectFilter {
                ToolbarItem(placement: .topBarLeading) {
                    projectFilter(model)
                }
            }
        }
        .task { await ensureLoaded() }
        .onChange(of: initialProject) { _, project in
            switchProject(to: project)
        }
        .onChange(of: model?.unauthorized ?? false) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
    }

    private func switchProject(to project: String) {
        guard let model, model.selectedProject != project else { return }
        model.selectedProject = project
        Task { await model.reloadUsage() }
    }

    @ViewBuilder
    private func content(_ model: UsageModel) -> some View {
        List {
            subscriptionSection(model)
            controls(model)
            budgetSection(model)
            usageSection(model)
        }
        .refreshable { Analytics.action("refresh", via: .pull); await model.refresh() }
    }

    // MARK: - Controls (grouping + date filter)

    @ViewBuilder
    private func controls(_ model: UsageModel) -> some View {
        @Bindable var model = model
        Section {
            Picker("Group by", selection: $model.grouping) {
                ForEach(UsageGrouping.allCases) { grouping in
                    Text(grouping.title).tag(grouping)
                }
            }
            .pickerStyle(.menu)
            // Filter changes reload only the usage rows (budget and the
            // provider allowance do not depend on them); a newer change
            // supersedes one still in flight.
            .onChange(of: model.grouping) { _, _ in
                Task { await model.reloadUsage() }
            }

            Toggle("Filter by date", isOn: $model.filterByDate)
                .onChange(of: model.filterByDate) { _, _ in
                    Task { await model.reloadUsage() }
                }
            if model.filterByDate {
                DatePicker("Since", selection: $model.since, displayedComponents: .date)
                    .onChange(of: model.since) { _, _ in
                        Task { await model.reloadUsage() }
                    }
                DatePicker("Until", selection: $model.until, displayedComponents: .date)
                    .onChange(of: model.until) { _, _ in
                        Task { await model.reloadUsage() }
                    }
            }
        }
    }

    // MARK: - Subscription allowance

    @ViewBuilder
    private func subscriptionSection(_ model: UsageModel) -> some View {
        if !model.subscriptionAccounts.isEmpty {
            Section {
                ForEach(model.subscriptionAccounts, id: \.provider) { account in
                    subscriptionAccount(account)
                }
            } header: {
                Text("Subscription allowance")
            } footer: {
                subscriptionFooter
            }
        } else if model.showsSubscriptionPlaceholder {
            // First fetch on this connection (a provider round trip, often
            // seconds): reserve a typical account's space so the allowance
            // does not push the rest of the screen down when it lands.
            Section {
                subscriptionAccount(Self.placeholderAccount, loading: true)
                    .redacted(reason: .placeholder)
                    .accessibilityElement(children: .ignore)
                    .accessibilityLabel("Loading subscription allowance")
            } header: {
                Text("Subscription allowance")
            } footer: {
                subscriptionFooter
            }
        }
    }

    private var subscriptionFooter: some View {
        Text("Shared provider allowance; separate from ycc token usage below.")
    }

    private func subscriptionAccount(
        _ account: Ycc_V1_SubscriptionUsageAccount, loading: Bool = false
    ) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text(account.provider.capitalized)
                    .font(.subheadline.weight(.semibold))
                if !account.plan.isEmpty {
                    Text(account.plan.capitalized)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                Spacer()
                if loading {
                    ProgressView()
                        .controlSize(.mini)
                        .unredacted()
                } else if account.state != "fresh" {
                    Text(account.state)
                        .font(.caption2.monospaced().weight(.medium))
                        .foregroundStyle(account.state == "stale" ? Theme.attention : Color.secondary)
                }
            }
            if !account.models.isEmpty {
                Text(account.models.joined(separator: ", "))
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            if account.windows.isEmpty {
                Text(account.message.isEmpty ? "Allowance unavailable" : account.message)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            } else {
                ForEach(account.windows, id: \.id) { window in
                    subscriptionWindow(window)
                }
            }
        }
        .padding(.vertical, 2)
    }

    /// Stand-in content for the loading placeholder: one account with the two
    /// windows (session + weekly) a subscription typically reports. Rendered
    /// redacted, so only its shape shows.
    private static let placeholderAccount: Ycc_V1_SubscriptionUsageAccount = {
        var account = Ycc_V1_SubscriptionUsageAccount()
        account.provider = "provider"
        account.plan = "plan"
        account.state = "fresh"
        account.models = ["model-family-name"]
        account.windows = [("session", "5-hour window"), ("weekly", "7-day window")].map { id, label in
            var window = Ycc_V1_SubscriptionUsageWindow()
            window.id = id
            window.label = label
            window.resetsAtUnix = Int64(Date().timeIntervalSince1970) + 3 * 3600
            return window
        }
        return account
    }()

    private func subscriptionWindow(_ window: Ycc_V1_SubscriptionUsageWindow) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack {
                Text(window.label)
                Spacer()
                Text(String(format: "%.0f%% used", window.usedPercent))
                    .monospacedDigit()
            }
            .font(.caption)
            ProgressView(value: min(max(window.usedPercent, 0), 100), total: 100)
                .tint(window.usedPercent >= 90 ? Theme.attention : .accentColor)
            if window.resetsAtUnix > 0 {
                Text("Resets \(Date(timeIntervalSince1970: TimeInterval(window.resetsAtUnix)), style: .relative)")
                    .font(.caption2)
                    .foregroundStyle(.secondary)
            }
        }
    }

    // MARK: - Budget

    @ViewBuilder
    private func budgetSection(_ model: UsageModel) -> some View {
        if let budget = model.budget {
            Section("Budget") {
                budgetRow("Session cost", UsageModel.formatCostCap(budget.sessionCost))
                budgetRow("Session tokens", UsageModel.formatTokenCap(budget.sessionTokens))
                budgetRow("Loop cost", UsageModel.formatCostCap(budget.loopCost))
                budgetRow("Loop tokens", UsageModel.formatTokenCap(budget.loopTokens))
            }
        }
    }

    private func budgetRow(_ label: String, _ value: String) -> some View {
        HStack {
            Text(label)
            Spacer()
            Text(value)
                .foregroundStyle(value == "Unlimited" ? .secondary : .primary)
                .monospacedDigit()
        }
        .font(.subheadline)
    }

    // MARK: - Usage breakdown

    @ViewBuilder
    private func usageSection(_ model: UsageModel) -> some View {
        if model.isLoading && !model.hasUsage {
            Section { HStack { Spacer(); ProgressView(); Spacer() } }
        } else if let errorMessage = model.errorMessage, !model.hasUsage {
            Section {
                Label(errorMessage, systemImage: "exclamationmark.triangle")
                    .foregroundStyle(.secondary)
            }
        } else if !model.hasUsage {
            Section {
                ContentUnavailableView(
                    "No usage recorded",
                    systemImage: "chart.bar",
                    description: Text("No priced token usage for this filter."))
            }
        } else {
            Section(model.grouping.title) {
                ForEach(Array(model.rows.enumerated()), id: \.offset) { _, row in
                    UsageRowView(label: model.label(for: row), row: row)
                }
            }
            if let total = model.total {
                Section {
                    UsageRowView(label: "Total", row: total, isTotal: true)
                }
            }
        }
    }

    private func projectFilter(_ model: UsageModel) -> some View {
        // A pick retargets this screen's route, whose change switches the
        // model; the direct switch is only a fallback.
        let selection = Binding(
            get: { model.selectedProject },
            set: { project in
                if !router.retargetTop(.usage(project: initialProject), to: .usage(project: project)) {
                    switchProject(to: project)
                }
            })
        return Menu {
            Picker("Project", selection: selection) {
                Text("All projects").tag("")
                ForEach(model.projects, id: \.name) { project in
                    Text(project.name).tag(project.name)
                }
            }
        } label: {
            Label(
                model.selectedProject.isEmpty ? "All projects" : model.selectedProject,
                systemImage: "line.3.horizontal.decrease.circle")
        }
    }

    private func ensureLoaded() async {
        if model == nil {
            guard let client = app.client else { return }
            model = UsageModel(
                source: client, selectedProject: initialProject, cache: app.dataCache)
        }
        // Appearance revalidates; the provider allowance is force-refreshed
        // only on the first load (pull-to-refresh forces it explicitly).
        await model?.load()
    }
}

/// A single usage row: the group label + a price-status badge on top, then the
/// token classes (in/out/cache) and total, with the cost trailing. Internal
/// (not file-private) so the per-session usage sheet can reuse the same row.
struct UsageRowView: View {
    let label: String
    let row: Ycc_V1_UsageRow
    var isTotal = false

    private var status: PriceStatus { PriceStatus(status: row.priceStatus) }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 6) {
                Text(label)
                    .font(isTotal ? .subheadline.weight(.semibold) : .subheadline)
                    .lineLimit(1)
                if let badge = status.badge {
                    StatusWord(text: badge, color: badgeColor)
                        .accessibilityLabel(badge)
                }
                Spacer(minLength: 4)
                Text(UsageModel.formatCost(row))
                    .font(.subheadline.monospacedDigit())
                    .foregroundStyle(status == .unpriced ? .secondary : .primary)
            }
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                // One Text with non-breaking spaces inside each class, so a
                // narrow row wraps between classes ("cache r 902.3M" stays
                // together) instead of splitting a label from its number.
                Text(tokenClasses)
                    .monospacedDigit()
                    .frame(maxWidth: .infinity, alignment: .leading)
                Text("Σ \(UsageModel.formatTokens(row.total))")
                    .monospacedDigit()
                    .fixedSize()
            }
            .font(.caption)
            .foregroundStyle(.secondary)
        }
        .padding(.vertical, 2)
    }

    private var tokenClasses: String {
        var classes = [("in", row.input), ("out", row.output)]
        if row.cacheRead > 0 { classes.append(("cache r", row.cacheRead)) }
        if row.cacheWrite > 0 { classes.append(("cache w", row.cacheWrite)) }
        return classes
            .map { "\($0.0) \(UsageModel.formatTokens($0.1))".replacingOccurrences(of: " ", with: "\u{00A0}") }
            .joined(separator: "   ")
    }

    private var badgeColor: Color {
        status == .unpriced ? .secondary : Theme.attention
    }
}
