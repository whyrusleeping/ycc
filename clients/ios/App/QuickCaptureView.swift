import SwiftUI
import YccKit

/// The quick-capture composer is a minimal `CreateTask` form — title, priority,
/// and an optional multiline
/// description — for phone-friendly idea capture. On **Save** it creates the task,
/// refreshes the backlog list, then dismisses.
struct QuickCaptureView: View {
    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss

    let model: BacklogModel
    /// Name the project in the title (⌘⇧N captures from any screen).
    var namesProject = false
    /// Opened from the keyboard: ready to type in the title.
    var focusesTitle = false

    @State private var title = ""
    @State private var body_ = ""
    @State private var priority = 3
    @FocusState private var titleFocused: Bool

    var body: some View {
        NavigationStack {
            Form {
                Section("Title") {
                    TextField("What needs doing?", text: $title, axis: .vertical)
                        .lineLimit(1...3)
                        .focused($titleFocused)
                }
                Section("Priority") {
                    Picker("Priority", selection: $priority) {
                        ForEach(1...5, id: \.self) { value in
                            Text("P\(value)").tag(value)
                        }
                    }
                    .pickerStyle(.segmented)
                    .accessibilityLabel("Task priority")
                }
                Section("Description") {
                    TextField("Details (optional, markdown)", text: $body_, axis: .vertical)
                        .lineLimit(3...12)
                }
                if let createError = model.createError {
                    Section {
                        Label(createError, systemImage: "exclamationmark.triangle")
                            .foregroundStyle(Theme.danger)
                            .font(.callout)
                    }
                }
            }
            .navigationTitle(namesProject ? "Capture in \(model.selectedProject)" : "Capture task")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                }
                ToolbarItem(placement: .confirmationAction) {
                    if model.isCreating {
                        ProgressView()
                    } else {
                        Button("Save") { save() }
                            .disabled(!model.canCreate(title: title))
                    }
                }
            }
        }
        .keyActions(.screen, [
            KeyAction("capture.save", "Save", group: "Capture task", KeyChord(.returnKey, .command)) {
                if model.canCreate(title: title) { save() }
            },
            KeyAction("capture.cancel", "Cancel", group: "Capture task", KeyChord(.escape),
                      fromTextFields: true) { dismiss() },
        ])
        .keyboardShortcutHelp()
        .onAppear {
            model.clearCreateError()
            if focusesTitle { titleFocused = true }
        }
        .onChange(of: model.unauthorized) { _, isUnauthorized in
            if isUnauthorized {
                dismiss()
                app.handleUnauthorized()
            }
        }
    }

    private func save() {
        Task {
            if await model.create(title: title, body: body_, priority: priority) {
                Analytics.submit("quick_capture")
                dismiss()
            }
        }
    }
}
