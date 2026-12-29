import SwiftUI
import LandRemoteCore

struct SessionSettings: View {
    @ObservedObject var owner: SceneOwner
    @Binding var showHUD: Bool
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            Form {
                if owner.mode == .desktop, let control = owner.control {
                    SystemActionControls(control: control)
                }
                Section {
                    NavigationLink {
                        NetworkDetails(owner: owner, showHUD: $showHUD)
                    } label: {
                        Label("网络状态", systemImage: "chart.bar.xaxis")
                    }
                    Toggle(isOn: Binding(get: { owner.sound }, set: { owner.setSound($0) })) {
                        Label("声音", systemImage: owner.sound ? "speaker.wave.2.fill" : "speaker.slash")
                    }
                    if owner.audioUnavailable {
                        Text("无法播放声音，请检查音频输出后重新开启。").font(.caption).foregroundStyle(Palette.warning)
                    } else if owner.sound && owner.stats?.audioActive != true {
                        Text("等待被控端发送声音…").font(.caption).foregroundStyle(.secondary)
                    }
                    if let error = owner.mediaError { Text(error).foregroundStyle(Palette.warning) }
                }
                QualityControls(owner: owner)
                if owner.mode == .desktop {
                    SuperScreenControls(owner: owner)
                } else {
                    Section("超级屏") { Text("仅观看时不能切换显示屏。请从「进入桌面」连接。") }
                }
            }
            .navigationTitle("显示与画质")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) { Button("完成") { dismiss() } }
            }
        }
        .tint(Palette.accent)
    }
}

private struct SystemActionControls: View {
    @ObservedObject var control: DesktopControl
    @State private var confirmingLock = false

    var body: some View {
        Section("系统快捷操作") {
            ForEach(SystemAction.allCases, id: \.self) { action in
                Button(role: action == .lock ? .destructive : nil) {
                    control.systemAction(action)
                } label: {
                    HStack {
                        Text(action.label)
                        Spacer()
                        Text(action.rawValue).font(.subheadline.monospaced()).foregroundStyle(.secondary)
                    }
                    .contentShape(Rectangle())
                }
                .disabled(!control.systemActionsReady)
            }
        }
        .onChange(of: control.lockRequest) { confirmingLock = $0 != nil }
        .onDisappear { control.cancelLock() }
        .alert("锁定电脑", isPresented: $confirmingLock, presenting: control.lockRequest) { request in
            Button("取消", role: .cancel) { control.cancelLock() }
            Button("确认锁定", role: .destructive) { control.confirmLock(request) }
        } message: { _ in
            Text("确定锁定被控电脑？锁定后移动端控制将暂停。")
        }
    }
}

private struct QualityControls: View {
    @ObservedObject var owner: SceneOwner
    @State private var slider = 8.0
    @State private var sliding = false
    private let labels = ["自动 推荐", "高清 8M", "超清 14M", "原画 30M"]
    private let values = [0, 8, 14, 30]
    private var traffic: String {
        let mbps = sliding ? slider : (owner.bitrate == 0 ? Double(owner.stats?.rxBitrateBps ?? 0) / 1e6 : Double(owner.bitrate))
        return mbps > 0 ? String(format: "%.1f MB/分钟", mbps * 7.5) : "等待码率数据"
    }

    var body: some View {
        Section("帧率") {
            Picker("帧率", selection: Binding(get: { owner.requestedFPS }, set: { owner.selectFPS($0) })) {
                Text("自动").tag(0)
                Text("30 帧").tag(30)
                Text("60 帧").tag(60)
            }
            .pickerStyle(.segmented)
            if owner.fps == 30 && owner.requestedFPS != 30 {
                Text("温度、电量和网络稳定一分钟后自动尝试提档。当前限制为 30 帧。")
                    .font(.caption).foregroundStyle(.secondary)
            }
        }
        Section("画质与码率") {
            LazyVGrid(columns: [GridItem(.adaptive(minimum: 110))], spacing: 8) {
                ForEach(values.indices, id: \.self) { index in
                    let selected = owner.bitrate == values[index]
                    Button { owner.selectBitrate(values[index]) } label: {
                        Text(labels[index]).font(.subheadline.weight(.medium))
                            .frame(maxWidth: .infinity, minHeight: 44)
                            .background(selected ? Palette.blue : Color.white.opacity(0.08),
                                        in: RoundedRectangle(cornerRadius: 10))
                    }
                    .accessibilityAddTraits(selected ? .isSelected : [])
                    .buttonStyle(.plain)
                }
            }
            VStack(alignment: .leading, spacing: 8) {
                LabeledContent("自定义码率", value: "\(Int(slider)) Mbps")
                Slider(value: $slider, in: 1...300, step: 1) { editing in
                    sliding = editing
                    if !editing { owner.selectBitrate(Int(slider)) }
                }
                .accessibilityLabel("自定义码率")
                .accessibilityValue("\(Int(slider)) Mbps")
                HStack {
                    Text("1 Mbps")
                    Spacer()
                    Text("300 Mbps")
                }
                .font(.caption2).foregroundStyle(.secondary)
                Text("预估消耗：\(traffic)").font(.footnote.monospacedDigit())
                if !sliding && owner.bitrate == 0 {
                    Text("自动画质按实际接收码率估算。").font(.caption).foregroundStyle(.secondary)
                }
            }
            .onAppear { if owner.bitrate > 0 { slider = Double(owner.bitrate) } }
            .onChange(of: owner.bitrate) { value in if value > 0 { slider = Double(value) } }
        }
    }
}

