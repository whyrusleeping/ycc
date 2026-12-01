import Foundation

// Hardware-keyboard shortcuts (docs/design/ios-client.md, "Hardware keyboard").
// The app's screens register what they can do while they are on screen; the
// rules here decide which registration a key press runs, which chords are
// installed with UIKit, and what the shortcut list shows. Mirrors the web
// client's action registry (clients/web/src/app/actions.ts).

/// Modifier keys of a chord.
public struct KeyModifiers: OptionSet, Hashable, Sendable {
    public let rawValue: Int
    public init(rawValue: Int) { self.rawValue = rawValue }

    public static let command = KeyModifiers(rawValue: 1 << 0)
    public static let shift = KeyModifiers(rawValue: 1 << 1)
    public static let option = KeyModifiers(rawValue: 1 << 2)
    public static let control = KeyModifiers(rawValue: 1 << 3)

    /// ⌃⌥⇧⌘, Apple's display order.
    public var glyphs: String {
        var out = ""
        if contains(.control) { out += "⌃" }
        if contains(.option) { out += "⌥" }
        if contains(.shift) { out += "⇧" }
        if contains(.command) { out += "⌘" }
        return out
    }
}

/// The key of a chord, without its modifiers.
public enum KeyInput: Hashable, Sendable {
    /// A printable key, lowercased ("k", "1", "/", " ").
    case character(String)
    case tab, escape, returnKey, up, down, left, right, pageUp, pageDown

    public var glyph: String {
        switch self {
        case .character(" "): return "Space"
        case .character(let c): return c.uppercased()
        case .tab: return "⇥"
        case .escape: return "Esc"
        case .returnKey: return "↩"
        case .up: return "↑"
        case .down: return "↓"
        case .left: return "←"
        case .right: return "→"
        case .pageUp: return "PgUp"
        case .pageDown: return "PgDn"
        }
    }
}

public struct KeyChord: Hashable, Sendable {
    public var input: KeyInput
    public var modifiers: KeyModifiers

    public init(_ input: KeyInput, _ modifiers: KeyModifiers = []) {
        self.input = input
        self.modifiers = modifiers
    }

    /// A printable key, e.g. `.key("b", .command)`.
    public static func key(_ character: String, _ modifiers: KeyModifiers = []) -> KeyChord {
        KeyChord(.character(character.lowercased()), modifiers)
    }

    /// Held with ⌘, ⌥ or ⌃: a chord, which may fire while text is being typed.
    public var isChord: Bool {
        !modifiers.isDisjoint(with: [.command, .option, .control])
    }

    /// "⌘B", "⌃⇧⇥", "J".
    public var label: String { modifiers.glyphs + input.glyph }
}

/// Where keyboard focus sits: what plain keys act on and what Tab moves
/// between. iPhone has no system keyboard focus, so the app tracks it.
public enum KeyRegion: String, Sendable {
    /// The session list (phone home, two-pane sidebar).
    case list
    /// A session's transcript.
    case transcript
    /// A session's message box.
    case composer
    /// Any other screen in the detail column or phone stack.
    case detail
}

/// What a shortcut does, independent of the closure that does it.
public struct KeyActionSpec: Sendable {
    public var id: String
    public var title: String
    /// Shortcut-list grouping, e.g. "Session".
    public var group: String
    /// The first is the one the shortcut list shows; the rest are aliases.
    public var chords: [KeyChord]
    /// Fires while a text field is being typed in. Defaults to chords only:
    /// plain keys belong to the text.
    public var whileTyping: Bool
    /// Only while focus sits in this region (nil: anywhere on its layer).
    public var region: KeyRegion?
    /// Also fires while an alert or confirmation dialog sits directly over
    /// its layer (⌘. confirming the stop dialog it opened).
    public var overAlert: Bool
    /// Overrides the shortcut list's key text (one line for ⌘1…⌘9).
    public var listLabel: String?
    /// Left out of the shortcut list (the other eight of ⌘1…⌘9).
    public var hidden: Bool
    /// Listed by the ⌘K switcher (with no chords, it is listed only there).
    /// Off for keys that only make sense pressed: focus moves, ⌘1…⌘9.
    public var inSwitcher: Bool
    /// Other words the switcher matches it by.
    public var keywords: String
    /// A plain key that also acts from any text field of its layer (Esc
    /// cancelling a form sheet): installed with UIKit while text is typed,
    /// as chords are. Implies ``whileTyping``.
    public var fromTextFields: Bool

