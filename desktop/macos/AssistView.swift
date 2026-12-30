import AppKit
import Combine
import SwiftUI

struct AssistView: View {
    @ObservedObject var model: Controller
    @Binding var form: AssistForm
    @Binding var signal: AssistSignal
    @FocusState private var editingCode: Bool

    private var canConnect: Bool {
        model.session == nil && !model.managingDevices && form.invite != nil
            && signal.problem(builtin: model.builtinAssist) == nil
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            VStack(alignment: .leading, spacing: 4) {
                Text("远程协助").font(Theme.heading).accessibilityAddTraits(.isHeader)
                Text("这台 Mac 仅作为主控端。使用伙伴的临时验证码连接，无需配对。")
                    .font(Theme.compact).foregroundColor(Theme.secondary)
            }
            InsetGroup("远控伙伴设备") {
                partnerFields
                if form.autofilled {
                    Label("已自动识别剪贴板信息并填入", systemImage: "checkmark")
                        .font(Theme.caption).foregroundColor(Theme.accentText).padding(.bottom, 12)
                        .accessibilityIdentifier("assistClipboardHint")
                }
                Hairline()
                AssistSignalFields(signal: $signal, builtin: model.builtinAssist, host: model.builtinSignalHost)
                Hairline()
                actions.padding(.vertical, 12)
            }
            if !model.recent.ids.isEmpty { recent }
        }
        .onAppear { checkClipboard() }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            checkClipboard()
        }
    }

    private var partnerFields: some View {
        HStack(spacing: 12) {
            VStack(alignment: .leading, spacing: 6) {
                Text("伙伴的设备 ID")
                TextField("976 035 642", text: $form.deviceID)
                    .accessibilityLabel("伙伴的设备 ID")
                    .onSubmit { editingCode = true }
            }
            VStack(alignment: .leading, spacing: 6) {
                Text("设备验证码")
                SecureField("输入 8 位验证码", text: $form.code)
                    .accessibilityLabel("设备验证码").focused($editingCode)
                    .onSubmit { connect(.control) }
            }
        }
        .textFieldStyle(.roundedBorder).controlSize(.large)
        .font(.system(size: 14, design: .monospaced))
        .padding(.vertical, 14)
        .disabled(model.session != nil)
    }

    @ViewBuilder private var actions: some View {
        if let current = model.session {
            HStack(spacing: 8) {
                if current.assisting {
                    Text(AssistInviteParser.formatID(current.deviceID) + " · " + current.status)
                        .font(Theme.mono).foregroundColor(Theme.secondary)
                } else {
                    Text("请先关闭当前远程窗口。").font(Theme.compact)
                }
                Spacer(minLength: 0)
                Button("查看窗口") { model.reveal() }
                if current.assisting {
                    Button(current.ended ? "关闭窗口" : "断开连接") { model.closeAssist() }
                }
            }.buttonStyle(ActionStyle())
        } else {
            HStack(spacing: 8) {
                Button("发起远程协助") { connect(.control) }.buttonStyle(ActionStyle(primary: true))
                Button("只读协助") { connect(.watch) }.buttonStyle(ActionStyle())
            }.disabled(!canConnect)
        }
    }

    private var recent: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("最近连接").font(Theme.body.weight(.semibold))
                Spacer()
                Button("清除记录") { model.recent.clear() }.buttonStyle(.plain)
                    .font(Theme.compact).foregroundColor(Theme.accentText)
            }
            LazyVGrid(columns: [GridItem(.adaptive(minimum: 136, maximum: 164), spacing: 8)],
                      alignment: .leading, spacing: 8) {
                ForEach(model.recent.ids, id: \.self) { id in
                    HStack(spacing: 0) {
                        Button {
                            form.selectRecent(id)
                            editingCode = true
                        } label: {
                            Text(AssistInviteParser.formatID(id)).font(Theme.mono)
                                .frame(maxWidth: .infinity, minHeight: 28)
                                .contentShape(Rectangle())
                        }.disabled(model.session != nil)
                        Button {
                            model.recent.remove(id)
                        } label: {
                            Image(systemName: "xmark").font(Theme.caption).foregroundColor(Theme.secondary)
                                .frame(width: 28, height: 28).contentShape(Rectangle())
                        }.accessibilityLabel("移除 " + AssistInviteParser.formatID(id))
                    }
                    .buttonStyle(.plain)
                    .background(Theme.group, in: RoundedRectangle(cornerRadius: Theme.smallRadius))
                }
            }
        }
    }

    private func checkClipboard() {
        guard model.session == nil else { return }
        let board = NSPasteboard.general
        form.applyClipboard(board.string(forType: .string), changeCount: board.changeCount)
    }

    private func connect(_ mode: SessionMode) {
        guard canConnect, let invite = form.invite, model.assist(invite, mode: mode, signal: signal) else { return }
        form.clearCode()
    }
}