private struct SuperScreenControls: View {
    @ObservedObject var owner: SceneOwner
    @State private var confirming = false
    @State private var remember = false
    private var display: SuperScreenSession { owner.display }

    private func selection<T>(_ key: WritableKeyPath<ScreenChoice, T>) -> Binding<T> {
        Binding(get: { display.choice[keyPath: key] }, set: { value in
            var next = display.choice
            next[keyPath: key] = value
            owner.selectScreen(next)
        })
    }

    var body: some View {
        Section("超级屏") {
            if let state = display.snapshot {
                if display.busy { Label("正在切换，输入已暂停", systemImage: "hourglass") }
                if !state.available {
                    Text("被控端未开放显示控制，请检查版本和桌面解锁状态。可继续使用普通桌面。")
                    Button("重新查询") { owner.queryDisplay() }.disabled(display.busy)
                } else if !state.sudoVDAInstalled {
                    Text("被控端未安装虚拟显示驱动 SudoVDA，当前使用普通桌面。")
                } else {
                    readback(state)
                    selectors(state).disabled(display.busy)
                    if !display.enabled {
                        Button("开启超级屏") {
                            remember = false
                            confirming = true
                        }
                        .disabled(display.busy)
                    }
                }
                if display.enabled {
                    Button("退出超级屏", role: .destructive) { owner.restoreDisplay() }
                        .disabled(display.busy)
                }
            } else {
                Button("查询被控端显示状态") { owner.queryDisplay() }
            }
            if let error = owner.displayError { Text(error).foregroundStyle(Palette.warning) }
        }
        .onChange(of: display.available && !display.busy && !display.enabled) { if !$0 { confirming = false } }
        .sheet(isPresented: $confirming) {
            NavigationStack {
                Form {
                    Section {
                        Text("开启后，Windows 将创建虚拟显示屏，暂时停用物理显示器。退出超级屏或断开连接时会自动恢复物理显示。")
                        Toggle("记住此设备设置", isOn: $remember)
                    } footer: {
                        Text("勾选后，下次进入这台电脑的桌面时会自动尝试开启。选择「退出超级屏」可取消自动开启。")
                    }
                    Button("确认开启") {
                        confirming = false
                        owner.selectScreen(display.choice, confirmation: remember)
                    }
                    .disabled(!display.available || display.busy || display.enabled)
                }
                .navigationTitle("开启超级屏？").navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) { Button("取消") { confirming = false } }
                }
            }
            .presentationDetents([.medium, .large])
        }
    }

    @ViewBuilder private func readback(_ s: DisplayStateSnapshot) -> some View {
        if s.currentWidth > 0 && s.currentHeight > 0 {
            LabeledContent(s.superScreenActive ? "超级屏实际尺寸" : "被控端显示屏",
                           value: "\(s.currentWidth)×\(s.currentHeight) · \(s.currentHz) Hz")
        }
        if s.encodedWidth > 0 && s.encodedHeight > 0 &&
            (s.encodedWidth != s.currentWidth || s.encodedHeight != s.currentHeight) {
            LabeledContent("视频编码尺寸", value: "\(s.encodedWidth)×\(s.encodedHeight)")
        }
        if s.superScreenActive {
            LabeledContent("已选缩放", value: s.userPinnedDPI == 0 ? "推荐" : "\(s.userPinnedDPI)%")
            if s.remembered { Label("已记住此设备设置", systemImage: "checkmark.circle") }
        }
        LabeledContent("当前 DPI", value: s.currentDPI == 0 ? "未知" : "\(s.currentDPI)%")
        LabeledContent("推荐 DPI", value: s.recommendedDPI == 0 ? "未知" : "\(s.recommendedDPI)%")
    }

    @ViewBuilder private func selectors(_ s: DisplayStateSnapshot) -> some View {
        Picker("分辨率", selection: selection(\.resolution)) {
            ForEach(ScreenResolution.allCases, id: \.self) { size in
                Text(size.rawValue).tag(size).disabled(size == .host && display.host == nil)
            }
        }
        Picker("缩放", selection: selection(\.dpi)) {
            Text(s.recommendedDPI > 0 ? "推荐 (\(s.recommendedDPI)%)" : "推荐").tag(0)
            ForEach(ScreenChoice.scales, id: \.self) { value in
                Text("\(value)%").tag(value)
                    .disabled(!s.dpiOptions.isEmpty && !s.dpiOptions.contains(value))
            }
        }
        Picker("方向", selection: selection(\.orientation)) {
            Text("横向").tag(DisplayOrientation.landscape)
            Text("竖向").tag(DisplayOrientation.portrait)
            Text("跟随本机方向").tag(DisplayOrientation.follow)
        }
        Toggle("自适应防遮挡（避开挖孔）", isOn: selection(\.avoidCutout))
    }
}
