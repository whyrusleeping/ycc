import SwiftUI
import YccKit
import YccProto

/// A destination pushed onto the home navigation stack. One enum for every push
/// keeps the stack path-driven (so the drawer can navigate) instead of scattering
/// `navigationDestination(item:)` bindings across the screen.
enum HomeDestination: Hashable {
    /// A session transcript. `live` selects `Subscribe` over
    /// `GetSessionTranscript`; `title` is the already-derived display name so
    /// the pushed screen is identifiable before its first event arrives.
    /// A non-empty `focusRow` opens the transcript at that row (a session
    /// search hit) instead of the latest one. `tasks` are focused task ids the
    /// source already knows (a search hit's summary), for the header until the
    /// session list or the transcript supplies them.
    case session(
        id: String, project: String, live: Bool, title: String, focusRow: String = "",
        tasks: [String] = [])
    /// A backlog task's detail screen. `title` is the already-loaded summary
    /// title so the pushed screen is identifiable before its detail arrives.
    /// `focusReply` scrolls to and focuses the owner-task response composer.
    case taskDetail(project: String, taskID: String, title: String, focusReply: Bool = false)
    case backlog(project: String)
    case workLoop(project: String)
    case workstreams(project: String)
    /// A project's live sessions and notice board (session coordination).
    case liveSessions(project: String)
    /// A project's watches (recurring daemon checks), and one watch's detail.
    case watches(project: String)
    case watch(project: String, name: String)
    case usage(project: String)
    /// The agents' project memory (memory.md), read-only.
    case memory(project: String)
    /// A project file or folder (read-only browser/viewer), optionally
    /// resolved against a session's worktree.
    case file(FileRoute)
    /// A project's git history (one branch's commits), and a commit's diff.
    case history(project: String)
    case commitDiff(project: String, sha: String)
    case settings
    /// Open owner tasks across every project ("Your tasks").
    case yourTasks
}

// MARK: - Slide-over container

/// A left-edge slide-over drawer using the Slack / Discord interaction model.
/// The drawer overlays the *whole* navigation stack, so
/// the current destination is preserved underneath while it is open.
///
/// It opens from a hamburger button (`isOpen`) or an interactive swipe from the
/// left edge, and closes by tapping the scrim, swiping it back, or selecting a
/// destination. The edge grab area is deliberately narrow so it never competes
/// with a list's vertical scrolling or a row's swipe actions.
struct DrawerContainer<Drawer: View, Content: View>: View {
    @Binding var isOpen: Bool
    /// Whether a left-edge swipe may reveal the drawer. Pass `false` while a
    /// screen is pushed, so the edge belongs to the system's interactive back
    /// gesture instead of fighting it.
    var edgeSwipeEnabled = true

    private let drawer: () -> Drawer
    private let content: () -> Content

    /// Live horizontal translation of an in-flight open/close drag.
    @State private var dragX: CGFloat = 0
    /// Measured container width. Read from a background reader rather than
    /// wrapping the body in a `GeometryReader`, which would strip the navigation
    /// stack's safe area and leave a gap under the status bar.
    @State private var containerWidth: CGFloat = 375
    /// The container's leading safe-area inset (a landscape notch, or the
    /// status rail on a foldable's cover display). The drawer lays out inside
    /// the safe area, so closing must also slide it past this.
    @State private var leadingInset: CGFloat = 0

    /// How far in from the leading edge a swipe may start and still open.
    private let edgeGrabWidth: CGFloat = 24
    private let openAnimation = Animation.interactiveSpring(response: 0.34, dampingFraction: 0.86)

    init(
        isOpen: Binding<Bool>,
        edgeSwipeEnabled: Bool = true,
        @ViewBuilder drawer: @escaping () -> Drawer,
        @ViewBuilder content: @escaping () -> Content
    ) {
        _isOpen = isOpen
        self.edgeSwipeEnabled = edgeSwipeEnabled
        self.drawer = drawer
        self.content = content
    }

    /// Drawer width: a large fraction of the screen, clamped so it stays usable
    /// from an iPhone SE up to a Pro Max.
    private var width: CGFloat { min(max(containerWidth * 0.78, 260), 330) }

