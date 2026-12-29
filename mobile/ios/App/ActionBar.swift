import SwiftUI
import UIKit
import LandRemoteCore

struct ControlStatus: View {
    @ObservedObject var control: DesktopControl

    var body: some View {
        let authorized = control.ready || control.systemActionsReady
        HStack(spacing: 6) {
            Image(systemName: authorized ? "cursorarrow" : "lock.fill")
            Text(authorized ? "控制中" : "验证中").fontWeight(.semibold)
            if !control.notice.isEmpty { Text(control.notice) }
            else if control.dragArmed { Text("单指拖动，抬手松开") }
            else if control.ready && !control.positioned {
                Text(control.directTouch ? "轻触左击，按住拖动" : "轻触定位，再点按左击")
            }
        }
        .lineLimit(1).minimumScaleFactor(0.8)
        .foregroundStyle(authorized ? Palette.accent : Palette.muted)
    }
}

struct ActionBar: View {
    @ObservedObject var owner: SceneOwner
    var body: some View {
        HStack(spacing: 6) {
            if let control = owner.control {
                DesktopBar(control: control)
            } else {
                Label(owner.mode == .desktop ? "请求控制" : "只读观察", systemImage: "lock.fill")
                    .font(.subheadline).foregroundStyle(Palette.accent)
                Spacer()
            }
            Button(role: .destructive) { owner.disconnect() } label: {
                Image(systemName: "xmark.circle.fill").font(.title2).frame(width: 44, height: 44)
            }
            .accessibilityLabel("断开连接")
        }
        .buttonStyle(.plain)
        .padding(.horizontal, 8).padding(.vertical, 4)
        .background(Palette.surface, in: RoundedRectangle(cornerRadius: 14))
    }
}

private struct DesktopBar: View {
    @ObservedObject var control: DesktopControl
    @State private var store = ShortcutStore()
    @State private var showShortcuts = false

    private func key(_ name: String, detail: String? = nil,
                     selected: Bool = false, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            VStack(spacing: 1) {
                Text(name).font(.subheadline.weight(.medium))
                if let detail { Text(detail).font(.caption2.monospaced()).foregroundStyle(.secondary) }
            }
            .lineLimit(1)
            .frame(minWidth: 44, minHeight: 44).padding(.horizontal, 4)
            .background(selected ? Palette.blue : Color.white.opacity(0.08),
                        in: RoundedRectangle(cornerRadius: 9))
        }
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    var body: some View {
        if let generation = control.editing {
            HStack(spacing: 6) {
                Button("取消") { control.closeEditor() }.frame(minWidth: 44, minHeight: 44)
                DraftField(control: control, generation: generation)
                    .id(generation).frame(height: 44).privacySensitive()
                Button { control.sendText() } label: {
                    VStack(spacing: 2) {
                        Text("发送文字").font(.subheadline)
                        Text(control.marked ? "组词中" : "\(control.count) / 64").font(.caption2.monospacedDigit())
                    }.frame(minWidth: 68, minHeight: 44)
                }
                .disabled(!control.canSend || !control.ready)
                .foregroundStyle(control.canSend && control.ready ? Palette.accent : Palette.muted)
            }
        } else {
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 6) {
                    Group {
                        key("左键") { control.click(1) }
                        key("右键") { control.click(2) }
                    }.disabled(!control.positioned || control.dragArmed)
                    if !control.directTouch {
                        key("拖动", selected: control.dragArmed) { control.armDrag() }
                            .disabled(!control.positioned)
                    }
                    key("文字") { control.openEditor() }.disabled(!control.canOpen)
                    key("按键编辑") {
                        control.setLocalPanel(.shortcutEditor)
                        showShortcuts = true
                    }
                    Divider().frame(height: 24)
                    ForEach(ShortcutBar.labels, id: \.self) { name in
                        key(name, selected: control.selected.contains(name)) { control.shortcut(name) }
                    }
                    ForEach(Array(store.cards.enumerated()), id: \.offset) { _, card in
                        let caps = card.combo == ShortcutBar.localCaps && control.selected.contains(card.combo)
                        key(card.label, detail: card.combo, selected: caps) {
                            control.shortcut(card.command)
                        }
                    }
                }
                .disabled(!control.ready || control.textBusy)
                .opacity(control.ready && !control.textBusy ? 1 : 0.45)
            }
            .fixedSize(horizontal: false, vertical: true)
            .sheet(isPresented: $showShortcuts, onDismiss: { control.setLocalPanel(nil) }) {
                ShortcutEditor(store: $store)
            }
        }
    }
}

/// UIKit owns composition and selection. Only the explicit button freezes a draft.
private struct DraftField: UIViewRepresentable {
    let control: DesktopControl
    let generation: UInt64

    final class Field: UITextView, UITextViewDelegate {
        var lost: (() -> Void)?
        func textViewDidEndEditing(_ textView: UITextView) {
            textView.text = ""
            lost?()
        }
        func textView(_ textView: UITextView, shouldChangeTextIn range: NSRange,
                      replacementText text: String) -> Bool {
            if text == "\n" && textView.markedTextRange == nil {
                textView.resignFirstResponder()
                return false
            }
            return true
        }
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
        view.accessibilityLabel = "本地草稿"
        view.autocorrectionType = .no
        view.smartQuotesType = .no
        view.smartDashesType = .no
        view.returnKeyType = .done
        view.lost = { [weak control] in
            if control?.editing == generation { control?.closeEditor() }
        }
        view.snapshot = { [weak control] units, marked in
            control?.draft(units, marked: marked, generation: generation)
        }
        control.field = view
        DispatchQueue.main.async { [weak view, weak control] in
            guard let control, control.editing == generation else { return }
            if view?.becomeFirstResponder() != true { control.closeEditor() }
        }
        return view
    }

    func updateUIView(_ uiView: Field, context: Context) {}
    static func dismantleUIView(_ uiView: Field, coordinator: ()) {
        uiView.lost = nil
        uiView.snapshot = nil
        uiView.delegate = nil
        uiView.resignFirstResponder()
        uiView.text = ""
    }
}
