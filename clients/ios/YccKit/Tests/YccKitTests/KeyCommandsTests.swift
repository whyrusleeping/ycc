import XCTest
@testable import YccKit

final class KeyCommandsTests: XCTestCase {
    private func registration(
        _ id: String, _ chords: [KeyChord], depth: Int = 0, level: KeyLevel = .shell, order: Int = 0,
        region: KeyRegion? = nil, whileTyping: Bool? = nil, overAlert: Bool = false, hidden: Bool = false
    ) -> KeyRegistration {
        KeyRegistration(
            spec: KeyActionSpec(id: id, title: id, group: "G", chords: chords, whileTyping: whileTyping,
                                region: region, overAlert: overAlert, hidden: hidden),
            depth: depth, level: level, order: order)
    }

    func testLabelsUseAppleModifierOrder() {
        XCTAssertEqual(KeyChord.key("n", [.command, .shift]).label, "⇧⌘N")
        XCTAssertEqual(KeyChord(.tab, [.shift, .control]).label, "⌃⇧⇥")
        XCTAssertEqual(KeyChord(.escape).label, "Esc")
        XCTAssertEqual(KeyChord.key(" ", .shift).label, "⇧Space")
    }

    func testPlainKeysNeverFireWhileTyping() {
        let plain = registration("down", [.key("j")])
        let chord = registration("back", [.key("[", .command)])
        let typing = KeyContext(isTyping: true)
        XCTAssertFalse(KeyResolver.isActive(plain, in: typing))
        XCTAssertTrue(KeyResolver.isActive(chord, in: typing))
        XCTAssertEqual(KeyResolver.installable([plain, chord], context: typing), [.key("[", .command)],
                       "an installed plain key would swallow the typed letter")
        XCTAssertEqual(KeyResolver.installable([plain, chord], context: KeyContext()).count, 2)
    }

    func testChordCanOptOutOfTypingAndPlainKeyCanOptIn() {
        let latest = registration("latest", [KeyChord(.down, .command)], whileTyping: false)
        let escape = registration("leave", [KeyChord(.escape)], whileTyping: true)
        let typing = KeyContext(isTyping: true)
        XCTAssertFalse(KeyResolver.isActive(latest, in: typing), "⌘↓ belongs to the text view while typing")
        XCTAssertTrue(KeyResolver.isActive(escape, in: typing))
    }

    func testRootTakesChordsAndWhileTypingTheTextFieldKeys() {
        let back = registration("back", [.key("[", .command)], depth: 1)
        let tab = registration("next", [KeyChord(.tab)], depth: 1, whileTyping: true)
        let cancel = KeyRegistration(
            spec: KeyActionSpec(id: "cancel", title: "Cancel", group: "G", chords: [KeyChord(.escape)],
                                fromTextFields: true),
            depth: 1, level: .screen, order: 1)
        XCTAssertTrue(cancel.spec.whileTyping)
        let all = [back, tab, cancel]
        XCTAssertEqual(KeyResolver.rootInstallable(all, context: KeyContext(isTyping: true, topDepth: 1)),
                       [.key("[", .command), KeyChord(.escape)])
        XCTAssertEqual(KeyResolver.rootInstallable(all, context: KeyContext(topDepth: 1)), [.key("[", .command)],
                       "not typing, the app's own responder offers Esc")
        XCTAssertEqual(KeyResolver.rootInstallable(all, context: KeyContext(isTyping: true, topDepth: 2)), [],
                       "an alert over the sheet takes its Esc back")
    }

    func testRegionScopedActionsNeedTheirFocus() {
        let listDown = registration("list.down", [.key("j")], region: .list)
        XCTAssertFalse(KeyResolver.isActive(listDown, in: KeyContext(focus: .transcript)))
        XCTAssertTrue(KeyResolver.isActive(listDown, in: KeyContext(focus: .list)))
        XCTAssertFalse(KeyResolver.isActive(listDown, in: KeyContext(focus: nil)))
    }

    func testOnlyTheTopmostLayerFires() {
        let main = registration("main.esc", [KeyChord(.escape)], depth: 0)
        let sheet = registration("sheet.esc", [KeyChord(.escape)], depth: 1)
        let underSheet = KeyContext(topDepth: 1)
        XCTAssertEqual(KeyResolver.resolve(KeyChord(.escape), in: [main, sheet], context: underSheet)?.spec.id,
                       "sheet.esc")
        XCTAssertEqual(KeyResolver.resolve(KeyChord(.escape), in: [main], context: underSheet)?.spec.id, nil,
                       "the main screen is inert under a sheet")
        XCTAssertEqual(KeyResolver.resolve(KeyChord(.escape), in: [main, sheet], context: KeyContext())?.spec.id,
                       "main.esc")
    }

    func testOverAlertActionsAnswerTheAlertDirectlyAboveThem() {
        let stop = registration("stop", [.key(".", .command)], depth: 0, overAlert: true)
        let other = registration("back", [.key("[", .command)], depth: 0)
        let alert = KeyContext(topDepth: 1, alertOnTop: true)
        XCTAssertTrue(KeyResolver.isActive(stop, in: alert))
        XCTAssertFalse(KeyResolver.isActive(other, in: alert))
        XCTAssertFalse(KeyResolver.isActive(stop, in: KeyContext(topDepth: 1, alertOnTop: false)),
                       "a sheet is not an alert")
        XCTAssertFalse(KeyResolver.isActive(stop, in: KeyContext(topDepth: 2, alertOnTop: true)),
                       "an alert over a sheet is not this layer's")
    }

