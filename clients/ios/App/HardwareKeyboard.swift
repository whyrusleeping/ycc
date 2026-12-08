import GameController
import SwiftUI
import UIKit
import UIKit.UIGestureRecognizerSubclass
import YccKit

// Hardware-keyboard shortcuts (docs/design/ios-client.md, "Hardware keyboard").
//
// Views offer shortcuts with `.keyActions(_:_:)` while they are on screen.
// `KeyboardHub` keeps them, installs the chords the current state can use as
// `UIKeyCommand`s on the window's root view controller (which every view and
// presented sheet reaches through the responder chain), and runs the winning
// action (`KeyResolver` in YccKit holds the rules). iPhone has no system
// keyboard focus, so the hub also tracks which area has focus.

/// A shortcut a view offers: what it is (``KeyActionSpec``) and what it does.
struct KeyAction {
    var spec: KeyActionSpec
    var run: @MainActor () -> Void

    init(
        _ id: String, _ title: String, group: String, _ chords: KeyChord...,
        whileTyping: Bool? = nil, region: KeyRegion? = nil, overAlert: Bool = false,
        listLabel: String? = nil, hidden: Bool = false, inSwitcher: Bool = true, keywords: String = "",
        fromTextFields: Bool = false,
        run: @escaping @MainActor () -> Void
    ) {
        spec = KeyActionSpec(
            id: id, title: title, group: group, chords: chords, whileTyping: whileTyping,
            region: region, overAlert: overAlert, listLabel: listLabel, hidden: hidden,
            inSwitcher: inSwitcher, keywords: keywords, fromTextFields: fromTextFields)
        self.run = run
    }
}

@MainActor
@Observable
final class KeyboardHub {
    static let shared = KeyboardHub()

    /// The area keyboard focus sits in (nil: none chosen yet).
    var focus: KeyRegion? {
        didSet { if focus != oldValue { scheduleSync() } }
    }
    /// A hardware key was pressed since the last touch: focus markers show.
    var showsFocus = false
    /// A hardware keyboard is connected.
    private(set) var hasHardwareKeyboard = GCKeyboard.coalesced != nil
    /// The shortcut list sheet, and what it lists (taken when it opens).
    var showsShortcutList = false
    private(set) var shortcutList: [KeyShortcutGroup] = []

    @ObservationIgnored private var entries: [ObjectIdentifier: Entry] = [:]
    @ObservationIgnored private var nextOrder = 0
    @ObservationIgnored private var isTyping = false
    /// One command object per chord, reused across installs and lookups.
    @ObservationIgnored private var commands: [KeyChord: UIKeyCommand] = [:]
    /// The chords installed on the root view controller.
    @ObservationIgnored private var installed = Set<KeyChord>()
    @ObservationIgnored private var syncScheduled = false
    @ObservationIgnored private weak var anchor: WindowKeyResponder?
    @ObservationIgnored private var observers: [NSObjectProtocol] = []

    private struct Entry {
        weak var view: UIView?
        var level: KeyLevel
        var order: Int
        var actions: [KeyAction]
    }

