import SwiftUI
import YccKit
import YccProto

/// What a Claude login sheet targets: the default account, a named account to
/// reconnect, or a new account for the pool.
struct ClaudeLoginTarget: Identifiable {
    var accountID = ""
    var displayLabel = ""
    var addAccount = false

    var id: String { addAccount ? "add" : "reconnect:\(accountID)" }
}

/// The account an editor sheet opens on.
struct SubscriptionAccountEditorTarget: Identifiable {
    let account: Ycc_V1_SubscriptionAccount
    var id: String { "\(account.provider):\(account.id)" }
}

extension SubscriptionPoolStatus {
    var color: Color {
        switch tone {
        case .live: return Theme.live
        case .warning: return Theme.attention
        case .danger: return Theme.danger
        case .muted: return Color.secondary
        }
    }
}

/// The settings screen's Claude subscription accounts: each account's routing
/// state and 7-day bounds, opening an editor on tap, plus an add/connect row.
struct ClaudeSubscriptionsSection: View {
    let model: SubscriptionAccountsModel
    let onEdit: @MainActor (Ycc_V1_SubscriptionAccount) -> Void
    let onLogin: @MainActor (ClaudeLoginTarget) -> Void

    var body: some View {
        Section {
            if let message = model.errorMessage {
                Label(message, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(Theme.attention)
                    .font(.callout)
            }
            if !model.hasLoaded && model.accounts.isEmpty {
                HStack(spacing: 8) {
                    ProgressView()
                    Text("Loading accounts…")
                        .foregroundStyle(Color.secondary)
                }
            }
            ForEach(model.accounts, id: \.id) { account in
                Button {
                    onEdit(account)
                } label: {
                    SubscriptionAccountRow(account: account)
                }
                .accessibilityHint("Edit name, limits, and login")
            }
            Button {
                onLogin(model.accounts.isEmpty ? ClaudeLoginTarget() : ClaudeLoginTarget(addAccount: true))
            } label: {
                Label(
                    model.accounts.isEmpty ? "Connect Claude…" : "Add Claude account…",
                    systemImage: model.accounts.isEmpty ? "key.fill" : "plus")
            }
        } header: {
            Text("Claude subscriptions")
        } footer: {
            Text("Higher-priority accounts are used first; equal priorities share sessions round-robin. At an account’s 7-day soft limit new sessions go elsewhere; at its hard limit running ones move too.")
        }
    }
}

/// One account in the settings list: name, status pill, identity caption, and
/// a bounds/leases summary.
struct SubscriptionAccountRow: View {
    let account: Ycc_V1_SubscriptionAccount

    var body: some View {
        HStack(spacing: 8) {
            VStack(alignment: .leading, spacing: 3) {
                HStack(spacing: 8) {
                    Text(account.displayName)
                        .foregroundStyle(Color.primary)
                        .lineLimit(1)
                    StatusWord(text: account.status.label, color: account.status.color, live: account.status == .active)
                }
                if !identity.isEmpty {
                    Text(identity)
                        .font(.caption)
                        .foregroundStyle(Color.secondary)
                        .lineLimit(1)
                }
                Text(details)
                    .font(.caption)
                    .foregroundStyle(Color.secondary)
                    .monospacedDigit()
                if let note {
                    Text(note)
                        .font(.caption2)
                        .foregroundStyle(account.status.color)
                        .lineLimit(2)
                }
            }
            Spacer(minLength: 4)
            Image(systemName: "chevron.right")
                .font(.caption.weight(.semibold))
                .foregroundStyle(Color(.tertiaryLabel))
                .accessibilityHidden(true)
        }
        .contentShape(Rectangle())
        .padding(.vertical, 1)
    }

    /// The id (when a label hides it) and the account email.
    private var identity: String {
        [account.displayName != account.id ? account.id : "", account.email]
            .filter { !$0.isEmpty }
            .joined(separator: " · ")
    }

    private var details: String {
        var parts: [String] = []
        if account.priority != 0 {
            parts.append("Priority \(account.priority)")
        }
        parts.append(account.limitsSummary)
        if account.activeLeases > 0 {
            parts.append(account.activeLeases == 1 ? "1 session" : "\(account.activeLeases) sessions")
        }
        return parts.joined(separator: " · ")
    }

    /// The daemon's routing note, or when a cooldown ends.
    private var note: String? {
        guard account.status != .active else { return nil }
        if account.status == .cooldown, account.cooldownUntilUnix > 0 {
            let until = Date(timeIntervalSince1970: TimeInterval(account.cooldownUntilUnix))
            return "Cooling down until \(until.formatted(date: .omitted, time: .shortened))"
        }
        return account.statusMessage.isEmpty ? nil : account.statusMessage
    }
}

/// Edit one Claude account: its label, enabled state, and 7-day soft/hard
/// limits; reconnect its login or remove it.
struct SubscriptionAccountEditorView: View {
    @Environment(\.dismiss) private var dismiss
    let model: SubscriptionAccountsModel
    let client: YccClient
    let accountID: String
    /// Called after the account was saved, reconnected, or removed.
    let onChanged: @MainActor () -> Void
    @State private var draft: SubscriptionAccountDraft
    @State private var confirmRemoval = false
    @State private var showReconnect = false

