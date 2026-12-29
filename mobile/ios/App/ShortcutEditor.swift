import SwiftUI
import LandRemoteCore

/// DesktopControl pauses the canvas before this local sheet takes focus.
struct ShortcutEditor: View {
    @Binding var store: ShortcutStore
    @Environment(\.dismiss) private var dismiss
    @State private var restoring = false

    var body: some View {
        NavigationStack {
            List {
                Section {
                    NavigationLink {
                        ShortcutForm(store: $store)
                    } label: {
                        Label("添加快捷键", systemImage: "plus.circle.fill")
                            .foregroundStyle(Palette.accent)
                    }
                } footer: {
                    Text("编辑时已暂停远端输入。快捷键保存在本机。")
                }
                Section("快捷键") {
                    ForEach(Array(store.cards.enumerated()), id: \.offset) { index, card in
                        NavigationLink {
                            ShortcutForm(store: $store, index: index, card: card)
                        } label: {
                            LabeledContent(card.label) {
                                Text(card.combo).font(.subheadline.monospaced())
                            }
                        }
                    }
                }
                Section {
                    Button("恢复默认", role: .destructive) { restoring = true }
                        .confirmationDialog("恢复默认快捷键？", isPresented: $restoring, titleVisibility: .visible) {
                            Button("恢复默认", role: .destructive) { store.restoreDefaults() }
                            Button("取消", role: .cancel) {}
                        } message: {
                            Text("将清除本机自定义的快捷键。")
                        }
                }
            }
            .navigationTitle("按键编辑")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("完成") { dismiss() }
                }
            }
        }
        .tint(Palette.accent)
    }
}

private struct ShortcutForm: View {
    @Binding var store: ShortcutStore
    let index: Int?
    @Environment(\.dismiss) private var dismiss
    @Environment(\.horizontalSizeClass) private var size
    @FocusState private var enteringLabel: Bool
    @State private var label: String
    @State private var keys: [String]
    @State private var deleting = false

    init(store: Binding<ShortcutStore>, index: Int? = nil, card: ShortcutCard? = nil) {
        _store = store
        self.index = index
        _label = State(initialValue: card?.label ?? "")
        _keys = State(initialValue: card?.keys ?? [])
    }

    private var localCaps: Bool { keys == [ShortcutBar.localCaps] }

    var body: some View {
        let chordError = ShortcutBar.chordError(keys)
        let validLabel = ShortcutStore.validLabel(label)
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                if localCaps {
                    Text("大小写锁定").font(.headline)
                    Text("仅在本机为单个字母切换 Shift，不更改远端锁定状态。")
                } else {
                    HStack {
                        TextField("名称（最多 5 个字）", text: $label)
                            .textFieldStyle(.roundedBorder).autocorrectionDisabled()
                            .focused($enteringLabel).submitLabel(.done)
                            .onSubmit { enteringLabel = false }
                        Text("\(label.unicodeScalars.count) / 5").font(.caption.monospacedDigit())
                            .foregroundStyle(label.isEmpty || validLabel ? Palette.muted : Palette.warning)
                    }
                    HStack {
                        Text(keys.isEmpty ? "点选下方按键" : keys.joined(separator: "+"))
                            .font(.headline.monospaced())
                        Spacer()
                        Button("清空") { keys.removeAll() }.disabled(keys.isEmpty)
                    }
                    Text(chordError ?? "最多 4 个按键，再点一次取消选择。")
                        .font(.footnote)
                        .foregroundStyle(keys.isEmpty || chordError == nil ? Palette.muted : Palette.warning)
                    keyboard
                }
                if let index {
                    Button("删除快捷键", role: .destructive) { deleting = true }
                        .frame(maxWidth: .infinity, minHeight: 44)
                        .confirmationDialog("删除这个快捷键？", isPresented: $deleting, titleVisibility: .visible) {
                            Button("删除", role: .destructive) {
                                store.delete(at: index)
                                dismiss()
                            }
                            Button("取消", role: .cancel) {}
                        }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding()
        }
        .scrollDismissesKeyboard(.interactively)
        .navigationTitle(index == nil ? "添加快捷键" : "按键编辑")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            if !localCaps {
                ToolbarItem(placement: .confirmationAction) {
                    Button("保存") {
                        if store.save(index: index, keys: keys, label: label) { dismiss() }
                    }
                    .disabled(!validLabel || chordError != nil)
                }
            }
        }
    }

    private var keyboard: some View {
        VStack(spacing: 6) {
            ForEach(ShortcutBar.keyboardRows(compact: size != .regular), id: \.self) { row in
                HStack(spacing: 4) {
                    ForEach(row, id: \.self) { key in
                        let selected = keys.contains(key)
                        Button {
                            enteringLabel = false
                            if selected { keys.removeAll { $0 == key } }
                            else if keys.count < 4 { keys = ShortcutBar.ordered(keys + [key]) }
                        } label: {
                            Text(key).font(.subheadline.weight(.medium))
                                .lineLimit(1).minimumScaleFactor(0.55)
                                .frame(minWidth: 0, maxWidth: .infinity, minHeight: 44)
                                .background(selected ? Palette.blue : Color.white.opacity(0.10),
                                            in: RoundedRectangle(cornerRadius: 7))
                        }
                        .buttonStyle(.plain)
                        .accessibilityAddTraits(selected ? .isSelected : [])
                        .disabled(keys.count == 4 && !selected)
                    }
                }
            }
        }
    }
}