    private init() {
        let center = NotificationCenter.default
        for (name, editing) in [
            (UITextField.textDidBeginEditingNotification, true),
            (UITextView.textDidBeginEditingNotification, true),
            (UITextField.textDidEndEditingNotification, false),
            (UITextView.textDidEndEditingNotification, false),
        ] {
            observers.append(center.addObserver(forName: name, object: nil, queue: .main) { [weak self] note in
                // The observer queue is `.main`, so this is main-thread by
                // construction; `assumeIsolated` states that for the compiler.
                MainActor.assumeIsolated {
                    self?.textEditingChanged(editing, field: note.object as? UIView)
                }
            })
        }
        for name in [Notification.Name.GCKeyboardDidConnect, .GCKeyboardDidDisconnect] {
            observers.append(center.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated {
                    self?.hasHardwareKeyboard = GCKeyboard.coalesced != nil
                    self?.claimKeys()
                }
            })
        }
        observers.append(center.addObserver(
            forName: UIApplication.didBecomeActiveNotification, object: nil, queue: .main
        ) { [weak self] _ in
            MainActor.assumeIsolated { self?.claimKeys() }
        })
    }

    // MARK: Registration

    fileprivate func update(_ view: UIView, level: KeyLevel, actions: [KeyAction]) {
        let id = ObjectIdentifier(view)
        let order = entries[id]?.order ?? {
            nextOrder += 1
            return nextOrder
        }()
        entries[id] = Entry(view: view, level: level, order: order, actions: actions)
        scheduleSync()
    }

    fileprivate func remove(_ view: UIView) {
        guard entries.removeValue(forKey: ObjectIdentifier(view)) != nil else { return }
        scheduleSync()
    }

    fileprivate func attach(_ anchor: WindowKeyResponder) {
        self.anchor = anchor
        claimKeys()
        scheduleSync()
    }

    /// With a hardware keyboard, keep first responder on the topmost layer,
    /// so keys reach that layer's shortcuts rather than a field under it (a
    /// session's message box stays first responder beneath its question
    /// sheet, taking typed text out of sight). The anchor moves into the
    /// topmost presented screen; an alert handles its own keys and is left
    /// alone.
    private func claimKeys() {
        guard hasHardwareKeyboard, let anchor, let window = homeWindow,
              var top = window.rootViewController else { return }
        while let presented = top.presentedViewController, !presented.isBeingDismissed { top = presented }
        if top is UIAlertController { return }
        if top.isBeingPresented {
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { [weak self] in self?.claimKeys() }
            return
        }
        let host: UIView = top === window.rootViewController ? window : (top.view ?? window)
        let topDepth = Self.depth(of: top)
        if let responder = currentFirstResponder() {
            if responder === anchor {
                if anchor.superview === host { return }
            } else {
                // Only take focus from a field while the keyboard is in use.
                guard showsFocus else { return }
                if let view = responder as? UIView, view.window != nil,
                   Self.presentationDepth(of: view) >= topDepth { return }
            }
        }
        if anchor.superview !== host { host.addSubview(anchor) }
        anchor.becomeFirstResponder()
    }

    /// The commands that would act right now, computed when UIKit asks: the
    /// first responders the app owns (the anchor, the message box) offer
    /// these, so a plain key, Tab, Esc or Return is only ever taken while a
    /// shortcut wants it, and otherwise reaches an alert, a field or iOS.
    func currentCommands() -> [UIKeyCommand] {
        let (context, registrations, _) = snapshot()
        return KeyResolver.installable(registrations, context: context).map(command(for:))
    }

    /// An alert or confirmation dialog is the topmost presentation.
    var isAlertOnTop: Bool { snapshot().0.alertOnTop }

    // MARK: Running

    /// Run the active action with this id (one shortcut handing on to another).
    func run(id: String) {
        let (context, registrations, actions) = snapshot()
        guard let winner = KeyResolver.resolve(id: id, in: registrations, context: context),
              let action = actions[winner.order]?.first(where: { $0.spec.id == id }) else { return }
        action.run()
    }

    fileprivate func perform(_ command: UIKeyCommand) {
        guard let chord = commands.first(where: { $0.value === command })?.key
            ?? Self.chord(for: command) else { return }
        showsFocus = true
        // A key press proves a keyboard, whatever GameController reports.
        if !hasHardwareKeyboard { hasHardwareKeyboard = true }
        let (context, registrations, actions) = snapshot()
        if let winner = KeyResolver.resolve(chord, in: registrations, context: context),
           let action = actions[winner.order]?.first(where: {
               $0.spec.id == winner.spec.id && $0.spec.chords.contains(chord)
           }) {
            // One name for every shortcut, so an action that records itself
            // (a send) is not counted twice under its own name. A held key
            // auto-repeats several times a second: one event per hold.
            Analytics.repeatableAction("keyboard.shortcut", attrs: ["id": winner.spec.id])
            action.run()
        }
        // Keys can arrive with nothing focused (iOS then asks the root
        // screen), but under a sheet they would not: hold first responder
        // from the first key on.
        DispatchQueue.main.async { [weak self] in self?.claimKeys() }
        scheduleSync()
    }

    /// Open the shortcut list for what the screen offers now.
    func presentShortcutList() {
        shortcutList = shortcutGroups()
        showsShortcutList = true
    }

    /// What the shortcut list shows for the topmost layer now.
    func shortcutGroups() -> [KeyShortcutGroup] {
        let (context, registrations, _) = snapshot()
        return KeyResolver.shortcutList(registrations, context: context)
    }

    /// The actions the ⌘K switcher lists for what the screen offers now
    /// (taken before it opens, while nothing covers the screen).
    func switcherActions() -> [GoToAction] {
        let (context, registrations, _) = snapshot()
        return KeyResolver.switcherActions(registrations, context: context).map(GoToAction.init)
    }

    /// Leave the main screen's message box, keeping keys flowing to the app
    /// (the anchor takes first responder). A field in a sheet is left alone:
    /// a session under a just-opened New chat must not take its focus away.
    func leaveMainComposer() {
        guard let field = currentFirstResponder() as? ComposerPasteTextView,
              Self.presentationDepth(of: field) == 0 else { return }
        field.resignFirstResponder()
        claimKeys()
    }

    /// A touch hides the focus markers until the next key press.
    fileprivate func touched() {
        if showsFocus { showsFocus = false }
    }

    private func textEditingChanged(_ editing: Bool, field: UIView?) {
        isTyping = editing
        scheduleSync()
        let composer = field is ComposerPasteTextView
        // UIKit posts these synchronously when first responder changes, which
        // SwiftUI can trigger from inside a view update: change observed
        // state one main-queue turn later.
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            // Another field (search, a form) takes typing from the message box.
            if editing, !composer, self.focus == .composer { self.focus = nil }
            guard !editing else { return }
            // SwiftUI sometimes rebuilds a focused message box (seen when a
            // New chat sheet comes up over a session being typed in): the
            // old field leaves the window and the new one never gets the
            // focus. While the keyboard is in use, hand it on.
            if composer, self.showsFocus, field?.window == nil { self.refocusComposer() }
            self.claimKeys()
        }
    }

    /// Focus the message box on the topmost screen, when there is exactly one
    /// and nothing else is being typed in.
    private func refocusComposer() {
        guard !(currentFirstResponder() is UITextInput),
              var top = homeWindow?.rootViewController else { return }
        while let presented = top.presentedViewController, !presented.isBeingDismissed { top = presented }
        var fields: [ComposerPasteTextView] = []
        var pending: [UIView] = top.view.map { [$0] } ?? []
        while let view = pending.popLast() {
            if let field = view as? ComposerPasteTextView, field.window != nil, field.isEditable {
                fields.append(field)
            }
            pending.append(contentsOf: view.subviews)
        }
        if fields.count == 1 { fields[0].becomeFirstResponder() }
    }

    // MARK: State

    /// The registrations with their actions, keyed by registration order.
    private func snapshot() -> (KeyContext, [KeyRegistration], [Int: [KeyAction]]) {
        var registrations: [KeyRegistration] = []
        var actions: [Int: [KeyAction]] = [:]
        for (id, entry) in entries {
            guard let view = entry.view, view.window != nil else {
                if entry.view == nil { entries[id] = nil }
                continue
            }
            let depth = Self.presentationDepth(of: view)
            actions[entry.order] = entry.actions
            for action in entry.actions {
                registrations.append(KeyRegistration(
                    spec: action.spec, depth: depth, level: entry.level, order: entry.order))
            }
        }
        var topDepth = 0
        var alertOnTop = false
        if var top = homeWindow?.rootViewController {
            while let presented = top.presentedViewController, !presented.isBeingDismissed {
                topDepth += 1
                top = presented
            }
            alertOnTop = top is UIAlertController
        }
        let context = KeyContext(isTyping: isTyping, focus: focus, topDepth: topDepth, alertOnTop: alertOnTop)
        return (context, registrations, actions)
    }

    private func scheduleSync() {
        guard !syncScheduled else { return }
        syncScheduled = true
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.syncScheduled = false
            self.sync()
        }
    }

    /// Install the chords (⌘, ⌥, ⌃) something would act on now on the root
    /// view controller, which every responder chain reaches, so they work
    /// from any text field too. Plain keys stay off it: an installed command
    /// swallows its key even when a sheet or alert has come up since, and
    /// those come only from ``currentCommands()``. The exception is a plain
    /// key meant to act from a text field (a form sheet's Esc), installed
    /// only while text is typed; an alert coming up ends that typing.
    private func sync() {
        guard let host = homeWindow?.rootViewController else { return }
        let (context, registrations, _) = snapshot()
        let wanted = KeyResolver.rootInstallable(registrations, context: context)
        for chord in installed where !wanted.contains(chord) {
            host.removeKeyCommand(command(for: chord))
            installed.remove(chord)
        }
        for chord in wanted where !installed.contains(chord) {
            host.addKeyCommand(command(for: chord))
            installed.insert(chord)
        }
        // A sheet with shortcuts registers (and syncs) as it appears.
        claimKeys()
    }

    /// The app's window (the anchor may be visiting a sheet that has left it).
    private var homeWindow: UIWindow? { anchor?.window ?? anchor?.home }

    private func currentFirstResponder() -> UIResponder? {
        FirstResponderProbe.find()
    }

    /// How many presentations deep a view sits: 0 on the main screen, 1 in
    /// a sheet, and so on.
    private static func presentationDepth(of view: UIView) -> Int {
        var responder: UIResponder? = view
        while let current = responder, !(current is UIViewController) { responder = current.next }
        return (responder as? UIViewController).map(depth(of:)) ?? 0
    }

    private static func depth(of controller: UIViewController) -> Int {
        var depth = 0
        var current = controller
        while let presenting = current.presentingViewController {
            depth += 1
            current = presenting
        }
        return depth
    }

    // MARK: UIKit key commands

    private func command(for chord: KeyChord) -> UIKeyCommand {
        if let command = commands[chord] { return command }
        let command = UIKeyCommand(
            input: Self.input(chord.input), modifierFlags: Self.flags(chord.modifiers),
            action: #selector(UIViewController.ycc_performKeyCommand(_:)))
        // Tab, Escape, arrows and Return otherwise go to the text system or
        // the system's own handling before the app's commands.
        command.wantsPriorityOverSystemBehavior = true
        commands[chord] = command
        return command
    }

    private static func chord(for command: UIKeyCommand) -> KeyChord? {
        guard let input = command.input else { return nil }
        var modifiers: KeyModifiers = []
        if command.modifierFlags.contains(.command) { modifiers.insert(.command) }
        if command.modifierFlags.contains(.shift) { modifiers.insert(.shift) }
        if command.modifierFlags.contains(.alternate) { modifiers.insert(.option) }
        if command.modifierFlags.contains(.control) { modifiers.insert(.control) }
        let key: KeyInput
        switch input {
        case "\t": key = .tab
        case UIKeyCommand.inputEscape: key = .escape
        case "\r": key = .returnKey
        case UIKeyCommand.inputUpArrow: key = .up
        case UIKeyCommand.inputDownArrow: key = .down
        case UIKeyCommand.inputLeftArrow: key = .left
        case UIKeyCommand.inputRightArrow: key = .right
        case UIKeyCommand.inputPageUp: key = .pageUp
        case UIKeyCommand.inputPageDown: key = .pageDown
        default: key = .character(input.lowercased())
        }
        return KeyChord(key, modifiers)
    }

    private static func input(_ key: KeyInput) -> String {
        switch key {
        case .character(let c): return c
        case .tab: return "\t"
        case .escape: return UIKeyCommand.inputEscape
        case .returnKey: return "\r"
        case .up: return UIKeyCommand.inputUpArrow
        case .down: return UIKeyCommand.inputDownArrow
        case .left: return UIKeyCommand.inputLeftArrow
        case .right: return UIKeyCommand.inputRightArrow
        case .pageUp: return UIKeyCommand.inputPageUp
        case .pageDown: return UIKeyCommand.inputPageDown
        }
    }

    private static func flags(_ modifiers: KeyModifiers) -> UIKeyModifierFlags {
        var flags: UIKeyModifierFlags = []
        if modifiers.contains(.command) { flags.insert(.command) }
        if modifiers.contains(.shift) { flags.insert(.shift) }
        if modifiers.contains(.option) { flags.insert(.alternate) }
        if modifiers.contains(.control) { flags.insert(.control) }
        return flags
    }
}

