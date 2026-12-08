import SwiftUI
import UIKit
import YccKit
import YccProto

/// Read-only-plus-interactive session transcript feed projected from the event
/// log. Live sessions
/// stream via `Subscribe`; persisted sessions load once via
/// `GetSessionTranscript`. The heavy lifting (folding, reconnect, actions) lives
/// in ``SessionViewModel``; this view is a thin renderer.
///
/// Interactions: a sticky input bar (`SendInput`), an answer sheet
/// for `ask_user` (`AnswerQuestion`/`AnswerQuestions`), and an overflow menu for
/// interrupt/resume/stop. Chrome (banners) reflects the derived session phase.
struct SessionView: View {
    @Environment(AppModel.self) private var app
    @Environment(HomeRouter.self) private var router
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.isCompactDetailBar) private var compactDetailToolbar
    @Environment(\.isTwoPaneSidebarOpen) private var sidebarBeside

    @State private var model: SessionViewModel
    @State private var composerFocused = false
    @State private var requestComposerFocus = false
    /// The composer's caret while focused (drives `#123` task mentions).
    @State private var composerCaret: Int?
    /// The backlog `#123` mentions suggest from, loaded on the first one.
    @State private var mentions: TaskMentionModel
    /// Keyboard overlap for manual avoidance of the bottom chrome — see
    /// KeyboardObserver for why the automatic keyboard safe area is not used.
    @StateObject private var keyboard = KeyboardObserver()
    /// Whether new content should keep the feed pinned to its newest row. The
    /// bottom marker can disappear briefly when the keyboard/composer changes the
    /// viewport or a streaming row grows, neither of which is a user request to
    /// stop following.
    @State private var isFollowingLatest = true
    /// Paging is explicit scrollback intent. Stale geometry/drag callbacks must
    /// not re-enable follow until a fresh drag or Jump to latest.
    @State private var isBrowsingEarlier = false
    @State private var historyAnchor: String?
    /// Keys of folded activity runs the reader has expanded (``TranscriptBlocks``).
    @State private var expandedActivityRuns: Set<String> = []
    @State private var didRunInitialPin = false
    /// This device's read mark as of opening the session, captured before
    /// viewing it advances the mark. The initial pin uses it to open an unread
    /// session at the agent's newest reply instead of the live edge.
    @State private var openReadMark: String?
    /// The transcript is the visible screen (not covered by a pushed diff or
    /// task): what loads into it counts as read (see `markRead`).
    @State private var isOnScreen = false
    /// Set when the initial pin ran over a cached transcript that had not yet
    /// caught up with the daemon (the model's ``SessionViewModel/resumeCatchUpCount``
    /// at that moment): the unread reply may only arrive with the catch-up.
    @State private var unreadRecheckAfterCatchUp: Int?
    /// User drags opt out of follow mode while the follow-state reconciler
    /// resumes it once the live edge is visible and dragging has gone quiet.
    /// Corrective scrolls keep a following transcript pinned through late layout.
    @State private var isDraggingTranscript = false
    /// Tracks scroll intent without invalidating the view on every movement. The
    /// raw drag flag can remain set when ScrollView swallows the gesture's
    /// `onEnded`; the reconciler treats it as stale after a short interval.
    /// `sawLiveEdge` preserves that the user reached the bottom if streaming growth
    /// moves the marker away before a quiet-period reconciler gets to run.
    private final class DragActivity {
        var last = Date.distantPast
        var watchdogScheduled = false
        var sawLiveEdge = false
        var lastTopY = CGFloat.nan
        /// A scroll-triggered earlier-page load is queued for the next turn.
        var autoLoadQueued = false
    }
    @State private var dragActivity = DragActivity()
    /// The content's width, which caps the title's (see `titleLabel`).
    @State private var contentWidth: CGFloat = 0
    /// The screen's bottom safe-area inset, below the bottom chrome.
    @State private var bottomInset: CGFloat = 0
    /// Geometry measured during layout. Nothing in `body` reads these, so they
    /// deliberately live outside view state: they are written from preference
    /// and GeometryReader callbacks, which run mid-layout, and a `@State` write
    /// there forces a second update pass in the same frame. That pass re-emits
    /// the bottom preference and re-fires `onChange(of: transcriptRevision)`
    /// if a streamed event landed in between — the "tried to update multiple
    /// times per frame" runtime warnings.
    private final class TranscriptGeometry {
        /// Whether the transcript's bottom marker is inside the viewport. This is
        /// measured geometrically: rows live in an eager VStack, so
        /// onAppear/onDisappear describes mounting, not viewport visibility.
        var latestVisible = true
        /// Bottom geometry observed after initial replay (nil until laid out).
        var initialBottomY: CGFloat?
        /// Current transcript viewport height. Keyboard and multiline-composer
        /// changes resize this even when the row data itself does not change.
        var viewportHeight: CGFloat = 0
        /// The bottom marker's latest reported position.
        var bottomY: CGFloat?

        /// A resize re-judges ``latestVisible`` against the last bottom
        /// position: a reopened short transcript reports that position once,
        /// before its viewport is measured, and never moves again, which
        /// would otherwise leave the live edge counted as off screen.
        func setViewportHeight(_ height: CGFloat) {
            viewportHeight = height
            if let bottomY { latestVisible = bottomY <= height + 8 }
        }
    }
    @State private var measured = TranscriptGeometry()
    /// Monotonic token used to coalesce the many scroll requests generated by a
    /// streaming turn into one post-layout jump, without overlapping animations.
    /// A reference box rather than view state: the revision `onChange` fires
    /// once per streamed event — often several per frame — and writing view
    /// state there trips "onChange action tried to update multiple times per
    /// frame".
    private final class ScrollToken {
        var value = 0
        /// A post-layout jump is queued but has not run yet. Further requests
        /// before it runs are redundant: it scrolls to whatever the bottom is by
        /// then. Skipping them avoids one forced layout flush per streamed event.
        var pending = false
    }
    @State private var scrollToken = ScrollToken()
    /// The transcript's scroll view, for hardware-keyboard scrolling.
    @State private var transcriptScroller = ScrollViewHandle()
    /// Draft text and pictures in the input bar. The picker/thumbnail
    /// affordances themselves live in `PictureComposer.swift`, shared with the
    /// new-session composer.
    @State private var draft = ""
    @State private var pictures: [DraftPicture] = []
    @State private var loadingPictures = false
    /// Pulsed true for one runloop turn right after a send. UIKit commits a
    /// pending autocorrection *after* the send action returns and writes the
    /// corrected string back into the binding, which is why a composer that was
    /// just cleared sometimes still shows the message that was sent. Turning
    /// autocorrection off for a beat makes UIKit discard that pending correction
    /// instead of committing it (see `send()`).
    @State private var suppressAutocorrect = false
    /// Whether the answer sheet is shown (decoupled from `pendingQuestion` so a
    /// swipe-dismiss can hide it while the pending gate persists — reopen via the
    /// banner).
    @State private var showQuestionSheet = false
    /// Whether the answer sheet's content is actually in a window (reported by
    /// ``WindowPresenceProbe``). `showQuestionSheet` alone can stay true for a
    /// presentation UIKit never put on screen — one requested as the app woke
    /// from the background — which hid both the sheet and the banner.
    @State private var questionSheetOnScreen = false
    /// Bumped by every answer-sheet request, so a newer one (or a closed gate)
    /// supersedes a request still waiting to present.
    @State private var questionSheetRequest = 0
    /// A question whose presentation was skipped while the scene was inactive.
    @State private var questionSheetOnActive: String?
    /// Uptime when the scene last became active; presentation waits it out.
    @State private var activeSince: TimeInterval = 0
    /// The question the sheet last showed. Answering closes the gate
    /// optimistically while the sheet is still animating away; keep rendering
    /// the question until it is gone instead of flashing an empty sheet.
    @State private var sheetQuestion: SessionProjection.PendingQuestion?
    /// Whether the destructive stop confirmation is shown.
    @State private var showStopConfirm = false
    /// The same confirmation opened from the composer's stop button, anchored
    /// there so its popover points at the button.
    @State private var showInlineStopConfirm = false
    /// Whether the per-session settings sheet is shown.
    @State private var showSettings = false
    /// Presents the per-session usage sheet.
    @State private var showSessionUsage = false
    /// Presents the session activity (agents / jobs) sheet.
    @State private var showActivity = false
    /// A commit to drill into via the diff viewer (set by tapping a commit row).
    @State private var commitTarget: CommitDiffTarget?
    @State private var workingChangesTarget: WorkingChangesTarget?
    /// Presents the file browser rooted at this session's workspace.
    @State private var showFiles = false
    /// The daemon-wide and this project's quick replies (empty: the swipe
    /// menu offers only its actions, e.g. against a daemon without them).
    @State private var quickReplies: [QuickReplyChoice] = []
    /// The composer's Photos picker is up (its button, or the swipe menu).
    @State private var showPicturePicker = false
    /// The new-session composer, opened from the swipe menu.
    @State private var showNewSession = false
    /// The project's notice board while a question is pending (session
    /// coordination): its active notices show in the answer sheet.
    @State private var coordination: CoordinationModel?
    /// A picked quick reply waiting out its undo window before it is sent.
    @State private var pendingQuickReply: PendingQuickReply?
    private struct PendingQuickReply: Equatable {
        let id = UUID()
        let choice: QuickReplyChoice
        let via: UsageAnalytics.Via
    }
    private static let quickReplyUndoSeconds: Double = 1
    /// This screen's claim on the (possibly cached) model: the model streams
    /// while some screen presents it and parks when the last one really
    /// leaves. Created on first appearance, never in `init` (which SwiftUI
    /// may run and discard many times).
    @State private var presentation: SessionPresentation?
    /// Earlier pages are loading to reach ``focusRowID``.
    @State private var isSeekingRow = false
    /// Why the transcript could not open at ``focusRowID``, shown briefly.
    @State private var rowSeekNotice: String?
    /// The row a search hit opened at, marked briefly once scrolled to.
    @State private var flashRowID: String?
    /// The transcript was opened at ``focusRowID`` and the reader has not
    /// moved since (no drag, no Jump to latest).
    @State private var holdsFocusRow = false
    /// Bumped by the header's "Opening prompt" action; the transcript stage,
    /// which owns the scroll proxy, runs the jump.
    @State private var openingPromptRequest = 0
    @State private var openingPromptJump: Task<Void, Never>?
    /// Earlier pages are loading to reach the opening prompt.
    @State private var isSeekingOpeningPrompt = false
    /// The opening prompt the header jumped to, held until the reader moves
    /// (a drag or Jump to latest), so a cached transcript's revalidating
    /// snapshot that drops it is paged back to it.
    @State private var heldOpeningPromptRowID: String?
    /// Which history seek (a search hit's or the header's) may still move
    /// the transcript: each new seek, and Jump to latest, takes it over.
    private final class SeekOwner { var current = 0 }
    @State private var seekOwner = SeekOwner()
    /// A focused task opened from the header's long-press menu.
    @State private var taskTarget: HeaderTaskTarget?
    /// Titles of the focused tasks, for the header menu's entries.
    @State private var taskTitles: [String: String] = [:]

    private let client: YccClient
    private let sessionList: SessionListModel?
    @State private var fallbackFollowUp = false
    /// A `ForkSession` call is in flight (one fork per tap).
    @State private var isForking = false
    @State private var isUpdatingFollowUp = false
    /// The app's session-model cache (nil: never cached).
    private let models: SessionModelCache?
    /// Whether the navigation source listed the session as live (a hint).
    private let listedLive: Bool
    private let project: String
    private let sessionID: String
    /// The display name carried in from the list, so the pushed screen is
    /// identifiable before (or without) any event arriving.
    private let title: String
    /// A row to open at instead of the latest one (a session search hit).
    private let focusRowID: String?
    /// Focused task ids the navigation source already knew (a search hit).
    private let focusTasks: [String]
    private static let bottomAnchor = "transcript-bottom"
    private static let transcriptCoordinateSpace = "transcript-scroll"
    /// The widest the transcript and the input bar below it get (about 720 pt
    /// of text inside the transcript's 16 pt margins), centred, so lines stay
    /// readable on a wide display. Phones are narrower and never reach it.
    private static let columnWidth: CGFloat = 752
    private static let dragQuietPeriod: TimeInterval = 0.35
    private static let dragActivityStalePeriod: TimeInterval = 1.0
    /// How close to the top of the mounted history (points) scrolling must
    /// come before the earlier page loads by itself — about where the Load
    /// earlier row comes into view, so restoring the reading anchor to the
    /// top barely moves the rows.
    private static let autoLoadEarlierReach: CGFloat = 80
    init(
        client: YccClient, project: String = "", sessionID: String, live: Bool, title: String = "",
        focusRowID: String? = nil, focusTasks: [String] = [],
        models: SessionModelCache? = nil, sessionList: SessionListModel? = nil
    ) {
        self.client = client
        self.focusRowID = focusRowID
        self.focusTasks = focusTasks
        self.sessionList = sessionList
        self.project = project
        self.sessionID = sessionID
        let make = {
            SessionViewModel(
                source: client, project: project, sessionID: sessionID,
                mode: live ? .live : .persisted,
                prefetchEarlierPage: true, pacesLiveTails: true)
        }
        // A recently viewed session comes back from the app-level cache with
        // its transcript already folded; `present` resumes its stream from the
        // cached cursor. This init may run on every parent update, so it only
        // looks up (no recency bump, eviction or mode change); `onAppear`
        // registers the instance @State actually kept with the cache.
        self.models = models
        self.listedLive = live
        let cached = models?.lookup(project: project, sessionID: sessionID, owner: client)
        _model = State(initialValue: cached ?? make())
        _mentions = State(initialValue: TaskMentionModel(client: client))
        let trimmed = title.trimmingCharacters(in: .whitespacesAndNewlines)
        self.title = trimmed.isEmpty
            ? (live ? "Live session" : "Session")
            : trimmed
    }

    var body: some View {
        // Split into stages: as one ~200-line modifier chain the type checker
        // gives up ("unable to type-check this expression in reasonable time").
        // Modifier order is unchanged: navigation, then presentations, then
        // lifecycle.
        withLifecycle(withPresentations(withNavigation(transcriptStage)))
            .modifier(QuickReplyMenuModifier(
                replies: quickReplies, actions: quickMenuActions,
                isAvailable: quickRepliesAvailable, onPick: queueQuickReply))
    }

    /// The scrolling transcript with follow-mode pill and anchor restoration.
    private var transcriptStage: some View {
        ScrollViewReader { proxy in
            ZStack(alignment: .bottom) {
                transcript(proxy: proxy)
                    // Replace the spinner-era ScrollView exactly once. Reusing
                    // its target registry can leave the loaded history at offset
                    // zero even after an early scrollTo(bottom) has run.
                    .id(model.hasCompletedInitialReplay)
                    .task(id: model.hasCompletedInitialReplay) { [ready = model.hasCompletedInitialReplay] in
                        guard ready else { return }
                        await pinInitialTranscript(proxy: proxy)
                    }
                    // Two-pane: a search hit in the session already shown
                    // keeps this screen and only changes the row to open at.
                    .onChange(of: focusRowID) { _, rowID in
                        guard let rowID, model.hasCompletedInitialReplay else { return }
                        Task { await openAtRow(rowID, proxy: proxy) }
                    }
                    .onChange(of: model.resumeCatchUpCount) { _, count in
                        reseekFocusRowAfterCatchUp(proxy: proxy)
                        if let rowID = heldOpeningPromptRowID, !isSeekingOpeningPrompt,
                           !model.visibleDurableRows.contains(where: { $0.id == rowID }) {
                            openingPromptRequest &+= 1
                        }
                        guard let baseline = unreadRecheckAfterCatchUp, count > baseline else { return }
                        unreadRecheckAfterCatchUp = nil
                        Task { await pinUnreadReplyAfterCatchUp(proxy: proxy) }
                    }
                if !isFollowingLatest {
                    jumpToLatestPill(proxy: proxy)
                        .padding(.bottom, 12)
                        .transition(.move(edge: .bottom).combined(with: .opacity))
                }
            }
            .animation(.default, value: isFollowingLatest)
            // The transcript-revision follow trigger lives inside the
            // transcript (TranscriptRevisionObserver) so the 25 ms stream
            // publishes it tracks never invalidate this body.
            .onChange(of: composerFocused) { _, _ in
                requestScrollToLatest(proxy: proxy)
            }
            .task(id: historyAnchor) {
                // Run after the expanded row hierarchy has been installed. A new
                // page, drag, jump, or disappearance cancels this restoration.
                guard let anchor = historyAnchor else { return }
                await Task.yield()
                guard !Task.isCancelled, isBrowsingEarlier,
                      historyAnchor == anchor else { return }
                proxy.scrollTo(displayedAnchor(anchor), anchor: .top)
            }
            // A fetched (not prefetched) earlier page lands after the anchor
            // restoration above already ran; restore it again once the rows
            // are actually installed. A drag or Jump to latest clears the
            // anchor first, so this never fights the user.
            .onChange(of: model.earlierPageRevision) { _, _ in
                guard let anchor = historyAnchor, isBrowsingEarlier else { return }
                Task { @MainActor in
                    await Task.yield()
                    guard isBrowsingEarlier, historyAnchor == anchor else { return }
                    proxy.scrollTo(displayedAnchor(anchor), anchor: .top)
                }
            }
            .onChange(of: openingPromptRequest) { _, _ in
                openingPromptJump?.cancel()
                openingPromptJump = Task { await jumpToOpeningPrompt(proxy: proxy) }
            }
            .overlay(alignment: .top) { KeyFocusMarker(region: .transcript) }
            .keyActions(.screen, keyboardActions(proxy: proxy))
        }
    }

    /// Title bar, toolbars, pushed destinations, file links and bottom chrome.
    private func withNavigation(_ content: some View) -> some View {
        content
            .navigationTitle(title)
            .navigationBarTitleDisplayMode(.inline)
            // The transcript scrolls the full height of the screen, so without an
            // opaque bar its text bleeds through behind the status bar and title.
            .toolbarBackground(.visible, for: .navigationBar)
            .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { contentWidth = $0 }
            .toolbar { titleToolbar }
            .toolbar { trailingToolbar }
            .navigationDestination(item: $commitTarget) { target in
                DiffView(
                    title: "Commit \(target.shortSha)",
                    content: .commit(project: project, sha: target.sha))
                .trackedView("diff")
                .keyActions(.screen, keyboardBack { commitTarget = nil })
            }
            .navigationDestination(item: $workingChangesTarget) { target in
                DiffView(title: "Working changes", content: .workingChanges(
                    project: project, session: sessionID, task: target.task,
                    knownSnapshot: target.snapshot))
                .trackedView("diff")
                .keyActions(.screen, keyboardBack { workingChangesTarget = nil })
            }
            .navigationDestination(item: $taskTarget) { target in
                TaskDetailView(
                    client: client, project: project, taskID: target.id,
                    taskTitle: taskTitles[target.id] ?? "", cache: app.dataCache)
                .keyActions(.screen, keyboardBack { taskTarget = nil })
            }
            // File links in agent markdown (and path-like code spans) open in a
            // sheet, resolved against this session's workspace — a workstream's
            // worktree while it exists — so the transcript keeps its place.
            .fileLinks(FileLinkContext(
                project: project, sessionID: sessionID, absoluteRoots: fileLinkRoots))
            .sheet(isPresented: $showFiles) {
                FileSheet(route: FileRoute(
                    project: project, sessionID: sessionID,
                    reference: FileReference(path: "", isDirectory: true)))
                .trackedView("files")
            }
            .safeAreaInset(edge: .bottom) { bottomChrome }
            // Manual keyboard avoidance (see KeyboardObserver): the automatic
            // keyboard safe area under a bottom `safeAreaInset` can get stuck after
            // sheet dismissals/navigation races (open SwiftUI bug, FB13296535),
            // stranding the input bar mid-screen with no keyboard beneath it. Opt
            // the whole screen out of the keyboard safe area and let `bottomChrome`
            // pad itself by the observed keyboard overlap instead.
            .ignoresSafeArea(.keyboard, edges: .bottom)
            .keyboardHost(keyboard)
            .onGeometryChange(for: CGFloat.self) { $0.safeAreaInsets.bottom } action: { bottomInset = $0 }
    }

    /// Sheets, alerts and dialogs, plus the gates that present them.
    private func withPresentations(_ content: some View) -> some View {
        content
            .sheet(isPresented: $showNewSession) {
                NewSessionView(
                    client: client, initialProject: project.isEmpty ? nil : project,
                    cache: app.dataCache
                ) { sessionID, project, title in
                    // As from the home screen's New chat: NewSessionView
                    // records the submit, and a workstream the daemon reported
                    // without a session opens where it can be followed.
                    showNewSession = false
                    if sessionID.isEmpty {
                        router.open(.workstreams(project: project))
                    } else {
                        router.open(.session(id: sessionID, project: project, live: true, title: title))
                    }
                }
                .trackedFlow("new_session")
            }
            .sheet(isPresented: $showSettings) {
                SessionSettingsView(client: client, sessionID: sessionID)
                    .trackedView("session_settings")
            }
            .sheet(isPresented: $showSessionUsage) {
                SessionUsageSheet(
                    client: client,
                    project: project,
                    sessionID: sessionID,
                    currentContextTokensEstimate: model.currentContextTokensEstimate)
                .trackedView("session_usage")
            }
            .sheet(isPresented: $showActivity) {
                SessionActivitySheet(client: client, project: project, sessionID: sessionID, session: model)
                    .trackedView("activity")
            }
            .sheet(isPresented: $showQuestionSheet) {
                if let pending = model.pendingQuestion ?? sheetQuestion {
                    QuestionSheet(
                        pending: pending,
                        notices: coordination?.notices ?? [],
                        onAnswerSingle: { optionIndex, text in
                            // The view model closes the gate before the round trip
                            // and restores it (with an alert) if the answer fails.
                            let accepted: Bool
                            Analytics.action("question.answer", attrs: ["kind": optionIndex >= 0 ? "option" : "text"])
                            if optionIndex >= 0 {
                                accepted = await model.answer(optionIndex: optionIndex)
                            } else {
                                accepted = await model.answer(text: text)
                            }
                            if accepted { noteAnswered() }
                        },
                        onAnswerBatch: { answers in
                            Analytics.action("question.answer", attrs: ["kind": "batch"])
                            if await model.answerBatch(answers) { noteAnswered() }
                        }
                    )
                    // A sheet is outside the transcript's file-link context:
                    // install it again so a question's pictures draw and its
                    // paths open (in a sheet over this one, which keeps the
                    // drafted answer).
                    .fileLinks(FileLinkContext(
                        project: project, sessionID: sessionID, absoluteRoots: fileLinkRoots))
                    // Tie the sheet's identity to the gate: if `pendingQuestion`
                    // changes shape while the sheet is open (e.g. a reopened session's
                    // resumed agent asks a differently-sized batch), a new `rowID`
                    // rebuilds QuestionSheet with correctly-sized @State instead of
                    // reusing stale `texts`/`selected` arrays and trapping on an
                    // out-of-range index.
                    .id(pending.rowID)
                    .trackedView("question")
                    .background(WindowPresenceProbe { questionSheetOnScreen = $0 })
                    .onDisappear { questionSheetOnScreen = false }
                }
            }
            // Present/dismiss the sheet as the pending gate opens and clears — the
            // event stream is the source of truth (answering here or elsewhere emits
            // `question_answered`, which clears `pendingQuestion`).
            // `initial` also presents a question already pending when a cached
            // session is re-opened (its value never changes, so no edge fires).
            // That first call arrives mid-push, so it waits for the navigation
            // transition to settle; the banner and transcript row show the
            // question meanwhile.
            .onChange(of: model.pendingQuestion?.rowID, initial: true) { oldRowID, rowID in
                if let question = model.pendingQuestion { sheetQuestion = question }
                // A question restored after a failed answer waits behind the banner
                // rather than re-presenting the sheet over the error alert.
                guard let rowID, rowID != model.rolledBackQuestionRowID else {
                    questionSheetRequest &+= 1
                    questionSheetOnActive = nil
                    showQuestionSheet = false
                    return
                }
                requestQuestionSheet(rowID: rowID, delay: oldRowID == rowID ? 0.45 : 0)
            }
            .onChange(of: model.unauthorized) { _, isUnauthorized in
                if isUnauthorized { app.handleUnauthorized() }
            }
            .alert(
                "Action failed",
                isPresented: actionErrorPresented,
                presenting: model.actionError
            ) { _ in
                Button("OK", role: .cancel) { model.actionError = nil }
            } message: { message in
                Text(message)
            }
            .modifier(StopConfirmation(isPresented: $showStopConfirm, model: model))
    }

    /// Model-cache registration, stream lifecycle and read marks.
    private func withLifecycle(_ content: some View) -> some View {
        content
            .onAppear {
                // Before `present` (in .task): make this @State instance the cached
                // one, bump recency, and let a parked persisted model adopt live.
                models?.activate(
                    model, project: project, sessionID: sessionID, live: listedLive, owner: client)
                if presentation == nil { presentation = SessionPresentation(model: model) }
                presentation?.begin()
                if !didRunInitialPin, openReadMark == nil {
                    openReadMark = app.readMarks.mark(for: sessionID) ?? ""
                }
                isOnScreen = true
                // A cached transcript is read as soon as it shows again.
                markRead()
                // A fork opens with its cut turn in the composer.
                if let seeded = app.takeSeededDraft(sessionID: sessionID) {
                    draft = seeded
                }
                // With a hardware keyboard a session opens ready to type
                // (no on-screen keyboard rises), unless the list beside it
                // keeps focus.
                let hub = KeyboardHub.shared
                if (hub.showsFocus && hub.focus == .composer)
                    || (hub.hasHardwareKeyboard && !(sidebarBeside && hub.focus == .list)) {
                    hub.focus = .composer
                    requestComposerFocus = true
                }
            }
            .onChange(of: KeyboardHub.shared.focus) { _, focus in
                if focus == .composer {
                    if !composerFocused { requestComposerFocus = true }
                } else if composerFocused {
                    KeyboardHub.shared.leaveMainComposer()
                }
            }
            // `present` resumes a cached model from its cursor and is a no-op when
            // returning (e.g. from a diff) to a model that is still streaming.
            // A persisted session is re-opened transparently by its first send.
            .task { model.present() }
            // The same session opened again from a live listing keeps this
            // screen (two-pane sidebar row, a link to it): check whether the
            // persisted transcript shown here went live elsewhere.
            .onChange(of: listedLive) { _, live in
                if live { model.probeListedLive() }
            }
            // The list row (beside the transcript in the two-pane sidebar)
            // follows what this session's stream shows: reload the list when
            // the session finishes, resumes or asks and the row still says
            // otherwise. Initial, so reopening a stale row corrects it too.
            .onChange(of: listedRowState, initial: true) { reconcileListedRow() }
            .task(id: project) {
                quickReplies = (try? await client.getQuickReplies(project: project)) ?? []
            }
            .task(id: model.pendingQuestion?.rowID) { await pollQuestionNotices() }
            .task(id: headerTaskIDs) { await loadTaskTitles(headerTaskIDs) }
            // What is on screen is read: the loaded transcript, a resumed
            // model's catch-up, and the session finishing while watched. The
            // two-pane sidebar shows the row beside the transcript, so it must
            // not stay unread until the session is left. A running session is
            // never unread, so its streamed events need no mark each.
            .onChange(of: model.hasCompletedInitialReplay) { markReadIfShown() }
            .onChange(of: model.resumeCatchUpCount) { markReadIfShown() }
            .onChange(of: model.phase) { markReadIfShown() }
            .onDisappear {
                isOnScreen = false
                // Leaving inside the undo window means "send it", not "drop it".
                sendPendingQuickReply()
                // Record the newest event the user was shown, so later agent
                // activity — a turn that lands, or the session finishing while
                // the phone is away — shows up as unread on the list.
                markRead()
                historyAnchor = nil
                invalidateScrollRequests()
                openingPromptJump?.cancel()
                isSeekingOpeningPrompt = false
                // A diff or task pushed on top of the transcript is not leaving
                // the session: keep streaming so Back is instant. Sheets never
                // fire onDisappear. If the stack is later replaced underneath,
                // dropping `presentation` with this view parks the model instead.
                guard commitTarget == nil, workingChangesTarget == nil,
                      taskTarget == nil else { return }
                presentation?.end()
            }
            .onChange(of: scenePhase) { _, phase in
                if phase == .active {
                    activeSince = ProcessInfo.processInfo.systemUptime
                    model.reconnect()
                    // Retry a presentation skipped while inactive, or one the
                    // flag claims but no window shows.
                    if let rowID = model.pendingQuestion?.rowID, !questionSheetOnScreen,
                       questionSheetOnActive == rowID || showQuestionSheet {
                        requestQuestionSheet(rowID: rowID, delay: 0)
                    }
                } else {
                    // Backgrounding may be the last thing that happens to this view;
                    // don't leave what is on screen counted as unread.
                    markRead()
                    // Stop streaming once really in the background (not while
                    // merely inactive: Control Center, a banner, the app
                    // switcher), so the stream does not keep retrying while
                    // iOS suspends the app; `.active` reconnects above.
                    if phase == .background { model.suspendForBackground() }
                }
            }
    }

    /// Follow the project's notices while a question waits; none otherwise.
    private func pollQuestionNotices() async {
        guard model.mode == .live, model.pendingQuestion != nil, !project.isEmpty else {
            coordination = nil
            return
        }
        let board = coordination ?? CoordinationModel(source: client, project: project, cache: app.dataCache)
        coordination = board
        await pollCoordination(board)
    }

    private var actionErrorPresented: Binding<Bool> {
        Binding(
            get: { model.actionError != nil },
            set: { if !$0 { model.actionError = nil } }
        )
    }

    /// Record everything folded so far as seen for this session.
    private func markRead() {
        app.readMarks.markRead(
            sessionID: sessionID, through: model.lastEventTimestamp, project: project)
    }

    /// Mark read only while the user can see the transcript.
    private func markReadIfShown() {
        guard isOnScreen, scenePhase == .active else { return }
        markRead()
    }

    // MARK: - Bottom chrome (banner + input bar)

    @ViewBuilder
    private var bottomChrome: some View {
        VStack(spacing: 0) {
            if let pending = pendingQuickReply {
                quickReplyUndoBar(pending)
            }
            streamFailureBanner
            rowSeekBanner
            if model.mode == .live {
                pendingQuestionBanner
                phaseBanner
            }
            inputBar
        }
        .frame(maxWidth: Self.columnWidth)
        .frame(maxWidth: .infinity)
        // Ride the keyboard by measured overlap (KeyboardObserver) rather than
        // the automatic keyboard safe area — see `.ignoresSafeArea(.keyboard)`
        // above. Padding sits *inside* the bar background so the material
        // covers the gap while the keyboard animates. Gated on `composerFocused`
        // so opening the keyboard in the two-pane sidebar's search field does
        // not lift this pane's input bar. Without the keyboard the bar sinks
        // part way into the bottom safe area instead (see `bottomSink`).
        .padding(.bottom, keyboardRaised ? keyboard.overlap : -bottomSink)
        .animation(.easeOut(duration: 0.25), value: composerFocused)
        .background(.bar)
    }

    /// The keyboard is up under the composer.
    private var keyboardRaised: Bool { composerFocused && keyboard.overlap > 0 }

    /// How far the bottom chrome dips into the bottom safe area while the
    /// keyboard is down. Above the full 34 pt home-indicator inset the input
    /// bar looked skewed upward (8 pt over the field, 42 pt under it, worst on
    /// the iPhone Duo's cover display); this keeps at least
    /// `minBottomClearance` under the bar's content and gives the transcript
    /// the rest.
    private var bottomSink: CGFloat {
        max(0, min(Self.maxBottomSink, bottomInset - Self.minBottomClearance))
    }
    private static let maxBottomSink: CGFloat = 16
    private static let minBottomClearance: CGFloat = 18

    /// The transcript stream gave up (a server error that kept repeating, a
    /// terminal status, a failed load): say why and offer a fresh start.
    @ViewBuilder
    private var streamFailureBanner: some View {
        if case .failed(let message) = model.state {
            banner(
                message.isEmpty ? "Couldn't load this session" : "Couldn't load: \(message)",
                systemImage: "exclamationmark.triangle.fill",
                tint: Theme.danger,
                action: ("Retry", {
                    Analytics.action("session.stream_retry")
                    model.retryConnection()
                })
            )
        }
    }

    /// Opening at a search hit far back pages earlier history in first; a
    /// row no longer in the session says so for a moment.
    @ViewBuilder
    private var rowSeekBanner: some View {
        if isSeekingRow {
            banner(
                "Loading earlier history to reach the matching message…",
                systemImage: "clock.arrow.circlepath", tint: .secondary)
        } else if isSeekingOpeningPrompt {
            banner(
                "Loading earlier history to reach the opening prompt…",
                systemImage: "clock.arrow.circlepath", tint: .secondary)
        } else if let rowSeekNotice {
            banner(rowSeekNotice, systemImage: "info.circle", tint: .secondary)
        }
    }

    /// When a question is pending but the sheet is not on screen (swipe-dismissed,
    /// or a presentation that never appeared), offer a way back in (the
    /// transcript row also still shows it as waiting).
    @ViewBuilder
    private var pendingQuestionBanner: some View {
        if let pending = model.pendingQuestion, !questionSheetOnScreen {
            banner(
                "A question is waiting",
                systemImage: "questionmark.bubble.fill",
                tint: Theme.attention,
                action: ("Answer", {
                    requestQuestionSheet(rowID: pending.rowID, delay: 0, userInitiated: true)
                })
            )
        }
    }

    /// Present the answer sheet for pending question `rowID` after `delay`,
    /// and no sooner than ``questionSheetWakeSettle`` after the scene became
    /// active: a sheet requested while the app is still waking can be marked
    /// presented without ever reaching the screen. A flag already stuck on such
    /// a presentation is reset first, and one that still does not appear is
    /// cleared so the banner offers Answer again.
    /// `userInitiated` (Answer, a tap on the row) also opens a question whose
    /// failed answer was rolled back, which otherwise waits behind the banner.
    private func requestQuestionSheet(rowID: String, delay: TimeInterval, userInitiated: Bool = false) {
        questionSheetRequest &+= 1
        let request = questionSheetRequest
        let wait = max(delay, activeSince + Self.questionSheetWakeSettle - ProcessInfo.processInfo.systemUptime)
        Task { @MainActor in
            @MainActor func current() -> Bool {
                request == questionSheetRequest && model.pendingQuestion?.rowID == rowID
                    && (userInitiated || rowID != model.rolledBackQuestionRowID) && !questionSheetOnScreen
            }
            if wait > 0 { try? await Task.sleep(nanoseconds: UInt64(wait * 1_000_000_000)) }
            guard current() else { return }
            guard scenePhase == .active else {
                questionSheetOnActive = rowID
                return
            }
            questionSheetOnActive = nil
            if showQuestionSheet {
                showQuestionSheet = false
                try? await Task.sleep(nanoseconds: 400_000_000)
                guard current() else { return }
            }
            showQuestionSheet = true
            try? await Task.sleep(nanoseconds: 1_500_000_000)
            if current(), showQuestionSheet { showQuestionSheet = false }
        }
    }

    private static let questionSheetWakeSettle: TimeInterval = 0.8

    /// Chrome follows the view model's *display* state: the durable phase,
    /// overridden while a control the user just triggered awaits its echo, so
    /// banners react on tap. Controls are disabled while a control RPC is in
    /// flight (no double submits).
    @ViewBuilder
    private var phaseBanner: some View {
        if model.isStopPending {
            banner("Stopping…", systemImage: "stop.circle", tint: .secondary)
        } else if model.displayPauseRequested {
            banner(
                "Pausing at next safe checkpoint…",
                systemImage: "pause.circle",
                tint: Theme.attention,
                action: ("Cancel pause", {
                    Analytics.action("session.resume", attrs: ["pending": "pause"])
                    Task { await model.resumeSession() }
                }),
                actionDisabled: model.isControlInFlight
            )
        } else {
            switch model.displayPhase {
            case .paused:
                banner(
                    "Paused — send a message to steer and continue",
                    systemImage: "pause.circle.fill",
                    tint: Theme.attention,
                    action: ("Continue", {
                        Analytics.action("session.resume")
                        Task { await model.resumeSession() }
                    }),
                    actionDisabled: model.isControlInFlight
                )
            case .idle where model.displayAwaitingJobs:
                banner("Waiting on background jobs — resumes when they finish",
                       systemImage: "hourglass", tint: Theme.info)
            case .error(let message, let retryable):
                let retryAction: (title: String, run: () -> Void)? =
                    retryable ? ("Retry", {
                        Analytics.action("session.retry")
                        Task { await model.retry() }
                    }) : nil
                banner(
                    message.isEmpty ? "Session error" : "Error: \(message)",
                    systemImage: "exclamationmark.triangle.fill",
                    tint: Theme.danger,
                    action: retryAction,
                    actionDisabled: model.isControlInFlight
                )
            case .stopped:
                banner("Session stopped", systemImage: "stop.circle.fill", tint: .secondary)
            case .idle, .running:
                EmptyView()
            }
        }
    }

    /// A status strip above the composer. Icon and text share one font so the
    /// symbol sits on the text's line. Quiet states (`.secondary`: stopping,
    /// stopped) blend into the bar in secondary text; coloured states read in
    /// primary text on a light wash of their colour, and their action button
    /// takes the same colour rather than the accent.
    private func banner(
        _ text: String,
        systemImage: String,
        tint: Color,
        action: (title: String, run: () -> Void)? = nil,
        actionDisabled: Bool = false
    ) -> some View {
        let quiet = tint == .secondary
        return HStack(spacing: 8) {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                Image(systemName: systemImage).foregroundStyle(tint)
                Text(text)
                    .foregroundStyle(quiet ? Color.secondary : Color.primary)
                    .lineLimit(3)
            }
            .font(.footnote)
            Spacer(minLength: 0)
            if let action {
                Button(action.title, action: action.run)
                    .font(.footnote.weight(.semibold))
                    .buttonStyle(.bordered)
                    .buttonBorderShape(.capsule)
                    .controlSize(.small)
                    .tint(tint)
                    .disabled(actionDisabled)
            }
        }
        // Same height with or without a button, so switching banners doesn't
        // make the composer jump.
        .frame(maxWidth: .infinity, minHeight: 28, alignment: .leading)
        .padding(.horizontal, 12)
        .padding(.vertical, 6)
        .background(quiet ? Color.clear : tint.opacity(0.12))
    }

    private var inputBar: some View {
        VStack(alignment: .leading, spacing: 6) {
            PictureStrip(pictures: $pictures)
            HStack(spacing: 8) {
                PicturePickerButton(
                    pictures: $pictures, isLoading: $loadingPictures, isPresented: $showPicturePicker
                ) { message in
                    model.actionError = message
                }
                ComposerTextField(
                    placeholder: "Message…",
                    text: $draft,
                    requestFocus: $requestComposerFocus,
                    onEditingChanged: { editing in
                        composerFocused = editing
                        // Keep the keyboard's focus in step with taps.
                        let hub = KeyboardHub.shared
                        if editing {
                            hub.focus = .composer
                        } else if hub.focus == .composer {
                            hub.focus = .transcript
                        }
                    },
                    maxLines: 5,
                    autocorrectionDisabled: suppressAutocorrect,
                    caret: $composerCaret,
                    onPasteImages: { images in
                        pictures = PictureComposer.load(
                            pasted: images, current: pictures
                        ) { message in
                            model.actionError = message
                        }
                    }
                )
                if model.mode == .live && model.displayPhase == .running && !model.isStopPending {
                    stopControl
                }
                Button {
                    send()
                } label: {
                    Image(systemName: "arrow.up.circle.fill")
                        .font(.title2)
                }
                // Otherwise VoiceOver reads the SF Symbol name.
                .accessibilityLabel("Send")
                .disabled(
                    loadingPictures ||
                    (draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && pictures.isEmpty)
                )
            }
        }
        .taskMentions(text: $draft, caret: $composerCaret, project: project, model: mentions)
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
        // Covers the picker and pasted images alike.
        .onChange(of: pictures.count) { old, new in
            if new > old { Analytics.action("composer.attach_image") }
        }
    }

    /// Inline stop while the agent runs, beside send (which still steers).
    /// Tap opens the confirmed hard stop; long-press offers the graceful pause
    /// at the next checkpoint instead.
    private var stopControl: some View {
        Menu {
            Button(role: .destructive) {
                Analytics.action("session.stop_open", via: .contextMenu)
                showInlineStopConfirm = true
            } label: {
                Label("Stop now…", systemImage: "stop.circle")
            }
            if !model.displayPauseRequested {
                Button {
                    Analytics.action("session.interrupt", via: .contextMenu)
                    Task { await model.interrupt() }
                } label: {
                    Label("Pause at next checkpoint", systemImage: "pause.circle")
                }
            }
        } label: {
            Image(systemName: "stop.circle.fill")
                .font(.title2)
                .foregroundStyle(Color.secondary)
        } primaryAction: {
            Analytics.action("session.stop_open")
            showInlineStopConfirm = true
        }
        .accessibilityLabel("Stop")
        .accessibilityHint("Long-press to pause at the next checkpoint instead")
        .disabled(model.isControlInFlight)
        .modifier(StopConfirmation(isPresented: $showInlineStopConfirm, model: model))
    }

    /// The session phase a message was sent in (analytics: `running` = a
    /// steer, matching the web client's attribute).
    private var composerPhase: String {
        switch model.displayPhase {
        case .running: return "running"
        case .paused: return "paused"
        case .idle: return "idle"
        case .stopped: return "stopped"
        case .error: return "error"
        }
    }

    private func send(via: UsageAnalytics.Via = .tap) {
        let text = draft
        let images = pictures.map(\.image)
        guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || !images.isEmpty else { return }
        Analytics.action("composer.send", via: via, attrs: [
            "phase": composerPhase,
            "pictures": images.isEmpty ? "false" : "true",
        ])
        draft = ""
        pictures = []
        // Clearing the binding is not enough on its own: if the keyboard still
        // holds an uncommitted autocorrection (the user tapped send without
        // accepting or dismissing the suggestion), UIKit commits it *after* this
        // action and writes the corrected text straight back into the freshly
        // emptied field — the message goes out but the composer keeps showing it.
        // Dropping autocorrection for one runloop turn makes UIKit throw that
        // pending correction away, and the deferred re-clear mops up any
        // write-back that still lands before the pulse takes effect.
        suppressAutocorrect = true
        Task { @MainActor in
            draft = ""
            suppressAutocorrect = false
        }
        Task { await model.send(text: text, images: images) }
    }

    // MARK: - Hardware keyboard

    /// The session's shortcuts: sending and leaving the message box, the
    /// transcript's scrolling keys, and the live controls. The app-wide ones
    /// (Tab, Esc, ⌘N, …) come from LandingView.
    private func keyboardActions(proxy: ScrollViewProxy) -> [KeyAction] {
        let hub = KeyboardHub.shared
        var actions: [KeyAction] = [
            KeyAction("composer.send", "Send", group: "Message",
                      KeyChord(.returnKey, .command)) {
                // The send button's guard: not while a picture is loading.
                guard !loadingPictures else { return }
                send(via: .keyboard)
            },
            KeyAction("composer.tab", "Pick the #task suggestion, else next area", group: "Message",
                      KeyChord(.tab), whileTyping: true, region: .composer) {
                if !acceptTopMention() { hub.run(id: "focus.next") }
            },
            KeyAction("composer.leave", "Leave the message box", group: "Message",
                      KeyChord(.escape), whileTyping: true, region: .composer) { hub.focus = .transcript },
            KeyAction("transcript.page_down", "Scroll a page down (also while typing)", group: "Transcript",
                      KeyChord(.pageDown), whileTyping: true, inSwitcher: false) {
                keyboardScroll(pages: 1, proxy: proxy)
            },
            KeyAction("transcript.page_up", "Scroll a page up (also while typing)", group: "Transcript",
                      KeyChord(.pageUp), whileTyping: true, inSwitcher: false) {
                keyboardScroll(pages: -1, proxy: proxy)
            },
            KeyAction("transcript.down", "Scroll down", group: "Transcript",
                      KeyChord(.down), .key("j"), region: .transcript) { keyboardScroll(lines: 1, proxy: proxy) },
            KeyAction("transcript.up", "Scroll up", group: "Transcript",
                      KeyChord(.up), .key("k"), region: .transcript) { keyboardScroll(lines: -1, proxy: proxy) },
            KeyAction("transcript.space_down", "Page down", group: "Transcript",
                      .key(" "), region: .transcript) { keyboardScroll(pages: 1, proxy: proxy) },
            KeyAction("transcript.space_up", "Page up", group: "Transcript",
                      .key(" ", .shift), region: .transcript) { keyboardScroll(pages: -1, proxy: proxy) },
            KeyAction("transcript.latest", "Jump to latest", group: "Transcript",
                      KeyChord(.down, .command), whileTyping: false, region: .transcript) {
                jumpToLatest(proxy: proxy)
            },
            KeyAction("transcript.opening_prompt", "Opening prompt", group: "Transcript",
                      KeyChord(.up, .command), whileTyping: false, region: .transcript) {
                openingPromptRequest &+= 1
            },
            KeyAction("transcript.reply", "Type a message", group: "Transcript",
                      KeyChord(.returnKey), region: .transcript) { hub.focus = .composer },
        ]
        if model.mode == .live {
            actions += [
                KeyAction("session.stop", "Stop… (again to confirm)", group: "Session",
                          .key(".", .command), overAlert: true, keywords: "terminate kill") { stopFromKeyboard() },
                KeyAction("session.interrupt", "Pause at the next checkpoint", group: "Session",
                          .key(".", [.command, .option]), keywords: "interrupt") {
                    guard model.displayPhase == .running, !model.displayPauseRequested,
                          !model.isControlInFlight, !model.isStopPending else { return }
                    Task { await model.interrupt() }
                },
                KeyAction("session.continue", "Retry or continue", group: "Session",
                          .key("r", .command), keywords: "resume cancel pause") { retryOrContinueFromKeyboard() },
            ]
        }
        if let pending = model.pendingQuestion {
            actions.append(KeyAction("session.answer", "Answer the question", group: "Session",
                                     .key("a", [.command, .shift]), keywords: "question reply ask") {
                requestQuestionSheet(rowID: pending.rowID, delay: 0, userInitiated: true)
            })
        }
        return actions + quickReplyKeys + switcherOnlyActions
    }

    /// ⌃1…⌃9 send the swipe menu's replies by position, through the same
    /// undo window, which ⌘Z closes.
    private var quickReplyKeys: [KeyAction] {
        var actions: [KeyAction] = []
        if quickRepliesAvailable {
            for (index, choice) in quickReplies.prefix(9).enumerated() {
                actions.append(KeyAction("quick_reply.\(index + 1)", "Send “\(choice.reply.label)”",
                                         group: "Quick replies", .key(String(index + 1), .control),
                                         keywords: "quick reply") {
                    guard quickRepliesAvailable else { return }
                    queueQuickReply(choice, via: .keyboard)
                })
            }
        }
        if pendingQuickReply != nil {
            actions.append(KeyAction("quick_reply.undo", "Undo the quick reply", group: "Quick replies",
                                     .key("z", .command), inSwitcher: false) { undoQuickReply(via: .keyboard) })
        }
        return actions
    }

    /// The overflow menu's other entries, which have no keys: the ⌘K
    /// switcher lists them by name. Its project screens are switcher
    /// entries of their own.
    private var switcherOnlyActions: [KeyAction] {
        var actions = [
            KeyAction("session.follow_up", isFlaggedForFollowUp ? "Remove follow-up flag" : "Flag for follow-up",
                      group: "Session", keywords: "flag") {
                guard !isUpdatingFollowUp, !(sessionList?.followUpUpdatingIDs.contains(sessionID) ?? false)
                else { return }
                toggleFollowUp()
            },
            KeyAction("session.usage", "Session usage", group: "Session", keywords: "cost tokens") {
                showSessionUsage = true
            },
            KeyAction("session.activity", "Activity", group: "Session", keywords: "subagents jobs steps") {
                Analytics.action("session.activity", via: .keyboard)
                showActivity = true
            },
            KeyAction("session.working_changes", "View working changes", group: "Session", keywords: "diff") {
                workingChangesTarget = WorkingChangesTarget(task: "", snapshot: "")
            },
            KeyAction("session.files", "Browse files", group: "Session", keywords: "workspace folder") {
                showFiles = true
            },
        ]
        if model.mode == .live {
            actions.append(KeyAction("session.settings", "Session settings", group: "Session",
                                     keywords: "model thinking preferences") {
                Analytics.action("session.settings", via: .keyboard)
                showSettings = true
            })
            if model.rolloverAvailable {
                actions.append(KeyAction("session.rollover", "Rollover coordinator context", group: "Session",
                                         keywords: "compact context") {
                    guard model.displayPhase != .paused, model.pendingQuestion == nil,
                          !model.isControlInFlight, !model.isStopPending else { return }
                    Analytics.action("session.rollover", via: .keyboard)
                    Task { await model.rolloverContext() }
                })
            }
        }
        return actions
    }

    /// Scroll the transcript as a drag would: reading leaves follow mode,
    /// and coming to rest at the live edge resumes it.
    private func keyboardScroll(pages: CGFloat = 0, lines: CGFloat = 0, proxy: ScrollViewProxy) {
        let delta = transcriptScroller.distance(pages: pages, lines: lines)
        guard delta != 0 else { return }
        noteUserScroll(towardOlder: delta < 0, proxy: proxy)
        transcriptScroller.scroll(by: delta)
    }

    /// Tab in the message box writes the first `#task` suggestion, as a tap
    /// on it would; false when none is showing.
    private func acceptTopMention() -> Bool {
        guard !project.isEmpty, let caret = composerCaret,
              let token = TaskMentions.token(in: draft, caret: caret),
              let task = TaskMentions.matches(mentions.tasks ?? [], digits: token.digits).first
        else { return false }
        let next = TaskMentions.apply(draft, token: token, id: task.id)
        composerCaret = next.caret
        draft = next.text
        return true
    }

    /// ⌘. opens the stop confirmation; pressed again while it shows, it
    /// confirms. Under any other alert it does nothing.
    private func stopFromKeyboard() {
        if KeyboardHub.shared.isAlertOnTop {
            guard showStopConfirm || showInlineStopConfirm else { return }
            showStopConfirm = false
            showInlineStopConfirm = false
            Analytics.action("session.stop.confirm", via: .keyboard)
            Task { await model.stopSession() }
        } else if !model.isControlInFlight, !model.isStopPending {
            showStopConfirm = true
        }
    }

    /// ⌘[ and Esc on a screen pushed from the session (a diff, a task): the
    /// session's own Back, not the app's, which would leave the session.
    private func keyboardBack(_ close: @escaping () -> Void) -> [KeyAction] {
        [KeyAction("nav.back_local", "Back", group: "Navigate",
                   .key("[", .command), KeyChord(.escape), listLabel: "⌘[ Esc", run: close)]
    }

    /// ⌘R: the status banner's Retry, Continue or Cancel pause.
    private func retryOrContinueFromKeyboard() {
        guard !model.isControlInFlight else { return }
        if case .error(_, let retryable) = model.displayPhase, retryable {
            Task { await model.retry() }
        } else if model.displayPhase == .paused || model.displayPauseRequested {
            Task { await model.resumeSession() }
        }
    }

    // MARK: - Quick replies

    /// The swipe menu answers a finished turn: not while the agent is running,
    /// a question is waiting, a stop is pending, something is typed or
    /// attached, or another pick is still in its undo window.
    private var quickRepliesAvailable: Bool {
        if model.mode == .live, model.displayPhase == .running { return false }
        return model.pendingQuestion == nil && !model.isStopPending && pendingQuickReply == nil
            && pictures.isEmpty && draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    /// The swipe menu's non-message actions, below the replies. Each opens
    /// the same flow as its button: the composer's Photos picker, and the
    /// home screen's New chat composer (in this session's project).
    private var quickMenuActions: [QuickReplyMenuAction] {
        var actions: [QuickReplyMenuAction] = []
        if !loadingPictures && !PictureAttachments.isFull(current: pictures.count) {
            actions.append(QuickReplyMenuAction(
                id: "picture", label: "Add pictures", symbol: "photo.on.rectangle"
            ) { showPicturePicker = true })
        }
        actions.append(QuickReplyMenuAction(
            id: "new_session", label: "New chat", symbol: "square.and.pencil"
        ) { showNewSession = true })
        return actions
    }

    /// Hold a picked reply for the undo window, then send it.
    private func queueQuickReply(_ choice: QuickReplyChoice, via: UsageAnalytics.Via) {
        let pending = PendingQuickReply(choice: choice, via: via)
        withAnimation(.easeOut(duration: 0.2)) { pendingQuickReply = pending }
        Task { @MainActor in
            try? await Task.sleep(nanoseconds: UInt64(Self.quickReplyUndoSeconds * 1_000_000_000))
            guard pendingQuickReply?.id == pending.id else { return }
            sendPendingQuickReply()
        }
    }

    private func sendPendingQuickReply() {
        guard let pending = pendingQuickReply else { return }
        withAnimation(.easeOut(duration: 0.2)) { pendingQuickReply = nil }
        Analytics.action("composer.quick_reply", via: pending.via, attrs: [
            "phase": composerPhase,
            "kind": pending.choice.analyticsKind,
        ])
        Task { await model.send(text: pending.choice.reply.text, images: []) }
    }

    private func undoQuickReply(via: UsageAnalytics.Via) {
        guard let pending = pendingQuickReply else { return }
        Analytics.action("composer.quick_reply_undo", via: via, attrs: [
            "kind": pending.choice.analyticsKind,
        ])
        withAnimation(.easeOut(duration: 0.2)) { pendingQuickReply = nil }
    }

    private func quickReplyUndoBar(_ pending: PendingQuickReply) -> some View {
        HStack(spacing: 8) {
            ProgressView().controlSize(.small)
            Text("Sending “\(pending.choice.reply.label)”…")
                .font(.footnote)
                .foregroundStyle(.secondary)
                .lineLimit(1)
            Spacer()
            Button("Undo") { undoQuickReply(via: .tap) }
            .font(.footnote.weight(.semibold))
            .buttonStyle(.bordered)
            .buttonBorderShape(.capsule)
            .controlSize(.small)
        }
        .frame(maxWidth: .infinity, minHeight: 28, alignment: .leading)
        .padding(.horizontal, 12)
        .padding(.vertical, 6)
        .background(Theme.accentFill.opacity(0.12))
        .transition(.move(edge: .bottom).combined(with: .opacity))
    }

    /// Take a failed provisional message — text and pictures — back into the
    /// composer for editing.
    private func restoreFailedMessage(_ id: String) {
        guard let message = model.discardFailedSend(id: id) else { return }
        let current = draft.trimmingCharacters(in: .whitespacesAndNewlines)
        draft = current.isEmpty ? message.text : message.text + "\n\n" + draft
        let restored = message.images.compactMap { image in
            UIImage(data: image.data).map { DraftPicture(image: image, preview: $0) }
        }
        if !restored.isEmpty {
            pictures = Array((restored + pictures).prefix(PictureComposer.maxPictures))
        }
        requestComposerFocus = true
    }

    /// Tell the rest of the app this session's question is dealt with, so the
    /// inbox and drawer badges stop nagging before the next list refresh.
    /// Harmless if the answer failed — the next refresh restores the truth.
    @MainActor
    private func noteAnswered() {
        app.noteQuestionAnswered(sessionID: sessionID)
    }

    /// The stream state the session list's row should agree with.
    private struct ListedRowState: Equatable {
        var replayed: Bool
        var live: Bool
        var phase: SessionProjection.Phase
        var awaitingJobs: Bool
        var waiting: Bool
    }

    private var listedRowState: ListedRowState {
        ListedRowState(
            replayed: model.hasCompletedInitialReplay, live: model.mode == .live,
            phase: model.phase, awaitingJobs: model.chrome.awaitingJobs,
            waiting: model.pendingQuestion != nil)
    }

    /// Reload the session list when its row for this session disagrees with
    /// the stream (``SessionListModel/rowDisagrees(_:live:phase:awaitingJobs:waiting:)``).
    /// Only a change in the stream's state calls this, so a disagreement the
    /// reload does not settle is not retried in a loop.
    private func reconcileListedRow() {
        let state = listedRowState
        guard state.replayed, let sessionList,
              let row = sessionList.session(sessionID: sessionID),
              SessionListModel.rowDisagrees(row, live: state.live, phase: state.phase,
                  awaitingJobs: state.awaitingJobs, waiting: state.waiting)
        else { return }
        Task { await sessionList.refresh() }
    }

    private func transcript(proxy: ScrollViewProxy) -> some View {
        ScrollView {
            // Keep transcript rows eagerly mounted. A LazyVStack can lose its
            // estimated content geometry when the last row changes height many
            // times per second (the streaming tail) while ScrollViewReader also
            // keeps that row pinned. The resulting stale offset presents as an
            // empty transcript until a manual scroll forces another layout pass.
            // Bound the initial eager layout to a recent page. Even collapsed
            // tool rows are expensive when a session contains thousands of them.
            //
            // Hot state is read only inside the child views below, each of
            // which observes just its own slice of the model (durable rows vs
            // streaming tails vs the revision token). A streamed snapshot then
            // re-evaluates the tail section alone — not this screen's toolbar,
            // banners and menus, nor the durable ForEach.
            VStack(alignment: .leading, spacing: 10) {
                TranscriptLoadingIndicator(model: model)
                DurableTranscriptRows(
                    model: model,
                    expandedRuns: expandedActivityRuns,
                    flashRowID: flashRowID,
                    onToggleRun: { run in toggleActivityRun(run) },
                    onLoadEarlier: {
                        Analytics.action("transcript.load_earlier")
                        loadEarlierRows()
                    },
                    onOpenCommit: { sha in
                        commitTarget = CommitDiffTarget(sha: sha)
                    },
                    onOpenReview: { task, snapshot in
                        workingChangesTarget = WorkingChangesTarget(task: task, snapshot: snapshot)
                    },
                    onOpenQuestion: { rowID in
                        Analytics.action("question.open_from_row")
                        requestQuestionSheet(rowID: rowID, delay: 0, userInitiated: true)
                    },
                    onFork: { seq in fork(at: seq) },
                    loadPicture: { [client, project, sessionID] attachmentID in
                        guard !attachmentID.isEmpty,
                              let image = try? await client.getSessionAttachment(
                                project: project,
                                sessionId: sessionID,
                                attachmentId: attachmentID
                              ) else { return nil }
                        return image.data
                    },
                    onEditFailedMessage: { id in restoreFailedMessage(id) }
                )
                LiveTranscriptTail(model: model)
                // A small marker row tells us geometrically when the latest
                // content is visible. With this eager VStack the marker remains
                // mounted while offscreen, so lifecycle callbacks cannot answer
                // that question reliably.
                Color.clear
                    .frame(height: 1)
                    .id(Self.bottomAnchor)
                    .background {
                        GeometryReader { geometry in
                            Color.clear.preference(
                                key: TranscriptBottomPreferenceKey.self,
                                value: geometry.frame(
                                    in: .named(Self.transcriptCoordinateSpace)).maxY)
                        }
                    }
                    // A background, not a sibling, so it takes no stack slot.
                    .background {
                        TranscriptRevisionObserver(model: model) {
                            requestScrollToLatest(proxy: proxy)
                        }
                    }
            }
            .padding()
            .frame(maxWidth: Self.columnWidth)
            .frame(maxWidth: .infinity)
            .background(ScrollViewLocator(handle: transcriptScroller))
            // Content growth below leaves this top edge fixed while unpinned;
            // user scrolling changes it. That lets the reconciler distinguish a
            // deliberate scroll away from streaming layout growth.
            .background {
                GeometryReader { geometry in
                    Color.clear.preference(
                        key: TranscriptTopPreferenceKey.self,
                        value: geometry.frame(
                            in: .named(Self.transcriptCoordinateSpace)).minY)
                }
            }
        }
        .coordinateSpace(name: Self.transcriptCoordinateSpace)
        // Scrolling the transcript dismisses the keyboard (the draft stays).
        // Not `.interactively`: UIKit posts no keyboard frame notifications
        // while the keyboard tracks the finger, so the manually avoided input
        // bar (KeyboardObserver) would hang in mid-air until release.
        .scrollDismissesKeyboard(.immediately)
        .onPreferenceChange(TranscriptBottomPreferenceKey.self) { bottomY in
            let tolerance: CGFloat = 8
            let now = Date()
            let dragAge = now.timeIntervalSince(dragActivity.last)
            // Only a currently active raw drag may stop follow here, so content
            // growth after release cannot masquerade as user scrollback. Bound the
            // flag by recency in case ScrollView swallows `onEnded`; the top-edge
            // handler intentionally uses recency alone to include deceleration.
            let dragging = isDraggingTranscript && dragAge < Self.dragActivityStalePeriod
            measured.bottomY = bottomY
            let isLatestVisible = bottomY <= measured.viewportHeight + tolerance
            measured.latestVisible = isLatestVisible
            if model.hasCompletedInitialReplay, bottomY < .greatestFiniteMagnitude {
                measured.initialBottomY = bottomY
            }
            // The first successful pin is not a display milestone until geometry
            // reports its bottom marker inside the viewport.
            if model.hasCompletedInitialReplay, didRunInitialPin,
               measured.initialBottomY != nil, measured.viewportHeight > 0, isLatestVisible {
                model.noteFirstDisplay()
            }
            if isLatestVisible {
                // Preserve that the user reached the live edge even if streaming
                // growth moves it away before drag reconciliation goes quiet.
                dragActivity.sawLiveEdge = true
            }
            // Only a recent user drag can opt out of follow mode. Content growth
            // while pinned can briefly move the marker below the viewport before
            // the explicit scroll request settles, and must not look like scrollback.
            if dragging, !isLatestVisible {
                stopFollowingLatest()
            } else if isLatestVisible || dragActivity.sawLiveEdge,
                      !isFollowingLatest, !isBrowsingEarlier, !dragging,
                      dragAge >= Self.dragQuietPeriod {
                // Reaching the live edge by scrolling is equivalent to tapping the
                // pill. If growth moved it again, restore the pin immediately.
                isFollowingLatest = true
                if !isLatestVisible {
                    requestScrollToLatest(proxy: proxy)
                }
            } else if !isLatestVisible, isFollowingLatest, !dragging {
                // A scroll can land before late text or keyboard layout finishes.
                // Coalesce a corrective non-animated pin rather than waiting for
                // the next transcript event to trigger another request.
                requestScrollToLatest(proxy: proxy)
            }
        }
        .onPreferenceChange(TranscriptTopPreferenceKey.self) { topY in
            let previousTopY = dragActivity.lastTopY
            let moved = !previousTopY.isNaN && abs(topY - previousTopY) > 0.5
            dragActivity.lastTopY = topY
            let dragAge = Date().timeIntervalSince(dragActivity.last)
            let dragging = dragAge < Self.dragActivityStalePeriod
            // Offset movement during a recent drag is user scrolling; unlike pure
            // growth below, it revokes a previously observed live-edge intent.
            if moved, dragging, !measured.latestVisible {
                dragActivity.sawLiveEdge = false
            }
            if moved { autoLoadEarlierIfAtTop() }
        }
        .simultaneousGesture(
            DragGesture(minimumDistance: 4)
                .onChanged { value in
                    noteUserScroll(towardOlder: value.translation.height > 0, proxy: proxy)
                }
                .onEnded { value in
                    guard model.hasCompletedInitialReplay else { return }
                    // Deceleration continues after this callback. Follow mode was
                    // already disabled as soon as the drag moved off the live edge.
                    isDraggingTranscript = false
                    dragActivity.last = Date()
                    autoLoadEarlierIfAtTop()
                    // Even if the marker is or recently was within tolerance at
                    // release, do not re-pin against a downward fling toward older
                    // content.
                    if value.predictedEndTranslation.height <= 0,
                       measured.latestVisible || dragActivity.sawLiveEdge,
                       !isFollowingLatest, !isBrowsingEarlier {
                        isFollowingLatest = true
                        requestScrollToLatest(proxy: proxy)
                    }
                    // Rubber-band and deceleration can settle at the live edge after
                    // the last geometry preference change. Reconcile once more after
                    // they have gone quiet so an idle transcript can resume too.
                    Task { @MainActor in
                        try? await Task.sleep(nanoseconds: 450_000_000)
                        guard !isFollowingLatest, !isBrowsingEarlier,
                              measured.latestVisible || dragActivity.sawLiveEdge,
                              !isDraggingTranscript else { return }
                        isFollowingLatest = true
                        if !measured.latestVisible {
                            requestScrollToLatest(proxy: proxy)
                        }
                    }
                }
        )
        .background {
            GeometryReader { reader in
                Color.clear
                    .onAppear { measured.setViewportHeight(reader.size.height) }
                    .onChange(of: reader.size.height) { _, height in
                        measured.setViewportHeight(height)
                        requestScrollToLatest(proxy: proxy)
                    }
            }
        }
        // Do not use `.defaultScrollAnchor(.bottom)` here. SwiftUI also consults
        // that anchor on content-size changes, which moves the viewport whenever
        // the live tail grows even while the user is reading scrollback. Initial
        // and subsequent live-edge positioning are both handled explicitly by
        // `requestScrollToLatest` while follow mode is enabled.
    }

    /// The user is scrolling the transcript (a drag, or the hardware
    /// keyboard): reading takes over from follow mode and any held seek,
    /// and once the scrolling goes quiet at the live edge, follow resumes.
    private func noteUserScroll(towardOlder: Bool, proxy: ScrollViewProxy) {
        guard model.hasCompletedInitialReplay else { return }
        if holdsFocusRow { holdsFocusRow = false }
        if heldOpeningPromptRowID != nil { heldOpeningPromptRowID = nil }
        if isBrowsingEarlier {
            isBrowsingEarlier = false
            historyAnchor = nil
            dragActivity.sawLiveEdge = false
        }
        dragActivity.last = Date()
        // Schedule from activity, not onEnded: ScrollView can swallow
        // onEnded, and an idle transcript may produce no later geometry
        // preference change to clear the wedged drag state.
        if !dragActivity.watchdogScheduled {
            dragActivity.watchdogScheduled = true
            Task { @MainActor in
                defer { dragActivity.watchdogScheduled = false }
                while true {
                    let elapsed = Date().timeIntervalSince(dragActivity.last)
                    guard elapsed < Self.dragActivityStalePeriod else { break }
                    let remaining = Self.dragActivityStalePeriod - elapsed
                    do {
                        try await Task.sleep(
                            nanoseconds: UInt64(remaining * 1_000_000_000))
                    } catch {
                        return
                    }
                }
                isDraggingTranscript = false
                autoLoadEarlierIfAtTop()
                if measured.latestVisible || dragActivity.sawLiveEdge,
                   !isFollowingLatest, !isBrowsingEarlier {
                    isFollowingLatest = true
                    if !measured.latestVisible {
                        requestScrollToLatest(proxy: proxy)
                    }
                }
            }
        }
        if !isDraggingTranscript { isDraggingTranscript = true }
        // At gesture recognition time the geometry preference can lag
        // the finger by one layout pass. A downward swipe is explicitly
        // toward older content, so it must win even before that pass.
        if !measured.latestVisible || towardOlder {
            dragActivity.sawLiveEdge = false
            stopFollowingLatest()
        }
    }

    private func loadEarlierRows() {
        guard let anchor = model.visibleDurableRows.first?.id else { return }
        var transaction = Transaction(animation: nil)
        transaction.disablesAnimations = true
        withTransaction(transaction) {
            stopFollowingLatest()
            isBrowsingEarlier = true
            dragActivity.sawLiveEdge = false
            measured.latestVisible = false
            invalidateScrollRequests()
            historyAnchor = anchor
            model.loadEarlierRows()
        }
    }

    /// Scrolling up to the top of the mounted history loads the page before
    /// it, as tapping Load earlier does. Only once the finger has lifted: a
    /// drag clears the reading anchor, so a page prepended mid-drag would
    /// shove the rows down. Only from user scrollback: opening at an unread
    /// reply, paging, and expanding a run set `isBrowsingEarlier` until the
    /// next drag, so a page restored near the top does not chain-load more.
    private func autoLoadEarlierIfAtTop() {
        guard model.hasCompletedInitialReplay, didRunInitialPin,
              model.earlierRowCount > 0, !model.isLoadingEarlier,
              !isFollowingLatest, !isBrowsingEarlier, !dragActivity.autoLoadQueued,
              dragActivity.lastTopY >= -Self.autoLoadEarlierReach else { return }
        let dragAge = Date().timeIntervalSince(dragActivity.last)
        guard !isDraggingTranscript || dragAge >= Self.dragActivityStalePeriod else { return }
        dragActivity.autoLoadQueued = true
        // Out of the layout/gesture callback that noticed the top: paging
        // writes view state, and the geometry may have moved on by then.
        Task { @MainActor in
            defer { dragActivity.autoLoadQueued = false }
            guard model.earlierRowCount > 0, !model.isLoadingEarlier,
                  !isFollowingLatest, !isBrowsingEarlier,
                  dragActivity.lastTopY >= -Self.autoLoadEarlierReach else { return }
            Analytics.action("transcript.load_earlier", via: .gesture)
            loadEarlierRows()
        }
    }

    /// Expand or fold an activity run. Expanding is reading: the steps open
    /// below the header the reader tapped, so stop following the live edge
    /// (which would otherwise scroll the header away) until a drag or the
    /// Jump to latest pill hands control back — the same contract as paging.
    private func toggleActivityRun(_ run: TranscriptBlocks.Run) {
        Analytics.action(run.isExpanded ? "transcript.fold_activity" : "transcript.expand_activity")
        if !run.isExpanded {
            stopFollowingLatest()
            isBrowsingEarlier = true
            dragActivity.sawLiveEdge = false
        }
        withAnimation(.snappy) {
            if run.isExpanded {
                expandedActivityRuns.remove(run.key)
            } else {
                expandedActivityRuns.insert(run.key)
            }
        }
    }

    /// The displayed view standing for `rowID`: the row, or the header of a
    /// folded run hiding it — a paging anchor can land inside a fold.
    private func displayedAnchor(_ rowID: String) -> String {
        let rows = model.visibleDurableRows
        let items = TranscriptBlocks.items(rows, expanded: expandedActivityRuns)
        return TranscriptBlocks.displayedID(of: rowID, in: items, rows: rows) ?? rowID
    }

    private func stopFollowingLatest() {
        guard isFollowingLatest else { return }
        isFollowingLatest = false
        // Invalidate a post-layout or keyboard-settle request that was queued
        // while the transcript was still following the live edge.
        invalidateScrollRequests()
    }

    /// Drop any queued jump to the live edge. Clearing `pending` here, rather
    /// than when the stale task wakes, lets the next request queue a fresh jump
    /// immediately instead of being swallowed as a duplicate.
    private func invalidateScrollRequests() {
        scrollToken.value &+= 1
        scrollToken.pending = false
    }

    @MainActor
    private func pinInitialTranscript(proxy: ScrollViewProxy) async {
        guard !Task.isCancelled, model.hasCompletedInitialReplay, !didRunInitialPin else { return }
        if let focusRowID {
            await openAtRow(focusRowID, proxy: proxy)
            return
        }
        // An unread session opens at the top of the agent's newest reply so it
        // reads from its start. A running session keeps following the live
        // edge, matching the list, which never badges a running session unread.
        var isRunning = false
        if case .running = model.phase { isRunning = true }
        if !isRunning, let mark = openReadMark,
           let reply = SessionReadStore.unreadReplyRowID(
               in: model.visibleDurableRows, after: mark) {
            await pinUnreadReply(reply, proxy: proxy)
            return
        }
        // A cached model shown again starts from its old rows (and phase); the
        // reply that made the session unread may only land with the resume's
        // catch-up, which re-checks for it.
        if openReadMark != nil, model.isParked || model.isCatchingUpAfterResume {
            unreadRecheckAfterCatchUp = model.resumeCatchUpCount
        }
        // A yield alone is not a layout barrier for hundreds of newly mounted
        // rows. Make bounded initial-only corrections as text layout settles.
        // Live revision tokens must not cancel these; user scrollback must.
        await Task.yield()
        for delay in [UInt64(0), 100_000_000, 250_000_000] {
            if delay > 0 {
                do { try await Task.sleep(nanoseconds: delay) }
                catch { return }
            }
            guard !Task.isCancelled, isFollowingLatest,
                  !isBrowsingEarlier, !isDraggingTranscript else { return }
            didRunInitialPin = true
            var transaction = Transaction(animation: nil)
            transaction.disablesAnimations = true
            withTransaction(transaction) {
                proxy.scrollTo(Self.bottomAnchor, anchor: .bottom)
            }
            // Short transcripts may already have been visibly laid out before
            // the pin; scrolling them doesn't necessarily change the preference.
            if let bottomY = measured.initialBottomY,
               measured.viewportHeight > 0,
               bottomY <= measured.viewportHeight + 8 {
                model.noteFirstDisplay()
            }
        }
    }

    /// Open at a session search hit's row, paging earlier history in until it
    /// is loaded. Like opening at an unread reply this is scrollback: follow
    /// mode stays off until a drag or Jump to latest. A drag while pages load
    /// hands the transcript back to the reader and stops the paging.
    @MainActor
    private func openAtRow(_ rowID: String, proxy: ScrollViewProxy) async {
        didRunInitialPin = true
        stopFollowingLatest()
        isBrowsingEarlier = true
        dragActivity.sawLiveEdge = false
        if !model.visibleDurableRows.contains(where: { $0.id == rowID }) {
            // Hold the mounted rows still while earlier pages prepend.
            historyAnchor = model.visibleDurableRows.first?.id
            isSeekingRow = true
        }
        seekOwner.current &+= 1
        let owner = seekOwner.current
        let result = await model.seekRow(
            rowID, while: { isBrowsingEarlier && seekOwner.current == owner })
        isSeekingRow = false
        // A later seek (the header's jump) owns the transcript now.
        guard seekOwner.current == owner else { return }
        switch result {
        case .found:
            holdsFocusRow = true
            await pinUnreadReply(rowID, proxy: proxy)
            guard !Task.isCancelled else { return }
            withAnimation(.easeOut(duration: 0.2)) { flashRowID = rowID }
            try? await Task.sleep(nanoseconds: 1_600_000_000)
            withAnimation(.easeOut(duration: 0.6)) { flashRowID = nil }
        case .missing, .failed:
            // A failed page already raised its own error.
            if result == .missing {
                rowSeekNotice = "The matching message is no longer in this session."
            }
            historyAnchor = nil
            isBrowsingEarlier = false
            isFollowingLatest = true
            requestScrollToLatest(proxy: proxy)
            guard result == .missing else { return }
            try? await Task.sleep(nanoseconds: 4_000_000_000)
            rowSeekNotice = nil
        case .cancelled:
            break
        }
    }

    /// A cached transcript's revalidating snapshot can replace the rows the
    /// search hit was opened at: page back to it, unless the reader has
    /// moved on (a drag or Jump to latest).
    private func reseekFocusRowAfterCatchUp(proxy: ScrollViewProxy) {
        guard let rowID = focusRowID, holdsFocusRow, !isSeekingRow,
              !model.visibleDurableRows.contains(where: { $0.id == rowID }) else { return }
        Task { await openAtRow(rowID, proxy: proxy) }
    }

    /// The resume catch-up of a cached transcript has landed after the
    /// initial pin: open at the unread reply it brought, as a cold open would
    /// have, unless the reader has scrolled or the session is running.
    @MainActor
    private func pinUnreadReplyAfterCatchUp(proxy: ScrollViewProxy) async {
        guard dragActivity.last == .distantPast, isFollowingLatest, !isBrowsingEarlier else { return }
        if case .running = model.phase { return }
        guard let mark = openReadMark,
              let reply = SessionReadStore.unreadReplyRowID(
                  in: model.visibleDurableRows, after: mark) else { return }
        await pinUnreadReply(reply, proxy: proxy)
    }

    /// Open at the top of an unread reply. This is scrollback like a paged-in
    /// history anchor: follow mode stays off (the Jump to latest pill shows)
    /// until a drag or the pill hands control back.
    @MainActor
    private func pinUnreadReply(_ rowID: String, proxy: ScrollViewProxy) async {
        didRunInitialPin = true
        stopFollowingLatest()
        isBrowsingEarlier = true
        dragActivity.sawLiveEdge = false
        historyAnchor = rowID
        var transaction = Transaction(animation: nil)
        transaction.disablesAnimations = true
        // Same bounded settle passes as the live-edge pin: freshly mounted
        // rows keep laying out text after the first scroll.
        for delay in [UInt64(0), 100_000_000, 250_000_000] {
            if delay > 0 {
                do { try await Task.sleep(nanoseconds: delay) }
                catch { return }
            } else {
                await Task.yield()
            }
            guard !Task.isCancelled, isBrowsingEarlier, historyAnchor == rowID,
                  !isDraggingTranscript else { return }
            withTransaction(transaction) {
                proxy.scrollTo(rowID, anchor: .top)
            }
        }
        model.noteFirstDisplay()
        // A reply short enough to leave the live edge on screen needs no
        // scrollback state: keep following so later turns stay pinned.
        if measured.latestVisible, isBrowsingEarlier, historyAnchor == rowID {
            historyAnchor = nil
            isBrowsingEarlier = false
            isFollowingLatest = true
        }
    }

    private func requestScrollToLatest(proxy: ScrollViewProxy) {
        guard isFollowingLatest, !scrollToken.pending else { return }
        scrollToken.pending = true
        scrollToken.value &+= 1
        let request = scrollToken.value
        Task { @MainActor in
            // Let the transcript, keyboard safe area, and composer all
            // finish the current layout pass. Stopping follow mode bumps the
            // token underneath us and supersedes this request.
            await Task.yield()
            // A superseded request was already cleared by the invalidator.
            guard request == scrollToken.value else { return }
            scrollToken.pending = false
            guard isFollowingLatest else { return }
            proxy.scrollTo(Self.bottomAnchor, anchor: .bottom)
            // Keyboard presentation is animated over several layout passes;
            // settle once more after it reaches its final safe-area height.
            if composerFocused {
                try? await Task.sleep(nanoseconds: 300_000_000)
                guard request == scrollToken.value, isFollowingLatest else { return }
                proxy.scrollTo(Self.bottomAnchor, anchor: .bottom)
            }
        }
    }

    private func jumpToLatestPill(proxy: ScrollViewProxy) -> some View {
        Button {
            Analytics.action("transcript.jump_latest")
            jumpToLatest(proxy: proxy)
        } label: {
            Label("Jump to latest", systemImage: "arrow.down")
                .font(.subheadline.weight(.semibold))
                .padding(.horizontal, 14)
                .padding(.vertical, 8)
                .background(.thinMaterial, in: Capsule())
                .overlay(Capsule().strokeBorder(.quaternary))
        }
        .buttonStyle(.plain)
    }

    private func jumpToLatest(proxy: ScrollViewProxy) {
        holdsFocusRow = false
        heldOpeningPromptRowID = nil
        // Takes the transcript from any pending seek, whose task then
        // leaves the banner alone: clear it here.
        seekOwner.current &+= 1
        openingPromptJump?.cancel()
        isSeekingOpeningPrompt = false
        historyAnchor = nil
        isBrowsingEarlier = false
        isFollowingLatest = true
        requestScrollToLatest(proxy: proxy)
    }

    /// A two-line inline title: the session's name over its project and live
    /// state. An inline `navigationTitle` alone can only show one line, and
    /// "which project is this?" is the question a cross-project feed makes
    /// constant. Folding the connection state in here also frees a toolbar slot
    /// for the backlog shortcut.
    ///
    /// Tapping it jumps to the opening prompt the title comes from; a long
    /// press also offers each focused task's detail. A tap gesture plus a
    /// context menu rather than a `Menu` with a primary action: a toolbar
    /// menu sizes its label past the space between the bar buttons, which
    /// clips the title instead of truncating it.
    @ToolbarContentBuilder
    private var titleToolbar: some ToolbarContent {
        ToolbarItem(placement: .principal) {
            titleLabel
                .contentShape(Rectangle())
                // Lift the header on a rounded platter, not as bare text
                // over the transcript.
                .contentShape(.contextMenuPreview, RoundedRectangle(cornerRadius: 10))
                .onTapGesture {
                    Analytics.action("session.header_opening_prompt")
                    openingPromptRequest &+= 1
                }
                .contextMenu {
                    Button {
                        Analytics.action("session.header_opening_prompt", via: .contextMenu)
                        openingPromptRequest &+= 1
                    } label: {
                        Label("Opening prompt", systemImage: "arrow.up.to.line")
                    }
                    ForEach(headerTaskIDs, id: \.self) { id in
                        Button {
                            Analytics.action("session.header_task", via: .contextMenu)
                            taskTarget = HeaderTaskTarget(id: id)
                        } label: {
                            Label(headerTaskMenuTitle(id), systemImage: "checklist")
                        }
                    }
                }
                .accessibilityAddTraits(.isButton)
                .accessibilityHint("Jumps to the opening prompt")
                .accessibilityAction {
                    openingPromptRequest &+= 1
                }
                .accessibilityActions {
                    ForEach(headerTaskIDs, id: \.self) { id in
                        Button(headerTaskMenuTitle(id)) { taskTarget = HeaderTaskTarget(id: id) }
                    }
                }
        }
    }

    /// The header's two lines.
    private var titleLabel: some View {
        VStack(spacing: 0) {
            Text(title)
                .font(.headline)
                .lineLimit(1)
                // Tail, not middle: these titles are derived from the
                // opening prompt, so the front of the string is the part
                // that identifies the session.
                .truncationMode(.tail)
            ViewThatFits(in: .horizontal) {
                subtitleRow(showTasks: true, showModel: true, showDuration: true)
                    .fixedSize(horizontal: true, vertical: false)
                subtitleRow(showTasks: true, showModel: true, showDuration: false)
                    .fixedSize(horizontal: true, vertical: false)
                subtitleRow(showTasks: true, showModel: false, showDuration: false)
                    .fixedSize(horizontal: true, vertical: false)
                subtitleRow(showTasks: false, showModel: false, showDuration: false)
            }
            .font(.caption2)
            .foregroundStyle(.secondary)
            .lineLimit(1)
        }
        // Capped by the content's width rather than a constant, so the title
        // uses a wide bar with breathing room beside the rail, and so the cap
        // changes with the display or orientation: the bar otherwise keeps the
        // width it gave the title before (seen narrower after a fold/unfold).
        .frame(maxWidth: contentWidth > 0 ? max(80, contentWidth - 48) : 250)
        .accessibilityElement(children: .combine)
    }

    /// One candidate density for the header subtitle. Earlier candidates fix
    /// their horizontal size so `ViewThatFits` drops whole secondary tokens
    /// cleanly on narrow bars instead of truncating every token to one letter.
    private func subtitleRow(showTasks: Bool, showModel: Bool, showDuration: Bool) -> some View {
        let hasTasks = showTasks && !headerTasks.isEmpty
        let hasModel = showModel && !model.coordinatorModel.isEmpty
        return HStack(spacing: 4) {
            if !project.isEmpty {
                Text(project)
            }
            if hasTasks {
                if !project.isEmpty { Text("·") }
                Text(headerTasks)
                    .monospacedDigit()
                    .accessibilityLabel(
                        (headerTaskIDs.count == 1 ? "task " : "tasks ")
                            + headerTaskIDs.joined(separator: ", "))
            }
            if hasModel {
                if !project.isEmpty || hasTasks { Text("·") }
                Text(model.coordinatorModel)
            }
            if showDuration {
                sessionDuration
            }
            connectionState
        }
    }

    /// "Task 0612 · Header jumps", or the bare id until its title loads.
    private func headerTaskMenuTitle(_ id: String) -> String {
        guard let title = taskTitles[id], !title.isEmpty else { return "Task \(id)" }
        return "Task \(id) · \(title)"
    }

    /// Titles for the header menu's task entries: from the app cache (a
    /// backlog or task screen seen earlier), else one `GetTask` each. A
    /// failed lookup leaves the entry as the bare id.
    private func loadTaskTitles(_ ids: [String]) async {
        guard !project.isEmpty else { return }
        let cache = app.dataCache
        let backlog = cache.value(.backlog(project), as: [Ycc_V1_BacklogTaskSummary].self) ?? []
        // One request at a time; focused tasks are few.
        for id in ids where taskTitles[id] == nil {
            if let title = backlog.first(where: { $0.id == id })?.title
                ?? cache.value(.task(project: project, id: id), as: Ycc_V1_TaskDetail.self)?.title {
                taskTitles[id] = title
                continue
            }
            guard let detail = try? await client.getTask(project: project, id: id),
                  !Task.isCancelled else { continue }
            taskTitles[id] = detail.title
        }
    }

    /// Jump to the session's opening prompt (the header's tap), loading the
    /// rest of the history first when it is not loaded. The transcript stays
    /// put (following or not) until the prompt is found: the pages install
    /// together and the prompt is then pinned at the top as scrollback,
    /// with follow mode off until a drag or Jump to latest. A drag, Jump to
    /// latest or a newer seek cancels the load; a failed one changes nothing.
    @MainActor
    private func jumpToOpeningPrompt(proxy: ScrollViewProxy) async {
        guard model.hasCompletedInitialReplay else { return }
        seekOwner.current &+= 1
        let owner = seekOwner.current
        let dragMark = dragActivity.last
        holdsFocusRow = false
        heldOpeningPromptRowID = nil
        isSeekingOpeningPrompt = !model.hasLoadedStart
        let seek = await model.seekOpeningPrompt(while: {
            seekOwner.current == owner && dragActivity.last == dragMark
        })
        // A newer seek owns the banner and the transcript now.
        guard seekOwner.current == owner else { return }
        isSeekingOpeningPrompt = false
        // A failed page already raised its own error.
        guard !Task.isCancelled, dragActivity.last == dragMark,
              seek.result == .found, let rowID = seek.rowID else { return }
        heldOpeningPromptRowID = rowID
        await pinUnreadReply(rowID, proxy: proxy)
        // A short transcript keeps following: nothing to hold.
        if isFollowingLatest { heldOpeningPromptRowID = nil }
    }

    /// The session's focused task ids: its listed summary's, then any the
    /// navigation source carried or the transcript's `task_focus` events add
    /// (a claim made after the list loaded, or a session the list has no row for).
    private var headerTaskIDs: [String] {
        var ids = sessionList?.session(sessionID: sessionID).map(SessionListModel.taskIDs(for:)) ?? []
        for id in focusTasks + model.focusTasks where !ids.contains(id) { ids.append(id) }
        return ids
    }

    /// The header's task text: "0466", "0466, 0470", or "0466, 0470, +2" as
    /// in the list rows' chips; VoiceOver reads every id.
    private var headerTasks: String {
        let ids = headerTaskIDs
        let shown = ids.count > 2 ? Array(ids.prefix(2)) + ["+\(ids.count - 2)"] : ids
        return shown.joined(separator: ", ")
    }

    /// How long the session has been running ("· 2h 05m"), from its listed
    /// summary. Ticks every 30s so a live session's figure keeps up; absent
    /// when the list model has no row for this session.
    @ViewBuilder
    private var sessionDuration: some View {
        if let summary = sessionList?.session(sessionID: sessionID),
           let started = SessionListModel.startedDate(summary) {
            TimelineView(.periodic(from: .now, by: 30)) { context in
                if let seconds = SessionListModel.sessionDuration(summary, now: context.date) {
                    HStack(spacing: 4) {
                        if !project.isEmpty || !headerTasks.isEmpty || !model.coordinatorModel.isEmpty {
                            Text("·")
                        }
                        Text(SessionListModel.durationText(seconds))
                            .monospacedDigit()
                    }
                    .accessibilityElement(children: .ignore)
                    .accessibilityLabel(
                        "\(summary.live ? "running for" : "ran for") "
                            + SessionListModel.durationAccessibilityText(seconds)
                            + ", started "
                            + started.formatted(date: .abbreviated, time: .shortened))
                }
            }
        }
    }

    /// The stream's state, rendered inline under the title rather than as its
    /// own toolbar button. Plain idle is quiet (like a persisted session and
    /// the web client), since sending a message resumes it automatically.
    @ViewBuilder
    private var connectionState: some View {
        switch model.state {
        case .streaming:
            if model.displayPhase != .idle || model.displayAwaitingJobs {
                HStack(spacing: 3) {
                    Rectangle().fill(Theme.live).frame(width: 5, height: 5)
                    Text("live")
                }
            }
        case .reconnecting:
            Text("· reconnecting…")
        case .loading:
            Text("· loading…")
        case .failed:
            HStack(spacing: 3) {
                Image(systemName: "exclamationmark.triangle.fill")
                Text("offline")
            }
            .foregroundStyle(Theme.attention)
        case .idle, .finished:
            EmptyView()
        }
    }

    /// The backlog is the other half of "what is this agent doing", so it stays
    /// one tap away from a session rather than only reachable from the home
    /// screen's drawer. Routed through ``HomeRouter`` (not a bare
    /// `NavigationLink`) so the jump replaces the stack — one Back from the
    /// backlog returns to Recent, not back through this session.
    /// Trailing session toolbar: the overflow menu, plus Backlog alongside it
    /// except in cramped two-pane inner portrait (where Backlog moves into the
    /// menu and is already one tap away in the sidebar).
    @ToolbarContentBuilder
    private var trailingToolbar: some ToolbarContent {
        ToolbarItemGroup(placement: .topBarTrailing) {
            actionMenuButton
            if !compactDetailToolbar {
                Button {
                    router.open(.backlog(project: project))
                } label: {
                    Label("Backlog", systemImage: "checklist")
                }
            }
        }
    }

    /// Absolute daemon-host roots (the project's path and the session's
    /// workspace, which is a workstream's worktree) that agent-written
    /// absolute paths are stripped of, so `![x](/abs/project/shot.png)` and
    /// absolute file links resolve like their relative forms, as on the web.
    private var fileLinkRoots: [String] {
        let projectPath = sessionList?.projects.first { $0.name == project }?.path ?? ""
        let workspace = sessionList?.session(sessionID: sessionID)?.workspace ?? ""
        // Ordered (not a Set) so the environment value stays equal across renders.
        let roots = [projectPath, workspace].filter { !$0.isEmpty }
        return roots.count == 2 && roots[0] == roots[1] ? [roots[0]] : roots
    }

    private var isFlaggedForFollowUp: Bool {
        sessionList?.session(sessionID: sessionID)?.followUp ?? fallbackFollowUp
    }

    /// Fork this session just before the user turn `seq` (`ForkSession`) and
    /// open the fork with that turn's text in its composer, to edit and
    /// resend. This session is unchanged.
    private func fork(at seq: Int64) {
        guard !isForking else { return }
        Analytics.action("transcript.fork", via: .contextMenu)
        isForking = true
        Task {
            defer { isForking = false }
            do {
                let fork = try await client.forkSession(
                    project: project, sessionId: sessionID, atSeq: seq)
                app.seedDraft(fork.text, sessionID: fork.sessionID)
                router.open(.session(id: fork.sessionID, project: project, live: false, title: title))
            } catch YccError.unauthorized {
                app.handleUnauthorized()
            } catch {
                model.actionError = (error as? YccError)?.displayMessage ?? error.localizedDescription
            }
        }
    }

    private func toggleFollowUp() {
        let flagged = !isFlaggedForFollowUp
        Analytics.action(flagged ? "session.follow_up" : "session.unflag", via: .menu)
        isUpdatingFollowUp = true
        Task {
            defer { isUpdatingFollowUp = false }
            if let sessionList {
                let updated = await sessionList.setFollowUp(
                    sessionID: sessionID, project: project, followUp: flagged)
                if updated {
                    fallbackFollowUp = flagged
                } else if sessionList.unauthorized {
                    app.handleUnauthorized()
                } else if let message = sessionList.followUpErrorMessage {
                    model.actionError = message
                }
            } else {
                do {
                    let response = try await client.setSessionFollowUp(
                        project: project, sessionID: sessionID, followUp: flagged)
                    fallbackFollowUp = response.followUp
                } catch YccError.unauthorized {
                    app.handleUnauthorized()
                } catch {
                    model.actionError = (error as? YccError)?.displayMessage ?? error.localizedDescription
                }
            }
        }
    }

    /// One overflow menu rather than a row of glyphs: settings, the other
    /// project destinations, and the interrupt / resume / stop controls.
    /// Shown for persisted transcripts too — the
    /// project destinations and the per-session usage sheet are just as
    /// useful on a finished session; only the live controls (settings,
    /// interrupt / resume / stop) are gated on `mode == .live`.
    private var actionMenuButton: some View {
        Menu {
                Button { toggleFollowUp() } label: {
                    Label(isFlaggedForFollowUp ? "Remove follow-up flag" : "Flag for follow-up",
                        systemImage: isFlaggedForFollowUp ? "flag.fill" : "flag")
                }
                .disabled(isUpdatingFollowUp || (sessionList?.followUpUpdatingIDs.contains(sessionID) ?? false))
                if model.mode == .live {
                    Button {
                        Analytics.action("session.settings", via: .menu)
                        showSettings = true
                    } label: {
                        Label("Session settings", systemImage: "gearshape")
                    }
                }
                Button {
                    showSessionUsage = true
                } label: {
                    Label("Session usage", systemImage: "sum")
                }
                Button {
                    Analytics.action("session.activity", via: .menu)
                    showActivity = true
                } label: {
                    Label("Activity", systemImage: "point.3.connected.trianglepath.dotted")
                }
                if compactDetailToolbar {
                    Button {
                        router.open(.backlog(project: project))
                    } label: {
                        Label("Backlog", systemImage: "checklist")
                    }
                }
                Button {
                    router.open(.workLoop(project: project))
                } label: {
                    Label("Work loop", systemImage: "arrow.triangle.2.circlepath")
                }
                Button {
                    router.open(.workstreams(project: project))
                } label: {
                    Label("Workstreams", systemImage: "arrow.triangle.branch")
                }
                Button {
                    router.open(.usage(project: project))
                } label: {
                    Label("Usage", systemImage: "chart.bar")
                }
                Button {
                    router.open(.memory(project: project))
                } label: {
                    Label("Memory", systemImage: "brain")
                }
                Button {
                    workingChangesTarget = WorkingChangesTarget(task: "", snapshot: "")
                } label: {
                    Label("View working changes", systemImage: "doc.text.magnifyingglass")
                }
                Button {
                    showFiles = true
                } label: {
                    Label("Browse files", systemImage: "folder")
                }
                if model.mode == .live {
                    Divider()
                    if model.displayPhase == .running && !model.displayPauseRequested {
                        Button {
                            Analytics.action("session.interrupt", via: .menu)
                            Task { await model.interrupt() }
                        } label: {
                            Label("Interrupt", systemImage: "pause.circle")
                        }
                        .disabled(model.isControlInFlight || model.isStopPending)
                    }
                    if model.displayPhase == .paused || model.displayPauseRequested {
                        Button {
                            Analytics.action("session.resume", via: .menu)
                            Task { await model.resumeSession() }
                        } label: {
                            Label(model.displayPauseRequested ? "Cancel pause" : "Continue", systemImage: "play.circle")
                        }
                        .disabled(model.isControlInFlight || model.isStopPending)
                    }
                    if model.rolloverAvailable && model.displayPhase != .paused {
                        Button {
                            Analytics.action("session.rollover", via: .menu)
                            Task { await model.rolloverContext() }
                        } label: {
                            Label("Rollover coordinator context", systemImage: "arrow.triangle.2.circlepath.circle")
                        }
                        .disabled(model.pendingQuestion != nil || model.isControlInFlight || model.isStopPending)
                    }
                    Divider()
                    Button(role: .destructive) {
                        Analytics.action("session.stop_open", via: .menu)
                        showStopConfirm = true
                    } label: {
                        Label(model.isStopPending ? "Stopping…" : "Stop…", systemImage: "stop.circle")
                    }
                    .disabled(model.isControlInFlight || model.isStopPending)
                }
            } label: {
                Label("Session actions", systemImage: "ellipsis.circle")
            }
    }
}