    public init(
        id: String, title: String, group: String, chords: [KeyChord],
        whileTyping: Bool? = nil, region: KeyRegion? = nil, overAlert: Bool = false,
        listLabel: String? = nil, hidden: Bool = false, inSwitcher: Bool = true, keywords: String = "",
        fromTextFields: Bool = false
    ) {
        self.id = id
        self.title = title
        self.group = group
        self.chords = chords
        self.fromTextFields = fromTextFields
        self.whileTyping = fromTextFields || (whileTyping ?? chords.allSatisfy(\.isChord))
        self.region = region
        self.overAlert = overAlert
        self.listLabel = listLabel
        self.hidden = hidden
        self.inSwitcher = inSwitcher
        self.keywords = keywords
    }
}

/// How specific a registration is: a screen's shortcut beats the shell's
/// same chord (a session's ⌘R over a list refresh).
public enum KeyLevel: Int, Comparable, Sendable {
    case shell = 0
    case screen = 1

    public static func < (a: KeyLevel, b: KeyLevel) -> Bool { a.rawValue < b.rawValue }
}

/// One registered shortcut as the resolver sees it.
public struct KeyRegistration: Sendable {
    public var spec: KeyActionSpec
    /// How many presentations (sheets, alerts) deep its view sits; 0 is the
    /// app's main screen.
    public var depth: Int
    public var level: KeyLevel
    /// Registration order; a later one wins a tie.
    public var order: Int

    public init(spec: KeyActionSpec, depth: Int, level: KeyLevel, order: Int) {
        self.spec = spec
        self.depth = depth
        self.level = level
        self.order = order
    }
}

/// The state a key press is judged in.
public struct KeyContext: Equatable, Sendable {
    public var isTyping: Bool
    public var focus: KeyRegion?
    /// How many presentations are stacked over the main screen.
    public var topDepth: Int
    /// The topmost presentation is an alert or confirmation dialog.
    public var alertOnTop: Bool

    public init(isTyping: Bool = false, focus: KeyRegion? = nil, topDepth: Int = 0, alertOnTop: Bool = false) {
        self.isTyping = isTyping
        self.focus = focus
        self.topDepth = topDepth
        self.alertOnTop = alertOnTop
    }
}

/// One line of the shortcut list.
public struct KeyShortcutItem: Hashable, Sendable {
    public var label: String
    public var title: String
}

/// A titled group of the shortcut list.
public struct KeyShortcutGroup: Hashable, Sendable {
    public var title: String
    public var items: [KeyShortcutItem]
}

public enum KeyResolver {
    /// Whether a registration can fire now: on the topmost layer (or right
    /// under an alert it may answer), in its region, and not a plain key
    /// while text is being typed.
    public static func isActive(_ registration: KeyRegistration, in context: KeyContext) -> Bool {
        let spec = registration.spec
        let onTop = registration.depth == context.topDepth
            || (spec.overAlert && context.alertOnTop && registration.depth == context.topDepth - 1)
        guard onTop else { return false }
        if let region = spec.region, region != context.focus { return false }
        if context.isTyping && !spec.whileTyping { return false }
        return true
    }

    /// The registration a chord runs: among the active ones bound to it, the
    /// region-scoped over the unscoped, then the screen over the shell, then
    /// the latest registered.
    public static func resolve(
        _ chord: KeyChord, in registrations: [KeyRegistration], context: KeyContext
    ) -> KeyRegistration? {
        registrations
            .filter { $0.spec.chords.contains(chord) && isActive($0, in: context) }
            .max(by: precedes)
    }

    /// The active registration with this id (one action invoking another).
    public static func resolve(
        id: String, in registrations: [KeyRegistration], context: KeyContext
    ) -> KeyRegistration? {
        registrations
            .filter { $0.spec.id == id && isActive($0, in: context) }
            .max(by: precedes)
    }