extension UIViewController {
    /// The target of every installed shortcut. Any view controller on the
    /// responder chain answers, so the command reaches the hub from the root
    /// screen, a sheet, or a focused text field alike.
    @objc func ycc_performKeyCommand(_ sender: UIKeyCommand) {
        KeyboardHub.shared.perform(sender)
    }
}

/// Finds the current first responder by sending a nil-targeted action, which
/// UIKit delivers to it.
private enum FirstResponderProbe {
    @MainActor private static weak var found: UIResponder?

    @MainActor static func find() -> UIResponder? {
        found = nil
        UIApplication.shared.sendAction(#selector(UIResponder.ycc_reportFirstResponder), to: nil, from: nil, for: nil)
        return found
    }

    @MainActor fileprivate static func report(_ responder: UIResponder) { found = responder }
}

extension UIResponder {
    @objc fileprivate func ycc_reportFirstResponder() {
        MainActor.assumeIsolated { FirstResponderProbe.report(self) }
    }
}

// MARK: - Views

extension View {
    /// Offer these shortcuts while this view is on screen. A screen's
    /// shortcuts (`.screen`) win the shell's (`.shell`) for the same chord.
    func keyActions(_ level: KeyLevel = .screen, _ actions: [KeyAction]) -> some View {
        background(KeyActionRegistrar(level: level, actions: actions))
    }
}

private struct KeyActionRegistrar: UIViewRepresentable {
    let level: KeyLevel
    let actions: [KeyAction]

