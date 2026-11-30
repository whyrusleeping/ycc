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
                ForEach(model.subscriptionAccounts, id: \.accountIdentity) { account in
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
                Text(account.accountTitle)
                    .font(.subheadline.weight(.semibold))
                    .lineLimit(1)
                if !account.plan.isEmpty {
                    Text(account.plan.capitalized)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
                Spacer(minLength: 4)
                if loading {
                    ProgressView()
                        .controlSize(.mini)
                        .unredacted()
                } else {
                    HStack(spacing: 8) {
                        if let badge = account.poolBadge {
                            StatusWord(text: badge.label, color: badge.color)
                        }
                        if account.state != "fresh" {
                            Text(account.state)
                                .font(.caption2.monospaced().weight(.medium))
                                .foregroundStyle(account.state == "stale" ? Theme.attention : Color.secondary)
                        }
                    }
                }
            }
            if let detail = Self.accountDetail(account) {
                Text(detail)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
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
                    subscriptionWindow(window, marks: account.capMarks(for: window))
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

    /// The account email and its live session count, when either is known.
    private static func accountDetail(_ account: Ycc_V1_SubscriptionUsageAccount) -> String? {
        var parts: [String] = []
        if !account.email.isEmpty { parts.append(account.email) }
        if account.activeLeases > 0 {
            parts.append(account.activeLeases == 1 ? "1 active session" : "\(account.activeLeases) active sessions")
        }
        return parts.isEmpty ? nil : parts.joined(separator: " · ")
    }

    private func subscriptionWindow(
        _ window: Ycc_V1_SubscriptionUsageWindow, marks: SubscriptionCapMarks?
    ) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack {
                Text(window.label)
                Spacer()
                Text(String(format: "%.0f%% used", window.usedPercent))
                    .monospacedDigit()
            }
            .font(.caption)
            ProgressView(value: min(max(window.usedPercent, 0), 100), total: 100)
                .tint(Self.windowTint(window, marks: marks))
                .overlay {
                    if let marks { CapMarkers(marks: marks) }
                }
            if window.resetsAtUnix > 0 || marks != nil {
                HStack(alignment: .firstTextBaseline) {
                    if window.resetsAtUnix > 0 {
                        Text("Resets \(Date(timeIntervalSince1970: TimeInterval(window.resetsAtUnix)), style: .relative)")
                    }
                    Spacer(minLength: 8)
                    if let marks {
                        Text(marks.legend)
                            .monospacedDigit()
                    }
                }
                .font(.caption2)
                .foregroundStyle(.secondary)
            }
        }
    }

    /// The bar's colour. With caps, they set the thresholds: past the hard
    /// cap it reads as danger, past the soft cap as attention. Without caps,
    /// 90% used reads as attention.
    private static func windowTint(_ window: Ycc_V1_SubscriptionUsageWindow, marks: SubscriptionCapMarks?) -> Color {
        let used = window.usedPercent / 100
        guard let marks else {
            return window.usedPercent >= 90 ? Theme.attention : .accentColor
        }
        if marks.hard > 0 && used >= marks.hard { return Theme.danger }
        if marks.soft > 0 && used >= marks.soft { return Theme.attention }
        return .accentColor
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

/// Soft and hard cap ticks laid over a 7-day allowance bar. An overlay, so it
/// never changes the bar's layout.
private struct CapMarkers: View {
    let marks: SubscriptionCapMarks

    var body: some View {
        GeometryReader { geometry in
            if marks.soft > 0 {
                tick(at: marks.soft, color: Theme.attention, in: geometry.size)
            }
            if marks.hard > 0 {
                tick(at: marks.hard, color: Theme.danger, in: geometry.size)
            }
        }
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }

    private func tick(at fraction: Double, color: Color, in size: CGSize) -> some View {
        let x = min(max(size.width * fraction, 1), max(size.width - 1, 1))
        // A halo in the row's background colour keeps a tick visible where
        // the bar's fill already has the tick's colour.
        return RoundedRectangle(cornerRadius: 1)
            .fill(color)
            .frame(width: 2, height: size.height + 6)
            .padding(1)
            .background(
                RoundedRectangle(cornerRadius: 2)
                    .fill(Color(.secondarySystemGroupedBackground)))
            .position(x: x, y: size.height / 2)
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
