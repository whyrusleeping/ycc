import SwiftUI
import YccKit
import YccProto

/// The answer panel for a pending `ask_user` gate, docked where the composer
/// is (as on the web), so the transcript above stays scrollable and its
/// pictures, files and folded steps open while an answer is drafted. A single
/// question offers its options as buttons (a tap answers) plus a free-text
/// field (`AnswerQuestion`). A batch is a stepper, one question at a time:
/// picking an option moves on to the next unanswered one, and one button
/// submits them all (`AnswerQuestions`, `answers[i]`).
///
/// The drafts live with the session screen (``answers``), so collapsing the
/// panel to its bar, or a failed answer's rollback, keeps them. The panel
/// goes away when the gate clears, answered here or from another client.
struct QuestionPanel: View {
    let pending: SessionProjection.PendingQuestion
    /// The project's active notices (session coordination); may be empty.
    var notices: [Ycc_V1_ProjectNotice] = []
    @Binding var answers: QuestionAnswers
    /// The question shown (a batch's step), which 1…9 answer.
    @Binding var current: Int
    /// The tallest the prompt and options get before they scroll.
    let maxBodyHeight: CGFloat
    /// Whether an answer field has the keyboard (the session screen lifts
    /// the panel above it).
    @Binding var isTyping: Bool
    /// An earlier answer is still in flight: the view model would drop this
    /// one, so submitting waits.
    var isBusy = false
    let onCollapse: () -> Void
    /// (optionIndex, text): optionIndex >= 0 selects an option, -1 sends text.
    let onAnswerSingle: @MainActor (Int, String) async -> Void
    /// Positional batch answers.
    let onAnswerBatch: @MainActor ([(text: String, optionIndex: Int)]) async -> Void

    /// Set while this panel's answer is being sent, so a second tap does not
    /// send again; cleared when the send returns with the gate still open.
    @State private var submitted = false
    private var locked: Bool { submitted || isBusy }
    @FocusState private var typingAnswer: Int?
    /// The prompt and options' natural height.
    @State private var bodyHeight: CGFloat = 0
    /// The panel's width, which picks one or two option columns.
    @State private var panelWidth: CGFloat = 0
    private static let twoColumnWidth: CGFloat = 520