/// The destructive hard-stop confirmation (spec: interactive clients confirm
/// StopSession), shared by the overflow menu and the composer's stop button.
private struct StopConfirmation: ViewModifier {
    @Binding var isPresented: Bool
    let model: SessionViewModel

    func body(content: Content) -> some View {
        content.confirmationDialog(
            "Stop this session?",
            isPresented: $isPresented,
            titleVisibility: .visible
        ) {
            Button("Stop session", role: .destructive) {
                Analytics.action("session.stop.confirm")
                Task { await model.stopSession() }
            }
            Button("Cancel", role: .cancel) { Analytics.action("session.stop.cancel") }
        } message: {
            Text("This hard-terminates the agent and its background jobs. Sending a message later continues the conversation.")
        }
    }
}

/// The first-load spinner. Its own tiny view so the hot values it checks
/// (rows, tails, state) invalidate only this.
private struct TranscriptLoadingIndicator: View {
    let model: SessionViewModel

    var body: some View {
        if model.durableRows.isEmpty, model.liveTails.isEmpty, model.state == .loading {
            ProgressView().frame(maxWidth: .infinity).padding(.top, 40)
        }
    }
}

/// "Load earlier", the durable transcript rows, and this client's unechoed
/// messages. Observes durable-row state only, so streaming live tails never
/// re-diff this ForEach (each row is also `.equatable()`, so a real change
/// re-renders only the rows that changed). Long runs of tool/reasoning steps
/// fold behind an ``ActivityRunHeader`` (``TranscriptBlocks``).
private struct DurableTranscriptRows: View {
    let model: SessionViewModel
    /// Keys of activity runs the reader has expanded.
    let expandedRuns: Set<String>
    /// The row a search hit opened at, while it is marked.
    let flashRowID: String?
    let onToggleRun: (TranscriptBlocks.Run) -> Void
    let onLoadEarlier: () -> Void
    let onOpenCommit: (String) -> Void
    let onOpenReview: (String, String) -> Void
    let onOpenQuestion: (String) -> Void
    let onFork: (Int64) -> Void
    // `nonisolated`: Swift 6.4 drops `@Sendable` when a View with inferred
    // main-actor isolation reads its own stored closure, warning on hand-off.
    nonisolated let loadPicture: @Sendable (String) async -> Data?
    let onEditFailedMessage: (String) -> Void

