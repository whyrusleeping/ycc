import SwiftUI
import YccKit

/// Browser-and-paste flow using Anthropic's registered callback page. The code
/// goes directly to a dedicated RPC, never the chat composer or a session event.
/// It (re)connects the default Claude account, reconnects a named one
/// (`accountID`), or adds a new named account to the daemon's pool.
struct AnthropicLoginView: View {
    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @Environment(\.openURL) private var openURL
    @State private var model: AnthropicLoginModel
    @State private var browserError: String?
    @State private var isClosing = false
    private let onConnected: @MainActor () -> Void

    init(
        client: YccClient, accountID: String = "", displayLabel: String = "",
        addAccount: Bool = false, onConnected: @escaping @MainActor () -> Void = {}
    ) {
        _model = State(initialValue: AnthropicLoginModel(
            source: client, accountID: accountID, displayLabel: displayLabel, addAccount: addAccount))
        self.onConnected = onConnected
    }

    var body: some View {
        Form {
            if model.isConnected {
                Section {
                    Label(connectedTitle, systemImage: "checkmark.circle.fill")
                        .foregroundStyle(Theme.live)
                        .symbolRenderingMode(.monochrome)
                    if let email = model.connectedEmail {
                        LabeledContent("Signed in as", value: email)
                    }
                    Text("Credentials were saved on the daemon. Existing Anthropic OAuth models will use them on their next request. No model settings were changed and no work loop was restarted.")
                    Text("You can close this screen and start the work loop when you’re ready.")
                }
                if let warning = model.connectedWarning {
                    Section {
                        Label(String(warning.prefix(1)).uppercased() + warning.dropFirst(), systemImage: "exclamationmark.triangle.fill")
                            .foregroundStyle(Theme.attention)
                        Text("To grow the pool, reconnect with a different Claude account, or remove one of the two in Settings.")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
            } else {
                Section {
                    Text("Sign in with your Claude subscription in the browser, then return here and paste the full code shown on Anthropic’s page (code#state).")
                    Text(targetDescription)
                        .foregroundStyle(.secondary)
                    if model.addAccount {
                        TextField("Account name (e.g. Work, Personal 2)", text: $model.label)
                            .textInputAutocapitalization(.words)
                            .autocorrectionDisabled()
                            .disabled(model.isBusy)
                    }
                    Button(model.authorizationURL == nil ? "Sign in to Anthropic" : "Start a new login") {
                        browserError = nil
                        Task {
                            if let url = await model.begin(), !isClosing { openBrowser(url) }
                        }
                    }
                    .disabled(model.isBusy)
                }
                if let url = model.authorizationURL {
                    Section("Finish login") {
                        Button("Reopen Anthropic sign-in page") { openBrowser(url) }
                        SecureField("Paste code#state", text: $model.code)
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                        Button("Complete login") { Task { await model.complete() } }
                            .disabled(!model.canSubmit)
                        if let expires = model.expiresAt {
                            Text("Login expires at \(expires.formatted(date: .omitted, time: .shortened)). Use a new login if it expires.")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        }
                    }
                }
                if model.isBusy {
                    Section {
                        ProgressView("Contacting daemon…")
                        Text("You can close this screen while waiting. If you already submitted a code, the daemon may still finish saving the login.")
                            .font(.caption)
                    }
                }
                if let error = model.errorMessage ?? browserError {
                    Section {
                        Label(error, systemImage: "exclamationmark.triangle")
                            .foregroundStyle(Theme.attention)
                        Text("If completion was interrupted, the daemon may have saved the login. You can try your work again, or start a new login. Never reuse a submitted code.")
                            .font(.caption)
                    }
                }
            }
        }
        .navigationTitle(model.title)
        .toolbar {
            ToolbarItem(placement: .cancellationAction) {
                Button(model.isConnected ? "Done" : "Cancel") {
                    isClosing = true
                    model.cancel()
                    dismiss()
                }
            }
        }
        .onDisappear {
            isClosing = true
            model.cancel()
        }
        .onChange(of: model.unauthorized) { _, unauthorized in
            if unauthorized { app.handleUnauthorized() }
        }
        .onChange(of: model.isConnected) { _, connected in
            if connected { onConnected() }
        }
    }

    private var connectedTitle: String {
        guard model.addAccount || !model.accountID.isEmpty else { return "Anthropic connected" }
        let name = model.connectedLabel ?? model.connectedAccountID ?? ""
        return name.isEmpty ? "Claude account connected" : "Connected “\(name)”"
    }

    private var targetDescription: String {
        if model.addAccount {
            return "This adds another Claude subscription to the daemon’s pool. New sessions are spread across your accounts, and an account at its 7-day limit hands work to the others. Access and refresh tokens stay on the daemon."
        }
        if !model.accountID.isEmpty {
            return "This replaces the login for this account only. Its name, limits, and enabled state are kept. Access and refresh tokens stay on the daemon."
        }
        return "This replaces the shared Anthropic subscription login for all projects on this daemon. Access and refresh tokens stay on the daemon."
    }

    private func openBrowser(_ url: URL) {
        openURL(url) { accepted in
            if !accepted { browserError = "Could not open the browser. Try reopening the sign-in page." }
        }
    }
}
