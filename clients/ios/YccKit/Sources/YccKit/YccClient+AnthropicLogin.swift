import Connect
import YccProto

extension YccClient: AnthropicLoginSource {
    /// Start a daemon-owned Claude subscription login. With no arguments this
    /// (re)connects the default account; `accountID` reconnects a named one,
    /// and `addAccount` saves a new account whose id the daemon derives from
    /// `label`.
    public func beginAnthropicLogin(
        accountID: String = "", label: String = "", addAccount: Bool = false
    ) async throws -> Ycc_V1_BeginAnthropicLoginResponse {
        var request = Ycc_V1_BeginAnthropicLoginRequest()
        request.accountID = accountID
        request.label = label
        request.addAccount = addAccount
        let response = await generated.beginAnthropicLogin(request: request)
        switch response.result {
        case .success(let message): return message
        case .failure(let error): throw Self.loginError(error)
        }
    }

    @discardableResult
    public func completeAnthropicLogin(attemptID: String, code: String) async throws -> AnthropicLoginResult {
        var request = Ycc_V1_CompleteAnthropicLoginRequest()
        request.attemptID = attemptID
        request.code = code
        // The daemon bounds the exchange at 30s; use the longer transport deadline.
        let response = await generatedBulk.completeAnthropicLogin(request: request)
        switch response.result {
        case .success(let message): return AnthropicLoginResult(message)
        case .failure(let error): throw Self.loginError(error)
        }
    }

    public func cancelAnthropicLogin(attemptID: String) async throws {
        var request = Ycc_V1_CancelAnthropicLoginRequest()
        request.attemptID = attemptID
        let response = await generated.cancelAnthropicLogin(request: request)
        if case .failure(let error) = response.result { throw Self.loginError(error) }
    }

    private static func loginError(_ error: ConnectError) -> YccError {
        if error.code == .unimplemented {
            return .rpc(message: "This daemon does not support phone login yet. Update the daemon and try again.")
        }
        return map(error)
    }
}

extension YccClient: SubscriptionAccountsSource {
    /// Subscription accounts with their live routing state. An empty
    /// `provider` lists every provider's accounts.
    public func listSubscriptionAccounts(provider: String = "") async throws -> [Ycc_V1_SubscriptionAccount] {
        var request = Ycc_V1_ListSubscriptionAccountsRequest()
        request.provider = provider
        let response = await generated.listSubscriptionAccounts(request: request)
        switch response.result {
        case .success(let message): return message.accounts
        case .failure(let error): throw Self.accountsError(error)
        }
    }

    /// Change an account's label, enabled state, priority or 7-day bounds. `nil`
    /// fields keep their stored values; a limit of 0 clears it.
    public func updateSubscriptionAccount(
        provider: String, id: String, label: String? = nil, disabled: Bool? = nil,
        softLimit: Double? = nil, hardLimit: Double? = nil, priority: Int32? = nil
    ) async throws -> Ycc_V1_SubscriptionAccount {
        var request = Ycc_V1_UpdateSubscriptionAccountRequest()
        request.provider = provider
        request.id = id
        if let label { request.label = label }
        if let disabled { request.disabled = disabled }
        if let softLimit { request.softLimit = softLimit }
        if let hardLimit { request.hardLimit = hardLimit }
        if let priority { request.priority = priority }
        let response = await generated.updateSubscriptionAccount(request: request)
        switch response.result {
        case .success(let message): return message.account
        case .failure(let error): throw Self.accountsError(error)
        }
    }

    /// Delete an account's stored credentials and its settings.
    public func removeSubscriptionAccount(provider: String, id: String) async throws {
        var request = Ycc_V1_RemoveSubscriptionAccountRequest()
        request.provider = provider
        request.id = id
        let response = await generated.removeSubscriptionAccount(request: request)
        if case .failure(let error) = response.result { throw Self.accountsError(error) }
    }

    private static func accountsError(_ error: ConnectError) -> YccError {
        if error.code == .unimplemented {
            return .rpc(message: "This daemon does not manage subscription accounts yet. Update the daemon and try again.")
        }
        return map(error)
    }
}
