import SwiftUI

/// The home screen's column layout on a regular-by-regular display (the
/// iPhone Duo's inner display): the session list in a leading sidebar beside
/// the detail stack. Everywhere else (the cover display, ordinary iPhones in
/// either orientation) `twoPane` is false and only the detail shows, which is
/// then the whole home navigation stack.
///
/// The detail is always the container's last child, so its identity — and
/// with it the navigation stack and every pushed screen's state (a session's
/// scroll position and draft) — survives folding and unfolding; only the
/// sidebar comes and goes.
struct TwoPaneLayout<Sidebar: View, Detail: View>: View {
    var twoPane: Bool
    @ViewBuilder var sidebar: Sidebar
    @ViewBuilder var detail: Detail

    @State private var width: CGFloat = 0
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

    var body: some View {
        HStack(spacing: 0) {
            if twoPane {
                sidebar
                    .frame(width: Self.sidebarWidth(containerWidth: width, bookFold: bookFold))
                Divider()
                    .ignoresSafeArea()
            }
            detail
                .frame(maxWidth: .infinity)
        }
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { width = $0 }
        .modifier(BookFoldReader(fold: $bookFold, enabled: twoPane))
        .animation(.snappy, value: bookFold)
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