    func makeUIView(context: Context) -> RegistrarView {
        let view = RegistrarView()
        view.isUserInteractionEnabled = false
        return view
    }

    func updateUIView(_ view: RegistrarView, context: Context) {
        view.level = level
        view.actions = actions
        view.publish()
    }

    static func dismantleUIView(_ view: RegistrarView, coordinator: ()) {
        KeyboardHub.shared.remove(view)
    }

    final class RegistrarView: UIView {
        var level: KeyLevel = .screen
        var actions: [KeyAction] = []

        override func didMoveToWindow() {
            super.didMoveToWindow()
            publish()
        }

        /// Registered only while in a window: a screen covered by a pushed
        /// one leaves the window, and its shortcuts go with it.
        func publish() {
            if window != nil {
                KeyboardHub.shared.update(self, level: level, actions: actions)
            } else {
                KeyboardHub.shared.remove(self)
            }
        }
    }
}

/// Installs, on the app's window, the responder that holds first responder
/// when no text field does (``WindowKeyResponder``), and the touch observer
/// that hides the focus markers.
struct KeyboardAnchor: UIViewRepresentable {
    func makeUIView(context: Context) -> KeyAnchorView {
        let view = KeyAnchorView()
        view.isUserInteractionEnabled = false
        return view
    }