    var body: some View {
        let closedX = -(width + leadingInset)
        let restingX: CGFloat = isOpen ? 0 : closedX
        let x = min(0, max(closedX, restingX + dragX))
        // 0 = fully closed, 1 = fully open. Drives scrim and shadow so a
        // half-finished swipe looks continuous rather than snapping. Kept as a
        // `Double` because that is what `opacity` and `shadow` take.
        let progress = Double(1 - (x / closedX))

        return ZStack(alignment: .leading) {
            content()

            if progress > 0.001 {
                Color.black
                    .opacity(0.35 * progress)
                    .ignoresSafeArea()
                    .contentShape(Rectangle())
                    .onTapGesture { setOpen(false) }
                    .gesture(closeDrag())
                    .accessibilityAddTraits(.isButton)
                    .accessibilityLabel("Close menu")
            }

            drawer()
                .frame(width: width, alignment: .topLeading)
                .frame(maxHeight: .infinity, alignment: .top)
                .background {
                    Color(.secondarySystemBackground)
                        .ignoresSafeArea()
                }
                .offset(x: x)
                .shadow(color: .black.opacity(0.22 * progress), radius: 16, x: 4)
                .accessibilityHidden(progress < 0.5)
        }
        // Simultaneous (not an overlaid grab strip): an invisible hit-testable
        // strip would swallow taps on the leading edge of every list row.
        .simultaneousGesture(
            edgeOpenDrag(),
            including: (isOpen || !edgeSwipeEnabled) ? .subviews : .all)
        .background {
            GeometryReader { geometry in
                Color.clear
                    .onAppear { containerWidth = geometry.size.width }
                    .onChange(of: geometry.size.width) { _, newWidth in
                        containerWidth = newWidth
                    }
            }
            .ignoresSafeArea()
        }
        // The container sits at the window's leading edge, so where its safe
        // area starts is the leading inset.
        .onGeometryChange(for: CGFloat.self) { max(0, $0.frame(in: .global).minX) } action: {
            leadingInset = $0
        }
        .animation(openAnimation, value: isOpen)
    }

    private func setOpen(_ open: Bool) {
        withAnimation(openAnimation) {
            dragX = 0
            isOpen = open
        }
    }

    /// A rightward swipe that starts within ``edgeGrabWidth`` of the leading
    /// edge reveals the drawer. Runs alongside the content's own gestures, so
    /// the guards below are what keep an ordinary list scroll from dragging it.
    private func edgeOpenDrag() -> some Gesture {
        DragGesture(minimumDistance: 12, coordinateSpace: .local)
            .onChanged { value in
                guard !isOpen,
                      value.startLocation.x <= edgeGrabWidth,
                      abs(value.translation.width) > abs(value.translation.height)
                else { return }
                dragX = max(0, value.translation.width)
            }
            .onEnded { value in
                guard dragX > 0 else { return }
                let committed = value.translation.width > width * 0.33
                    || value.predictedEndTranslation.width > width * 0.6
                setOpen(committed)
            }
    }

    /// A leftward swipe anywhere on the scrim puts the drawer back.
    private func closeDrag() -> some Gesture {
        DragGesture(minimumDistance: 8)
            .onChanged { value in
                dragX = min(0, value.translation.width)
            }
            .onEnded { value in
                let committed = value.translation.width < -width * 0.33
                    || value.predictedEndTranslation.width < -width * 0.6
                setOpen(!committed)
            }
    }
}

// MARK: - Drawer content

/// The workspace drawer's contents: the daemon-wide recent-session inbox, the
/// registered projects with live-activity badges, and the account footer. The
/// Usage lives here as an unscoped, all-projects rollup. The other project-scoped
/// destinations (backlog / workstreams), along with a project-scoped Usage entry,
/// hang off the toolbar of each project's session list instead.
struct WorkspaceDrawer: View {
    /// The active server profile's display name, shown under the wordmark.
    let serverName: String
    let model: SessionListModel
    /// The detail column's current root destination when shown inside the
    /// two-pane sidebar, so Usage and Settings reflect active selection.
    var activeDestination: HomeDestination? = nil
    /// The subscription allowance at a glance, under the server name; nil
    /// (no subscription accounts, or not loaded yet) leaves it out.
    var allowance: SubscriptionAllowanceSummary? = nil
    /// Shown in the two-pane sidebar header to step straight back to the
    /// current scope's session list without changing projects.
    var onReturnToSessions: (() -> Void)? = nil

