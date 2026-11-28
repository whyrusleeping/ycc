import SwiftUI
import UIKit

/// Tracks how far the software keyboard intrudes past the window's bottom safe
/// area, driven directly by UIKit keyboard notifications.
///
/// Why this exists: SessionView's bottom chrome lives in a
/// `.safeAreaInset(edge: .bottom)`, and SwiftUI's *automatic* keyboard
/// avoidance for that inset can get stuck — a known open SwiftUI bug
/// (FB13296535, FB11957786): after a sheet dismisses with the keyboard up, or a
/// keyboard dismissal races a navigation transition, the keyboard safe area
/// fails to collapse and the input bar is left floating mid-screen with no
/// keyboard under it. Driving the offset from `keyboardWillChangeFrame` /
/// `keyboardWillHide` cannot wedge that way: UIKit always delivers the hide
/// notification, so the overlap always returns to zero.
///
/// The published `overlap` is the padding a view sitting flush above the bottom
/// safe area needs in order to clear the keyboard (i.e. keyboard intrusion
/// minus the home-indicator inset it already sits above), animated with the
/// keyboard's own duration. It is measured against the window of the view
/// marked with ``SwiftUI/View/keyboardHost(_:)``, and measured again whenever
/// that view changes size (rotation, moving to another display).
@MainActor
final class KeyboardObserver: ObservableObject {
    @Published private(set) var overlap: CGFloat = 0

    private var tokens: [NSObjectProtocol] = []
    /// The keyboard's last reported end frame, in the coordinates of the
    /// screen it is on (the notification's object); nil once it hides.
    private var keyboard: (frame: CGRect, screen: UIScreen?)?
    /// The window hosting the observing view; the key window until it reports.
    private weak var hostWindow: UIWindow?

    init() {
        let center = NotificationCenter.default
        for name in [
            UIResponder.keyboardWillChangeFrameNotification,
            UIResponder.keyboardWillHideNotification,
        ] {
            tokens.append(
                center.addObserver(forName: name, object: nil, queue: .main) { [weak self] note in
                    // The observer queue is `.main`, so this is main-thread by
                    // construction; `assumeIsolated` states that for the compiler.
                    MainActor.assumeIsolated { self?.apply(note) }
                })
        }
    }

    deinit {
        for token in tokens { NotificationCenter.default.removeObserver(token) }
    }

    private func apply(_ note: Notification) {
        if note.name == UIResponder.keyboardWillHideNotification {
            keyboard = nil
        } else if let endFrame = note.userInfo?[UIResponder.keyboardFrameEndUserInfoKey] as? CGRect {
            keyboard = (endFrame, note.object as? UIScreen)
        } else {
            return
        }
        update(duration: note.userInfo?[UIResponder.keyboardAnimationDurationUserInfoKey] as? Double ?? 0.25)
    }

    fileprivate func hostDidChange(_ window: UIWindow?) {
        hostWindow = window
        update(duration: 0)
    }

    private func update(duration: Double) {
        // UIKit posts these notifications synchronously when first-responder
        // status changes, which SwiftUI can trigger from inside a view update
        // (applying a focus change, dismissing a sheet). Publishing there is
        // "Publishing changes from within view updates", so hop one main-queue
        // turn; the keyboard animation is still starting, so nothing visibly lags.
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            let target = self.measure()
            guard target != self.overlap else { return }
            withAnimation(.easeOut(duration: max(duration, 0.01))) {
                self.overlap = target
            }
        }
    }

    /// The keyboard's intrusion into the host window less its bottom safe
    /// area; zero for a keyboard on another screen.
    private func measure() -> CGFloat {
        guard let keyboard, let window = hostWindow ?? Self.keyWindow else { return 0 }
        if let screen = keyboard.screen, screen !== window.screen { return 0 }
        return Self.overlap(
            of: window.convert(keyboard.frame, from: window.screen.coordinateSpace),
            in: window.bounds, bottomInset: window.safeAreaInsets.bottom)
    }

    /// How far a keyboard at `frame` (window coordinates) rises above the
    /// bottom safe area of a window with `bounds`. Only the part inside the
    /// window, with height, counts: while a window moves between a foldable's
    /// displays UIKit posts zero-height frames above the window's top or at the
    /// other display's bottom edge, and no later notification is guaranteed to
    /// undo them.
    nonisolated static func overlap(of frame: CGRect, in bounds: CGRect, bottomInset: CGFloat) -> CGFloat {
        let covered = bounds.intersection(frame)
        guard !covered.isNull, covered.height > 0 else { return 0 }
        return max(0, bounds.maxY - covered.minY - bottomInset)
    }

    private static var keyWindow: UIWindow? {
        UIApplication.shared.connectedScenes
            .compactMap { $0 as? UIWindowScene }
            .flatMap(\.windows)
            .first(where: \.isKeyWindow)
    }
}

extension View {
    /// Measures `observer`'s keyboard overlap against this view's window, and
    /// again whenever this view changes size. Apply it to a view that spans
    /// the screen and ignores the keyboard safe area.
    func keyboardHost(_ observer: KeyboardObserver) -> some View {
        background(KeyboardHostProbe(observer: observer).allowsHitTesting(false))
    }
}

private struct KeyboardHostProbe: UIViewRepresentable {
    let observer: KeyboardObserver

    func makeUIView(context: Context) -> ProbeView {
        let view = ProbeView()
        view.isUserInteractionEnabled = false
        view.observer = observer
        return view
    }

    func updateUIView(_ view: ProbeView, context: Context) {
        view.observer = observer
    }

    final class ProbeView: UIView {
        weak var observer: KeyboardObserver?

        override func didMoveToWindow() {
            super.didMoveToWindow()
            observer?.hostDidChange(window)
        }

        override func layoutSubviews() {
            super.layoutSubviews()
            observer?.hostDidChange(window)
        }
    }
}
