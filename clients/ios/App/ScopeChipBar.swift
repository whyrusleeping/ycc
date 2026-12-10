import SwiftUI
import YccKit

/// One-tap scope switching for the home session list: "Needs you" (the
/// cross-project queue of questions and replies to revisit), "Recent", and every
/// registered project — pinned ones first in a fixed order, then the rest
/// most recently active first — each carrying the drawer's live-activity
/// cues. Long-press a project chip to pin or unpin it, so the projects being
/// triaged keep their place instead of shuffling by recency. Usage analytics showed the drawer was mostly used as a
/// project switcher (open → pick → close), so the common switch lives here and
/// the drawer keeps the rarer project management. Tapping the selected chip
/// again toggles that scope between its latest sessions and its live ones.
struct ScopeChipBar: View {
    let model: SessionListModel
    /// Pin or unpin a project chip (its context menu).
    var onTogglePin: ((String) -> Void)?
    /// Show the cross-project "Needs you" queue (the first chip).
    let onSelectNeedsYou: () -> Void
    /// Select the daemon-wide feed (`nil`) or a project; `position` is the
    /// chip's index after Needs you (0 = Recent), recorded so analytics can
    /// tell whether the recency order puts the wanted project within reach.
    let onSelect: (_ project: String?, _ position: Int) -> Void

    /// Scroll ids for the Needs you and Recent chips. Registered project
    /// names are never empty, and a newline never occurs in one.
    private static let needsYouID = "\n"
    private static let recentID = ""

    private var selectedID: String {
        model.showsNeedsYou ? Self.needsYouID : model.selectedProject ?? Self.recentID
    }

    var body: some View {
        let projects = model.scopeChipProjects
        let counts = model.needsYouCounts
        ScrollViewReader { proxy in
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 6) {
                    NeedsYouChip(
                        questions: counts.questions, toRevisit: counts.toRevisit,
                        isSelected: model.showsNeedsYou, action: onSelectNeedsYou)
                        .id(Self.needsYouID)
                    ScopeChip(
                        title: "Recent",
                        systemImage: "clock.arrow.circlepath",
                        isSelected: model.selectedProject == nil && !model.showsNeedsYou,
                        isLive: model.selectedProject == nil && model.showsLiveOnly,
                        activity: model.totalActivity
                    ) { onSelect(nil, 0) }
                        .id(Self.recentID)
                    ForEach(Array(projects.enumerated()), id: \.element.name) { index, project in
                        let pinned = model.isPinned(project.name)
                        ScopeChip(
                            title: project.name,
                            isSelected: model.selectedProject == project.name,
                            isLive: model.selectedProject == project.name && model.showsLiveOnly,
                            isPinned: pinned,
                            activity: model.activity(forProject: project.name)
                        ) { onSelect(project.name, index + 1) }
                            .id(project.name)
                            .contextMenu {
                                if let onTogglePin {
                                    Button {
                                        onTogglePin(project.name)
                                    } label: {
                                        if pinned {
                                            Label("Unpin chip", systemImage: "pin.slash")
                                        } else {
                                            Label("Pin chip", systemImage: "pin")
                                        }
                                    }
                                }
                            }
                    }
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 8)
            }
            .fadesAtHorizontalSafeArea()
            // A scope chosen elsewhere (drawer, deep link, new chat) may sit
            // off-screen; bring it into view.
            .onAppear { proxy.scrollTo(selectedID, anchor: .center) }
            .onChange(of: selectedID) { _, id in
                withAnimation { proxy.scrollTo(id, anchor: .center) }
            }
        }
    }
}

/// The "Needs you" chip: the questions waiting across every project in the
/// attention colour, then the replies to revisit in the accent colour.
private struct NeedsYouChip: View {
    let questions: Int
    let toRevisit: Int
    let isSelected: Bool
    let action: () -> Void

    private let shape = RoundedRectangle(cornerRadius: 6, style: .continuous)

    var body: some View {
        Button(action: action) {
            HStack(spacing: 6) {
                Image(systemName: "tray.full")
                    .font(.caption)
                Text("Needs you")
                    .font(.subheadline.monospaced())
                    .lineLimit(1)
                if questions > 0 {
                    count(questions, color: Theme.attention)
                }
                if toRevisit > 0 {
                    count(toRevisit, color: .accentColor)
                }
            }
            .foregroundStyle(isSelected ? Color(.systemBackground) : Color.primary)
            .padding(.horizontal, 10)
            .padding(.vertical, 6)
            .background(shape.fill(isSelected ? Color.primary : Color.clear))
            .overlay(shape.strokeBorder(isSelected ? Color.clear : Color(.separator), lineWidth: 1))
            .contentShape(shape)
        }
        .buttonStyle(.plain)
        .accessibilityLabel(accessibilityLabel)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
    }

    private func count(_ count: Int, color: Color) -> some View {
        Text("\(count)")
            .font(.caption.monospaced().weight(.semibold))
            .foregroundStyle(isSelected ? Color(.systemBackground) : color)
    }

    private var accessibilityLabel: String {
        var parts = ["Needs you"]
        if questions > 0 { parts.append("\(questions) waiting for an answer") }
        if toRevisit > 0 { parts.append("\(toRevisit) to revisit") }
        if questions == 0 && toRevisit == 0 { parts.append("nothing waiting") }
        return parts.joined(separator: ", ")
    }
}

