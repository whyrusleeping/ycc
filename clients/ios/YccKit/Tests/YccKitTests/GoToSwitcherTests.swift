import XCTest
@testable import YccKit

final class GoToSwitcherTests: XCTestCase {
    private func titles(_ results: [GoToResult]) -> [String] { results.map(\.item.title) }

    private func session(_ id: String, _ title: String, project: String = "alpha",
                         marker: GoToMarker? = nil) -> GoToSession {
        GoToSession(id: id, project: project, live: false, title: title,
                    keywords: "\(project) \(id)", marker: marker)
    }

    // MARK: Fuzzy matching

    func testWordStartsBeatScatteredMatches() throws {
        let newSession = try XCTUnwrap(FuzzyMatcher.match(word: "nses", in: "New session"))
        let unassigned = try XCTUnwrap(FuzzyMatcher.match(word: "nses", in: "Unassigned sessions"))
        XCTAssertGreaterThan(newSession.score, unassigned.score)
        XCTAssertEqual(newSession.indices, [0, 4, 5, 6])
    }

    func testNonSubsequenceDoesNotMatch() {
        XCTAssertNil(FuzzyMatcher.match(word: "xyz", in: "Backlog"))
        XCTAssertNil(FuzzyMatcher.match(word: "golb", in: "Backlog"), "characters must appear in order")
        XCTAssertNotNil(FuzzyMatcher.match(word: "BKLG", in: "Backlog"), "case is ignored")
    }

    func testEveryWordMustMatchInAnyOrder() {
        XCTAssertNotNil(FuzzyMatcher.match(words: ["loop", "work"], title: "Work loop"))
        XCTAssertNil(FuzzyMatcher.match(words: ["work", "zz"], title: "Work loop"))
    }

    func testSecondaryTextMatchesAtADiscountWithoutHighlighting() throws {
        let viaKeyword = try XCTUnwrap(FuzzyMatcher.match(words: ["commits"], title: "History", secondary: "commits git log"))
        XCTAssertEqual(viaKeyword.indices, [], "a secondary match highlights nothing in the title")
        let viaTitle = try XCTUnwrap(FuzzyMatcher.match(words: ["commits"], title: "commits", secondary: ""))
        XCTAssertGreaterThan(viaTitle.score, viaKeyword.score)
    }

    // MARK: Catalog

    func testQueryPrefixes() {
        XCTAssertEqual(GoToCatalog.parse("> stop").mode, .actions)
        XCTAssertEqual(GoToCatalog.parse("> stop").text, "stop")
        XCTAssertEqual(GoToCatalog.parse("@fix").mode, .sessions)
        XCTAssertEqual(GoToCatalog.parse("@fix").text, "fix")
        XCTAssertEqual(GoToCatalog.parse(" back ").mode, .all)
        XCTAssertEqual(GoToCatalog.parse(" back ").text, "back")
    }

    func testEmptyQueryListsWaitingThenRecentSessionsThenScreensThenActions() {
        var sessions = (1...8).map { session("s\($0)", "Session \($0)") }
        sessions[5].marker = .needsAnswer
        sessions[6].marker = .unread
        let sources = GoToSources(
            sessions: sessions, openSessionID: "s1", projects: ["alpha"], target: "alpha",
            actions: [GoToAction(id: "nav.new_chat", title: "New chat", group: "Navigate", shortcut: "⌘N")])
        let results = GoToCatalog.results(sources, query: "")
        // Waiting and unread first, then the most recent up to six in all,
        // never the open session.
        XCTAssertEqual(Array(titles(results).prefix(6)),
                       ["Session 6", "Session 7", "Session 2", "Session 3", "Session 4", "Session 5"])
        let rest = results.dropFirst(6).map(\.item)
        XCTAssertEqual(rest.first?.kind, .screen)
        XCTAssertEqual(rest.last?.title, "New chat")
        XCTAssertEqual(rest.last?.shortcut, "⌘N")
    }

    func testTargetProjectScreensCoverTheOverflowMenus() {
        let sources = GoToSources(projects: ["alpha", "beta"], target: "alpha",
                                  screenShortcuts: [.backlog: "⌘B", .settings: "⌘,"])
        let screens = GoToCatalog.results(sources, query: "").map(\.item)
        // The home list's toolbar and overflow (and the session's): every
        // project screen for the target, by its bare name, and Settings.
        XCTAssertEqual(screens.map(\.title), [
            "Backlog", "Work loop", "Workstreams", "Live sessions", "Watches", "Usage", "Memory", "Files",
            "History", "Settings",
        ])
        XCTAssertEqual(screens.first?.target, .screen(.backlog, project: "alpha"))
        XCTAssertEqual(screens.first?.shortcut, "⌘B")
        XCTAssertEqual(screens.last?.target, .screen(.settings, project: ""))
        for screen in GoToScreen.allCases {
            let top = GoToCatalog.results(sources, query: screen.title).first?.item
            XCTAssertEqual(top?.target, .screen(screen, project: screen.isProjectScreen ? "alpha" : ""),
                           "\(screen.title) is reachable by name")
        }
    }

    func testRecentFeedOffersAllProjectsWorkstreamsAndOtherProjectsScreens() {
        let sources = GoToSources(projects: ["alpha", "beta"], target: nil)
        XCTAssertEqual(GoToCatalog.results(sources, query: "").map(\.item.target),
                       [.screen(.workstreams, project: ""), .screen(.settings, project: "")])
        let top = GoToCatalog.results(sources, query: "beta back").first?.item
        XCTAssertEqual(top?.title, "beta › Backlog")
        XCTAssertEqual(top?.target, .screen(.backlog, project: "beta"))
    }