    init(
        model: SubscriptionAccountsModel, client: YccClient,
        account: Ycc_V1_SubscriptionAccount, onChanged: @escaping @MainActor () -> Void
    ) {
        self.model = model
        self.client = client
        self.accountID = account.id
        self.onChanged = onChanged
        _draft = State(initialValue: SubscriptionAccountDraft(account))
    }

    private var account: Ycc_V1_SubscriptionAccount? { model.account(id: accountID) }

    private var isDirty: Bool {
        guard let account else { return false }
        return draft.isDirty(comparedTo: account)
    }

    var body: some View {
        Form {
            if let message = model.errorMessage {
                Section {
                    Label(message, systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(Theme.danger)
                        .font(.callout)
                }
            }
            if let account {
                statusSection(account)
            }
            Section {
                LabeledContent("Label") {
                    TextField("Label", text: $draft.label, prompt: Text(accountID))
                        .textInputAutocapitalization(.words)
                        .autocorrectionDisabled()
                        .multilineTextAlignment(.trailing)
                }
                Toggle("Enabled", isOn: $draft.isEnabled)
            } header: {
                Text("Account")
            } footer: {
                Text("A disabled account takes no new sessions; its login is kept.")
            }
            Section {
                LabeledContent("Priority") {
                    TextField("0", text: $draft.priority)
                        .keyboardType(.numbersAndPunctuation)
                        .multilineTextAlignment(.trailing)
                        .monospacedDigit()
                        .frame(maxWidth: 96)
                }
                if let problem = draft.priorityProblem {
                    Label(problem, systemImage: "exclamationmark.circle")
                        .font(.caption)
                        .foregroundStyle(Theme.danger)
                }
            } header: {
                Text("Routing")
            } footer: {
                Text("Higher priority accounts are used first; accounts with the same priority round-robin. Leave empty or 0 for default.")
            }
            Section {
                limitField("7-day soft limit", text: $draft.softLimit)
                limitField("7-day hard limit", text: $draft.hardLimit)
                if let problem = draft.limitsProblem {
                    Label(problem, systemImage: "exclamationmark.circle")
                        .font(.caption)
                        .foregroundStyle(Theme.danger)
                }
            } header: {
                Text("Limits (% of 7-day allowance)")
            } footer: {
                Text("At the soft limit new sessions go to your other accounts; at the hard limit running sessions move too. Leave empty or 0 for no limit.")
            }
            Section {
                Button {
                    showReconnect = true
                } label: {
                    Label("Reconnect…", systemImage: "key.fill")
                }
            } footer: {
                Text("Sign in again, for example after the login expired. The name, limits, and enabled state are kept.")
            }
            Section {
                Button(role: .destructive) {
                    confirmRemoval = true
                } label: {
                    Label("Remove account", systemImage: "trash")
                        .foregroundStyle(Theme.danger)
                }
            }
        }
        .navigationTitle(account?.displayName ?? accountID)
        .navigationBarTitleDisplayMode(.inline)
        .disabled(model.isApplying)
        .toolbar {
            ToolbarItem(placement: .cancellationAction) {
                Button("Cancel") {
                    model.clearError()
                    dismiss()
                }
            }
            ToolbarItem(placement: .confirmationAction) {
                Button("Save") { Task { await save() } }
                    .disabled(!isDirty || draft.problem != nil || model.isApplying)
            }
        }
        .onAppear { model.clearError() }
        // The model is shared with the settings list: an error from this
        // editor must not linger there once the sheet closes.
        .onDisappear { model.clearError() }
        .alert("Remove Claude account?", isPresented: $confirmRemoval) {
            Button("Remove", role: .destructive) { Task { await remove() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Delete “\(account?.displayName ?? accountID)” and its stored login from the daemon? Its name and limits are removed too. You can add it again by signing in.")
        }
        .sheet(isPresented: $showReconnect) {
            NavigationStack {
                AnthropicLoginView(
                    client: client, accountID: accountID,
                    displayLabel: account?.displayName ?? accountID,
                    onConnected: onChanged)
            }
            .trackedView("anthropic_login")
        }
    }

    private func statusSection(_ account: Ycc_V1_SubscriptionAccount) -> some View {
        Section {
            LabeledContent("Status") {
                StatusWord(text: account.status.label, color: account.status.color, live: account.status == .active)
            }
            if !account.statusMessage.isEmpty {
                Text(account.statusMessage)
                    .font(.caption)
                    .foregroundStyle(Color.secondary)
            }
            if !account.email.isEmpty {
                LabeledContent("Email", value: account.email)
            }
            LabeledContent("Account id", value: account.id)
            if account.activeLeases > 0 {
                LabeledContent("Active sessions", value: "\(account.activeLeases)")
            }
        }
    }

    private func limitField(_ title: String, text: Binding<String>) -> some View {
        LabeledContent(title) {
            HStack(spacing: 2) {
                TextField("off", text: text)
                    .keyboardType(.decimalPad)
                    .multilineTextAlignment(.trailing)
                    .monospacedDigit()
                    .frame(maxWidth: 80)
                Text("%")
                    .foregroundStyle(Color.secondary)
            }
        }
    }

    private func save() async {
        if await model.save(draft, for: accountID) {
            Analytics.action("settings.subscription.save")
            onChanged()
            dismiss()
        }
    }

    private func remove() async {
        if await model.remove(id: accountID) {
            onChanged()
            dismiss()
        }
    }
}
