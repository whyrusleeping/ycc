import SwiftUI
import YccKit
import YccProto

/// Keep the window the user tapped, even if home refreshes behind the sheet.
struct ProjectRecap: Identifiable {
    let project: String
    let summary: ProjectDigestSummary
    let since: String
    let asOf: String
    var id: String { project }

    var headlineWithTime: String {
        guard let start = ProjectDigestSummary.date(since) else { return summary.headline }
        let stamp = start.formatted(date: Calendar.current.isDateInToday(start) ? .omitted : .abbreviated,
                                    time: .shortened)
        return "\(summary.headline) · since \(stamp)"
    }

    var window: String? {
        guard let start = ProjectDigestSummary.date(since) else { return nil }
        let from = start.formatted(date: .abbreviated, time: .shortened)
        guard let end = ProjectDigestSummary.date(asOf) else { return "Since \(from)" }
        let sameDay = Calendar.current.isDate(start, inSameDayAs: end)
        return from + " – " + end.formatted(date: sameDay ? .omitted : .abbreviated, time: .shortened)
    }
}

struct ProjectDigestCard: View {
    let recap: ProjectRecap
    let onScreen: Bool
    let viewRecap: () -> Void
    let dismiss: () -> Void
    let shown: () async -> Void

    var body: some View {
        Button(action: viewRecap) {
            VStack(alignment: .leading, spacing: 5) {
                Text("Since you last looked")
                    .font(.subheadline.weight(.semibold))
                    .padding(.trailing, 44)
                Text(recap.headlineWithTime)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .padding(.trailing, 40)
                if let preview = recap.summary.groups.first?.tasks.first {
                    Text(preview.title)
                        .font(.subheadline)
                        .lineLimit(2)
                }
                HStack(spacing: 4) {
                    Text("View recap")
                    Image(systemName: "chevron.right").imageScale(.small)
                }
                .font(.footnote.weight(.semibold))
                .foregroundStyle(Color.accentColor)
                .padding(.top, 3)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.vertical, 4)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .overlay(alignment: .topTrailing) {
            Button {
                Analytics.action("project.digest_dismiss")
                dismiss()
            } label: {
                Image(systemName: "xmark")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(Color.secondary)
                    .frame(width: 44, height: 44)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Dismiss recap card")
        }
        .task(id: onScreen ? recap.asOf : nil) { if onScreen { await shown() } }
    }
}

struct ProjectRecapSheet: View {
    let recap: ProjectRecap
    let client: YccClient
    let open: (HomeDestination) -> Void
    @Environment(\.dismiss) private var dismiss
    /// Only visible rows request context. Keep even an empty excerpt so scrolling
    /// back through the snapshot doesn't repeatedly read the same task files.
    @State private var notes: [String: String] = [:]

    var body: some View {
        NavigationStack {
            List {
                Section {
                    VStack(alignment: .leading, spacing: 5) {
                        Text(recap.summary.headline).font(.headline)
                        if let window = recap.window {
                            Text(window).font(.footnote).foregroundStyle(.secondary)
                        }
                    }
                } header: { Text(recap.project) }

                ForEach(recap.summary.groups) { group in
                    Section {
                        ForEach(group.tasks, id: \.id) { task in
                            RecapTaskRow(task: task, note: notes[task.id]) {
                                Analytics.action("project.digest_task")
                                open(.taskDetail(project: recap.project, taskID: task.id, title: task.title))
                            }
                            .task(id: task.id) {
                                guard notes[task.id] == nil,
                                      let detail = try? await client.getTask(project: recap.project, id: task.id),
                                      !Task.isCancelled else { return }
                                notes[task.id] = detail.status == task.status ? ProjectDigestSummary.recapNote(detail) ?? "" : ""
                            }
                        }
                    } header: {
                        Text("\(sectionTitle(group.kind)) (\(group.tasks.count))")
                    }
                }
                if let loop = recap.summary.loop {
                    Section("Work loop") {
                        VStack(alignment: .leading, spacing: 6) {
                            Text(loop.state.isEmpty ? "Running" : loop.state.capitalized).font(.headline)
                            if !loop.outcome.isEmpty { Text(loop.outcome).font(.subheadline) }
                            if let counts = ProjectDigestSummary.runTotals(loop) {
                                Text("This run: \(counts)").font(.subheadline).foregroundStyle(.secondary)
                            }
                            Button("View work loop") {
                                Analytics.action("project.digest_loop")
                                open(.workLoop(project: recap.project))
                            }
                            .buttonStyle(.borderless)
                            .font(.subheadline.weight(.semibold))
                            .padding(.vertical, 4)
                        }
                        .padding(.vertical, 2)
                    }
                }
            }
            .navigationTitle("Project recap")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } } }
        }
        .presentationDragIndicator(.visible)
    }

    private func sectionTitle(_ kind: ProjectDigestSummary.GroupKind) -> String {
        switch kind {
        case .owner: "Needs you"
        case .inReview: "Ready for review"
        case .blocked: "Blocked"
        case .completed: "Completed work"
        }
    }
}

private struct RecapTaskRow: View {
    let task: Ycc_V1_ProjectDigestTask
    let note: String?
    let open: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 5) {
            HStack(spacing: 6) {
                Text(task.id).monospacedDigit()
                if task.owner, ["blocked", "in_review"].contains(task.status) {
                    Text(task.status == "blocked" ? "· Blocked" : "· In review")
                }
            }
            .font(.caption)
            .foregroundStyle(.secondary)
            Text(task.title).font(.headline).fixedSize(horizontal: false, vertical: true)
            if let note, !note.isEmpty { Text(note).font(.subheadline).foregroundStyle(.secondary) }
            Button("View task", action: open)
                .buttonStyle(.borderless)
                .font(.subheadline.weight(.semibold))
                .accessibilityLabel("View task \(task.id)")
                .padding(.vertical, 4)
        }
        .padding(.vertical, 2)
    }
}
