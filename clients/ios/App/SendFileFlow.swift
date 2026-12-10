import SwiftUI
import UIKit
import UniformTypeIdentifiers
import YccKit

/// "Send file to project…": the system document picker, then a sheet that
/// sends the picked file in resumable chunks into the project's
/// `.ycc/uploads` (docs/design/ios-client.md, "Navigation and interaction").
/// `onSent` receives the finished project-relative path; the session view
/// uses it to mention the file in its composer.
struct SendFileFlow: ViewModifier {
    @Environment(AppModel.self) private var app
    @Binding var isPickerPresented: Bool
    let project: String
    var onSent: ((String) -> Void)? = nil

    @State private var upload: FileUploadModel?
    @State private var openError: String?

    func body(content: Content) -> some View {
        content
            .fileImporter(isPresented: $isPickerPresented, allowedContentTypes: [.item], allowsMultipleSelection: false) { result in
                switch result {
                case .success(let urls): if let url = urls.first { open(url) }
                case .failure(let error): openError = error.localizedDescription
                }
            } onCancellation: {
                Analytics.action("send_file.cancel", attrs: ["stage": "picker"])
            }
            .sheet(item: $upload) { model in
                SendFileSheet(model: model, mentionsInComposer: onSent != nil)
                    .interactiveDismissDisabled(model.isActive)
                    .trackedView("send_file")
            }
            .alert("Can't open the file", isPresented: Binding(
                get: { openError != nil }, set: { if !$0 { openError = nil } }
            )) {
                Button("OK", role: .cancel) { openError = nil }
            } message: {
                Text(openError ?? "")
            }
    }

    /// The sheet comes up at once, while the model opens the file (a cloud
    /// file may download first), so the open shows progress and can be
    /// canceled. The picker cannot open again while the sheet is up.
    private func open(_ url: URL) {
        guard let client = app.client, upload?.isActive != true else { return }
        let model = FileUploadModel(
            source: client, project: project, fileName: url.lastPathComponent,
            open: { try await LocalUploadFile.open(url) })
        // Outcomes reach the caller whether or not the sheet is on screen.
        let onSent = onSent, app = app
        model.onFinish = { path in
            Analytics.action("send_file.submit", via: .auto)
            onSent?(path)
        }
        model.onUnauthorized = { app.handleUnauthorized() }
        upload = model
        model.start()
    }
}

extension View {
    func sendFileFlow(
        isPresented: Binding<Bool>, project: String, onSent: ((String) -> Void)? = nil
    ) -> some View {
        modifier(SendFileFlow(isPickerPresented: isPresented, project: project, onSent: onSent))
    }
}