    func updateUIView(_ view: KeyAnchorView, context: Context) {}
}

final class KeyAnchorView: UIView {
    private var touchObserver: TouchObserver?
    private var responder: WindowKeyResponder?

    override func didMoveToWindow() {
        super.didMoveToWindow()
        guard let window else { return }
        if touchObserver?.view !== window {
            let observer = TouchObserver { KeyboardHub.shared.touched() }
            window.addGestureRecognizer(observer)
            touchObserver = observer
        }
        if responder?.superview !== window {
            let responder = WindowKeyResponder(frame: .zero)
            responder.isUserInteractionEnabled = false
            responder.home = window
            window.addSubview(responder)
            self.responder = responder
        }
        if let responder { KeyboardHub.shared.attach(responder) }
    }
}

/// The first responder while no text field is one, so keys always start
/// somewhere that offers the app's commands. It sits on the window, outside
/// every screen, and moves into the topmost presented sheet while one shows
/// (presenting a sheet drops first responder outside it). It offers the
/// installed commands itself, and its responder chain runs through the
/// topmost presented screen down to the root view controller.
final class WindowKeyResponder: UIView {
    /// The window it was installed on, kept while it visits a sheet.
    weak var home: UIWindow?

    override var canBecomeFirstResponder: Bool { true }

    override var keyCommands: [UIKeyCommand]? { KeyboardHub.shared.currentCommands() }

    @objc func ycc_performKeyCommand(_ sender: UIKeyCommand) {
        KeyboardHub.shared.perform(sender)
    }

    override var next: UIResponder? {
        guard var top = window?.rootViewController else { return super.next }
        while let presented = top.presentedViewController, !presented.isBeingDismissed { top = presented }
        return top
    }
}

/// Reports every touch and immediately fails, so it never takes part in
/// recognition or delays a touch.
private final class TouchObserver: UIGestureRecognizer {
    private let onTouch: @MainActor () -> Void

    init(onTouch: @escaping @MainActor () -> Void) {
        self.onTouch = onTouch
        super.init(target: nil, action: nil)
        cancelsTouchesInView = false
        delaysTouchesBegan = false
        delaysTouchesEnded = false
    }

    override func touchesBegan(_ touches: Set<UITouch>, with event: UIEvent) {
        onTouch()
        state = .failed
    }
}

/// A thin accent line marking the focused area while the keyboard is in use.
struct KeyFocusMarker: View {
    let region: KeyRegion

