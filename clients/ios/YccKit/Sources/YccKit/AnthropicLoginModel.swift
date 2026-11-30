import Foundation
import Observation
import YccProto

public protocol AnthropicLoginSource: Sendable {
    func beginAnthropicLogin(
        accountID: String, label: String, addAccount: Bool
    ) async throws -> Ycc_V1_BeginAnthropicLoginResponse
    func completeAnthropicLogin(attemptID: String, code: String) async throws -> AnthropicLoginResult
    func cancelAnthropicLogin(attemptID: String) async throws
}

/// Non-secret outcome of a completed Claude login: which account the daemon
/// saved, and any non-fatal notice (e.g. the same Claude account is already
/// connected under another name).
public struct AnthropicLoginResult: Equatable, Sendable {
    public var accountID: String
    public var label: String
    public var email: String
    public var warning: String

    public init(accountID: String = "", label: String = "", email: String = "", warning: String = "") {
        self.accountID = accountID
        self.label = label
        self.email = email
        self.warning = warning
    }

    public init(_ response: Ycc_V1_CompleteAnthropicLoginResponse) {
        self.init(
            accountID: response.accountID, label: response.label,
            email: response.email, warning: response.warning)
    }
}

/// Sensitive, transient UI state. Never put this model in AppDataCache, session
/// history, preferences, or diagnostics. Tokens are exchanged/stored by the daemon.
@MainActor
@Observable
public final class AnthropicLoginModel {
    public var code = ""
    /// The new account's display name (add mode only); the daemon derives the
    /// account id from it.
    public var label = ""
    /// The account a reconnect targets; empty means the default account, or a
    /// new one in add mode.
    public let accountID: String
    /// The reconnected account's current name, for the title only. A
    /// reconnect never sends it, so the daemon keeps the stored label.
    public let displayLabel: String
    public let addAccount: Bool
    public private(set) var authorizationURL: URL?
    public private(set) var expiresAt: Date?
    public private(set) var isBusy = false
    public private(set) var isConnected = false
    public private(set) var errorMessage: String?
    public private(set) var unauthorized = false
    /// The saved account, its email, and any non-fatal notice, once connected.
    public private(set) var connectedAccountID: String?
    public private(set) var connectedLabel: String?
    public private(set) var connectedEmail: String?
    public private(set) var connectedWarning: String?
    private var attemptID: String?
    private var generation = 0
    private let source: AnthropicLoginSource
    private let now: () -> Date

    public init(
        source: AnthropicLoginSource, accountID: String = "", displayLabel: String = "",
        addAccount: Bool = false, now: @escaping () -> Date = Date.init
    ) {
        self.source = source
        self.accountID = accountID
        self.displayLabel = displayLabel
        self.addAccount = addAccount && accountID.isEmpty
        self.now = now
    }

    /// The screen title for this login's target.
    public var title: String {
        if addAccount { return "Add Claude account" }
        if !accountID.isEmpty {
            let name = displayLabel.trimmingCharacters(in: .whitespacesAndNewlines)
            return "Reconnect \(name.isEmpty ? accountID : name)"
        }
        return "Anthropic login"
    }

    /// The label sent with a new login: the typed name in add mode, and
    /// nothing otherwise so a reconnect keeps the stored one.
    var requestLabel: String {
        addAccount ? label.trimmingCharacters(in: .whitespacesAndNewlines) : ""
    }

    public var canSubmit: Bool {
        !isBusy && attemptID != nil && !code.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    /// A new begin supersedes any earlier pending login on this daemon.
    public func begin() async -> URL? {
        guard !isBusy else { return nil }
        generation += 1
        let requestGeneration = generation
        clearAttempt()
        errorMessage = nil
        isConnected = false
        clearConnected()
        isBusy = true
        defer { if generation == requestGeneration { isBusy = false } }
        do {
            let response = try await source.beginAnthropicLogin(
                accountID: accountID, label: requestLabel, addAccount: addAccount)
            guard generation == requestGeneration else {
                try? await source.cancelAnthropicLogin(attemptID: response.attemptID)
                return nil
            }
            guard let url = URL(string: response.authorizationURL),
                  url.scheme == "https", url.host == "claude.com",
                  url.path == "/cai/oauth/authorize", url.user == nil, url.password == nil,
                  !response.attemptID.isEmpty,
                  Double(response.expiresAtUnix) > now().timeIntervalSince1970 else {
                errorMessage = "The daemon returned an invalid or expired login. Update the daemon and try again."
                try? await source.cancelAnthropicLogin(attemptID: response.attemptID)
                return nil
            }
            attemptID = response.attemptID
            authorizationURL = url
            expiresAt = Date(timeIntervalSince1970: Double(response.expiresAtUnix))
            return url
        } catch {
            guard generation == requestGeneration else { return nil }
            handle(error)
            return nil
        }
    }

    public func complete() async {
        guard !isBusy, let id = attemptID else { return }
        guard let expiresAt, now() < expiresAt else {
            errorMessage = "This login expired. Start a new login and use its new code."
            await cancel().value
            return
        }
        let pasted = code.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !pasted.isEmpty else { return }
        let requestGeneration = generation
        // Clear the sensitive field and browser URL before the RPC. Every submit
        // consumes the attempt, including ambiguous network failures: never retry it.
        clearAttempt()
        errorMessage = nil
        isBusy = true
        defer { if generation == requestGeneration { isBusy = false } }
        do {
            let result = try await source.completeAnthropicLogin(attemptID: id, code: pasted)
            guard generation == requestGeneration else { return }
            connectedAccountID = result.accountID.isEmpty ? nil : result.accountID
            connectedLabel = Self.nonEmpty(result.label)
            connectedEmail = Self.nonEmpty(result.email)
            connectedWarning = Self.nonEmpty(result.warning)
            isConnected = true
        } catch {
            guard generation == requestGeneration else { return }
            handle(error)
        }
    }

    /// Clear locally immediately; cancel only this screen's pending attempt.
    /// A late Begin response is cleaned up by its generation check above.
    @discardableResult
    public func cancel() -> Task<Void, Never> {
        let id = attemptID
        generation += 1
        clearAttempt()
        isBusy = false
        // Local invalidation must be synchronous with dismissal, not delayed
        // until an onDisappear task gets scheduled (which could open Safari late).
        return Task {
            if let id { try? await source.cancelAnthropicLogin(attemptID: id) }
        }
    }

    private func clearConnected() {
        connectedAccountID = nil
        connectedLabel = nil
        connectedEmail = nil
        connectedWarning = nil
    }

    private static func nonEmpty(_ value: String) -> String? {
        let trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : trimmed
    }

    private func clearAttempt() {
        code = ""
        attemptID = nil
        authorizationURL = nil
        expiresAt = nil
    }

    private func handle(_ error: Error) {
        if case YccError.unauthorized = error {
            unauthorized = true
        } else {
            errorMessage = (error as? YccError)?.displayMessage ?? "Login could not be completed. Check your connection and start a new login."
        }
    }
}
