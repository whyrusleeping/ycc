import SwiftUI
import UIKit

/// A UIKit-backed replacement for the composers' SwiftUI `TextField`, existing
/// for exactly one capability SwiftUI does not offer: pasting an IMAGE inside
/// the message box. `UITextField`/SwiftUI `TextField` refuse image pastes — the
/// long-press Paste menu never even appears for a copied screenshot — so the
/// only way to honor "copy picture, long-press, Paste" is a `UITextView`
/// subclass that opts into image pastes and hands them to the picture draft.
///
/// Everything else here is faithfully reimplementing what the SwiftUI field
/// gave for free, styled to match `.roundedBorder`:
/// - placeholder label (UITextView has no built-in placeholder),
/// - growth with content up to `maxLines`, then internal scrolling,
/// - one-shot focus requests and editing-state notifications,
/// - Return inserts a newline; sending is only via the explicit send control,
/// - the autocorrect-suppression pulse (see SessionView.send()),
/// - `.disabled(...)` support via the SwiftUI environment.
///
/// It also reports the caret (for `#123` task mentions) and can place it after
/// a programmatic text change.
struct ComposerTextField: View {
    let placeholder: String
    @Binding var text: String
    /// Consumed once. Observing that editing began must not itself request focus:
    /// an update during scroll dismissal would otherwise reopen the keyboard.
    @Binding var requestFocus: Bool
    var onEditingChanged: (Bool) -> Void = { _ in }
    /// Grow with content up to this many lines, then scroll internally
    /// (mirrors the previous `lineLimit(1...N)`).
    var maxLines: Int = 5
    /// Pulsed true for a runloop turn after sending — makes the keyboard drop a
    /// pending autocorrection instead of committing it into the cleared draft.
    var autocorrectionDisabled: Bool = false
    /// The caret as a UTF-16 offset while the field is focused with an empty
    /// selection, else nil. Setting it alongside `text` places the caret
    /// after that programmatic edit.
    var caret: Binding<Int?>? = nil
    /// Receives pictures pasted into the field (long-press → Paste, or ⌘V).
    let onPasteImages: @MainActor ([UIImage]) -> Void

    var body: some View {
        Representable(
            placeholder: placeholder,
            text: $text,
            requestFocus: $requestFocus,
            onEditingChanged: onEditingChanged,
            caret: caret,
            maxLines: maxLines,
            autocorrectionDisabled: autocorrectionDisabled,
            onPasteImages: onPasteImages
        )
        // Approximate `.textFieldStyle(.roundedBorder)` so the swap is not a
        // visual redesign of the input bar.
        .background(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .fill(Color(.systemBackground)))
        .overlay(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .strokeBorder(Color(.systemGray4), lineWidth: 0.5))
    }
}

/// The text view that accepts image pastes. `UITextView` (unlike `UITextField`)
/// lets `canPerformAction` advertise paste support for non-text content; the
/// override makes the system Paste affordance appear whenever the pasteboard
/// holds an image. Reading the images inside `paste(_:)` is user-initiated, so
/// iOS shows no paste-permission alert.
final class ComposerPasteTextView: UITextView {
    var onPasteImages: (@MainActor ([UIImage]) -> Void)?
    /// Fires when the view lands in a window — the moment a deferred focus
    /// request (binding set true before presentation finished) can succeed.
    var onDidMoveToWindow: (@MainActor () -> Void)?
    let placeholderLabel = UILabel()

    override func canPerformAction(_ action: Selector, withSender sender: Any?) -> Bool {
        if action == #selector(paste(_:)), UIPasteboard.general.hasImages {
            return true
        }
        return super.canPerformAction(action, withSender: sender)
    }

    /// The hardware keyboard's shortcuts that apply while typing here (Tab,
    /// Esc, ⌘↩, …; see HardwareKeyboard.swift), computed as UIKit asks.
    override var keyCommands: [UIKeyCommand]? {
        (super.keyCommands ?? []) + KeyboardHub.shared.currentCommands()
    }

    override func paste(_ sender: Any?) {
        let pasteboard = UIPasteboard.general
        if pasteboard.hasImages, let images = pasteboard.images, !images.isEmpty {
            onPasteImages?(images)
            // Deliberately NOT calling super: a copied web image usually rides
            // with its URL string, and pasting that text alongside the
            // attachment would splat a URL into the draft the user never typed.
            return
        }
        super.paste(sender)
    }

    override func didMoveToWindow() {
        super.didMoveToWindow()
        if window != nil { onDidMoveToWindow?() }
    }
}