/// A squared scope chip. Selected is inverted (primary fill, background-
/// coloured label); unselected is a hairline outline. The trailing cue is a
/// small live square per active session, plus one plain mono count for the
/// loudest of question > unread, so a chip stays compact.
private struct ScopeChip: View {
    let title: String
    var systemImage: String?
    let isSelected: Bool
    /// The selected scope shows its live view (a second tap toggles it).
    var isLive = false
    /// Pinned to the front of the bar: a small pin before the title.
    var isPinned = false
    let activity: ProjectActivity
    let action: () -> Void

    private let shape = RoundedRectangle(cornerRadius: 6, style: .continuous)

    var body: some View {
        Button(action: action) {
            HStack(spacing: 6) {
                if let systemImage {
                    Image(systemName: systemImage)
                        .font(.caption)
                } else if isPinned {
                    Image(systemName: "pin.fill")
                        .font(.system(size: 9, weight: .semibold))
                        .rotationEffect(.degrees(45))
                        .opacity(isSelected ? 1 : 0.55)
                        .accessibilityHidden(true)
                }
                Text(title)
                    .font(.subheadline.monospaced())
                    .lineLimit(1)
                cue
            }
            .foregroundStyle(isSelected ? Color(.systemBackground) : Color.primary)
            .padding(.horizontal, 10)
            .padding(.vertical, 6)
            // The live view fills the selected chip in the live colour, so
            // the scope says which view it shows.
            .background(shape.fill(isLive ? Theme.live : isSelected ? Color.primary : Color.clear))
            .overlay(shape.strokeBorder(isSelected ? Color.clear : Color(.separator), lineWidth: 1))
            .contentShape(shape)
            // The pin menu lifts just the chip.
            .contentShape(.contextMenuPreview, shape)
        }
        .buttonStyle(.plain)
        .accessibilityLabel(accessibilityLabel)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
        .accessibilityValue([isPinned ? "pinned" : "", isLive ? "live sessions" : ""]
            .filter { !$0.isEmpty }.joined(separator: ", "))
        .accessibilityHint(isSelected ? (isLive ? "Shows the latest sessions" : "Shows only live sessions") : "")
    }

    /// On the inverted (selected) chip the state colours would fight the fill,
    /// so the cue takes the label colour there.
    private func cueColor(_ color: Color) -> Color {
        isSelected ? Color(.systemBackground) : color
    }

    /// The live squares always show while work is in flight, so a project
    /// that also has unread or waiting sessions doesn't look idle; the count
    /// beside them is the loudest of question > unread.
    @ViewBuilder
    private var cue: some View {
        if activity.active > 0 {
            liveSquares(working: activity.working, awaitingJobs: activity.awaitingJobs)
        }
        if activity.needsAnswer > 0 {
            count(activity.needsAnswer, color: cueColor(Theme.attention))
        } else if activity.unread > 0 {
            count(activity.unread, color: cueColor(.accentColor))
        }
    }

    /// One live square per active session, filled top to bottom in columns
    /// of three (a full column fits the label's line height), so the chip
    /// only widens past three sessions. Working sessions are filled; those
    /// idle and only waiting on their own background jobs follow as hollow
    /// squares, so a project of waiting loop sessions doesn't look busy.
    private func liveSquares(working: Int, awaitingJobs: Int) -> some View {
        let active = working + awaitingJobs
        let perColumn = 3
        let columns = (active + perColumn - 1) / perColumn
        return HStack(alignment: .top, spacing: 2) {
            ForEach(0..<columns, id: \.self) { column in
                VStack(spacing: 2) {
                    ForEach(0..<min(perColumn, active - column * perColumn), id: \.self) { row in
                        LiveSquare(hollow: column * perColumn + row >= working, color: cueColor(Theme.live))
                    }
                }
            }
        }
    }

    private func count(_ count: Int, color: Color) -> some View {
        Text("\(count)")
            .font(.caption.monospaced().weight(.semibold))
            .foregroundStyle(color)
    }

    private var accessibilityLabel: String {
        ([title] + activity.accessibilityParts).joined(separator: ", ")
    }
}

/// A live-activity square: filled for a working session, a hollow outline
/// for one idle and only waiting on its own background jobs.
struct LiveSquare: View {
    var hollow = false
    var color: Color = Theme.live
    var size: CGFloat = 5

    var body: some View {
        Group {
            if hollow {
                Rectangle().strokeBorder(color, lineWidth: 1)
            } else {
                Rectangle().fill(color)
            }
        }
        .frame(width: size, height: size)
    }
}

extension ProjectActivity {
    /// "2 working", "1 waiting on jobs" — the live squares, for accessibility.
    var liveDescription: [String] {
        var parts: [String] = []
        if working > 0 { parts.append("\(working) working") }
        if awaitingJobs > 0 { parts.append("\(awaitingJobs) waiting on jobs") }
        return parts
    }

    /// Every cue, loudest first, for accessibility labels and values.
    var accessibilityParts: [String] {
        var parts: [String] = []
        if needsAnswer > 0 { parts.append("\(needsAnswer) waiting for an answer") }
        if unread > 0 { parts.append("\(unread) with unread agent messages") }
        return parts + liveDescription
    }
}

extension View {
    /// Pin `bar` below the navigation bar. iOS 26 gets a real safe-area bar
    /// (the scroll-edge effect blurs list rows under it); earlier systems use
    /// an inset on the bar material.
    @ViewBuilder
    func topBar<Bar: View>(@ViewBuilder _ bar: () -> Bar) -> some View {
        if #available(iOS 26.0, *) {
            safeAreaBar(edge: .top, spacing: 0, content: bar)
        } else {
            safeAreaInset(edge: .top, spacing: 0) { bar().background(.bar) }
        }
    }
}
