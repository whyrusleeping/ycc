import SwiftUI
import UIKit
import YccKit

/// ⌘K: go to a session, project or screen, or run an action, by name
/// (docs/design/ios-client.md, "Hardware keyboard"). `GoToCatalog` in YccKit
/// lists and ranks the entries, as the web client's command palette does.
/// ↑/↓ (or ⌃N/⌃P) move, Return opens, Esc or ⌘K closes. The pick goes back
/// through `onChoose`; the caller acts on it once the sheet has closed.
struct GoToSwitcherSheet: View {
    @Environment(\.dismiss) private var dismiss
    let sources: GoToSources
    let onChoose: (GoToItem) -> Void
    @State private var query = ""
    @State private var selected = 0

    private var results: [GoToResult] { GoToCatalog.results(sources, query: query) }

    var body: some View {
        let results = self.results
        let selection = min(selected, max(results.count - 1, 0))
        NavigationStack {
            VStack(spacing: 0) {
                HStack(spacing: 8) {
                    Image(systemName: "magnifyingglass")
                        .foregroundStyle(Color.secondary)
                        .accessibilityHidden(true)
                    GoToQueryField(text: $query, placeholder: "Session, project, screen or action") {
                        open(selection)
                    }
                    .frame(height: 36)
                }
                .padding(.horizontal, 16)
                Divider()
                ScrollViewReader { proxy in
                    List {
                        ForEach(Array(results.enumerated()), id: \.element.id) { index, result in
                            Button { choose(result.item) } label: {
                                GoToRow(result: result)
                            }
                            .foregroundStyle(.primary)
                            .listRowBackground(index == selection ? Color.accentColor.opacity(0.16) : nil)
                            .id(result.id)
                        }
                    }
                    .listStyle(.plain)
                    .overlay {
                        if results.isEmpty { ContentUnavailableView.search(text: query) }
                    }
                    .onChange(of: selection) { _, index in
                        guard results.indices.contains(index) else { return }
                        proxy.scrollTo(results[index].id)
                    }
                }
                Divider()
                Text("↑↓ move · ↩ open · esc close · > actions · @ sessions")
                    .font(.caption2.monospaced())
                    .foregroundStyle(Color.secondary)
                    .lineLimit(1)
                    .minimumScaleFactor(0.8)
                    .padding(.vertical, 8)
                    .accessibilityHidden(true)
            }
            .navigationTitle("Go to")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                }
            }
        }
        .onChange(of: query) { _, _ in selected = 0 }
        .keyActions(.screen, [
            KeyAction("go_to.down", "Next", group: "Go to",
                      KeyChord(.down), .key("n", .control), whileTyping: true) { move(1) },
            KeyAction("go_to.up", "Previous", group: "Go to",
                      KeyChord(.up), .key("p", .control), whileTyping: true) { move(-1) },
            KeyAction("go_to.open", "Open", group: "Go to",
                      KeyChord(.returnKey), whileTyping: true) { open(selected) },
            KeyAction("go_to.close", "Close", group: "Go to",
                      KeyChord(.escape), .key("k", .command), whileTyping: true) { dismiss() },
        ])
        .trackedView("palette")
    }

    /// Move the selection, stopping at the list's ends.
    private func move(_ step: Int) {
        let count = results.count
        guard count > 0 else { return }
        selected = min(max(min(selected, count - 1) + step, 0), count - 1)
    }

    private func open(_ index: Int) {
        let results = self.results
        guard !results.isEmpty else { return }
        choose(results[min(index, results.count - 1)].item)
    }

    private func choose(_ item: GoToItem) {
        onChoose(item)
        dismiss()
    }
}

/// One entry: its kind, the waiting/unread marker, the title with the
/// matched characters picked out, its detail, and its shortcut.
private struct GoToRow: View {
    let result: GoToResult

    var body: some View {
        let item = result.item
        HStack(spacing: 10) {
            Text(item.kind.label)
                .font(.caption2.monospaced())
                .foregroundStyle(Color.secondary)
                .frame(width: 54, alignment: .leading)
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    switch item.marker {
                    case .needsAnswer:
                        Image(systemName: "bell.badge.fill")
                            .font(.caption)
                            .foregroundStyle(Theme.attention)
                            .accessibilityLabel("Needs answer")
                    case .unread:
                        Circle()
                            .fill(Color.accentColor)
                            .frame(width: 8, height: 8)
                            .accessibilityLabel("Unread")
                    case nil:
                        EmptyView()
                    }
                    Text(highlighted)
                        .lineLimit(1)
                }
                if !item.detail.isEmpty {
                    Text(item.detail)
                        .font(.caption)
                        .foregroundStyle(Color.secondary)
                        .lineLimit(1)
                }
            }
            Spacer(minLength: 8)
            if let shortcut = item.shortcut {
                Text(shortcut)
                    .font(.caption.monospaced())
                    .foregroundStyle(Color.secondary)
                    .fixedSize()
            }
        }
        .contentShape(Rectangle())
        .accessibilityElement(children: .combine)
    }

    private var highlighted: AttributedString {
        let matched = Set(result.indices)
        guard !matched.isEmpty else { return AttributedString(result.item.title) }
        var out = AttributedString()
        for (index, character) in result.item.title.enumerated() {
            var part = AttributedString(String(character))
            if matched.contains(index) {
                part.foregroundColor = .accentColor
                part.inlinePresentationIntent = .stronglyEmphasized
            }
            out += part
        }
        return out
    }
}

/// The switcher's query field: focused as it appears, and offering the
/// hardware keyboard's shortcuts while typing (as the message box does), so
/// arrows, Return and Esc reach the switcher instead of the text.
private struct GoToQueryField: UIViewRepresentable {
    @Binding var text: String
    let placeholder: String
    let onSubmit: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> QueryTextField {
        let field = QueryTextField()
        field.placeholder = placeholder
        field.autocorrectionType = .no
        field.autocapitalizationType = .none
        field.spellCheckingType = .no
        field.smartDashesType = .no
        field.smartQuotesType = .no
        field.returnKeyType = .go
        field.clearButtonMode = .whileEditing
        field.font = .preferredFont(forTextStyle: .body)
        field.adjustsFontForContentSizeCategory = true
        field.delegate = context.coordinator
        field.addTarget(context.coordinator, action: #selector(Coordinator.changed(_:)), for: .editingChanged)
        field.setContentHuggingPriority(.defaultLow, for: .horizontal)
        return field
    }

    func updateUIView(_ field: QueryTextField, context: Context) {
        context.coordinator.parent = self
        if field.text != text { field.text = text }
    }

    final class Coordinator: NSObject, UITextFieldDelegate {
        var parent: GoToQueryField

        init(_ parent: GoToQueryField) { self.parent = parent }

        @objc func changed(_ field: UITextField) {
            parent.text = field.text ?? ""
        }

        /// The on-screen keyboard's Go (a hardware Return is the switcher's
        /// own shortcut).
        func textFieldShouldReturn(_ field: UITextField) -> Bool {
            parent.onSubmit()
            return false
        }
    }

    final class QueryTextField: UITextField {
        private var focusedOnce = false

        override var keyCommands: [UIKeyCommand]? {
            (super.keyCommands ?? []) + KeyboardHub.shared.currentCommands()
        }

        override func didMoveToWindow() {
            super.didMoveToWindow()
            guard window != nil, !focusedOnce else { return }
            focusedOnce = true
            DispatchQueue.main.async { [weak self] in _ = self?.becomeFirstResponder() }
        }
    }
}