private struct Representable: UIViewRepresentable {
    let placeholder: String
    @Binding var text: String
    @Binding var requestFocus: Bool
    let onEditingChanged: (Bool) -> Void
    let caret: Binding<Int?>?
    let maxLines: Int
    let autocorrectionDisabled: Bool
    let onPasteImages: @MainActor ([UIImage]) -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> ComposerPasteTextView {
        let view = ComposerPasteTextView()
        view.delegate = context.coordinator
        view.font = .preferredFont(forTextStyle: .body)
        view.adjustsFontForContentSizeCategory = true
        view.backgroundColor = .clear
        // Scrolling stays enabled permanently: content shorter than the cap
        // simply has nothing to scroll, and toggling `isScrollEnabled` from a
        // SwiftUI sizing pass is a notorious source of layout loops.
        view.isScrollEnabled = true
        view.textContainerInset = UIEdgeInsets(top: 7, left: 4, bottom: 7, right: 4)
        view.textContainer.lineFragmentPadding = 4

        let label = view.placeholderLabel
        label.font = .preferredFont(forTextStyle: .body)
        label.adjustsFontForContentSizeCategory = true
        label.textColor = .placeholderText
        label.numberOfLines = 1
        label.isAccessibilityElement = false
        label.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(label)
        // frameLayoutGuide, not the scroll view's edges: the label must stay
        // pinned to the visible bounds, not the scrollable content.
        NSLayoutConstraint.activate([
            label.leadingAnchor.constraint(
                equalTo: view.frameLayoutGuide.leadingAnchor,
                constant: view.textContainerInset.left + view.textContainer.lineFragmentPadding),
            label.topAnchor.constraint(
                equalTo: view.frameLayoutGuide.topAnchor,
                constant: view.textContainerInset.top),
            label.trailingAnchor.constraint(
                lessThanOrEqualTo: view.frameLayoutGuide.trailingAnchor,
                constant: -(view.textContainerInset.right + view.textContainer.lineFragmentPadding)),
        ])

        view.onDidMoveToWindow = { [weak view, weak coordinator = context.coordinator] in
            if let view { coordinator?.applyFocusRequest(to: view) }
        }
        return view
    }

    func updateUIView(_ view: ComposerPasteTextView, context: Context) {
        let coordinator = context.coordinator
        coordinator.parent = self
        view.onPasteImages = onPasteImages

        // Never stomp active marked text (CJK and other multistage input):
        // replacing the text mid-composition breaks the IME. The binding and
        // the view reconverge on the next non-marked change.
        if view.markedTextRange == nil, view.text != text {
            // Programmatic edits move the selection; the caret binding is not
            // written back from inside this update pass.
            coordinator.applyingUpdate = true
            view.text = text
            if let at = caret?.wrappedValue, at <= (text as NSString).length {
                view.selectedRange = NSRange(location: at, length: 0)
            }
            coordinator.applyingUpdate = false
        }
        view.placeholderLabel.text = placeholder
        view.placeholderLabel.isHidden = !view.text.isEmpty
        view.accessibilityLabel = placeholder
        view.isEditable = context.environment.isEnabled

        let type: UITextAutocorrectionType = autocorrectionDisabled ? .no : .default
        if view.autocorrectionType != type {
            view.autocorrectionType = type
            // The input system only honors the change after a reload; this is
            // what actually discards a pending correction during the pulse.
            if view.isFirstResponder { view.reloadInputViews() }
        }

        coordinator.applyFocusRequest(to: view)
    }

    func sizeThatFits(
        _ proposal: ProposedViewSize,
        uiView: ComposerPasteTextView,
        context: Context
    ) -> CGSize? {
        guard let width = proposal.width, width.isFinite, width > 0 else { return nil }
        let fitted = uiView.sizeThatFits(
            CGSize(width: width, height: .greatestFiniteMagnitude))
        let font = uiView.font ?? .preferredFont(forTextStyle: .body)
        let insets = uiView.textContainerInset
        let maxHeight = (font.lineHeight * CGFloat(maxLines)).rounded(.up)
            + insets.top + insets.bottom
        return CGSize(width: width, height: min(fitted.height, maxHeight))
    }

    @MainActor
    final class Coordinator: NSObject, UITextViewDelegate {
        var parent: Representable
        /// Set while `updateUIView` writes the text, so the selection change
        /// it causes does not write the caret binding mid-update.
        var applyingUpdate = false

        init(_ parent: Representable) { self.parent = parent }

        func applyFocusRequest(to view: UITextView) {
            guard parent.requestFocus else { return }
            // Responder changes call the editing delegates; escape the SwiftUI
            // update pass and only consume the request once the field is ready.
            DispatchQueue.main.async { [weak self, weak view] in
                guard let self, let view, self.parent.requestFocus,
                      view.window != nil, view.isEditable else { return }
                self.parent.requestFocus = false
                if !view.isFirstResponder { view.becomeFirstResponder() }
            }
        }

        private func reportCaret(_ textView: UITextView) {
            guard let caret = parent.caret, !applyingUpdate else { return }
            let range = textView.selectedRange
            let value: Int? = textView.isFirstResponder && range.length == 0 ? range.location : nil
            if caret.wrappedValue != value { caret.wrappedValue = value }
        }

        func textViewDidChangeSelection(_ textView: UITextView) {
            reportCaret(textView)
        }

        func textViewDidChange(_ textView: UITextView) {
            if let view = textView as? ComposerPasteTextView {
                // Direct update so the placeholder cannot lag a keystroke
                // behind the SwiftUI round-trip.
                view.placeholderLabel.isHidden = !textView.text.isEmpty
            }
            if parent.text != textView.text {
                parent.text = textView.text
            }
            reportCaret(textView)
        }

        func textViewDidBeginEditing(_ textView: UITextView) {
            parent.onEditingChanged(true)
            reportCaret(textView)
        }

        func textViewDidEndEditing(_ textView: UITextView) {
            if parent.requestFocus { parent.requestFocus = false }
            parent.onEditingChanged(false)
            if let caret = parent.caret, caret.wrappedValue != nil { caret.wrappedValue = nil }
        }
    }
}
