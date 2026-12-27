import SwiftUI
import UIKit
import LandRemoteCore

struct ActionBar: View {
    @ObservedObject var owner: SceneOwner
    @Environment(\.horizontalSizeClass) private var size

    var body: some View {
        VStack(spacing: 6) {
            if owner.editing && owner.active { DraftBar(owner: owner) }
            HStack(spacing: 8) {
                Label("Read-only", systemImage: "lock.fill")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(Palette.accent)
                    .lineLimit(1)
                Spacer(minLength: 0)
                Button {
                    owner.editing.toggle()
                } label: {
                    Image(systemName: owner.editing ? "keyboard.chevron.compact.down" : "keyboard")
                        .frame(minWidth: 44, minHeight: 44)
                }
                .accessibilityLabel("Toggle local editor")
                .keyboardShortcut("k", modifiers: .command)
                .disabled(!owner.active)
                Button(role: .destructive) {
                    owner.disconnect()
                } label: {
                    Image(systemName: "xmark.circle.fill").frame(minWidth: 44, minHeight: 44)
                }
                .accessibilityLabel("Disconnect")
                .keyboardShortcut("d", modifiers: [.command, .shift])
                .disabled(!owner.busy)
            }
            .buttonStyle(.plain)
            .font(.title3)
            if size == .regular {
                Text("⌘K  Local editor     ⇧⌘D  Disconnect")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 6)
        .frame(maxWidth: 540)
        .background(Color(red: 20/255, green: 22/255, blue: 26/255).opacity(0.9),
                    in: RoundedRectangle(cornerRadius: 14))
        .overlay(RoundedRectangle(cornerRadius: 14).stroke(.white.opacity(0.12)))
    }
}

private struct DraftBar: View {
    @ObservedObject var owner: SceneOwner
    @State private var editor = LocalEditor()

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Local draft only. Closing clears the draft.").font(.caption).foregroundStyle(.secondary)
            DraftField(editor: $editor)
                .frame(height: 60)
                .privacySensitive()
            HStack {
                Button("Done") {
                    editor.done()
                    owner.editing = false
                }
                .frame(minWidth: 44, minHeight: 44)
                Spacer()
                Text(editor.marked ? "Composing" : "\(editor.text.utf16.count) / 64")
                    .font(.caption.monospacedDigit())
                Button("Send") {
                    _ = editor.freezeForSend()
                }
                .frame(minWidth: 44, minHeight: 44)
                .disabled(!editor.canSend || !owner.permitsText)
            }
        }
        .onDisappear { editor.cancel() }
    }
}

/// Leave UIKit in charge of the marked range and selection. Replacing text
/// during updateUIView would commit or discard an in-progress IME edit.
private struct DraftField: UIViewRepresentable {
    @Binding var editor: LocalEditor

    final class Field: UITextView, UITextViewDelegate {
        var snapshot: (([UInt16], Bool) -> Void)?

        func textViewDidChange(_ textView: UITextView) { capture() }
        override func setMarkedText(_ markedText: String?, selectedRange: NSRange) {
            super.setMarkedText(markedText, selectedRange: selectedRange)
            capture()
        }
        override func unmarkText() {
            super.unmarkText()
            capture()
        }
        private func capture() {
            let storage = textStorage.mutableString
            var units = [UInt16](repeating: 0, count: storage.length)
            if !units.isEmpty { storage.getCharacters(&units, range: NSRange(location: 0, length: storage.length)) }
            snapshot?(units, markedTextRange != nil)
        }
        override func canPerformAction(_ action: Selector, withSender sender: Any?) -> Bool {
            if action == #selector(paste(_:)) || action == #selector(copy(_:)) || action == #selector(cut(_:)) {
                return false
            }
            return super.canPerformAction(action, withSender: sender)
        }
    }

    func makeUIView(context: Context) -> Field {
        let view = Field()
        view.font = .preferredFont(forTextStyle: .body)
        view.backgroundColor = .secondarySystemBackground
        view.layer.cornerRadius = 8
        view.delegate = view
        view.accessibilityLabel = "Local draft"
        view.autocorrectionType = .no
        view.smartQuotesType = .no
        view.smartDashesType = .no
        view.snapshot = { units, marked in _ = editor.update(utf16: units, marked: marked) }
        DispatchQueue.main.async { [weak view] in view?.becomeFirstResponder() }
        return view
    }

    func updateUIView(_ uiView: Field, context: Context) {}
    static func dismantleUIView(_ uiView: Field, coordinator: ()) {
        uiView.snapshot = nil
        uiView.delegate = nil
        uiView.resignFirstResponder()
        uiView.text = ""
    }
}