    var body: some View {
        let hub = KeyboardHub.shared
        if hub.showsFocus && hub.focus == region {
            Rectangle()
                .fill(Color.accentColor)
                .frame(height: 2)
                .frame(maxWidth: .infinity)
                .allowsHitTesting(false)
                .accessibilityHidden(true)
        }
    }
}

/// A SwiftUI `ScrollView`'s underlying `UIScrollView`, found by
/// ``ScrollViewLocator``, so keys can scroll it by a distance (a
/// `ScrollViewProxy` only scrolls to views).
///
/// Keys add their distance to a target the offset follows on a critically
/// damped spring, frame by frame. A held arrow repeats about ten times a
/// second: an animated `setContentOffset` per repeat restarted its ease from
/// wherever the last one had got to, so the transcript crawled and lurched,
/// and the spring's continuous velocity turns the repeats into a steady glide.
@MainActor
final class ScrollViewHandle {
    weak var scrollView: UIScrollView?
    /// One arrow key's step.
    static let line: CGFloat = 56
    /// The spring's stiffness (rad/s): one step settles in about ¼ s.
    private static let stiffness: CGFloat = 16

    /// Where the keys are taking the offset (nil: not scrolling).
    private var target: CGFloat?
    /// The offset last set here: anything else moving it (a drag, a jump to
    /// a row) ends the key scroll.
    private var lastSet: CGFloat = 0
    /// The offset's speed (points per second, toward larger offsets).
    private var velocity: CGFloat = 0
    private var link: CADisplayLink?

    /// The signed distance to scroll for these pages and lines from where
    /// the keys are already heading, clamped to the content (0 at the end it
    /// would run past).
    func distance(pages: CGFloat, lines: CGFloat) -> CGFloat {
        guard let scrollView else { return 0 }
        let insets = scrollView.adjustedContentInset
        let page = max(scrollView.bounds.height - insets.top - insets.bottom - Self.line, Self.line)
        let wanted = pages * page + lines * Self.line
        let from = currentTarget(scrollView)
        let (minY, maxY) = Self.bounds(scrollView)
        return min(max(from + wanted, minY), maxY) - from
    }

    func scroll(by distance: CGFloat) {
        guard let scrollView else { return }
        let (minY, maxY) = Self.bounds(scrollView)
        let start = currentTarget(scrollView)
        if target == nil || abs(scrollView.contentOffset.y - lastSet) > 1 {
            // Starting afresh: halt a fling or animated scroll still moving
            // the offset, which would otherwise end this one on its first frame.
            scrollView.setContentOffset(scrollView.contentOffset, animated: false)
            lastSet = scrollView.contentOffset.y
            velocity = 0
        }
        target = min(max(start + distance, minY), maxY)
        if link == nil {
            let link = CADisplayLink(target: DisplayLinkTarget { [weak self] link in self?.step(link) },
                                     selector: #selector(DisplayLinkTarget.fire(_:)))
            link.add(to: .main, forMode: .common)
            self.link = link
        }
    }

    /// The key scroll's target, else the resting offset.
    private func currentTarget(_ scrollView: UIScrollView) -> CGFloat {
        if let target, abs(scrollView.contentOffset.y - lastSet) <= 1 { return target }
        return scrollView.contentOffset.y
    }

    private func step(_ link: CADisplayLink) {
        guard let scrollView, scrollView.window != nil, let wanted = target,
              !scrollView.isTracking, abs(scrollView.contentOffset.y - lastSet) <= 1
        else { return stop() }
        let (minY, maxY) = Self.bounds(scrollView)
        let goal = min(max(wanted, minY), maxY)
        let t = CGFloat(min(max(link.targetTimestamp - link.timestamp, 1.0 / 120), 1.0 / 30))
        // The critically damped spring's exact step: e(t) = (e₀ + (v₀ + ωe₀)t)e^(−ωt).
        let w = Self.stiffness
        let offset = scrollView.contentOffset.y - goal
        let decay = exp(-w * t)
        let drift = velocity + w * offset
        var next = goal + (offset + drift * t) * decay
        velocity = (velocity - w * drift * t) * decay
        next = min(max(next, minY), maxY)
        if abs(goal - next) < 0.5, abs(velocity) < 20 { next = goal }
        scrollView.contentOffset.y = next
        lastSet = next
        if next == goal { stop() }
    }

    private func stop() {
        link?.invalidate()
        link = nil
        target = nil
        velocity = 0
    }

    private static func bounds(_ scrollView: UIScrollView) -> (CGFloat, CGFloat) {
        let insets = scrollView.adjustedContentInset
        let minY = -insets.top
        return (minY, max(minY, scrollView.contentSize.height + insets.bottom - scrollView.bounds.height))
    }
}

/// A `CADisplayLink` target that does not retain the handle driving it.
private final class DisplayLinkTarget: NSObject {
    private let onFrame: @MainActor (CADisplayLink) -> Void