    /// Select the daemon-wide feed (`nil`) or a named project.
    let onSelectProject: (String?) -> Void
    let onOpen: (HomeDestination) -> Void
    let onAddProject: () -> Void
    let onRenameProject: (Ycc_V1_ProjectInfo) -> Void
    let onRemoveProject: (Ycc_V1_ProjectInfo) -> Void
    let onDisconnect: () -> Void

    var body: some View {
        VStack(spacing: 0) {
            header
            Divider()
            ScrollView {
                VStack(alignment: .leading, spacing: 2) {
                    DrawerRow(
                        title: "Recent sessions",
                        systemImage: "clock.arrow.circlepath",
                        isSelected: model.selectedProject == nil && !model.showsNeedsYou,
                        activity: model.totalActivity
                    ) { onSelectProject(nil) }

                    sectionHeader("Projects")
                    ForEach(model.projects, id: \.name) { project in
                        DrawerRow(
                            title: project.name,
                            systemImage: "folder",
                            isSelected: model.selectedProject == project.name,
                            detail: project.hasGit ? gitSyncBadge(project.git) : nil,
                            activity: model.activity(forProject: project.name)
                        ) { onSelectProject(project.name) }
                            .contextMenu {
                                Button {
                                    onRenameProject(project)
                                } label: {
                                    Label("Rename project…", systemImage: "pencil")
                                }
                                Button(role: .destructive) {
                                    onRemoveProject(project)
                                } label: {
                                    Label("Remove project…", systemImage: "trash")
                                }
                            }
                    }
                    DrawerRow(
                        title: "Add project…",
                        systemImage: "folder.badge.plus",
                        // Tinted, not muted: it is an action, and grey made it
                        // read as a disabled row.
                        tint: .accentColor,
                        action: onAddProject)
                }
                .padding(.horizontal, 10)
                .padding(.top, 10)
                .padding(.bottom, 16)
            }
            Divider()
            footer
        }
    }

    /// The scope the sidebar's session page shows.
    private var scopeName: String {
        model.showsNeedsYou ? "Needs you" : model.selectedProject ?? "Recent"
    }

