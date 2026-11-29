import SwiftUI

/// The home screen's column layout on a regular-by-regular display (the
/// iPhone Duo's inner display): the session list in a leading sidebar beside
/// the detail stack. Everywhere else (the cover display, ordinary iPhones in
/// either orientation) — or while the user has collapsed the sidebar —
/// `showsSidebar` is false and only the detail shows, which is then either the
/// whole home navigation stack or the full-width detail column.
///
/// The detail is always the container's first child, so its identity — and
/// with it the navigation stack and every pushed screen's state (a session's
/// scroll position and draft) — survives folding, unfolding, and toggling the
/// sidebar; only the sidebar comes and goes.
///
/// Toggling the sidebar slides it over the leading edge while the detail
/// takes its new width in one step: animating the detail's width relays out
/// its whole navigation stack (an eager transcript, the bar) on every frame,
/// which ran the slide at about 15 fps.
struct TwoPaneLayout<Sidebar: View, Detail: View>: View {
    var showsSidebar: Bool
    @ViewBuilder var sidebar: Sidebar
    @ViewBuilder var detail: Detail

    @Environment(\.displayScale) private var displayScale
    @State private var size: CGSize = .zero
    /// The x of the fold's centre, while the device is partly folded with the
    /// fold running top to bottom (a book); nil when flat or in portrait.
    @State private var bookFold: CGFloat?

    /// The fold sets the column boundary only while both columns keep at
    /// least this much room.
    static var minimumColumn: CGFloat { 300 }

    /// The sidebar's width: in book pose up to the fold, so neither column's
    /// content crosses it; otherwise a list-sized column (329 pt across the
    /// landscape inner display, 280 pt in portrait), leaving the detail the
    /// rest.
    static func sidebarWidth(containerWidth: CGFloat, bookFold: CGFloat?) -> CGFloat {
        if let bookFold, bookFold >= minimumColumn, containerWidth - bookFold >= minimumColumn {
            return bookFold
        }
        return min(max(containerWidth * 0.38, 280), 360)
    }

    /// True in portrait with the sidebar open (Duo inner portrait): the detail
    /// column has no side rail and shares its narrow top bar with the system
    /// status items, so secondary detail toolbar items fold into overflow.
    private var compactDetailBar: Bool {
        showsSidebar && size.height > size.width
    }

    var body: some View {
        let sidebarWidth = Self.sidebarWidth(containerWidth: size.width, bookFold: bookFold)
        ZStack(alignment: .leading) {
            detail
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .environment(\.isTwoPaneSidebarOpen, showsSidebar)
                .environment(\.isCompactDetailBar, compactDetailBar)
                // The sidebar and its hairline divider.
                .padding(.leading, showsSidebar ? sidebarWidth + 1 / displayScale : 0)
                .transaction(value: showsSidebar) { $0.animation = nil }
            if showsSidebar {
                HStack(spacing: 0) {
                    sidebar
                        .frame(width: sidebarWidth)
                    Divider()
                        .ignoresSafeArea()
                }
                .transition(.move(edge: .leading))
                // Above the detail while sliding out, too: a removed view
                // otherwise drops behind its siblings.
                .zIndex(1)
            }
        }
        .onGeometryChange(for: CGSize.self) { $0.size } action: { size = $0 }
        .modifier(BookFoldReader(fold: $bookFold, enabled: showsSidebar))
        .animation(.snappy, value: bookFold)
    }
}

private struct TwoPaneSidebarOpenKey: EnvironmentKey {
    static let defaultValue = false
}

private struct CompactDetailBarKey: EnvironmentKey {
    static let defaultValue = false
}

extension EnvironmentValues {
    /// True while the two-pane layout is showing its leading sidebar beside
    /// the detail column.
    var isTwoPaneSidebarOpen: Bool {
        get { self[TwoPaneSidebarOpenKey.self] }
        set { self[TwoPaneSidebarOpenKey.self] = newValue }
    }

    /// True while the two-pane sidebar is open in portrait, leaving the detail
    /// navigation bar narrow and sharing its top edge with the status items.
    var isCompactDetailBar: Bool {
        get { self[CompactDetailBarKey.self] }
        set { self[CompactDetailBarKey.self] = newValue }
    }
}

/// Reports where a vertical fold divides the view while the hinge is partly
/// open. Hinges and reserved regions exist from iOS 27.1; earlier systems
/// never report a fold.
private struct BookFoldReader: ViewModifier {
    @Binding var fold: CGFloat?
    var enabled: Bool

    func body(content: Content) -> some View {
        if #available(iOS 27.1, *) {
            content.modifier(HingeFoldReader(fold: $fold, enabled: enabled))
        } else {
            content
        }
    }
}

@available(iOS 27.1, *)
private struct HingeFoldReader: ViewModifier {
    @Binding var fold: CGFloat?
    var enabled: Bool
    @State private var partlyOpen = false
    /// The vertical division region's centre in this view, active or not: the
    /// region only turns active once folded, and its frame is what matters.
    @State private var divisionX: CGFloat?

    func body(content: Content) -> some View {
        content
            .onHingeChange(isEnabled: enabled) { _, context in
                partlyOpen = context.hinge?.status == .partiallyOpen
            }
            .onGeometryChange(for: CGFloat?.self) { proxy in
                proxy.reservedRegions(kind: .division, options: .includeInactive)
                    .first { $0.frame.height > $0.frame.width }
                    .map { $0.frame.midX }
            } action: { divisionX = $0 }
            .onChange(of: FoldInputs(enabled: enabled, partlyOpen: partlyOpen, x: divisionX), initial: true) { _, inputs in
                fold = inputs.enabled && inputs.partlyOpen ? inputs.x : nil
            }
    }

    private struct FoldInputs: Equatable {
        var enabled: Bool
        var partlyOpen: Bool
        var x: CGFloat?
    }
}
