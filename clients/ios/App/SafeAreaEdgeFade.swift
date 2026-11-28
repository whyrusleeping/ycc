import SwiftUI

extension View {
    /// Keep a horizontal scroller's content out of the horizontal safe area,
    /// fading it out over `fade` points at each inset edge. A scroll view draws
    /// its content edge to edge, so on a display whose status items and
    /// toolbar buttons form a side rail (iPhone Duo) chips and columns would
    /// pass behind the clock and between the buttons. An edge without an inset
    /// is left as it is. Scrolling to the end still brings the last item clear
    /// of the fade as long as the content's end margin is at least `fade`.
    func fadesAtHorizontalSafeArea(_ fade: CGFloat = 12) -> some View {
        mask {
            // The mask takes the view's layout frame, which stops at the
            // horizontal safe area, so content drawn beyond it is cut off.
            GeometryReader { geometry in
                HStack(spacing: 0) {
                    if geometry.safeAreaInsets.leading > 0 {
                        LinearGradient(colors: [.clear, .black], startPoint: .leading, endPoint: .trailing)
                            .frame(width: fade)
                    }
                    Color.black
                    if geometry.safeAreaInsets.trailing > 0 {
                        LinearGradient(colors: [.black, .clear], startPoint: .leading, endPoint: .trailing)
                            .frame(width: fade)
                    }
                }
            }
            // Vertically the content may still draw into the safe area (under
            // the bars and the home indicator) as before.
            .ignoresSafeArea(edges: .vertical)
        }
    }
}
