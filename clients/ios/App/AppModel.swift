import Foundation
import Observation
import YccKit

/// App-wide state: owns the ``ConnectionStore`` and the active ``YccClient``.
///
/// Views flag a mid-session `.unauthorized` failure by calling
/// ``AppModel/handleUnauthorized()``, which clears the active client and drops
/// back to the connect screen — the whole app is gated on `client != nil`.
@MainActor
@Observable
final class AppModel {
    let store: ConnectionStore

    /// Per-session "seen up to here" marks driving the unread badges on the
    /// session list and drawer, synced through the active daemon. Owned here so
    /// the list model and every session view share one set of marks.
    let readMarks = SessionReadStore()

    /// Per-connection, in-memory warm start for screens the home router
    /// rebuilds on every visit (backlog, workstreams, work loop, usage, task
    /// detail, the new-session catalog), the shared project list, and the
    /// recently viewed session models (``AppDataCache/sessionModels``). Cleared
    /// on every server/credential change so one daemon's data never shows for
    /// another — clearing also stops every cached session stream.
    let dataCache = AppDataCache()

    /// The authenticated client for the active server, or `nil` when
    /// disconnected (which shows the connect screen).
    private(set) var client: YccClient? {
        didSet {
            readMarks.sync = client
            pushServerChanged()
        }
    }

    /// Keeps this install's APNs token registered with the active daemon.
    let push = PushRegistrar(device: PushPermission.deviceIdentity())

    /// A deep link awaiting consumption once the app is connected and the
    /// landing view is on screen. Set by ``handleDeepLink(_:)`` on
    /// `.onOpenURL` — including a cold-start launch URL — and cleared by the
    /// landing view after it routes to the target.
    var pendingDeepLink: DeepLink?

    /// Composer text a session screen starts with, by session id: a fork's
    /// cut turn, to edit and resend. Taken (and so cleared) by the screen.
    @ObservationIgnored private var seededDrafts: [String: String] = [:]

    func seedDraft(_ text: String, sessionID: String) {
        guard !text.isEmpty, !sessionID.isEmpty else { return }
        seededDrafts[sessionID] = text
    }

    func takeSeededDraft(sessionID: String) -> String? {
        seededDrafts.removeValue(forKey: sessionID)
    }

    /// Sessions whose pending question this client just answered, awaiting
    /// application to the (separately owned) session list.
    ///
    /// The daemon is the source of truth, but the inbox only reloads on an
    /// explicit refresh — so without this the home feed and drawer badges keep
    /// nagging about a question the user has already dealt with. The session
    /// view posts here; ``LandingView`` drains it into its list model.
    private(set) var answeredQuestionSessions: Set<String> = []

    /// Record that a session's pending question was answered from this client.
    func noteQuestionAnswered(sessionID: String) {
        guard !sessionID.isEmpty else { return }
        answeredQuestionSessions.insert(sessionID)
    }

    /// Drain the answered-question notices once they have been applied.
    func clearAnsweredQuestionNotices() {
        guard !answeredQuestionSessions.isEmpty else { return }
        answeredQuestionSessions.removeAll()
    }

    init(store: ConnectionStore = ConnectionStore()) {
        self.store = store
        // Transcript decode tasks pre-render inline markdown off the main
        // actor into MarkdownText's cache (task 0404).
        InlineMarkdownCache.registerWarmup()
        Analytics.installCatalog()
        // Restore a previously-authenticated session on launch.
        if let profile = store.activeProfile, let token = store.activeToken {
            client = YccClient(baseURL: profile.baseURL, token: token)
            // Observers do not run during init.
            readMarks.sync = client
            pushServerChanged()
        }
    }

    // MARK: - Push registration

    /// Point push registration at the active connection and register.
    private func pushServerChanged() {
        let profile = store.activeProfile
        let key = profile.map { "\($0.id.uuidString) \($0.baseURL.absoluteString)" } ?? ""
        push.setServer(source: client, key: key, name: profile?.name ?? "")
        registerPushDevice()
    }

    /// Register the device token with the active daemon if not yet done
    /// (also called when the app becomes active, retrying a failure).
    func registerPushDevice() {
        Task { await push.registerIfNeeded() }
    }

    var isConnected: Bool { client != nil }

    /// Persist a validated profile + token and mark the session authenticated.
    func connect(name: String, baseURL: URL, token: String) throws {
        let profile = try store.saveProfile(name: name, baseURL: baseURL, token: token)
        dataCache.clear()
        client = YccClient(baseURL: profile.baseURL, token: token)
    }

    /// Disconnect and return to the connect screen, keeping the saved profile.
    func disconnect() {
        store.clearActive()
        dataCache.clear()
        client = nil
    }

    /// Called when any RPC fails with ``YccError/unauthorized`` mid-session:
    /// drop the client so the UI returns to the connect screen.
    func handleUnauthorized() {
        dataCache.clear()
        client = nil
        store.clearActive()
    }

    // MARK: - Deep links

    /// Handle a `ycc://` deep link from `.onOpenURL` (warm start) or a cold-start
    /// launch URL. A link with `?server=<name>` first best-effort switches to
    /// the saved profile named `<name>` (if it exists, has a stored token and
    /// is not already active); the parsed link is then held in ``pendingDeepLink`` for the
    /// landing view to consume once connected. Unrecognised URLs are ignored.
    func handleDeepLink(_ url: URL) {
        guard let link = DeepLink(url: url) else { return }
        // Pushes always name their server; re-selecting the active profile
        // would rebuild the client and clear the caches the link resolves with.
        if let server = link.server, store.activeProfile?.name != server || client == nil {
            selectProfile(named: server)
        }
        pendingDeepLink = link
    }

    /// Switch the active server to the saved profile named `name`, rebuilding the
    /// client from its Keychain token. No-op (returns `false`) when no such
    /// profile exists or it has no stored token — the pending deep link then
    /// resolves against whatever server is already active.
    @discardableResult
    func selectProfile(named name: String) -> Bool {
        guard let profile = store.profiles.first(where: { $0.name == name }),
              let token = store.token(for: profile.id) else {
            return false
        }
        store.selectProfile(profile.id)
        dataCache.clear()
        client = YccClient(baseURL: profile.baseURL, token: token)
        return true
    }
}
