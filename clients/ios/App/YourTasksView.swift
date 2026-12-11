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
/// most-blocking first, each with a short preview and the open tasks waiting on
/// it. Tapping one (or **Reply**) opens its detail with the inline response box
/// below the ask; **Chat** starts an interactive chat session seeded with the
/// task and its dependents.
struct YourTasksView: View {
    @Environment(AppModel.self) private var app
    @Environment(HomeRouter.self) private var router
    let model: OwnerTasksModel
    @State private var startingKey: String?
    @State private var chatError: String?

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
        .alert(
            "Couldn’t start chat",
            isPresented: Binding(
                get: { chatError != nil },
                set: { if !$0 { chatError = nil } }),
            presenting: chatError
        ) { _ in
            Button("OK", role: .cancel) { chatError = nil }
        } message: { message in
            Text(message)
        }
    }

    private func row(_ task: Ycc_V1_OwnerTask) -> some View {
        let isStarting = startingKey == task.key
        return VStack(alignment: .leading, spacing: 8) {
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
                    if !task.summary.isEmpty {
                        Text(task.summary)
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                            .lineLimit(3)
                            .multilineTextAlignment(.leading)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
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
            HStack(spacing: 10) {
                Button {
                    Analytics.action("your_tasks.reply")
                    router.path.append(.taskDetail(
                        project: task.project, taskID: task.id, title: task.title, focusReply: true))
                } label: {
                    Label("Reply", systemImage: "arrowshape.turn.up.left")
                        .font(.subheadline.weight(.medium))
                        .foregroundStyle(Color.primary)
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.bordered)
                .buttonBorderShape(.roundedRectangle(radius: 10))
                .tint(.primary)
                .disabled(startingKey != nil)

                Button {
                    startChat(task)
                } label: {
                    if isStarting {
                        ProgressView()
                            .controlSize(.small)
                            .frame(maxWidth: .infinity)
                    } else {
                        Label("Chat", systemImage: "bubble.left.and.bubble.right")
                            .font(.subheadline.weight(.medium))
                            .frame(maxWidth: .infinity)
                    }
                }
                .buttonStyle(.bordered)
                .buttonBorderShape(.roundedRectangle(radius: 10))
                .disabled(startingKey != nil)
            }
            .padding(.top, 2)
        }
        .padding(.vertical, 4)
    }

    private func startChat(_ task: Ycc_V1_OwnerTask) {
        guard startingKey == nil, let client = app.client else { return }
        startingKey = task.key
        Analytics.action("your_tasks.chat")
        let prompt = OwnerTasksModel.chatPrompt(
            taskID: task.id, title: task.title, unblocks: task.unblocks.map(\.id))
        let sessionTitle = task.title.isEmpty ? "Owner task \(task.id)" : task.title
        Task {
            defer { startingKey = nil }
            do {
                let sessionID = try await client.startSession(
                    project: task.project, mode: "chat", prompt: prompt)
                router.open(.session(
                    id: sessionID, project: task.project, live: true, title: sessionTitle))
            } catch YccError.unauthorized {
                app.handleUnauthorized()
            } catch let YccError.rpc(message) {
                chatError = message
            } catch let YccError.notFound(message) {
                chatError = message
            } catch let YccError.failedPrecondition(message) {
                chatError = message
            } catch {
                chatError = error.localizedDescription
            }
        }
    }
}

extension Ycc_V1_OwnerTask {
    /// Unique across projects (ids repeat between backlogs).
    var key: String { "\(project)/\(self.id)" }
}