    var body: some View {
        // Keep immutable history separate from rapidly-changing tails.
        // Building one combined array every 100ms made SwiftUI diff the
        // entire transcript for every snapshot.
        // Scrolling up to this row loads the page by itself
        // (``SessionView/autoLoadEarlierIfAtTop()``); the button remains for
        // VoiceOver, and to retry a failed load.
        if model.earlierRowCount > 0 {
            if model.isLoadingEarlier {
                ProgressView()
                    .frame(maxWidth: .infinity, minHeight: 34)
                    .accessibilityLabel("Loading earlier")
            } else {
                Button {
                    onLoadEarlier()
                } label: {
                    Label("Load earlier", systemImage: "arrow.up")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.bordered)
            }
        }
        let rows = model.visibleDurableRows
        // A fork's copied questions that were still open no longer wait.
        let lastFork = TranscriptRow.lastForkIndex(rows)
        // One flat list of rows and run headers, so a row keeps its identity
        // (and disclosure state) when its run grows long enough to fold.
        ForEach(TranscriptBlocks.items(rows, expanded: expandedRuns)) { item in
            switch item {
            case .row(let index, _, let showsActorHeading, let inRun):
                TranscriptRowView(
                    row: rows[index],
                    showsActorHeading: showsActorHeading,
                    questionDropped: rows[index].isQuestionDroppedByFork(at: index, lastFork: lastFork),
                    onOpenCommit: onOpenCommit,
                    onOpenReview: onOpenReview,
                    onOpenQuestion: onOpenQuestion,
                    onFork: onFork,
                    loadDetail: { rowID in await model.loadDetail(rowID: rowID) },
                    loadPicture: loadPicture
                )
                .equatable()
                .modifier(ActivityRunRail(isInRun: inRun))
                .background {
                    if item.id == flashRowID {
                        RoundedRectangle(cornerRadius: 10, style: .continuous)
                            .fill(Color.accentColor.opacity(0.15))
                            .padding(-6)
                            .transition(.opacity)
                    }
                }
                .id(item.id)
            case .runHeader(let run):
                ActivityRunHeader(run: run) { onToggleRun(run) }
                    .id(item.id)
            }
        }
        // Messages sent from this client that the log has not echoed
        // yet: shown at once, retired by the durable user_input row.
        ForEach(model.pendingUserMessages) { message in
            PendingUserMessageRow(
                message: message,
                onRetry: {
                    Analytics.action("message.retry")
                    Task { await model.retrySend(id: message.id) }
                },
                onEdit: {
                    Analytics.action("message.edit")
                    onEditFailedMessage(message.id)
                })
                .id(message.id)
        }
    }
}