    /// The chords to install now. An installed chord swallows its key, so a
    /// plain key is installed only while something would act on it.
    public static func installable(_ registrations: [KeyRegistration], context: KeyContext) -> Set<KeyChord> {
        var out = Set<KeyChord>()
        for registration in registrations where isActive(registration, in: context) {
            out.formUnion(registration.spec.chords)
        }
        return out
    }

    /// The chords to install on the root view controller, which every
    /// responder chain reaches, text fields' included: the held-modifier
    /// chords, and while text is typed the plain keys of actions that also
    /// act from a text field. Other plain keys are offered only by the app's
    /// own responders, as an installed one swallows its key.
    public static func rootInstallable(_ registrations: [KeyRegistration], context: KeyContext) -> Set<KeyChord> {
        var out = Set<KeyChord>()
        for registration in registrations where isActive(registration, in: context) {
            let fromField = context.isTyping && registration.spec.fromTextFields
            out.formUnion(registration.spec.chords.filter { $0.isChord || fromField })
        }
        return out
    }

    /// The shortcut list: what the top layer offers in any focus area, typing
    /// or not, each chord once per area (the winning registration's title),
    /// grouped in first-seen order with registration order inside a group.
    public static func shortcutList(
        _ registrations: [KeyRegistration], context: KeyContext
    ) -> [KeyShortcutGroup] {
        let candidates = registrations
            .filter { !$0.spec.hidden }
            .sorted { $0.order < $1.order }
        var groups: [KeyShortcutGroup] = []
        var seen = Set<String>()
        for registration in candidates {
            // Judge each in the area it belongs to; the unscoped compete
            // among themselves.
            var area = context
            area.focus = registration.spec.region
            area.isTyping = false
            guard isActive(registration, in: area), let chord = registration.spec.chords.first,
                  !seen.contains("\(registration.spec.region?.rawValue ?? "")|\(chord.label)"),
                  resolve(chord, in: registrations, context: area)?.spec.id == registration.spec.id
            else { continue }
            seen.insert("\(registration.spec.region?.rawValue ?? "")|\(chord.label)")
            let item = KeyShortcutItem(
                label: registration.spec.listLabel ?? chord.label, title: registration.spec.title)
            if let index = groups.firstIndex(where: { $0.title == registration.spec.group }) {
                groups[index].items.append(item)
            } else {
                groups.append(KeyShortcutGroup(title: registration.spec.group, items: [item]))
            }
        }
        return groups
    }

    /// The actions the ⌘K switcher lists: what the top layer offers outside
    /// any focus area (an area's keys act on the focus the switcher takes
    /// away), typing or not, each id once (the winning registration): the
    /// screen's before the shell's, each in registration order.
    public static func switcherActions(
        _ registrations: [KeyRegistration], context: KeyContext
    ) -> [KeyActionSpec] {
        var area = context
        area.isTyping = false
        var winners: [String: (registration: KeyRegistration, index: Int)] = [:]
        for (index, registration) in registrations.enumerated() {
            let spec = registration.spec
            guard spec.inSwitcher, !spec.hidden, spec.region == nil, isActive(registration, in: area)
            else { continue }
            if let current = winners[spec.id], !precedes(current.registration, registration) { continue }
            winners[spec.id] = (registration, index)
        }
        return winners.values
            .sorted { a, b in
                if a.registration.level != b.registration.level {
                    return a.registration.level > b.registration.level
                }
                return (a.registration.order, a.index) < (b.registration.order, b.index)
            }
            .map(\.registration.spec)
    }

    private static func precedes(_ a: KeyRegistration, _ b: KeyRegistration) -> Bool {
        let aScoped = a.spec.region != nil, bScoped = b.spec.region != nil
        if aScoped != bScoped { return !aScoped }
        if a.level != b.level { return a.level < b.level }
        return a.order < b.order
    }
}

public enum KeyCycling {
    /// The item after (or before) `current`, wrapping around; the first (or
    /// last) when `current` is absent or not among `items`.
    public static func neighbor<T: Equatable>(of current: T?, in items: [T], forward: Bool) -> T? {
        guard !items.isEmpty else { return nil }
        guard let current, let index = items.firstIndex(of: current) else {
            return forward ? items.first : items.last
        }
        let next = (index + (forward ? 1 : items.count - 1)) % items.count
        return items[next]
    }
}
