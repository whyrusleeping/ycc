import Foundation
import XCTest
@testable import YccKit

/// The analytics catalog must name everything the app records: an action
/// missing from it shows up as used but is never listed as available, which
/// skews the report's never-used list. Scans the app target's sources
/// (`clients/ios/App`, beside this package) for the names they record.
final class UsageAnalyticsCatalogTests: XCTestCase {
    private static var appDirectory: URL {
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // YccKitTests
            .deletingLastPathComponent() // Tests
            .deletingLastPathComponent() // YccKit
            .deletingLastPathComponent() // ios
            .appendingPathComponent("App")
    }

    private func appSources() throws -> [(name: String, text: String)] {
        let directory = Self.appDirectory
        guard let files = try? FileManager.default.contentsOfDirectory(atPath: directory.path) else {
            throw XCTSkip("app sources not found at \(directory.path)")
        }
        return try files.filter { $0.hasSuffix(".swift") }.sorted().map { file in
            (file, try String(contentsOf: directory.appendingPathComponent(file), encoding: .utf8))
        }
    }

    func testCatalogNamesEveryRecordedActionViewAndFlow() throws {
        let sources = try appSources()
        XCTAssertFalse(sources.isEmpty)
        var actions: [String: String] = [:] // name -> file
        var views: [String: String] = [:]
        var flows: [String: String] = [:]
        for (file, text) in sources {
            for call in ["Analytics.action(", "Analytics.repeatableAction("] {
                for name in Self.firstArgumentLiterals(of: call, in: text) { actions[name] = file }
            }
            for name in Self.labelledLiterals("track", in: text) { actions[name] = file }
            for name in Self.firstArgumentLiterals(of: "Analytics.submit(", in: text) { flows[name] = file }
            for name in Self.firstArgumentLiterals(of: ".trackedFlow(", in: text) { flows[name] = file }
            for name in Self.labelledLiterals("flow", in: text) { flows[name] = file }
            for call in [".trackedView(", "UsageAnalytics.shared.present(", "UsageAnalytics.shared.setScreen("] {
                for name in Self.firstArgumentLiterals(of: call, in: text) { views[name] = file }
            }
        }
        // Pushed screens report their HomeDestination's kind.
        let router = try XCTUnwrap(sources.first { $0.name == "HomeRouter.swift" }).text
        for kind in Self.screenKinds(in: router) {
            views[UsageAnalyticsCatalog.viewName(screenKind: kind)] = "HomeRouter.swift"
        }

        // The scan found the calls it is meant to (guards the scanner itself).
        XCTAssertNotNil(actions["keyboard.shortcut"])
        XCTAssertNotNil(actions["sidebar.hide"])
        XCTAssertNotNil(actions["watches.parked"])
        XCTAssertNotNil(flows["project_choice_new_session"])
        XCTAssertNotNil(views["keyboard_shortcuts"])
        XCTAssertNotNil(views["session"])

        let catalogActions = Set(UsageAnalyticsCatalog.actions)
        let catalogViews = Set(UsageAnalyticsCatalog.views)
        let catalogFlows = Set(UsageAnalyticsCatalog.flows)
        for (name, file) in actions.sorted(by: { $0.key < $1.key }) {
            XCTAssertTrue(catalogActions.contains(name), "action \(name) (\(file)) is missing from UsageAnalyticsCatalog.actions")
        }
        for (name, file) in flows.sorted(by: { $0.key < $1.key }) {
            XCTAssertTrue(catalogFlows.contains(name), "flow \(name) (\(file)) is missing from UsageAnalyticsCatalog.flows")
        }
        for (name, file) in views.sorted(by: { $0.key < $1.key }) {
            XCTAssertTrue(catalogViews.contains(name), "view \(name) (\(file)) is missing from UsageAnalyticsCatalog.views")
        }
    }

