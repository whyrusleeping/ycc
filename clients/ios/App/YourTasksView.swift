import SwiftUI
import YccKit
import YccProto

/// The home list's "waiting on you" row: the count of open owner tasks
/// across projects, opening ``YourTasksView``. Shown only while there are some.
struct OwnerTasksBanner: View {
    let count: Int
    let action: () -> Void

    var body: some View {
        if let line = OwnerTasksModel.bannerLine(count: count) {
            Button(action: action) {
                HStack(spacing: 10) {
                    Image(systemName: "person.crop.circle.badge.exclamationmark")
                        .foregroundStyle(Theme.attention)
                    Text(line)
                        .font(.subheadline)
                        .foregroundStyle(Color.primary)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    Image(systemName: "chevron.right")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(Color(.tertiaryLabel))
                }
            }
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(line)
            .accessibilityHint("Shows the tasks only you can do")
            .accessibilityAddTraits(.isButton)
        }
    }
}

/// "Your tasks": open owner tasks (assignee: owner) across every project,
/// most-blocking first, each with the open tasks waiting on it. Tapping one
/// opens its detail; **Done…** completes it with an outcome note.
struct YourTasksView: View {
    @Environment(AppModel.self) private var app
    @Environment(HomeRouter.self) private var router
    let model: OwnerTasksModel
    @State private var completing: Completing?

    /// The owner task whose completion sheet is up.
    private struct Completing: Identifiable {
        let task: Ycc_V1_OwnerTask
        var id: String { task.key }
    }

    var body: some View {
        List {
            if let error = model.loadError {
                Label(error, systemImage: "exclamationmark.triangle")
                    .font(.callout)
                    .foregroundStyle(Theme.danger)
            }
            ForEach(model.projectErrors, id: \.self) { error in
                Label(error, systemImage: "exclamationmark.triangle")
                    .font(.footnote)
                    .foregroundStyle(Theme.attention)
            }
            if model.tasks.isEmpty, model.loadError == nil {
                Text("Nothing is waiting on you.")
                    .foregroundStyle(.secondary)
            }
            ForEach(model.tasks, id: \.key) { task in
                Section {
                    row(task)
                }
            }
        }
        .navigationTitle("Your tasks")
        .navigationBarTitleDisplayMode(.inline)
        .refreshable { Analytics.action("refresh", via: .pull); await model.refresh() }
        .task { await model.refresh() }
        .onChange(of: model.unauthorized) { _, isUnauthorized in
            if isUnauthorized { app.handleUnauthorized() }
        }
        .sheet(item: $completing) { item in
            let task = item.task
            CompleteOwnerTaskSheet(project: task.project, taskID: task.id, title: task.title) { note in
                await model.complete(task, note: note)
            }
            .trackedFlow("complete_owner_task")
        }
    }

    private func row(_ task: Ycc_V1_OwnerTask) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            Button {
                Analytics.action("your_tasks.open_task")
                router.path.append(.taskDetail(project: task.project, taskID: task.id, title: task.title))
            } label: {
                VStack(alignment: .leading, spacing: 4) {
                    HStack(spacing: 6) {
                        Text(task.project)
                            .font(.caption2.monospaced())
                            .foregroundStyle(.secondary)
                        Text(task.id)
                            .font(.caption2.monospaced())
                            .foregroundStyle(.secondary)
                        Spacer(minLength: 4)
                        PriorityBadge(priority: task.priority)
                    }
                    Text(task.title.isEmpty ? "(untitled)" : task.title)
                        .font(.headline)
                        .foregroundStyle(Color.primary)
                        .multilineTextAlignment(.leading)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            .buttonStyle(.plain)
            if let line = OwnerTasksModel.unblocksLine(task) {
                VStack(alignment: .leading, spacing: 2) {
                    Text(line)
                        .font(.caption.weight(.medium))
                        .foregroundStyle(Theme.attention)
                    ForEach(task.unblocks, id: \.id) { dependent in
                        Text("\(dependent.id)  \(dependent.title)")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                    }
                }
            } else {
                Text("No open task depends on it.")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            Button {
                Analytics.action("your_tasks.done")
                completing = Completing(task: task)
            } label: {
                Text("Done…")
                    .frame(maxWidth: .infinity)
            }
            .buttonStyle(.borderedProminent)
        }
        .padding(.vertical, 4)
    }
}

extension Ycc_V1_OwnerTask {
    /// Unique across projects (ids repeat between backlogs).
    var key: String { "\(project)/\(self.id)" }
}

/// Collects the user's outcome note for an owner task and submits it.
/// `submit` returns an error message, or nil once the task is done.
struct CompleteOwnerTaskSheet: View {
    @Environment(\.dismiss) private var dismiss
    let project: String
    let taskID: String
    let title: String
    let submit: (String) async -> String?

    @State private var note = ""
    @State private var isSaving = false
    @State private var error: String?
    @FocusState private var focused: Bool

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    Text(title.isEmpty ? "(untitled)" : title)
                        .font(.headline)
                    Text("\(project) · \(taskID)")
                        .font(.caption.monospaced())
                        .foregroundStyle(.secondary)
                }
                Section {
                    TextField("What you did, for the agents waiting on it", text: $note, axis: .vertical)
                        .lineLimit(4...10)
                        .focused($focused)
                } header: {
                    Text("Outcome note")
                } footer: {
                    Text("Name credentials by their environment variable (set with `ycc token set KEY_ENV`), never their values.")
                }
                if let error {
                    Section {
                        Label(error, systemImage: "exclamationmark.triangle.fill")
                            .font(.callout)
                            .foregroundStyle(Theme.danger)
                    }
                }
            }
            .navigationTitle("Mark done")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                        .disabled(isSaving)
                }
                ToolbarItem(placement: .confirmationAction) {
                    if isSaving {
                        ProgressView()
                    } else {
                        Button("Done") { save() }
                            .disabled(note.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    }
                }
            }
            .onAppear { focused = true }
        }
        .interactiveDismissDisabled(isSaving)
    }

    private func save() {
        isSaving = true
        error = nil
        Task {
            let failure = await submit(note)
            isSaving = false
            if let failure {
                error = failure
            } else {
                dismiss()
            }
        }
    }
}