/// The summary line of a folded run of agent steps: how many, which tools,
/// how long. Tapping shows (or folds back) the steps above the newest few.
private struct ActivityRunHeader: View {
    let run: TranscriptBlocks.Run
    let onToggle: () -> Void

    /// Named tools shown before the rest collapse into "+N".
    private static let shownTools = 3

    var body: some View {
        Button(action: onToggle) {
            HStack(spacing: 8) {
                Image(systemName: "square.stack.3d.up")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .frame(width: 16)
                VStack(alignment: .leading, spacing: 2) {
                    Text(title)
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(.primary)
                    if !breakdown.isEmpty {
                        Text(breakdown)
                            .font(.caption2)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                            .truncationMode(.tail)
                    }
                }
                Spacer(minLength: 4)
                Text(run.isExpanded ? "Fold" : "Show \(run.hiddenCount) more")
                    .font(.caption2.weight(.medium))
                    .foregroundStyle(.tint)
                Image(systemName: "chevron.down")
                    .font(.caption2)
                    .foregroundStyle(.tertiary)
                    .rotationEffect(.degrees(run.isExpanded ? 180 : 0))
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 8)
            .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
            .contentShape(RoundedRectangle(cornerRadius: 10))
        }
        .buttonStyle(.plain)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(breakdown.isEmpty ? title : "\(title). \(breakdown)")
        .accessibilityHint(run.isExpanded
            ? "Folds the earlier steps"
            : "Shows \(run.hiddenCount) earlier steps")
        .accessibilityAddTraits(.isButton)
    }