    private var header: some View {
        VStack(alignment: .leading, spacing: 10) {
            headerTitle
            if let allowance {
                AllowanceMeter(summary: allowance) {
                    Analytics.action("usage.allowance_meter", attrs: ["from": "drawer"])
                    onOpen(.usage(project: ""))
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 18)
        .padding(.top, 10)
        .padding(.bottom, 14)
    }

    private var headerTitle: some View {
        HStack(alignment: .center, spacing: 8) {
            VStack(alignment: .leading, spacing: 2) {
                Text("ycc")
                    .font(.title2.monospaced().weight(.bold))
                HStack(spacing: 5) {
                    Image(systemName: "antenna.radiowaves.left.and.right")
                        .font(.caption2)
                    Text(serverName.isEmpty ? "connected" : serverName)
                        .font(.caption.monospaced())
                        .lineLimit(1)
                }
                .foregroundStyle(.secondary)
            }
            Spacer(minLength: 4)
            if let onReturnToSessions {
                Button(action: onReturnToSessions) {
                    HStack(spacing: 4) {
                        Text(scopeName)
                            .lineLimit(1)
                        Image(systemName: "chevron.forward")
                            .font(.caption.weight(.semibold))
                    }
                    .font(.subheadline.weight(.medium))
                    .foregroundStyle(Color.accentColor)
                    .padding(.horizontal, 10)
                    .padding(.vertical, 6)
                    .background(Color.accentColor.opacity(0.12), in: Capsule())
                }
                .buttonStyle(.plain)
                .accessibilityLabel(model.showsNeedsYou ? "Back to Needs you" : "Back to \(scopeName) sessions")
            }
        }
    }

    private var footer: some View {
        VStack(alignment: .leading, spacing: 2) {
            DrawerRow(
                title: "Usage",
                systemImage: "chart.bar",
                isSelected: activeDestination?.screenKind == "usage"
            ) {
                onOpen(.usage(project: ""))
            }
            DrawerRow(
                title: "Settings",
                systemImage: "gearshape",
                isSelected: activeDestination?.screenKind == "settings"
            ) {
                onOpen(.settings)
            }
            DrawerRow(title: "Disconnect", systemImage: "rectangle.portrait.and.arrow.right", isMuted: true) {
                onDisconnect()
            }
        }
        .padding(.horizontal, 10)
        .padding(.vertical, 8)
    }

    private func sectionHeader(_ title: String) -> some View {
        Text(title.lowercased())
            .font(.caption.monospaced())
            .foregroundStyle(.secondary)
            .lineLimit(1)
            .padding(.horizontal, 10)
            .padding(.top, 18)
            .padding(.bottom, 4)
            .frame(maxWidth: .infinity, alignment: .leading)
    }
}

/// One tappable drawer entry: icon, title, optional live-activity badge, and a
/// quiet neutral fill when it is the current scope.
private struct DrawerRow: View {
    let title: String
    let systemImage: String
    var isSelected = false
    /// Renders the title/icon in a quieter style for secondary actions.
    var isMuted = false
    /// Overrides the icon + title colour, for affirmative actions.
    var tint: Color?
    /// Quiet trailing context, used for a project's compact git-sync badge.
    var detail: String?
    var activity: ProjectActivity?
    let action: () -> Void

    private var iconColor: Color {
        if let tint { return tint }
        return isSelected ? Color.accentColor : Color.secondary
    }

    private var titleColor: Color {
        if let tint { return tint }
        return isMuted ? Color.secondary : Color.primary
    }

    var body: some View {
        Button(action: action) {
            HStack(spacing: 10) {
                Image(systemName: systemImage)
                    .font(.footnote)
                    .frame(width: 20)
                    .foregroundStyle(iconColor)
                Text(title)
                    .font(.subheadline.weight(isSelected ? .semibold : .regular))
                    .foregroundStyle(titleColor)
                    .lineLimit(1)
                if let detail, !detail.isEmpty {
                    Text(detail)
                        .font(.caption.monospacedDigit())
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
                Spacer(minLength: 6)
                if let activity, !activity.isEmpty {
                    ActivityBadge(activity: activity)
                }
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 9)
            .background(
                RoundedRectangle(cornerRadius: 6, style: .continuous)
                    .fill(isSelected ? Color.primary.opacity(0.08) : Color.clear))
            .contentShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
        }
        .buttonStyle(.plain)
        .accessibilityLabel(accessibilityLabel)
    }

    private var accessibilityLabel: String {
        guard let activity, !activity.isEmpty else { return title }
        return ([title] + activity.accessibilityParts).joined(separator: ", ")
    }
}

/// Live-activity badges for a drawer row. A waiting question is the loudest
/// state a phone client exists to surface, so it outranks plain activity; unread
/// agent output sits between the two — it needs the user eventually, not now.
/// Also used by the new-chat project chooser.
struct ActivityBadge: View {
    let activity: ProjectActivity

    var body: some View {
        // Plain mono numbers in the state colour, no filled pills.
        HStack(spacing: 8) {
            if activity.needsAnswer > 0 {
                HStack(spacing: 3) {
                    Image(systemName: "bell.badge.fill")
                        .font(.system(size: 9))
                    Text("\(activity.needsAnswer)")
                        .font(.caption.monospaced().weight(.semibold))
                }
                .foregroundStyle(Theme.attention)
            }
            if activity.unread > 0 {
                Text("\(activity.unread)")
                    .font(.caption.monospaced().weight(.semibold))
                    .foregroundStyle(Color.accentColor)
            }
            if activity.working > 0 {
                liveCount(activity.working, hollow: false)
            }
            // Idle and only waiting on its own background jobs: a hollow
            // square, so a project of waiting loop sessions doesn't look busy.
            if activity.awaitingJobs > 0 {
                liveCount(activity.awaitingJobs, hollow: true)
            }
        }
        // Read the counts' meaning, not bare numerals (the new-chat chooser
        // has no row label of its own that explains them).
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(activity.accessibilityParts.joined(separator: ", "))
    }

    private func liveCount(_ count: Int, hollow: Bool) -> some View {
        HStack(spacing: 3) {
            LiveSquare(hollow: hollow)
            Text("\(count)")
                .font(.caption.monospaced())
                .foregroundStyle(.secondary)
        }
    }
}
