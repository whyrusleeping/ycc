import SwiftUI
import YccKit
import YccProto

/// A row of the "Needs you" queue for a live session asking a question: where
/// and when, the session's title, then the question itself. A single question
/// with options offers them as buttons that answer it in one tap; a batch, a
/// free-text question or a gate that could not be read opens the session,
/// whose answer panel takes it. Tapping the text opens the session too.
struct NeedsYouQuestionRow: View {
    let session: Ycc_V1_SessionSummary
    let project: String
    let state: NeedsYouModel.QuestionState
    /// The shown gate was read for this version of the row.
    let isCurrent: Bool
    let isAnswering: Bool
    var isUnread = false
    var isCursor = false
    let open: () -> Void
    let answer: (_ optionIndex: Int, _ option: String) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Button(action: open) { summary }
                .buttonStyle(.plain)
                .accessibilityHint("Opens the session")
            controls
                .padding(.leading, 20)
        }
        .padding(EdgeInsets(top: 12, leading: 16, bottom: 12, trailing: 16))
        .frame(maxWidth: .infinity, alignment: .leading)
        .overlay { KeyCursorOutline(isShown: isCursor) }
        .listRowInsets(EdgeInsets())
        .alignmentGuide(.listRowSeparatorLeading) { _ in NeedsYouHeader.textInset }
    }

    private var summary: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            Image(systemName: "bell.badge.fill")
                .font(.subheadline)
                .imageScale(.small)
                .foregroundStyle(Theme.attention)
                .frame(width: 14)
                .accessibilityLabel("needs answer")
            VStack(alignment: .leading, spacing: 4) {
                NeedsYouHeader(project: project, isWatchRun: session.origin == "watch",
                               date: SessionListModel.recencyDate(session))
                Text(SessionListModel.displayTitle(for: session))
                    .font(isUnread ? .subheadline.weight(.semibold) : .subheadline)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                prompt
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .contentShape(Rectangle())
    }

    @ViewBuilder
    private var prompt: some View {
        switch state {
        case .loaded(let question):
            VStack(alignment: .leading, spacing: 2) {
                Text(InlineMarkdownCache.parse(question.prompt))
                    .font(.body)
                    .foregroundStyle(.primary)
                    .lineLimit(8)
                if question.questions.count > 1 {
                    Text("+\(question.questions.count - 1) more question\(question.questions.count == 2 ? "" : "s")")
                        .font(.caption.monospaced())
                        .foregroundStyle(.secondary)
                }
            }
        case .loading:
            Text("Reading the question…")
                .font(.body)
                .foregroundStyle(.tertiary)
        case .unavailable:
            Text("Open the session to see the question.")
                .font(.body)
                .foregroundStyle(.secondary)
        }
    }

    @ViewBuilder
    private var controls: some View {
        if case .loaded(let question) = state, let options = question.oneTapOptions {
            VStack(alignment: .leading, spacing: 6) {
                ForEach(Array(options.enumerated()), id: \.offset) { index, option in
                    Button {
                        answer(index, option)
                    } label: {
                        HStack(alignment: .firstTextBaseline, spacing: 8) {
                            Text("\(index + 1)")
                                .font(.caption.monospaced())
                                .foregroundStyle(.secondary)
                                .accessibilityHidden(true)
                            Text(option)
                                .multilineTextAlignment(.leading)
                                .frame(maxWidth: .infinity, alignment: .leading)
                        }
                        .padding(.vertical, 2)
                    }
                    .buttonStyle(.bordered)
                    .buttonBorderShape(.roundedRectangle(radius: 8))
                    .tint(.primary)
                    .accessibilityLabel(option)
                    .accessibilityHint("Answers the question")
                }
                if isAnswering {
                    HStack(spacing: 6) {
                        ProgressView().controlSize(.small)
                        Text("Answering…")
                    }
                    .font(.caption)
                    .foregroundStyle(.secondary)
                }
            }
            .disabled(!isCurrent || isAnswering)
        } else if state != .loading {
            Button(action: open) {
                Label("Answer in the session", systemImage: "arrow.up.forward.square")
                    .font(.subheadline)
            }
            .buttonStyle(.bordered)
            .buttonBorderShape(.roundedRectangle(radius: 8))
        }
    }
}

/// A row of the "Needs you" queue for a finished conversation to revisit:
/// where and how long ago the agent replied, the title and one line of the
/// reply, with Done beside it to settle it (Undo follows).
struct NeedsYouRevisitRow: View {
    let session: Ycc_V1_SessionSummary
    let project: String
    let isUpdating: Bool
    var isUnread = false
    var isCursor = false
    let open: () -> Void
    let done: () -> Void