    private var title: String {
        let steps = run.summary.steps == 1 ? "1 step" : "\(run.summary.steps) steps"
        guard let duration = ActivitySummary.compactDuration(run.summary.duration) else { return steps }
        return "\(steps) · \(duration)"
    }

    /// "Bash 5 · Read 4 · Edit 2 · +3 · thinking 3".
    private var breakdown: String {
        let tools = run.summary.tools
        var parts = tools.prefix(Self.shownTools).map { "\($0.name) \($0.count)" }
        let others = tools.dropFirst(Self.shownTools).reduce(0) { $0 + $1.count }
        if others > 0 { parts.append("+\(others)") }
        if run.summary.reasoning > 0 { parts.append("thinking \(run.summary.reasoning)") }
        return parts.joined(separator: " · ")
    }
}

/// Indents the steps of a folded run behind a thin leading rail so they read
/// as one group under its header. Always applied (zero when outside a run) so
/// a row joining a run keeps its view identity.
private struct ActivityRunRail: ViewModifier {
    let isInRun: Bool

    func body(content: Content) -> some View {
        content
            .padding(.leading, isInRun ? 14 : 0)
            .overlay(alignment: .leading) {
                Capsule()
                    .fill(Color.secondary.opacity(0.25))
                    .frame(width: 2)
                    .padding(.leading, 7)
                    .opacity(isInRun ? 1 : 0)
            }
    }
}

