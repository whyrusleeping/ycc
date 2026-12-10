import SwiftUI
import YccKit
import YccProto

/// The project home's "Since you last looked" card (`GetProjectDigest`):
/// tasks completed, blocked or sent to review since the user last looked,
/// open tasks waiting on the user, and the work loop's outcome. Rows open the
/// task, the loop screen, the backlog or Your tasks; × dismisses the card.
/// `shown` runs whenever the card appears or its digest (`asOf`) changes.
struct ProjectDigestCard: View {
    let project: String
    let summary: ProjectDigestSummary
    let since: String
    let asOf: String
    let open: (HomeDestination) -> Void
    let dismiss: () -> Void
    let shown: () async -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                VStack(alignment: .leading, spacing: 2) {
                    Text("Since you last looked")
                        .font(.subheadline.weight(.semibold))
                    Text(subtitle)
                        .font(.caption)
                        .foregroundStyle(Color.secondary)
                }
                .accessibilityElement(children: .combine)
                Spacer(minLength: 0)
                Button {
                    Analytics.action("project.digest_dismiss")
                    dismiss()
                } label: {
                    Image(systemName: "xmark")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(Color.secondary)
                        .frame(width: 28, height: 28)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Dismiss")
            }
            ForEach(summary.groups) { group in
                VStack(alignment: .leading, spacing: 4) {
                    Text("\(group.label) (\(group.tasks.count))")
                        .font(.caption.weight(.medium))
                        .foregroundStyle(Color.secondary)
                    ForEach(group.tasks.prefix(ProjectDigestSummary.groupLimit), id: \.id) { task in
                        Button {
                            Analytics.action("project.digest_task")
                            open(.taskDetail(project: project, taskID: task.id, title: task.title))
                        } label: {
                            HStack(spacing: 6) {
                                Text(task.id)
                                    .font(.caption.monospacedDigit())
                                    .foregroundStyle(Color.secondary)
                                Text(task.title)
                                    .font(.subheadline)
                                    .foregroundStyle(Color.primary)
                                    .lineLimit(1)
                                Spacer(minLength: 0)
                            }
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .accessibilityHint("Opens the task")
                    }
                    let more = group.tasks.count - ProjectDigestSummary.groupLimit
                    if more > 0 {
                        Button("+\(more) more") {
                            Analytics.action("project.digest_more")
                            open(group.kind == .owner ? .yourTasks : .backlog(project: project))
                        }
                        .font(.caption)
                        .buttonStyle(.borderless)
                    }
                }
            }
            if let loop = summary.loop {
                Button {
                    Analytics.action("project.digest_loop")
                    open(.workLoop(project: project))
                } label: {
                    HStack(spacing: 6) {
                        Image(systemName: "arrow.triangle.2.circlepath")
                            .font(.caption)
                            .foregroundStyle(Color.secondary)
                        Text(loop)
                            .font(.caption)
                            .foregroundStyle(Color.primary)
                            .lineLimit(2)
                        Spacer(minLength: 0)
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityHint("Opens the work loop")
            }
        }
        .padding(.vertical, 4)
        .task(id: asOf) { await shown() }
    }

    private var subtitle: String {
        guard let date = ProjectDigestSummary.date(since) else { return summary.headline }
        let ago = date.formatted(.relative(presentation: .named))
        return "\(summary.headline) · since \(ago)"
    }
}