    func testPrecedenceRegionThenLevelThenOrder() {
        let chord = KeyChord(.tab)
        let shell = registration("shell", [chord], level: .shell, order: 1)
        let screen = registration("screen", [chord], level: .screen, order: 0)
        let scopedShell = registration("scoped", [chord], level: .shell, order: 0, region: .composer)
        let later = registration("later", [chord], level: .screen, order: 5)
        XCTAssertEqual(KeyResolver.resolve(chord, in: [shell, screen], context: KeyContext())?.spec.id, "screen")
        XCTAssertEqual(KeyResolver.resolve(chord, in: [shell, screen, later], context: KeyContext())?.spec.id,
                       "later")
        XCTAssertEqual(
            KeyResolver.resolve(chord, in: [shell, screen, scopedShell], context: KeyContext(focus: .composer))?
                .spec.id,
            "scoped")
    }

    func testResolveByID() {
        let next = registration("focus.next", [KeyChord(.tab)], region: .list)
        XCTAssertNil(KeyResolver.resolve(id: "focus.next", in: [next], context: KeyContext(focus: .detail)))
        XCTAssertNotNil(KeyResolver.resolve(id: "focus.next", in: [next], context: KeyContext(focus: .list)))
    }

    func testShortcutListShowsWinnersOncePerChordInGroups() {
        let back = KeyRegistration(
            spec: KeyActionSpec(id: "back", title: "Back", group: "Navigate", chords: [.key("[", .command)]),
            depth: 0, level: .shell, order: 0)
        let shellNew = KeyRegistration(
            spec: KeyActionSpec(id: "new.shell", title: "New chat", group: "Navigate", chords: [.key("n", .command)]),
            depth: 0, level: .shell, order: 1)
        let screenNew = KeyRegistration(
            spec: KeyActionSpec(id: "new.screen", title: "New chat here", group: "Session",
                                chords: [.key("n", .command)]),
            depth: 0, level: .screen, order: 2)
        let chip1 = KeyRegistration(
            spec: KeyActionSpec(id: "chip1", title: "Scope", group: "Navigate", chords: [.key("1", .command)],
                                listLabel: "⌘1…⌘9"),
            depth: 0, level: .shell, order: 3)
        let chip2 = KeyRegistration(
            spec: KeyActionSpec(id: "chip2", title: "Scope 2", group: "Navigate", chords: [.key("2", .command)],
                                hidden: true),
            depth: 0, level: .shell, order: 4)
        let list = KeyResolver.shortcutList([back, shellNew, screenNew, chip1, chip2], context: KeyContext())
        XCTAssertEqual(list.map(\.title), ["Navigate", "Session"])
        XCTAssertEqual(list[0].items.map(\.title), ["Back", "Scope"])
        XCTAssertEqual(list[0].items.map(\.label), ["⌘[", "⌘1…⌘9"])
        XCTAssertEqual(list[1].items.map(\.title), ["New chat here"])
    }

    func testShortcutListCoversEveryAreaWhateverHasFocus() {
        let listDown = KeyRegistration(
            spec: KeyActionSpec(id: "list.down", title: "Next row", group: "Session list",
                                chords: [.key("j")], region: .list),
            depth: 0, level: .shell, order: 0)
        let scroll = KeyRegistration(
            spec: KeyActionSpec(id: "transcript.down", title: "Scroll down", group: "Transcript",
                                chords: [.key("j")], region: .transcript),
            depth: 0, level: .screen, order: 1)
        let next = KeyRegistration(
            spec: KeyActionSpec(id: "focus.next", title: "Next area", group: "Focus",
                                chords: [KeyChord(.tab)], whileTyping: true),
            depth: 0, level: .shell, order: 2)
        let mention = KeyRegistration(
            spec: KeyActionSpec(id: "composer.tab", title: "Pick suggestion", group: "Message",
                                chords: [KeyChord(.tab)], whileTyping: true, region: .composer),
            depth: 0, level: .screen, order: 3)
        let sheet = KeyRegistration(
            spec: KeyActionSpec(id: "sheet", title: "Sheet", group: "Sheet", chords: [KeyChord(.escape)]),
            depth: 1, level: .screen, order: 4)
        let list = KeyResolver.shortcutList(
            [listDown, scroll, next, mention, sheet], context: KeyContext(isTyping: true, focus: .composer))
        XCTAssertEqual(list.map(\.title), ["Session list", "Transcript", "Focus", "Message"],
                       "plain keys of unfocused areas listed; a covered layer is not")
        XCTAssertEqual(list[2].items.map(\.title), ["Next area"], "the unscoped Tab keeps its own line")
    }

    func testCyclingWrapsAndStartsAtTheEnds() {
        let items = ["a", "b", "c"]
        XCTAssertEqual(KeyCycling.neighbor(of: "b", in: items, forward: true), "c")
        XCTAssertEqual(KeyCycling.neighbor(of: "c", in: items, forward: true), "a")
        XCTAssertEqual(KeyCycling.neighbor(of: "a", in: items, forward: false), "c")
        XCTAssertEqual(KeyCycling.neighbor(of: nil, in: items, forward: true), "a")
        XCTAssertEqual(KeyCycling.neighbor(of: "z", in: items, forward: false), "c")
        XCTAssertNil(KeyCycling.neighbor(of: "a", in: [String](), forward: true))
    }
}