/// Each streaming actor's live tail plus the "working" acknowledgement — the
/// only transcript section a 25 ms streamed snapshot re-evaluates.
private struct LiveTranscriptTail: View {
    let model: SessionViewModel

    var body: some View {
        let tails = model.liveTails
        ForEach(Array(tails.enumerated()), id: \.element.id) { offset, liveTail in
            // Each actor owns a stable subtree. Equatable rendering lets
            // one subagent append without re-running the unchanged tails;
            // the changed row still receives every snapshot for TextKit.
            TranscriptRowView(
                row: liveTail,
                model: model.coordinatorModel,
                showsActorHeading: liveTail.startsActorRun(after: previousRow(offset, tails))
            )
                .equatable()
                .id(liveTail.id)
        }
        if model.liveTails.isEmpty, model.isAwaitingAgentActivity {
            TranscriptWorkingRow(modelName: model.coordinatorModel)
                .id("agent-working")
        }
    }

    /// The row rendered directly above tail `offset`: the previous tail, else
    /// the last durable row — unless an unechoed user message sits between
    /// them, which breaks the subagent run.
    private func previousRow(_ offset: Int, _ tails: [TranscriptRow]) -> TranscriptRow? {
        if offset > 0 { return tails[offset - 1] }
        return model.pendingUserMessages.isEmpty ? model.durableRows.last : nil
    }
}

/// Immediate acknowledgement after StartSession/SendInput, shown until the
/// event stream produces the first meaningful piece of agent activity. Names
/// the model when the log has told us which one is working.
private struct TranscriptWorkingRow: View {
    let modelName: String

    var body: some View {
        HStack(spacing: 10) {
            ProgressView()
                .controlSize(.small)
            Text(label)
                .font(.subheadline)
                .foregroundStyle(.secondary)
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 10)
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 14))
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
        .accessibilityLabel(label)
    }

    private var label: String {
        modelName.isEmpty ? "Agent is working…" : "\(modelName) is working…"
    }
}

/// Forwards every transcript revision (a scalar token, cheaper than comparing
/// rows) to the screen's follow-latest scroll request, from inside the
/// transcript so the screen body itself does not observe the token.
private struct TranscriptRevisionObserver: View {
    let model: SessionViewModel
    let onChange: () -> Void

    var body: some View {
        Color.clear
            .onChange(of: model.transcriptRevision, initial: true) { _, _ in
                onChange()
            }
            .onChange(of: model.liveRevealRevision) { _, _ in
                onChange()
            }
    }
}

/// Carries the transcript tail's vertical position out of its scroll content so
/// follow mode can distinguish a user reading scrollback from a tail that merely
/// moved during live layout.
private struct TranscriptBottomPreferenceKey: PreferenceKey {
    static let defaultValue = CGFloat.greatestFiniteMagnitude
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) {
        value = nextValue()
    }
}

/// Carries the transcript content's top edge so drag-driven viewport movement can
/// be distinguished from a streaming tail growing below a stationary viewport.
private struct TranscriptTopPreferenceKey: PreferenceKey {
    static let defaultValue = CGFloat.nan
    /// Keep the measured edge: sibling subtrees that never set the key reduce
    /// in as the NaN default and would otherwise overwrite it, leaving the top
    /// unknown (no scrollback revocation, no automatic Load earlier).
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) {
        let next = nextValue()
        if !next.isNaN { value = next }
    }
}

/// Renders a single ``TranscriptRow``. Bubbles for messages; collapsed,
/// tappable disclosure rows for thinking and tool calls; compact system rows.
/// Also used by the Activity sheet for an agent's filtered transcript.
struct TranscriptRowView: View, Equatable {
    let row: TranscriptRow
    /// The logical model currently producing turns, shown beside the coordinator's
    /// streaming indicator. Only supplied for live tails; durable rows leave it
    /// empty. It participates in ``==`` so a role change refreshes the label.
    var model: String = ""
    /// Whether a subagent row shows its "🌻 name" heading. Only the first row
    /// of a consecutive same-actor run does (``TranscriptRow/startsActorRun``),
    /// so a burst of tool calls is not interleaved with repeated name lines.
    var showsActorHeading = true
    /// An unanswered question row that a later fork marker dropped: it no
    /// longer waits, so it reads as closed and offers no answer.
    var questionDropped = false
    /// Called with the commit sha when a `commit_made` row is tapped.
    var onOpenCommit: (String) -> Void = { _ in }
    var onOpenReview: (String, String) -> Void = { _, _ in }
    /// Opens the answer sheet from a waiting question row; nil where the row
    /// cannot answer (the Activity sheet).
    var onOpenQuestion: ((String) -> Void)?
    /// Forks the session just before a user turn (by its `user_input` seq);
    /// nil where the transcript offers no fork (the Activity sheet).
    var onFork: ((Int64) -> Void)?
    /// Fetches a large abbreviated row only when its disclosure is opened.
    var loadDetail: @MainActor (String) async -> Void = { _ in }
    /// Lazily retrieves a retained user picture. Returning nil renders the
    /// metadata fallback instead of a broken thumbnail.
    nonisolated var loadPicture: @Sendable (String) async -> Data? = { _ in nil }