    var body: some View {
        HStack(alignment: .center, spacing: 10) {
            Button(action: open) { summary }
                .buttonStyle(.plain)
                .accessibilityHint("Opens the session")
            Button("Done", action: done)
                .font(.subheadline)
                .buttonStyle(.bordered)
                .buttonBorderShape(.roundedRectangle(radius: 8))
            .disabled(isUpdating || session.turnEndedAt.isEmpty)
            .accessibilityHint("Takes this session off To revisit")
        }
        .padding(EdgeInsets(top: 12, leading: 16, bottom: 12, trailing: 16))
        .overlay { KeyCursorOutline(isShown: isCursor) }
        .listRowInsets(EdgeInsets())
        .alignmentGuide(.listRowSeparatorLeading) { _ in NeedsYouHeader.textInset }
    }

    private var summary: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            Image(systemName: "arrowshape.turn.up.left.fill")
                .font(.subheadline)
                .imageScale(.small)
                .foregroundStyle(Color.accentColor)
                .frame(width: 14)
                .accessibilityLabel("to revisit")
            VStack(alignment: .leading, spacing: 4) {
                NeedsYouHeader(project: project, isWatchRun: session.origin == "watch",
                               date: SessionListModel.parseTimestamp(session.turnEndedAt)
                                   ?? SessionListModel.recencyDate(session),
                               agePrefix: "replied ")
                Text(SessionListModel.displayTitle(for: session))
                    .font(isUnread ? .body.weight(.semibold) : .body)
                    .foregroundStyle(.primary)
                    .lineLimit(2)
                if !session.replyPreview.isEmpty {
                    Text(session.replyPreview)
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                        .lineLimit(2)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .contentShape(Rectangle())
    }
}

/// The queue row's first line: the project (and a watch run's mark), then
/// how long ago.
private struct NeedsYouHeader: View {
    /// Where a queue row's text column starts: the row margin, the gutter
    /// icon and the gap after it. Separators start there.
    static let textInset: CGFloat = 16 + 14 + 6

    let project: String
    var isWatchRun = false
    let date: Date?
    var agePrefix = ""

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            Text(project)
                .foregroundStyle(.primary.opacity(0.8))
                .lineLimit(1)
                .accessibilityLabel("project \(project)")
            if isWatchRun {
                Text("watch run").lineLimit(1)
            }
            Spacer(minLength: 4)
            if let date {
                Text(agePrefix + SessionListModel.compactAge(of: date))
                    .monospacedDigit()
                    .lineLimit(1)
                    .fixedSize()
                    .accessibilityLabel(agePrefix + date.formatted(.relative(presentation: .named, unitsStyle: .wide)))
            }
        }
        .font(.caption.monospaced())
        .foregroundStyle(.secondary)
    }
}

/// Keep the queue action next to the reply it settles (not in the toolbar,
/// which is also on screen when reading or searching older history).
struct SessionRevisitFooter: View {
    let transcript: SessionViewModel
    let list: SessionListModel
    let needsYou: NeedsYouModel
    @State private var error: String?

    var body: some View {
        if let row = list.revisitSession(sessionID: transcript.sessionID),
           !row.turnEndedAt.isEmpty, transcript.showsRevisitTurn(row.turnEndSeq) {
            HStack {
                Text("On your To revisit list")
                    .foregroundStyle(.secondary)
                Spacer()
                Button("Done") {
                    Task {
                        error = nil
                        let receipt = await needsYou.markDone(row, list: list) {
                            Analytics.action("needs_you.done", attrs: ["from": "session"])
                        }
                        if receipt == nil { error = needsYou.errorMessage }
                    }
                }
                .buttonStyle(.bordered)
                .disabled(needsYou.doneUpdatingIDs.contains(row.sessionID))
                .accessibilityHint("Takes this session off To revisit")
            }
            .font(.subheadline)
        }
        if let receipt = needsYou.doneReceipt, receipt.sessionID == transcript.sessionID {
            NeedsYouUndoBar(title: receipt.title) {
                Task {
                    error = nil
                    let restored = await needsYou.undoDone(receipt, list: list) {
                        Analytics.action("needs_you.undo_done", attrs: ["from": "session"])
                    }
                    if !restored { error = needsYou.errorMessage }
                }
            }
        }
        if let error {
            Text(error).font(.footnote).foregroundStyle(.red)
        }
    }
}

/// The bar a Done leaves at the bottom of the queue or transcript for a few seconds.
struct NeedsYouUndoBar: View {
    let title: String
    let undo: () -> Void

    var body: some View {
        HStack(spacing: 12) {
            Text("Done: \(title)")
                .font(.subheadline)
                .lineLimit(1)
            Spacer(minLength: 8)
            Button("Undo", action: undo)
                .font(.subheadline.weight(.semibold))
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 12)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
        .padding(.horizontal, 12)
        .padding(.bottom, 8)
    }
}