    private var count: Int { pending.questions.count }
    private var shown: Int { min(max(current, 0), max(count - 1, 0)) }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            header
            if pending.questions.indices.contains(shown) {
                let question = pending.questions[shown]
                // The prompt and options scroll inside the panel once they
                // outgrow it; short ones take only the room they need.
                ScrollView {
                    questionBody(question, index: shown)
                        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { bodyHeight = $0 }
                }
                .scrollBounceBehavior(.basedOnSize)
                // Say so when options run past the fold (the iPhone Duo's
                // cover display, a long batch question).
                .scrollIndicatorsFlash(onAppear: true)
                .frame(height: min(bodyHeight, maxBodyHeight))
                // Each batch step starts at its prompt, not where the last
                // one was scrolled to (the answer field below is kept).
                .id(shown)
                answerField(question, index: shown)
                if pending.isBatch { batchActions }
            }
        }
        .padding(.horizontal, 12)
        .padding(.top, 10)
        .padding(.bottom, 8)
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { panelWidth = $0 }
        .background(alignment: .top) {
            Theme.attention.frame(height: 2).opacity(0.7)
        }
        .onChange(of: typingAnswer) { _, index in
            isTyping = index != nil
            if let index { current = index }
        }
        // `.id(rowID)` rebuilds the panel for a new gate; this keeps the
        // drafts sized if the same gate changes shape.
        .onChange(of: pending) { _, newValue in answers.sync(to: newValue) }
        .onDisappear { isTyping = false }
        .keyActions(.screen, keyboardActions)
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Answer the agent's question")
    }

    private var header: some View {
        HStack(spacing: 8) {
            Image(systemName: "questionmark.bubble.fill")
                .foregroundStyle(Theme.attention)
            Text(pending.isBatch ? "Question \(shown + 1) of \(count)" : "Question")
                .font(.subheadline.weight(.semibold))
            Spacer(minLength: 0)
            if pending.isBatch { steps }
            Button(action: onCollapse) {
                Image(systemName: "chevron.down")
                    .font(.subheadline.weight(.semibold))
                    .frame(width: 32, height: 28)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.borderless)
            .foregroundStyle(Color.secondary)
            .accessibilityLabel("Hide the answer panel")
        }
    }

    /// A batch's questions as numbered steps; answered ones are checked.
    private var steps: some View {
        HStack(spacing: 4) {
            ForEach(0..<count, id: \.self) { index in
                let done = answers.isAnswered(index)
                Button {
                    go(to: index)
                } label: {
                    Group {
                        if done && index != shown {
                            Image(systemName: "checkmark").font(.caption2.weight(.bold))
                        } else {
                            Text("\(index + 1)").font(.caption.monospacedDigit().weight(.semibold))
                        }
                    }
                    .frame(width: 24, height: 24)
                    .foregroundStyle(index == shown ? Theme.onAccentFill : done ? Theme.live : Color.secondary)
                    .background(
                        index == shown ? Theme.accentFill : Color(.tertiarySystemFill),
                        in: Circle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Question \(index + 1)\(done ? ", answered" : "")")
                .accessibilityAddTraits(index == shown ? .isSelected : [])
            }
        }
    }

    private func questionBody(_ question: SessionProjection.Question, index: Int) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            MarkdownText(text: question.prompt)
                .font(.callout)
                .accessibilityAddTraits(.isHeader)
            // Two columns on a wide pane (the iPhone Duo's inner display, a
            // landscape phone), which is short: full-width rows there took
            // half its height.
            let columns = panelWidth >= Self.twoColumnWidth ? 2 : 1
            Grid(horizontalSpacing: 8, verticalSpacing: 8) {
                ForEach(Array(stride(from: 0, to: question.options.count, by: columns)), id: \.self) { first in
                    GridRow(alignment: .top) {
                        ForEach(first..<min(first + columns, question.options.count), id: \.self) { optIdx in
                            optionButton(index: index, optIdx: optIdx, option: question.options[optIdx])
                        }
                    }
                }
            }
            if !notices.isEmpty {
                VStack(alignment: .leading, spacing: 4) {
                    Text(notices.count == 1 ? "Project notice" : "Project notices · \(notices.count)")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(Color.secondary)
                    ForEach(notices, id: \.id) { NoticeRow(notice: $0) }
                }
                .padding(.top, 4)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func optionButton(index: Int, optIdx: Int, option: String) -> some View {
        let selected = answers.selection(at: index) == optIdx && !answers.hasText(at: index)
        return Button {
            pick(option: optIdx, at: index)
        } label: {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                if showsKeys, optIdx < 9 {
                    Text("\(optIdx + 1)")
                        .font(.caption.monospaced())
                        .foregroundStyle(Color.secondary)
                        .accessibilityHidden(true)
                }
                Text(option)
                    .font(.callout)
                    .foregroundStyle(Color.primary)
                    .multilineTextAlignment(.leading)
                Spacer(minLength: 0)
                if selected {
                    Image(systemName: "checkmark").foregroundStyle(Theme.live)
                }
            }
            .padding(.horizontal, 12)
            .padding(.vertical, 9)
            // Fills its grid row, so side-by-side options match heights.
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .leading)
            .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
            .overlay(
                RoundedRectangle(cornerRadius: 10)
                    .strokeBorder(selected ? Theme.live.opacity(0.6) : Color(.separator).opacity(0.5)))
            .contentShape(RoundedRectangle(cornerRadius: 10))
        }
        .buttonStyle(.plain)
        // A batch's options only pick, which may go on while another answer
        // is sent; a single question's answer.
        .disabled(pending.isBatch ? submitted : locked)
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    private func answerField(_ question: SessionProjection.Question, index: Int) -> some View {
        HStack(alignment: .bottom, spacing: 8) {
            TextField(
                question.options.isEmpty ? "Type your answer…" : "Or type your own…",
                text: Binding(get: { answers.text(at: index) }, set: { answers.setText($0, at: index) }),
                axis: .vertical)
                .lineLimit(1...4)
                .focused($typingAnswer, equals: index)
                .padding(.horizontal, 12)
                .padding(.vertical, 8)
                .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 18))
                .disabled(submitted)
            if !pending.isBatch {
                Button {
                    submitSingle(optionIndex: -1, text: answers.text(at: 0))
                } label: {
                    Image(systemName: "arrow.up.circle.fill").font(.title2)
                }
                .accessibilityLabel("Send answer")
                .disabled(locked || !answers.hasText(at: 0))
            }
        }
    }

    private var batchActions: some View {
        let remaining = (0..<count).filter { !answers.isAnswered($0) }.count
        let complete = answers.isComplete(for: pending)
        return HStack(spacing: 8) {
            if shown > 0 {
                Button("Back") { go(to: shown - 1) }
                    .buttonStyle(.bordered)
            }
            if shown + 1 < count {
                Button("Next") { go(to: shown + 1) }
                    .buttonStyle(.bordered)
            }
            Spacer(minLength: 0)
            if complete {
                Button {
                    submitBatch()
                } label: {
                    Text("Send \(count) answers").fontWeight(.semibold)
                }
                .buttonStyle(.borderedProminent)
                .tint(Theme.accentFill)
                .foregroundStyle(Theme.onAccentFill)
                .disabled(locked)
            } else {
                Text("\(remaining) left to answer")
                    .font(.subheadline)
                    .foregroundStyle(Color.secondary)
            }
        }
        .controlSize(.small)
        .buttonBorderShape(.capsule)
    }

    /// The keyboard is in use: the option keys show.
    private var showsKeys: Bool { KeyboardHub.shared.showsFocus }

    /// 1…9 answer the shown question with that option, Tab and ⇧Tab step
    /// through a batch, ⌘↩ sends and Esc hides the panel.
    private var keyboardActions: [KeyAction] {
        let options = pending.questions.indices.contains(shown) ? pending.questions[shown].options.count : 0
        var actions = (0..<min(options, 9)).map { option in
            KeyAction("question.option_\(option + 1)", "Pick that option", group: "Question",
                      .key(String(option + 1)), listLabel: "1…9", hidden: option > 0, inSwitcher: false) {
                pick(option: option, at: shown)
            }
        }
        if pending.isBatch {
            actions += [
                KeyAction("question.next", "Next question", group: "Question", KeyChord(.tab),
                          inSwitcher: false, fromTextFields: true) { go(to: (shown + 1) % count) },
                KeyAction("question.previous", "Previous question", group: "Question",
                          KeyChord(.tab, .shift), inSwitcher: false, fromTextFields: true) {
                    go(to: (shown + count - 1) % count)
                },
            ]
        }
        actions += [
            KeyAction("question.submit", pending.isBatch ? "Submit answers" : "Send the typed answer",
                      group: "Question", KeyChord(.returnKey, .command), fromTextFields: true) {
                if pending.isBatch {
                    submitBatch()
                } else if answers.hasText(at: 0) {
                    submitSingle(optionIndex: -1, text: answers.text(at: 0))
                }
            },
            KeyAction("question.hide", "Hide the answer panel", group: "Question",
                      KeyChord(.escape), fromTextFields: true) {
                typingAnswer = nil
                onCollapse()
            },
        ]
        return actions
    }

    private func pick(option: Int, at index: Int) {
        guard !submitted, pending.questions.indices.contains(index),
              option < pending.questions[index].options.count else { return }
        if pending.isBatch {
            answers.select(option: option, at: index)
            if let next = answers.nextUnanswered(after: index) { go(to: next) }
        } else {
            submitSingle(optionIndex: option, text: "")
        }
    }

    /// Show question `index`; its answer field takes the typing if one had it.
    private func go(to index: Int) {
        withAnimation(.snappy) { current = index }
        if typingAnswer != nil { typingAnswer = index }
    }

    private func submitBatch() {
        guard !locked, answers.isComplete(for: pending) else { return }
        let batch = answers.batchAnswers
        submitted = true
        typingAnswer = nil
        Task {
            await onAnswerBatch(batch)
            submitted = false
        }
    }

    /// Answer in the background; the view model closes the gate
    /// optimistically (the panel goes) and restores it with an alert on
    /// failure.
    private func submitSingle(optionIndex: Int, text: String) {
        guard !locked else { return }
        submitted = true
        typingAnswer = nil
        Task {
            await onAnswerSingle(optionIndex, text)
            submitted = false
        }
    }
}