    /// The callbacks are stable for a transcript row's lifetime; row payload and
    /// the optional live model label are the only inputs that should invalidate
    /// its subtree. This keeps old MarkdownText rows from being reparsed whenever
    /// a live tail changes.
    static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.row == rhs.row && lhs.model == rhs.model
            && lhs.showsActorHeading == rhs.showsActorHeading
            && lhs.questionDropped == rhs.questionDropped
    }

    var body: some View {
        if row.actorEmoji.isEmpty || !showsActorHeading {
            rowContent
        } else {
            VStack(alignment: .leading, spacing: 4) {
                Text("\(row.actorEmoji) \(row.actor)")
                    .font(.caption2.weight(.medium))
                    .foregroundStyle(.secondary)
                    .accessibilityLabel("Subagent \(row.actor)")
                rowContent
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    @ViewBuilder
    private var rowContent: some View {
        switch row.kind {
        case .userMessage(let text, let pictures):
            VStack(alignment: .leading, spacing: 4) {
                userBubble(text: text, pictures: pictures, status: row.userInputStatus)
                if row.detailAvailable { detailButton("Load full message") }
            }
        case .modelMessage(let text):
            // The plant prefix already carries the subagent label; coordinator
            // rows retain the existing textual actor heading inside the bubble.
            VStack(alignment: .leading, spacing: 4) {
                bubble(text: text, isUser: false, actor: row.actorEmoji.isEmpty ? row.actor : "")
                if row.detailAvailable { detailButton("Load full message") }
            }
        case .finalReport(let text):
            VStack(alignment: .leading, spacing: 4) {
                finalReport(text)
                if row.detailAvailable { detailButton("Load full report") }
            }
        case .thinking(let text):
            ExpandableRow(
                title: "Thinking",
                systemImage: "brain",
                tint: .secondary,
                preview: ToolPreview.oneLine(text),
                detail: text,
                detailIsAside: true,
                loadDetail: detailLoader
            )
        case .tool(let name, let status, let args, let output):
            ToolRowView(
                name: name, status: status, args: args, output: output,
                loadDetail: detailLoader)
        case .question(let prompt, let options, let answer):
            QuestionRowView(
                prompt: prompt, options: options, answer: answer, dropped: questionDropped,
                onAnswer: answer == nil && !questionDropped
                    ? onOpenQuestion.map { open in { open(row.id) } } : nil)
        case .assumption(let questions, let response):
            VStack(alignment: .leading, spacing: 4) {
                AssumptionRowView(questions: questions, response: response)
                if row.detailAvailable { detailButton("Load full assumption") }
            }
        case .system(let text):
            systemRow(text)
        case .review(let review):
            ReviewRowView(review: review) {
                onOpenReview(review.task, review.reviewedSnapshot)
            }
        case .commit(let text, let sha):
            commitRow(text, sha: sha)
        case .coordination(let text):
            CoordinationRowView(text: text, loadDetail: detailLoader)
        case .forked(let parent):
            ForkedRowView(parent: parent)
        case .liveTail(let text):
            liveTail(
                text,
                append: row.liveAppend,
                appendBaseUTF8: row.liveAppendBaseUTF8
            )
        }
    }

    /// Disclosure-driven detail fetch for abbreviated rows, or nil when the row
    /// is already complete. Built here rather than inline: a `cond ? { … } : nil`
    /// ternary over a closure literal does not type-check.
    private var detailLoader: (@MainActor () async -> Void)? {
        guard row.detailAvailable else { return nil }
        let rowID = row.id
        let load = loadDetail
        return { await load(rowID) }
    }

    private func detailButton(_ title: String) -> some View {
        Button(title) {
            Analytics.action("transcript.load_detail")
            Task { await loadDetail(row.id) }
        }
            .font(.caption)
            .buttonStyle(.borderless)
    }

    /// "Fork from here" for a user turn: a new session holding everything
    /// before this message, with the message in its composer to edit and
    /// resend. Only durable turns (a `user_input` seq) can be forked.
    private var forkAction: MessageMenuAction? {
        guard let onFork, row.seq > 0 else { return nil }
        let seq = row.seq
        return MessageMenuAction(
            title: "Fork from here", systemImage: "arrow.triangle.branch"
        ) { onFork(seq) }
    }

    private func userBubble(
        text: String,
        pictures: [TranscriptRow.Picture],
        status: TranscriptRow.UserInputStatus?
    ) -> some View {
        HStack {
            Spacer(minLength: 40)
            VStack(alignment: .trailing, spacing: 8) {
                if !pictures.isEmpty {
                    LazyVGrid(
                        columns: pictures.count == 1
                            ? [GridItem(.flexible())]
                            : [GridItem(.flexible()), GridItem(.flexible())],
                        spacing: 6
                    ) {
                        ForEach(Array(pictures.enumerated()), id: \.offset) { _, picture in
                            TranscriptPicture(picture: picture, loadPicture: loadPicture)
                        }
                    }
                    .frame(maxWidth: pictures.count == 1 ? 260 : 300)
                    // A picture-only message offers its fork on the pictures.
                    .contentShape(.contextMenuPreview, RoundedRectangle(cornerRadius: 14))
                    .selectableMessage(nil, title: "Message", extra: text.isEmpty ? forkAction : nil)
                }
                if !text.isEmpty {
                    // Copy and Select Text come from the long-press menu below.
                    Text(text)
                        .padding(.horizontal, 12)
                        .padding(.vertical, 8)
                        .background(Theme.userBubble, in: RoundedRectangle(cornerRadius: 14))
                        .foregroundStyle(Color.primary)
                        .contentShape(.contextMenuPreview, RoundedRectangle(cornerRadius: 14))
                        .selectableMessage(text, title: "Message", extra: forkAction)
                }
                if let status {
                    Label(
                        status == .queued ? "Queued" : "Delivered",
                        systemImage: status == .queued ? "clock" : "checkmark"
                    )
                    .font(.caption2)
                    .foregroundStyle(.secondary)
                    .accessibilityLabel(status == .queued ? "Message queued" : "Message delivered")
                }
            }
        }
    }

    private func bubble(text: String, isUser: Bool, actor: String = "") -> some View {
        HStack {
            if isUser { Spacer(minLength: 40) }
            VStack(alignment: isUser ? .trailing : .leading, spacing: 2) {
                if !isUser, !actor.isEmpty {
                    Text(actor).font(.caption2).foregroundStyle(.secondary)
                }
                Group {
                    if isUser {
                        // User messages stay plain text — they were typed, not
                        // authored in markdown.
                        Text(text.isEmpty ? " " : text)
                            .textSelection(.enabled)
                    } else {
                        // Agent messages render as markdown (headings, lists,
                        // inline styles, fenced code blocks).
                        MarkdownText(text: text.isEmpty ? " " : text)
                    }
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 8)
                .background(
                    isUser ? Theme.userBubble : Color(.secondarySystemBackground),
                    in: RoundedRectangle(cornerRadius: 14)
                )
                .foregroundStyle(Color.primary)
                // Long-press offers Copy and Select Text (partial selection
                // needs UIKit; see SelectableTextSheet).
                .contentShape(.contextMenuPreview, RoundedRectangle(cornerRadius: 14))
                .selectableMessage(isUser || text.isEmpty ? nil : text, title: "Message")
            }
            if !isUser { Spacer(minLength: 40) }
        }
    }

    /// The finish message is the primary result of a session, not a lifecycle
    /// footnote: keep it always expanded, render its Markdown structure, and give
    /// it a distinct success card that remains easy to find in a long transcript.
    private func finalReport(_ text: String) -> some View {
        VStack(alignment: .leading, spacing: 10) {
            Label("Finished", systemImage: "checkmark.circle.fill")
                .font(.headline)
                .foregroundStyle(Theme.live)
            MarkdownText(text: text)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
        .overlay {
            RoundedRectangle(cornerRadius: 10)
                .stroke(Theme.live.opacity(0.4), lineWidth: 1)
        }
        .contentShape(.contextMenuPreview, RoundedRectangle(cornerRadius: 10))
        .selectableMessage(text, title: "Finished")
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Session finished")
    }

    private func systemRow(_ text: String) -> some View {
        // First-baseline alignment keeps the bullet on the first line of a
        // wrapped note instead of floating at its vertical middle.
        HStack(alignment: .firstTextBaseline, spacing: RowGutter.spacing) {
            Text("•")
                .font(.caption)
                .foregroundStyle(.tertiary)
                .frame(width: RowGutter.iconWidth)
                .accessibilityHidden(true)
            Text(text)
                .font(.caption)
                .foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    /// A commit row: like a system row, but tappable to drill into the commit's
    /// diff when a sha is present. Without a sha it degrades to a plain row.
    @ViewBuilder
    private func commitRow(_ text: String, sha: String) -> some View {
        if sha.isEmpty {
            systemRow(text)
        } else {
            Button {
                onOpenCommit(sha)
            } label: {
                HStack(alignment: .firstTextBaseline, spacing: RowGutter.spacing) {
                    Image(systemName: "arrow.triangle.branch")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .frame(width: RowGutter.iconWidth)
                    // The full message is one tap away in the diff view.
                    Text(text)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(2)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    Image(systemName: "chevron.right")
                        .font(.caption2)
                        .foregroundStyle(.tertiary)
                }
            }
            .buttonStyle(.plain)
        }
    }

    private var streamingLabel: String {
        if !row.actorEmoji.isEmpty { return "streaming" }
        let actor = row.actor.trimmingCharacters(in: .whitespacesAndNewlines)
        if !actor.isEmpty, actor != "coordinator" {
            return "\(actor) · streaming"
        }
        return model.isEmpty ? "streaming" : "\(model) · streaming"
    }

    private func liveTail(
        _ text: String,
        append: String?,
        appendBaseUTF8: Int?
    ) -> some View {
        HStack {
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 4) {
                    ProgressView().scaleEffect(0.6)
                    Text(streamingLabel)
                        .font(.caption2).foregroundStyle(.secondary)
                }
                // Unlike SwiftUI.Text, this keeps one TextKit storage/layout tree
                // alive and appends the new suffix for ordinary growing snapshots.
                // Replacing an ever-longer Text at 10 Hz repeatedly shaped and laid
                // out the full response, producing quadratic-feeling slowdown.
                IncrementalStreamingText(
                    text: text,
                    append: append,
                    appendBaseUTF8: appendBaseUTF8
                )
                .padding(.horizontal, 12)
                    .padding(.vertical, 8)
                    .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 14))
                    .foregroundStyle(.primary)
            }
            Spacer(minLength: 40)
        }
    }
}

/// One lazily-loaded picture inside a user transcript row. The placeholder is
/// intentionally durable: old logs and reclaimed payloads still communicate
/// that the original message contained a picture.
private struct TranscriptPicture: View {
    let picture: TranscriptRow.Picture
    let loadPicture: @Sendable (String) async -> Data?
    @State private var data: Data?
    @State private var finishedLoading = false

    var body: some View {
        Group {
            if let data, let image = UIImage(data: data) {
                Image(uiImage: image)
                    .resizable()
                    .scaledToFit()
                    .frame(maxHeight: 280)
            } else {
                VStack(spacing: 6) {
                    if !finishedLoading && !picture.attachmentID.isEmpty {
                        ProgressView()
                    } else {
                        Image(systemName: "photo")
                            .font(.title2)
                    }
                    Text("Picture attached")
                        .font(.caption)
                    if !picture.filename.isEmpty {
                        Text(picture.filename)
                            .font(.caption2)
                            .lineLimit(1)
                    }
                }
                .foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, minHeight: 100)
            }
        }
        .padding(4)
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 14))
        .clipShape(RoundedRectangle(cornerRadius: 14))
        .task(id: picture.attachmentID) {
            guard !picture.attachmentID.isEmpty else {
                finishedLoading = true
                return
            }
            data = await loadPicture(picture.attachmentID)
            finishedLoading = true
        }
        .accessibilityLabel(picture.filename.isEmpty ? "Picture attached" : "Picture attached, \(picture.filename)")
    }
}

/// A non-scrolling, selectable TextKit view optimized for snapshot-style model
/// output. Normal snapshots extend the previous text, so mutate NSTextStorage by
/// only the suffix and let TextKit incrementally lay out the addition. A retry or
/// other non-prefix replacement falls back to replacing the complete value.
private struct IncrementalStreamingText: UIViewRepresentable {
    let text: String
    let append: String?
    let appendBaseUTF8: Int?

    final class Coordinator {
        var renderedText = ""
        var renderedUTF8Count = 0
        var font: UIFont?
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeUIView(context: Context) -> UITextView {
        let view = UITextView()
        view.backgroundColor = .clear
        view.isEditable = false
        view.isSelectable = true
        view.isScrollEnabled = false
        view.textContainerInset = .zero
        view.textContainer.lineFragmentPadding = 0
        view.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        view.setContentHuggingPriority(.required, for: .vertical)
        return view
    }

    func updateUIView(_ view: UITextView, context: Context) {
        let font = UIFont.preferredFont(forTextStyle: .body)
        let foreground = UIColor.label
        let attributes: [NSAttributedString.Key: Any] = [
            .font: font,
            .foregroundColor: foreground,
        ]
        let coordinator = context.coordinator
        var nextUTF8Count = coordinator.renderedUTF8Count

        if coordinator.font != font {
            // Dynamic Type/style changes are rare and legitimately require a
            // complete relayout; streamed snapshots normally stay on append path.
            view.attributedText = NSAttributedString(string: text, attributes: attributes)
            nextUTF8Count = text.utf8.count
        } else if let append,
                  let appendBaseUTF8,
                  appendBaseUTF8 == coordinator.renderedUTF8Count {
            // Fast path from a daemon-provided verified base offset: no growing
            // prefix/count scan and no reconstruction of the accumulated string.
            if !append.isEmpty {
                view.textStorage.append(NSAttributedString(string: append, attributes: attributes))
            }
            nextUTF8Count = appendBaseUTF8 + append.utf8.count
        } else if text.hasPrefix(coordinator.renderedText) {
            // Compatibility path for older daemons that only send snapshots.
            let suffix = text.dropFirst(coordinator.renderedText.count)
            if !suffix.isEmpty {
                view.textStorage.append(NSAttributedString(string: String(suffix), attributes: attributes))
            }
            nextUTF8Count = text.utf8.count
        } else if text != coordinator.renderedText {
            // Retry/reset, lossy hint gap, or another non-prefix replacement.
            view.attributedText = NSAttributedString(string: text, attributes: attributes)
            nextUTF8Count = text.utf8.count
        }

        coordinator.renderedText = text
        coordinator.renderedUTF8Count = nextUTF8Count
        coordinator.font = font
    }

    func sizeThatFits(
        _ proposal: ProposedViewSize,
        uiView: UITextView,
        context: Context
    ) -> CGSize? {
        guard let width = proposal.width else { return nil }
        let fitted = uiView.sizeThatFits(
            CGSize(width: width, height: .greatestFiniteMagnitude))
        return CGSize(width: width, height: fitted.height)
    }
}

/// The leading column shared by compact transcript rows (tool calls, thinking,
/// lifecycle notes, commits, reviews): every icon or bullet is centred in the
/// same fixed-width slot so icons and text line up down the transcript.
private enum RowGutter {
    static let iconWidth: CGFloat = 16
    static let spacing: CGFloat = 6
    /// Leading inset that puts follow-on lines under a row's text column.
    static var textInset: CGFloat { iconWidth + spacing }
}

/// A `review_submitted` verdict: a scannable verdict line, then the reviewer's
/// summary in its own clamped paragraph (tap to expand), then the action to
/// inspect exactly the snapshot that was reviewed.
private struct ReviewRowView: View {
    let review: TranscriptRow.Review
    let onOpen: () -> Void

    @State private var expanded = false

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(alignment: .firstTextBaseline, spacing: RowGutter.spacing) {
                Image(systemName: symbol)
                    .font(.caption)
                    .foregroundStyle(tint)
                    .frame(width: RowGutter.iconWidth)
                Text(verdictLabel)
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(tint)
                    .layoutPriority(1)
                Text(meta)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .truncationMode(.tail)
            }
            .accessibilityElement(children: .combine)

            Group {
                if !review.summary.isEmpty {
                    Text(review.summary)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(expanded ? nil : 3)
                        .truncationMode(.tail)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                        .onTapGesture { withAnimation(.snappy) { expanded.toggle() } }
                        .accessibilityAddTraits(.isButton)
                        .accessibilityHint(expanded ? "Collapses the summary" : "Shows the full summary")
                }
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Button("View reviewed changes", action: onOpen)
                        .font(.caption)
                        .buttonStyle(.borderless)
                    if !review.reviewedSnapshot.isEmpty {
                        Text(String(review.reviewedSnapshot.prefix(7)))
                            .font(.caption2.monospaced())
                            .foregroundStyle(.tertiary)
                            .accessibilityLabel("Snapshot \(review.reviewedSnapshot.prefix(7))")
                    }
                }
            }
            .padding(.leading, RowGutter.textInset)
        }
    }

    private var meta: String {
        [review.reviewer, review.round.map { "round \($0)" } ?? "", review.findings]
            .filter { !$0.isEmpty }
            .joined(separator: " · ")
    }

    private var verdictLabel: String {
        switch review.verdict {
        case "ACCEPT": return "Accepted"
        case "REVISE": return "Revise"
        default: return review.verdict.capitalized
        }
    }

    private var symbol: String {
        switch review.verdict {
        case "ACCEPT": return "checkmark.seal.fill"
        case "REVISE": return "arrow.uturn.backward.circle.fill"
        default: return "questionmark.circle"
        }
    }

    private var tint: Color {
        switch review.verdict {
        case "ACCEPT": return Theme.live
        case "REVISE": return Theme.attention
        default: return .secondary
        }
    }
}

/// The `session_forked` marker ending a fork's copied history: "Forked from
/// <session>", opening that session on tap.
private struct ForkedRowView: View {
    @Environment(AppModel.self) private var app
    let parent: String

    var body: some View {
        if parent.isEmpty {
            label(chevron: false)
        } else {
            Button {
                Analytics.action("transcript.open_fork_parent")
                if let url = URL(string: "ycc://session/\(parent)") { app.handleDeepLink(url) }
            } label: {
                label(chevron: true)
            }
            .buttonStyle(.plain)
            .accessibilityHint("Opens the session this one was forked from")
        }
    }

    private func label(chevron: Bool) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: RowGutter.spacing) {
            Image(systemName: "arrow.triangle.branch")
                .font(.caption)
                .foregroundStyle(.secondary)
                .frame(width: RowGutter.iconWidth)
            Text(parent.isEmpty ? "Forked" : "Forked from \(parent)")
                .font(.caption)
                .foregroundStyle(.secondary)
                .lineLimit(1)
                .truncationMode(.middle)
                .frame(maxWidth: .infinity, alignment: .leading)
            if chevron {
                Image(systemName: "chevron.right")
                    .font(.caption2)
                    .foregroundStyle(.tertiary)
            }
        }
        .contentShape(Rectangle())
    }
}

/// A `coordination_notice` row: what other sessions are doing, as the daemon
/// told the coordinator (an overlap notice or a notice board digest). Distinct
/// from lifecycle notes, folded to its first line; expanded, session ids link
/// to their session.
private struct CoordinationRowView: View {
    let text: String
    /// Fetches the full text of an abbreviated (indexed) row on expansion.
    var loadDetail: (@MainActor () async -> Void)?

    @State private var expanded = false

    var body: some View {
        let variant = CoordinationFormat.variant(text)
        VStack(alignment: .leading, spacing: 6) {
            Button {
                Analytics.action(expanded ? "transcript.collapse_row" : "transcript.expand_row",
                                 attrs: ["row": "coordination"])
                let opening = !expanded
                withAnimation(.snappy) { expanded.toggle() }
                if opening, let loadDetail { Task { await loadDetail() } }
            } label: {
                HStack(spacing: RowGutter.spacing) {
                    Image(systemName: variant == .board ? "flag" : "arrow.left.arrow.right")
                        .font(.caption)
                        .foregroundStyle(Theme.info)
                        .frame(width: RowGutter.iconWidth)
                    Text(variant.title)
                        .font(.caption.weight(.medium))
                        .foregroundStyle(Theme.info)
                    if !expanded {
                        Text(CoordinationFormat.headline(text))
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                            .truncationMode(.tail)
                    }
                    Spacer(minLength: 4)
                    Image(systemName: expanded ? "chevron.up" : "chevron.down")
                        .font(.caption2).foregroundStyle(.tertiary)
                }
            }
            .buttonStyle(.plain)
            .accessibilityLabel("\(variant.title): \(CoordinationFormat.headline(text))")

            if expanded {
                SessionLinkedText(text: text)
                    .font(.footnote)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(10)
                    .background(Theme.info.opacity(0.08), in: RoundedRectangle(cornerRadius: 10))
            }
        }
    }
}

/// A collapsed one-liner that expands to reveal detail text on tap.
private struct ExpandableRow: View {
    let title: String
    let systemImage: String
    var tint: Color = .secondary
    /// A one-line hint of the body, shown while collapsed. Without it a stack of
    /// "Thinking" rows says nothing about what the agent was actually weighing.
    var preview: String = ""
    let detail: String
    /// Render the body as a quiet aside (dimmed + italic) rather
    /// than as prose competing with the model's actual reply.
    var detailIsAside = false
    var loadDetail: (@MainActor () async -> Void)?

    @State private var expanded = false

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Button {
                let opening = !expanded
                withAnimation(.snappy) { expanded.toggle() }
                if opening, let loadDetail { Task { await loadDetail() } }
            } label: {
                HStack(spacing: RowGutter.spacing) {
                    Image(systemName: systemImage)
                        .font(.caption)
                        .foregroundStyle(tint)
                        .frame(width: RowGutter.iconWidth)
                    Text(title)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    if !preview.isEmpty, !expanded {
                        Text(preview)
                            .font(.caption)
                            .foregroundStyle(.tertiary)
                            .lineLimit(1)
                            .truncationMode(.tail)
                    }
                    Spacer(minLength: 4)
                    Image(systemName: expanded ? "chevron.up" : "chevron.down")
                        .font(.caption2).foregroundStyle(.tertiary)
                }
            }
            .buttonStyle(.plain)

            if expanded {
                Group {
                    if detailIsAside {
                        Text(detail)
                            .font(.footnote.italic())
                            .foregroundStyle(.secondary)
                    } else {
                        Text(detail)
                            .font(.callout)
                    }
                }
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(10)
                .background(Color(.tertiarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
            }
        }
    }
}

/// A tool call collapsed to `icon + name + what it acted on`, expandable to the
/// full args and output. The argument preview is what makes a long transcript
/// scannable — a column of bare "Bash ✓" rows carries no information.
private struct ToolRowView: View {
    let name: String
    let status: TranscriptRow.ToolStatus
    let args: String
    let output: String
    var loadDetail: (@MainActor () async -> Void)?
    /// The argument summary. Parsing `args` JSON is the expensive part of a
    /// collapsed tool row, and `body` read it twice (label + accessibility);
    /// compute it once per row value instead.
    private let preview: String

    @State private var expanded = false