    init(_ onFrame: @escaping @MainActor (CADisplayLink) -> Void) {
        self.onFrame = onFrame
    }

    @objc func fire(_ link: CADisplayLink) {
        MainActor.assumeIsolated { onFrame(link) }
    }
}

/// Placed inside a `ScrollView`'s content: records the scroll view holding it.
struct ScrollViewLocator: UIViewRepresentable {
    let handle: ScrollViewHandle

    func makeUIView(context: Context) -> LocatorView {
        let view = LocatorView()
        view.isUserInteractionEnabled = false
        view.handle = handle
        return view
    }

    func updateUIView(_ view: LocatorView, context: Context) {
        view.handle = handle
    }

    final class LocatorView: UIView {
        weak var handle: ScrollViewHandle?

        override func didMoveToWindow() {
            super.didMoveToWindow()
            guard window != nil else { return }
            var ancestor = superview
            while let current = ancestor, !(current is UIScrollView) { ancestor = current.superview }
            if let scrollView = ancestor as? UIScrollView { handle?.scrollView = scrollView }
        }
    }
}

/// The outline of the session list's keyboard row.
struct KeyCursorOutline: View {
    let isShown: Bool

    var body: some View {
        if isShown {
            RoundedRectangle(cornerRadius: 6, style: .continuous)
                .strokeBorder(Color.accentColor, lineWidth: 2)
                .padding(2)
                .allowsHitTesting(false)
                .accessibilityHidden(true)
        }
    }
}

/// Lets ⌘F focus a `.searchable` field (iOS 18 and later; a no-op before).
struct SearchFieldFocus: ViewModifier {
    var isFocused: FocusState<Bool>.Binding

    func body(content: Content) -> some View {
        if #available(iOS 18.0, *) {
            content.searchFocused(isFocused)
        } else {
            content
        }
    }
}

extension View {
    /// ⌘/ on a sheet: the shortcut list over it. The app shell's ⌘/ is inert
    /// under a sheet, as everything below the top layer is.
    func keyboardShortcutHelp() -> some View {
        modifier(ShortcutHelpHost())
    }
}

private struct ShortcutHelpHost: ViewModifier {
    /// The list while it shows, taken as it opens.
    @State private var groups: [KeyShortcutGroup]?

    func body(content: Content) -> some View {
        content
            .keyActions(.screen, [
                KeyAction("keyboard.shortcuts", "Keyboard shortcuts", group: "Navigate",
                          .key("/", .command), keywords: "help keys") {
                    groups = KeyboardHub.shared.shortcutGroups()
                },
            ])
            .sheet(isPresented: Binding(get: { groups != nil }, set: { if !$0 { groups = nil } })) {
                KeyboardShortcutListSheet(groups: groups ?? [])
            }
    }
}

/// ⌘/: the shortcuts the screen offered when it was opened.
struct KeyboardShortcutListSheet: View {
    @Environment(\.dismiss) private var dismiss
    let groups: [KeyShortcutGroup]

    var body: some View {
        NavigationStack {
            List {
                ForEach(groups, id: \.title) { group in
                    Section(group.title) {
                        ForEach(Array(group.items.enumerated()), id: \.offset) { _, item in
                            HStack {
                                Text(item.title)
                                Spacer(minLength: 12)
                                Text(item.label)
                                    .font(.body.monospaced())
                                    .foregroundStyle(.secondary)
                            }
                            .accessibilityElement(children: .combine)
                        }
                    }
                }
            }
            .navigationTitle("Keyboard shortcuts")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("Done") { dismiss() }
                }
            }
        }
        .keyActions(.screen, [
            KeyAction("shortcuts.close", "Close", group: "Shortcuts",
                      KeyChord(.escape), .key("/", .command)) { dismiss() },
        ])
        .trackedView("keyboard_shortcuts")
    }
}
