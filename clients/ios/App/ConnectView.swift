import SwiftUI
import YccKit

/// Enter a base URL and token, validate via `ListProjects` (401 → "invalid
/// token"), and persist on success. Nothing is persisted unless validation
/// succeeds.
///
/// Saved profiles are offered as one-tap reconnects — after a `Disconnect` (or
/// a mid-session 401) the profile survives but its Keychain token may not, so
/// picking one prefills the form rather than silently reconnecting.
struct ConnectView: View {
    @Environment(AppModel.self) private var model

    @State private var name = ""
    @State private var baseURL = "http://"
    @State private var token = ""
    @State private var errorMessage: String?
    @State private var isConnecting = false
    @FocusState private var focus: Row?

    /// The form's text fields (focusable) and the Connect button, as scroll
    /// targets.
    private enum Row: Hashable { case name, url, token, connect }

    var body: some View {
        NavigationStack {
            ScrollViewReader { proxy in
                Form {
                    Section {
                        brandHeader
                            .listRowBackground(Color.clear)
                            .listRowInsets(EdgeInsets(top: 24, leading: 16, bottom: 20, trailing: 16))
                    }

                    if !model.store.profiles.isEmpty {
                        Section("Saved servers") {
                            ForEach(model.store.profiles) { profile in
                                Button {
                                    name = profile.name
                                    baseURL = profile.baseURL.absoluteString
                                    token = model.store.token(for: profile.id) ?? ""
                                    focus = token.isEmpty ? .token : nil
                                } label: {
                                    HStack {
                                        // Color.primary/.secondary, not the
                                        // hierarchical styles: inside a Form button
                                        // those resolve to the accent tint.
                                        VStack(alignment: .leading, spacing: 2) {
                                            Text(profile.name)
                                                .foregroundStyle(Color.primary)
                                            Text(profile.baseURL.absoluteString)
                                                .font(.caption.monospaced())
                                                .foregroundStyle(Color.secondary)
                                                .lineLimit(1)
                                                .truncationMode(.middle)
                                        }
                                        Spacer()
                                        Image(systemName: "arrow.up.left.circle")
                                            .foregroundStyle(.tint)
                                    }
                                }
                            }
                        }
                    }

                    Section {
                        TextField("Name (optional)", text: $name)
                            .textInputAutocapitalization(.never)
                            .focused($focus, equals: .name)
                            .submitLabel(.next)
                            .onSubmit { focus = .url }
                            .id(Row.name)
                        TextField("http://daemon.tailnet:7777", text: $baseURL)
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                            .keyboardType(.URL)
                            .focused($focus, equals: .url)
                            .submitLabel(.next)
                            .onSubmit { focus = .token }
                            .id(Row.url)
                        SecureField("Bearer token", text: $token)
                            .focused($focus, equals: .token)
                            .submitLabel(.go)
                            .onSubmit {
                                if isValidInput && !isConnecting { connect() }
                            }
                            .id(Row.token)
                    } header: {
                        Text("Server")
                    } footer: {
                        Text("The address of a `ycc daemon`, reachable over your tailnet or VPN, plus its bearer token.")
                    }

                    if let errorMessage {
                        Section {
                            Label(errorMessage, systemImage: "exclamationmark.triangle.fill")
                                .foregroundStyle(Theme.danger)
                                .font(.callout)
                        }
                    }

                    Section {
                        Button(action: connect) {
                            HStack {
                                Spacer()
                                if isConnecting {
                                    ProgressView()
                                } else {
                                    Text("Connect").fontWeight(.semibold)
                                }
                                Spacer()
                            }
                        }
                        .disabled(isConnecting || !isValidInput)
                        .id(Row.connect)
                    }
                    .listRowBackground(isValidInput && !isConnecting ? Theme.accentFill : Color(.tertiarySystemFill))
                    .foregroundStyle(isValidInput && !isConnecting ? Theme.onAccentFill : Color.secondary)
                }
                .frame(maxWidth: 580)
                .frame(maxWidth: .infinity)
                .background(Color(.systemGroupedBackground).ignoresSafeArea())
                // The form's own keyboard avoidance only brings the field's text
                // to the keyboard's edge, and not again when the next field's
                // keyboard is taller. Once the keyboard settles, show the whole
                // focused row; from the token field, show Connect below it too.
                .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardDidShowNotification)) { _ in
                    revealFocusedRow(proxy)
                }
                .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardDidChangeFrameNotification)) { _ in
                    revealFocusedRow(proxy)
                }
            }
            .navigationBarTitleDisplayMode(.inline)
        }
    }

    private func revealFocusedRow(_ proxy: ScrollViewProxy) {
        guard let focus else { return }
        withAnimation { proxy.scrollTo(focus == .token ? Row.connect : focus) }
    }

    /// The app's mark and a one-line explanation of what this screen is for.
    private var brandHeader: some View {
        VStack(spacing: 10) {
            YccMark(size: 76)
            Text("ycc")
                .font(.largeTitle.monospaced().weight(.bold))
            Text("Watch and steer your coding agents from anywhere.")
                .font(.subheadline)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
        }
        .frame(maxWidth: .infinity)
        .accessibilityElement(children: .combine)
    }

    private var isValidInput: Bool {
        parsedURL != nil && !token.isEmpty
    }

    private var parsedURL: URL? {
        let trimmed = baseURL.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let url = URL(string: trimmed), let scheme = url.scheme,
              scheme == "http" || scheme == "https", url.host != nil
        else { return nil }
        return url
    }

    private func connect() {
        guard let url = parsedURL else { return }
        errorMessage = nil
        isConnecting = true
        let displayName = name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            ? (url.host ?? url.absoluteString)
            : name
        Task {
            defer { isConnecting = false }
            let client = YccClient(baseURL: url, token: token)
            do {
                // Validate credentials with a real authenticated round-trip.
                _ = try await client.listProjects()
                try model.connect(name: displayName, baseURL: url, token: token)
            } catch YccError.unauthorized {
                errorMessage = "Invalid token."
            } catch let YccError.rpc(message) {
                errorMessage = message
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }
}