    init(
        name: String, status: TranscriptRow.ToolStatus, args: String, output: String,
        loadDetail: (@MainActor () async -> Void)? = nil
    ) {
        self.name = name
        self.status = status
        self.args = args
        self.output = output
        self.loadDetail = loadDetail
        self.preview = ToolPreview.summary(tool: name, args: args)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Button {
                let opening = !expanded
                withAnimation(.snappy) { expanded.toggle() }
                if opening, let loadDetail { Task { await loadDetail() } }
            } label: {
                HStack(spacing: RowGutter.spacing) {
                    Image(systemName: ToolPreview.symbol(for: name))
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .frame(width: RowGutter.iconWidth)
                    Text(name)
                        .font(.caption.monospaced())
                        .foregroundStyle(.primary)
                        .layoutPriority(1)
                    if !preview.isEmpty {
                        Text(preview)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                            .truncationMode(.tail)
                    }
                    Spacer(minLength: 4)
                    statusBadge
                    Image(systemName: expanded ? "chevron.up" : "chevron.down")
                        .font(.caption2).foregroundStyle(.tertiary)
                }
            }
            .buttonStyle(.plain)

            if expanded {
                VStack(alignment: .leading, spacing: 8) {
                    if !args.isEmpty { detailBlock(label: "args", text: args) }
                    if !output.isEmpty { detailBlock(label: "output", text: output) }
                }
            }
        }
        .accessibilityElement(children: .combine)
        .accessibilityLabel(preview.isEmpty ? name : "\(name), \(preview)")
    }

    private var statusBadge: some View {
        Group {
            switch status {
            case .running:
                ProgressView().scaleEffect(0.6)
            case .ok:
                Image(systemName: "checkmark.circle.fill").foregroundStyle(Theme.live)
            case .error:
                Image(systemName: "xmark.circle.fill").foregroundStyle(Theme.danger)
            }
        }
        .font(.caption2)
    }

    private func detailBlock(label: String, text: String) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(label).font(.caption2).foregroundStyle(.secondary)
            Text(text)
                .font(.caption.monospaced())
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(8)
                .background(Color(.tertiarySystemBackground), in: RoundedRectangle(cornerRadius: 8))
        }
    }
}

/// Reports, after the fact, whether the view it backs is in a window: proof
/// that a presented sheet's content reached the screen, which `onAppear` is
/// not.
private struct WindowPresenceProbe: UIViewRepresentable {
    let onChange: (Bool) -> Void

    func makeUIView(context: Context) -> ProbeView {
        let view = ProbeView()
        view.isUserInteractionEnabled = false
        view.onChange = onChange
        return view
    }

    func updateUIView(_ view: ProbeView, context: Context) {
        view.onChange = onChange
    }

    final class ProbeView: UIView {
        var onChange: ((Bool) -> Void)?

        override func didMoveToWindow() {
            super.didMoveToWindow()
            let inWindow = window != nil
            // Not during UIKit's hierarchy update: state writes belong to the
            // next run-loop turn (delivered even if this view is gone by then).
            let report = onChange
            DispatchQueue.main.async { report?(inWindow) }
        }
    }
}

/// A pending or resolved `ask_user` question row.
private struct QuestionRowView: View {
    let prompt: String
    let options: [String]
    let answer: String?
    /// Unanswered when the session was forked after it: closed, not waiting.
    var dropped = false
    /// Opens the answer sheet; set only while the question waits.
    var onAnswer: (() -> Void)?

    var body: some View {
        if let onAnswer {
            // A tap gesture rather than a Button: a button label would swallow
            // taps on the prompt's pictures and file links.
            card
                .contentShape(RoundedRectangle(cornerRadius: 10))
                .onTapGesture(perform: onAnswer)
                .accessibilityAddTraits(.isButton)
                .accessibilityHint("Opens the answer sheet")
        } else {
            card
        }
    }

    private var card: some View {
        // Attention is "needs you"; once answered the card goes neutral so an
        // old question doesn't keep reading as an open gate.
        let waiting = answer == nil && !dropped
        let tint: Color = waiting ? Theme.attention : .secondary
        return VStack(alignment: .leading, spacing: 6) {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                Image(systemName: answer != nil ? "checkmark.bubble" : waiting ? "questionmark.bubble" : "bubble")
                    .foregroundStyle(answer != nil ? Theme.live : waiting ? Theme.attention : .secondary)
                // Markdown, as in the answer sheet: a question about a picture
                // or a file shows it here too.
                MarkdownText(text: prompt).font(.callout.weight(.medium))
            }
            if !options.isEmpty {
                ForEach(Array(options.enumerated()), id: \.offset) { _, option in
                    Text("• \(option)").font(.caption).foregroundStyle(.secondary)
                }
            }
            if let answer {
                // A non-nil answer means the gate is closed, even if the text
                // is empty (an option-only or blank batch slot) — never keep
                // telling the user to answer a question they answered.
                Text(answer.isEmpty ? "Answered" : "Answered: \(answer)")
                    .font(.caption)
                    .foregroundStyle(Theme.live)
            } else if dropped {
                Text("not answered before the fork")
                    .font(.caption2.monospaced())
                    .foregroundStyle(.secondary)
            } else {
                Text(onAnswer == nil ? "waiting for an answer" : "waiting for an answer · tap to answer")
                    .font(.caption2.monospaced())
                    .foregroundStyle(Theme.attention)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(10)
        .background(tint.opacity(0.08), in: RoundedRectangle(cornerRadius: 10))
        .overlay(RoundedRectangle(cornerRadius: 10).strokeBorder(tint.opacity(0.3)))
    }
}

/// Unattended handling is evidence in the transcript, never an interactive gate.
private struct AssumptionRowView: View {
    let questions: [SessionProjection.Question]
    let response: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Label("Unattended — system assumption", systemImage: "gearshape")
                .font(.callout.weight(.medium))
            ForEach(Array(questions.enumerated()), id: \.offset) { _, question in
                Text(question.prompt).font(.callout)
                ForEach(Array(question.options.enumerated()), id: \.offset) { _, option in
                    Text("• \(option)").font(.caption)
                }
            }
            if let response {
                Text(response.isEmpty ? "Answered automatically" : "Answered automatically: \(response)")
                    .font(.caption)
            } else {
                Text("Answering automatically…").font(.caption)
            }
        }
        .foregroundStyle(.secondary)
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(10)
        .background(Color(.tertiarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
    }
}

/// The answer sheet for a pending `ask_user` gate. A single question offers its
/// suggested options as buttons plus a free-text field (`AnswerQuestion`). A
/// batch renders one section per question and submits positionally
/// (`AnswerQuestions`, `answers[i]`). The sheet auto-dismisses when the gate
/// clears (answered here or from another client) via the parent's `onChange`.
private struct QuestionSheet: View {
    let pending: SessionProjection.PendingQuestion
    /// The project's active notices (session coordination); may be empty.
    var notices: [Ycc_V1_ProjectNotice] = []
    /// (optionIndex, text): optionIndex >= 0 selects an option, -1 sends text.
    /// `@MainActor` because these callbacks touch the session/app view models.
    let onAnswerSingle: @MainActor (Int, String) async -> Void
    /// Positional batch answers.
    let onAnswerBatch: @MainActor ([(text: String, optionIndex: Int)]) async -> Void

    @Environment(\.dismiss) private var dismiss
    /// Set on the first submit: the sheet dismisses at once and the answer is
    /// sent in the background, so a second tap before the dismissal finishes
    /// must not send again.
    @State private var submitted = false
    /// Per-question drafts (picked option or typed text), keyed to the gate.
    @State private var answers: QuestionAnswers
    /// The question the keyboard's 1…9 answer (Tab moves it).
    @State private var current = 0
    /// The question whose answer field is being typed in.
    @FocusState private var typingAnswer: Int?

    init(
        pending: SessionProjection.PendingQuestion,
        notices: [Ycc_V1_ProjectNotice] = [],
        onAnswerSingle: @escaping @MainActor (Int, String) async -> Void,
        onAnswerBatch: @escaping @MainActor ([(text: String, optionIndex: Int)]) async -> Void
    ) {
        self.pending = pending
        self.notices = notices
        self.onAnswerSingle = onAnswerSingle
        self.onAnswerBatch = onAnswerBatch
        _answers = State(initialValue: QuestionAnswers(for: pending))
    }

    var body: some View {
        NavigationStack {
            ScrollViewReader { proxy in
                Form {
                    ForEach(Array(pending.questions.enumerated()), id: \.offset) { index, question in
                        // The question is the point of this sheet: render it as
                        // full-size prose, not a small-caps section header that
                        // truncates a multi-sentence, self-contained ask. It is a
                        // clear row in its own section (not a header, and not the
                        // answers' first row) so the answers stay a properly
                        // rounded card and `scrollTo` can land on it: a Form
                        // resolves header and Section ids to the first row, so
                        // advancing used to hide the question under the nav bar.
                        Section {
                            VStack(alignment: .leading, spacing: 4) {
                                if pending.isBatch {
                                    Text("\(index + 1)/\(pending.questions.count)")
                                        .font(.caption.monospaced())
                                        .foregroundStyle(Color.secondary)
                                        .accessibilityLabel("Question \(index + 1) of \(pending.questions.count)")
                                }
                                MarkdownText(text: question.prompt)
                                    .font(.callout)
                                    .foregroundStyle(Color.primary)
                            }
                            .accessibilityElement(children: .combine)
                            .accessibilityAddTraits(.isHeader)
                            .listRowBackground(Color.clear)
                            .listRowInsets(EdgeInsets(top: 12, leading: 16, bottom: 4, trailing: 16))
                            .overlay {
                                KeyCursorOutline(isShown: pending.isBatch && index == current && showsKeys)
                                    .padding(.horizontal, -10)
                                    .padding(.vertical, -6)
                            }
                            .id(Self.anchor(forQuestion: index))
                        }
                        .listSectionSpacing(0)
                        Section {
                            ForEach(Array(question.options.enumerated()), id: \.offset) { optIdx, option in
                                optionRow(index: index, optIdx: optIdx, option: option, proxy: proxy)
                            }
                            TextField(
                                question.options.isEmpty ? "Type an answer…" : "Or type your own…",
                                text: binding(index), axis: .vertical)
                                .lineLimit(1...4)
                                .focused($typingAnswer, equals: index)
                            if !pending.isBatch {
                                singleSendSection
                            }
                        }
                        .listSectionSpacing(20)
                    }

                    if pending.isBatch {
                        Section {
                            Button {
                                submitBatch()
                            } label: {
                                HStack {
                                    Spacer()
                                    Text("Submit answers").fontWeight(.semibold)
                                    Spacer()
                                }
                            }
                            .disabled(!canSubmitBatch)
                        } footer: {
                            if !canSubmitBatch {
                                Text("Answer every question to submit.")
                            }
                        }
                        .id(Self.submitAnchor)
                        .listRowBackground(canSubmitBatch ? Theme.accentFill : Color(.tertiarySystemFill))
                        .foregroundStyle(canSubmitBatch ? Theme.onAccentFill : Color.secondary)
                    }

                    // After the answers, so the question stays on top: what
                    // the project's sessions were told, which may hold the
                    // context the question asks about.
                    QuestionNoticesSection(notices: notices)
                }
                .keyActions(.screen, keyboardActions(proxy: proxy))
                .keyboardShortcutHelp()
            }
            // The sheet's `.id(rowID)` rebuilds it for a new gate; this keeps
            // the drafts sized if the same gate changes shape.
            .onChange(of: pending) { _, newValue in answers.sync(to: newValue) }
            // Typing in a question's field makes it the keyboard's.
            .onChange(of: typingAnswer) { _, index in
                if let index { current = index }
            }
            .navigationTitle(pending.isBatch ? "Answer questions" : "Question")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                // Batches submit from the bottom section only (it is also the
                // auto-scroll target after the last answer).
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                }
            }
        }
    }

    /// Scroll anchors, so answering one question can carry the user to the next
    /// one (and to the submit button after the last).
    private static func anchor(forQuestion index: Int) -> String { "question-\(index)" }
    private static let submitAnchor = "submit"

    private func optionRow(
        index: Int, optIdx: Int, option: String, proxy: ScrollViewProxy
    ) -> some View {
        Button {
            if pending.isBatch {
                answers.select(option: optIdx, at: index)
                advance(from: index, proxy: proxy)
            } else {
                // Single question: an option tap answers immediately.
                submitSingle(optionIndex: optIdx, text: "")
            }
        } label: {
            HStack(spacing: 10) {
                Image(systemName: answers.selection(at: index) == optIdx
                    ? "largecircle.fill.circle" : "circle")
                    .foregroundStyle(answers.selection(at: index) == optIdx ? Color.accentColor : .secondary)
                Text(option)
                    // Color.primary, not `.primary`: inside a Form button the
                    // hierarchical style resolves to the tint (accent).
                    .foregroundStyle(Color.primary)
                    .multilineTextAlignment(.leading)
                Spacer(minLength: 0)
                if showsKeys, index == current, optIdx < 9 {
                    Text("\(optIdx + 1)")
                        .font(.caption.monospaced())
                        .foregroundStyle(Color.secondary)
                        .accessibilityHidden(true)
                }
            }
        }
    }

    /// The keyboard is in use: the current question and its option keys show.
    private var showsKeys: Bool { KeyboardHub.shared.showsFocus }

    /// 1…9 answer the current question with that option, Tab and ⇧Tab move
    /// between a batch's questions, ⌘↩ sends and Esc cancels.
    private func keyboardActions(proxy: ScrollViewProxy) -> [KeyAction] {
        let options = pending.questions.indices.contains(current) ? pending.questions[current].options.count : 0
        var actions = (0..<min(options, 9)).map { option in
            KeyAction("question.option_\(option + 1)", "Pick that option", group: "Question",
                      .key(String(option + 1)), listLabel: "1…9", hidden: option > 0, inSwitcher: false) {
                pick(option: option, proxy: proxy)
            }
        }
        if pending.isBatch {
            actions += [
                KeyAction("question.next", "Next question", group: "Question", KeyChord(.tab),
                          inSwitcher: false, fromTextFields: true) {
                    go(to: (current + 1) % pending.questions.count, proxy: proxy)
                },
                KeyAction("question.previous", "Previous question", group: "Question",
                          KeyChord(.tab, .shift), inSwitcher: false, fromTextFields: true) {
                    go(to: (current + pending.questions.count - 1) % pending.questions.count, proxy: proxy)
                },
            ]
        }
        actions += [
            KeyAction("question.submit", pending.isBatch ? "Submit answers" : "Send the typed answer",
                      group: "Question", KeyChord(.returnKey, .command)) {
                if pending.isBatch {
                    submitBatch()
                } else if answers.hasText(at: 0) {
                    submitSingle(optionIndex: -1, text: answers.text(at: 0))
                }
            },
            KeyAction("question.cancel", "Cancel", group: "Question", KeyChord(.escape), fromTextFields: true) {
                dismiss()
            },
        ]
        return actions
    }

    /// A number key: the option's tap on the current question.
    private func pick(option: Int, proxy: ScrollViewProxy) {
        guard pending.questions.indices.contains(current),
              option < pending.questions[current].options.count else { return }
        if pending.isBatch {
            answers.select(option: option, at: current)
            advance(from: current, proxy: proxy)
        } else {
            submitSingle(optionIndex: option, text: "")
        }
    }

    /// Tab: the next question, its answer field taking the typing if one had it.
    private func go(to index: Int, proxy: ScrollViewProxy) {
        current = index
        if typingAnswer != nil { typingAnswer = index }
        withAnimation(.snappy) {
            proxy.scrollTo(Self.anchor(forQuestion: index), anchor: .top)
        }
    }

    /// After answering question `index`, bring the next unanswered question (or
    /// the submit button) into view. Scanning for the next *unanswered* question
    /// keeps revisiting an earlier answer from bouncing the user back down.
    private func advance(from index: Int, proxy: ScrollViewProxy) {
        let next = answers.nextUnanswered(after: index)
        // The keyboard's question follows (it stays put after the last).
        if let next { current = next }
        let target = next.map(Self.anchor(forQuestion:)) ?? Self.submitAnchor
        withAnimation(.snappy) {
            proxy.scrollTo(target, anchor: .top)
        }
    }

    /// A binding to a per-question text draft.
    private func binding(_ index: Int) -> Binding<String> {
        Binding(get: { answers.text(at: index) }, set: { answers.setText($0, at: index) })
    }

    /// For a single question, provide an inline send action for free text.
    private var singleSendSection: some View {
        Button("Send") {
            submitSingle(optionIndex: -1, text: answers.text(at: 0))
        }
        .disabled(!answers.hasText(at: 0))
    }

    /// Whether the drafts answer every question the sheet shows.
    private var canSubmitBatch: Bool { answers.isComplete(for: pending) }

    private func submitBatch() {
        guard !submitted, canSubmitBatch else { return }
        let batch = answers.batchAnswers
        submitted = true
        dismiss()
        Task { await onAnswerBatch(batch) }
    }

    /// Dismiss immediately and answer in the background; the view model closes
    /// the gate optimistically and restores it with an alert on failure.
    private func submitSingle(optionIndex: Int, text: String) {
        guard !submitted else { return }
        submitted = true
        dismiss()
        Task { await onAnswerSingle(optionIndex, text) }
    }
}

private struct WorkingChangesTarget: Hashable, Identifiable {
    let task: String
    let snapshot: String
    var id: String { task + ":" + snapshot }
}

/// A commit to drill into via the diff viewer, from a tapped `commit_made` row.
/// `Identifiable` drives `navigationDestination(item:)`.
private struct CommitDiffTarget: Identifiable, Hashable {
    let sha: String
    var id: String { sha }
    /// A short display sha for the nav title (first 8 chars).
    var shortSha: String { String(sha.prefix(8)) }
}

/// A focused task opened from the session header's long-press menu.
private struct HeaderTaskTarget: Identifiable, Hashable {
    let id: String
}

/// A message this client submitted that the durable log has not echoed yet.
/// Rendered like a user bubble (dimmed) with its delivery state; a failed send
/// offers Retry, or Edit to take the text back into the composer.
private struct PendingUserMessageRow: View {
    let message: SessionViewModel.PendingUserMessage
    let onRetry: () -> Void
    let onEdit: () -> Void

    var body: some View {
        HStack {
            Spacer(minLength: 40)
            VStack(alignment: .trailing, spacing: 6) {
                if !message.images.isEmpty {
                    Label(
                        message.images.count == 1 ? "1 picture" : "\(message.images.count) pictures",
                        systemImage: "photo")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                if !message.text.isEmpty {
                    Text(message.text)
                        .padding(.horizontal, 12)
                        .padding(.vertical, 8)
                        .background(
                            Theme.userBubble.opacity(message.isFailed ? 0.5 : 0.8),
                            in: RoundedRectangle(cornerRadius: 14))
                        .foregroundStyle(Color.primary)
                }
                statusLine
            }
        }
    }

    @ViewBuilder
    private var statusLine: some View {
        switch message.status {
        case .sending:
            Label("Sending…", systemImage: "arrow.up.circle")
                .font(.caption2)
                .foregroundStyle(.secondary)
        case .sent:
            Label("Sent", systemImage: "checkmark")
                .font(.caption2)
                .foregroundStyle(.secondary)
        case .failed(let reason):
            VStack(alignment: .trailing, spacing: 4) {
                Label("Not sent: \(reason)", systemImage: "exclamationmark.circle")
                    .font(.caption2)
                    .foregroundStyle(Theme.danger)
                    .multilineTextAlignment(.trailing)
                HStack(spacing: 8) {
                    Button("Edit", action: onEdit)
                        .buttonStyle(.bordered)
                    Button("Retry", action: onRetry)
                        .buttonStyle(.accent)
                }
                .font(.caption.weight(.semibold))
                .controlSize(.small)
            }
        }
    }
}