    func testTargetProjectScreensAreNotRepeatedUnderItsName() {
        let sources = GoToSources(projects: ["alpha", "beta"], target: "alpha")
        let ids = GoToCatalog.results(sources, query: "memory").map(\.item.id)
        XCTAssertTrue(ids.contains("screen:memory"))
        XCTAssertTrue(ids.contains("screen:beta:memory"))
        XCTAssertFalse(ids.contains("screen:alpha:memory"))
        XCTAssertEqual(GoToCatalog.results(sources, query: "all workstreams").first?.item.target,
                       .screen(.workstreams, project: ""), "every project's workstreams stay reachable")
    }

    func testProjectsScopeTheList() {
        let sources = GoToSources(projects: ["alpha", "wheeler"], target: "alpha")
        let top = GoToCatalog.results(sources, query: "wheel").first?.item
        XCTAssertEqual(top?.kind, .project)
        XCTAssertEqual(top?.target, .scope("wheeler"))
        XCTAssertEqual(GoToCatalog.results(sources, query: "recent").first?.item.target, .scope(nil))
    }

    func testWaitingSessionOutranksAnEqualMatchAndTheOpenOneSinks() {
        let sources = GoToSources(
            sessions: [
                session("a", "Fix login bug"),
                session("b", "Fix login bug", marker: .needsAnswer),
                session("c", "Fix login bug"),
            ],
            openSessionID: "a")
        XCTAssertEqual(GoToCatalog.results(sources, query: "login").map(\.item.id),
                       ["session:b", "session:c", "session:a"])
    }

    func testSessionsMatchByProjectAndIdAtADiscount() {
        let sources = GoToSources(sessions: [session("s_quiet-otter-1234", "Refactor", project: "wheeler")])
        XCTAssertEqual(GoToCatalog.results(sources, query: "otter").first?.item.id, "session:s_quiet-otter-1234")
        XCTAssertEqual(GoToCatalog.results(sources, query: "wheeler").first?.item.target,
                       .session(id: "s_quiet-otter-1234", project: "wheeler", live: false, title: "Refactor"))
    }

    func testActionsRankFirstAmongEqualMatchesAndPrefixesNarrow() {
        let sources = GoToSources(
            sessions: [session("s1", "Stop")],
            actions: [GoToAction(id: "session.stop", title: "Stop", group: "Session", keywords: "kill")])
        XCTAssertEqual(GoToCatalog.results(sources, query: "stop").map(\.item.id), ["action:session.stop", "session:s1"])
        XCTAssertEqual(GoToCatalog.results(sources, query: "> stop").map(\.item.id), ["action:session.stop"])
        XCTAssertEqual(GoToCatalog.results(sources, query: "@stop").map(\.item.id), ["session:s1"])
        XCTAssertEqual(GoToCatalog.results(sources, query: "kill").first?.item.id, "action:session.stop",
                       "keywords match")
    }

    // MARK: Registered actions

    private func registration(
        _ id: String, _ chords: [KeyChord], depth: Int = 0, level: KeyLevel = .shell, order: Int = 0,
        region: KeyRegion? = nil, whileTyping: Bool? = nil, hidden: Bool = false, inSwitcher: Bool = true
    ) -> KeyRegistration {
        KeyRegistration(
            spec: KeyActionSpec(id: id, title: id, group: "G", chords: chords, whileTyping: whileTyping,
                                region: region, hidden: hidden, inSwitcher: inSwitcher),
            depth: depth, level: level, order: order)
    }

    func testSwitcherListsTheTopLayersActionsOutsideFocusAreas() {
        let registrations = [
            registration("nav.back", [.key("[", .command)], order: 1),
            registration("focus.next", [KeyChord(.tab)], order: 1, whileTyping: true, inSwitcher: false),
            registration("nav.scope_2", [.key("2", .command)], order: 1, hidden: true),
            registration("list.down", [.key("j")], order: 1, region: .list),
            registration("session.follow_up", [], level: .screen, order: 2),
            registration("session.stop", [.key(".", .command)], level: .screen, order: 2),
            registration("sheet.close", [KeyChord(.escape)], depth: 1, order: 3),
        ]
        // Typing in the message box hides nothing: the switcher takes the
        // focus away.
        let context = KeyContext(isTyping: true, focus: .list)
        XCTAssertEqual(KeyResolver.switcherActions(registrations, context: context).map(\.id),
                       ["session.follow_up", "session.stop", "nav.back"],
                       "the screen's first, then the shell's; no area keys, opted-out, hidden or covered layers")
    }

    func testSwitcherListsEachIdOnceAsItsWinner() {
        let shell = registration("nav.back", [.key("[", .command)], level: .shell, order: 1)
        var screen = registration("nav.back", [.key("[", .command)], level: .screen, order: 2)
        screen.spec.title = "Back to the session"
        let listed = KeyResolver.switcherActions([shell, screen], context: KeyContext())
        XCTAssertEqual(listed.map(\.title), ["Back to the session"])
    }

    func testChordlessActionsStayOutOfTheShortcutListAndKeys() {
        let chordless = registration("session.activity", [], level: .screen)
        XCTAssertTrue(KeyResolver.shortcutList([chordless], context: KeyContext()).isEmpty)
        XCTAssertTrue(KeyResolver.installable([chordless], context: KeyContext()).isEmpty)
        XCTAssertEqual(GoToAction(chordless.spec).shortcut, nil)
        XCTAssertEqual(GoToAction(registration("nav.back", [.key("[", .command)]).spec).shortcut, "⌘[")
    }
}