/// Progress, cancel and the finished path of one file being sent.
private struct SendFileSheet: View {
    @Environment(\.dismiss) private var dismiss
    @Environment(\.scenePhase) private var scenePhase
    let model: FileUploadModel
    let mentionsInComposer: Bool
    @State private var copied = false
    @State private var backgroundTask: UIBackgroundTaskIdentifier = .invalid

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    Label {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(model.fileName).lineLimit(2)
                            if model.phase != .opening {
                                Text(model.size.formatted(.byteCount(style: .file)))
                                    .font(.footnote)
                                    .foregroundStyle(.secondary)
                            }
                        }
                    } icon: {
                        Image(systemName: "doc")
                    }
                } footer: {
                    Text(model.project.isEmpty ? "To the project's .ycc/uploads" : "To \(model.project)'s .ycc/uploads")
                }
                statusSection
            }
            .navigationTitle("Send file")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                if model.isActive {
                    // Not once the daemon may be placing the file.
                    if model.canCancel {
                        ToolbarItem(placement: .cancellationAction) {
                            Button("Cancel", role: .cancel) {
                                Analytics.action("send_file.cancel", attrs: ["stage": "upload"])
                                model.cancel()
                            }
                        }
                    }
                } else {
                    ToolbarItem(placement: .confirmationAction) {
                        Button("Done") { dismiss() }
                    }
                }
            }
        }
        .presentationDetents([.medium, .large])
        // Keep sending for the screen's lifetime, and briefly after the user
        // switches apps; a suspended upload resumes when the app returns.
        .onChange(of: model.isActive, initial: true) { _, active in
            UIApplication.shared.isIdleTimerDisabled = active
            if active { beginBackgroundTime() } else { endBackgroundTime() }
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .active, model.isActive { beginBackgroundTime() }
        }
        .onDisappear {
            UIApplication.shared.isIdleTimerDisabled = false
            endBackgroundTime()
        }
    }

    @ViewBuilder
    private var statusSection: some View {
        switch model.phase {
        case .opening:
            Section {
                HStack(spacing: 10) {
                    ProgressView()
                    Text("Opening the file…")
                }
            }
        case .preparing:
            progressSection("Checking the file…", detail: nil)
        case .uploading:
            progressSection("Sending…", detail: nil)
        case .reconnecting(let message):
            progressSection("Connection lost. Retrying…", detail: message, attention: true)
        case .finishing:
            Section {
                HStack(spacing: 10) {
                    ProgressView()
                    Text("Finishing…")
                }
            }
        case .done(let path):
            Section {
                Label("Sent", systemImage: "checkmark.circle.fill")
                    .foregroundStyle(.green)
                HStack {
                    Text(path)
                        .font(.callout.monospaced())
                        .textSelection(.enabled)
                    Spacer()
                    Button {
                        Analytics.action("send_file.copy_path")
                        UIPasteboard.general.string = path
                        copied = true
                    } label: {
                        Label(copied ? "Copied" : "Copy", systemImage: copied ? "checkmark" : "doc.on.doc")
                    }
                    .buttonStyle(.borderless)
                }
            } footer: {
                Text(mentionsInComposer
                     ? "Added to your message, so the agent learns where the file is."
                     : "Agents can read the file at this path.")
            }
        case .unconfirmed:
            Section {
                Label("The connection dropped as the daemon saved the file.", systemImage: "questionmark.circle")
                    .foregroundStyle(Theme.attention)
            } footer: {
                Text("It is most likely in the project's .ycc/uploads already. Check there before sending it again.")
            }
        case .failed(let message):
            Section {
                Label(message, systemImage: "exclamationmark.triangle")
                    .foregroundStyle(Theme.attention)
                Button("Retry") {
                    Analytics.action("send_file.retry")
                    model.start()
                }
            } footer: {
                Text("Retry continues from the bytes the daemon already has.")
            }
        case .canceled:
            Section {
                Label("Canceled", systemImage: "xmark.circle")
                    .foregroundStyle(.secondary)
            } footer: {
                Text("The daemon discards what it received. If it can't be reached now, the partial file stays until a later upload to this project clears it.")
            }
        }
    }

    private func progressSection(_ title: String, detail: String?, attention: Bool = false) -> some View {
        let bytes = model.phase == .preparing ? model.hashedBytes : model.sentBytes
        return Section {
            VStack(alignment: .leading, spacing: 8) {
                ProgressView(value: model.fraction) {
                    Text(title)
                        .foregroundStyle(attention ? Theme.attention : .primary)
                } currentValueLabel: {
                    Text("\(bytes.formatted(.byteCount(style: .file))) of \(model.size.formatted(.byteCount(style: .file)))")
                        .monospacedDigit()
                }
                if let detail {
                    Text(detail)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
            .padding(.vertical, 4)
        } footer: {
            Text("Keep ycc open until it finishes; if the connection drops, sending continues from where it stopped.")
        }
    }

    private func beginBackgroundTime() {
        guard backgroundTask == .invalid else { return }
        backgroundTask = UIApplication.shared.beginBackgroundTask(withName: "ycc.send_file") {
            endBackgroundTime()
        }
    }

    private func endBackgroundTime() {
        guard backgroundTask != .invalid else { return }
        UIApplication.shared.endBackgroundTask(backgroundTask)
        backgroundTask = .invalid
    }
}