    func testCatalogIsWellFormed() {
        let actions = UsageAnalyticsCatalog.actions
        let views = UsageAnalyticsCatalog.views
        XCTAssertEqual(Set(actions).count, actions.count, "duplicate actions")
        XCTAssertEqual(Set(views).count, views.count, "duplicate views")
        for name in actions + views {
            XCTAssertEqual(UsageAnalytics.token(name, max: 80), name, "\(name) is not a valid event name")
        }
        for flow in UsageAnalyticsCatalog.flows {
            XCTAssertTrue(views.contains(flow), "flow \(flow) is a view while open")
            for verb in ["open", "submit", "cancel"] {
                XCTAssertTrue(actions.contains("\(flow).\(verb)"))
            }
        }
    }

    // MARK: Scanning

    /// String literals in the first argument of every `call` (e.g.
    /// `Analytics.action(open ? "a.hide" : "a.show", via: …)` gives both).
    /// Interpolated literals are dynamic and skipped.
    static func firstArgumentLiterals(of call: String, in text: String) -> [String] {
        var names: [String] = []
        var searchStart = text.startIndex
        while let range = text.range(of: call, range: searchStart..<text.endIndex) {
            searchStart = range.upperBound
            names += literals(in: argument(from: range.upperBound, in: text))
        }
        return names
    }

    /// Literals passed as `label: "…"` (a `track:` or `flow:` parameter).
    static func labelledLiterals(_ label: String, in text: String) -> [String] {
        var names: [String] = []
        var searchStart = text.startIndex
        let needle = "\(label): \""
        while let range = text.range(of: needle, range: searchStart..<text.endIndex) {
            searchStart = range.upperBound
            // Back up to the opening quote.
            let quote = text.index(before: range.upperBound)
            names += literals(in: argument(from: quote, in: text))
        }
        return names
    }

    /// The text from `start` up to the first top-level `,` or the closing
    /// bracket.
    private static func argument(from start: String.Index, in text: String) -> Substring {
        var depth = 0
        var inString = false
        var index = start
        while index < text.endIndex {
            let char = text[index]
            if inString {
                if char == "\\" {
                    index = text.index(after: index)
                } else if char == "\"" {
                    inString = false
                }
            } else {
                switch char {
                case "\"": inString = true
                case "(", "[", "{": depth += 1
                case ")", "]", "}":
                    if depth == 0 { return text[start..<index] }
                    depth -= 1
                case ",":
                    if depth == 0 { return text[start..<index] }
                default: break
                }
            }
            if index < text.endIndex { index = text.index(after: index) }
        }
        return text[start..<text.endIndex]
    }

    private static func literals(in argument: Substring) -> [String] {
        var out: [String] = []
        var current: String?
        var escaped = false
        var dynamic = false
        for char in argument {
            if var literal = current {
                if escaped {
                    escaped = false
                    if char == "(" { dynamic = true }
                    literal.append(char)
                    current = literal
                } else if char == "\\" {
                    escaped = true
                    current = literal
                } else if char == "\"" {
                    if !dynamic, !literal.isEmpty { out.append(literal) }
                    current = nil
                } else {
                    literal.append(char)
                    current = literal
                }
            } else if char == "\"" {
                current = ""
                dynamic = false
            }
        }
        return out
    }

    /// HomeDestination screen kinds: the prefixes of `screenID`'s values.
    static func screenKinds(in router: String) -> Set<String> {
        guard let start = router.range(of: "var screenID: String"),
              let end = router.range(of: "var screenKind", range: start.upperBound..<router.endIndex) else {
            return []
        }
        let body = router[start.upperBound..<end.lowerBound]
        var kinds: Set<String> = []
        for literal in literals(in: body) {
            if let kind = literal.split(separator: ":", omittingEmptySubsequences: false).first, !kind.isEmpty {
                kinds.insert(String(kind))
            }
        }
        // Interpolated ids are dynamic literals and skipped above; read the
        // leading word of each `return "kind:` too.
        var searchStart = body.startIndex
        while let range = body.range(of: "return \"", range: searchStart..<body.endIndex) {
            searchStart = range.upperBound
            let kind = body[range.upperBound...].prefix { $0.isLetter }
            if !kind.isEmpty { kinds.insert(String(kind)) }
        }
        return kinds
    }
}
