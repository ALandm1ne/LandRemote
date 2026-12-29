import SwiftUI
import LandRemoteCore

enum Palette {
    static let canvas = Color(red: 18/255, green: 19/255, blue: 21/255)
    static let surface = Color(red: 26/255, green: 27/255, blue: 30/255)
    static let blue = Color(red: 52/255, green: 101/255, blue: 232/255)
    static let accent = Color(red: 138/255, green: 176/255, blue: 1)
    static let text = Color(red: 245/255, green: 245/255, blue: 247/255)
    static let muted = Color(red: 154/255, green: 159/255, blue: 168/255)
    static let warning = Color(red: 1, green: 123/255, blue: 132/255)
}

@main struct LandRemoteApp: App {
    var body: some Scene {
        WindowGroup {
            Workbench()
                .preferredColorScheme(.dark)
                .tint(Palette.blue)
                .environment(\.locale, Locale(identifier: "zh-Hans"))
        }
    }
}

private enum DevicePanel: Identifiable, Equatable {
    case pair, signal, rename(PeerRecord)

    var id: String {
        switch self {
        case .pair: return "配对电脑"
        case .signal: return "信令设置"
        case .rename: return "重命名电脑"
        }
    }
}

@MainActor private final class Devices: ObservableObject {
    @Published var panel: DevicePanel?
    @Published private(set) var directory: PeerList?
    @Published private(set) var summary: SignalSummary?
    @Published private(set) var failure: SessionFailure?
    @Published private(set) var notice: String?
    @Published private(set) var request: ManagementRequest?
    private var pairing = false
    private var cancelled = false
    private var refreshAfterClose = false
    private var suspended = true

    func open(_ panel: DevicePanel) {
        failure = nil
        notice = nil
        self.panel = panel
        if panel == .signal { run(.getSignalConfig) }
    }

    func resume() {
        suspended = false
        if request == nil { run(.listPeers) } else { refreshAfterClose = true }
    }

    func run(_ command: ControllerCommand, network: NetworkConfig? = nil) {
        guard !suspended, request == nil else { return }
        let current = ManagementRequest()
        request = current
        cancelled = false
        failure = nil
        // Capture only the public result message, never the submitted secrets.
        let message: String
        switch command {
        case .pair:
            pairing = true
            message = "配对成功，请核对安全码。"
        case .confirmPair: message = "已确认安全码。"
        case .revokePeer: message = "已撤销配对。"
        case .upsertPeer: message = "已保存名称。"
        case .configureSignal, .importSignalConfig: message = "信令配置已更新。"
        default: message = ""
        }
        current.start(command, network: network) { [weak self] result in
            guard let self, self.request === current else { return }
            self.request = nil
            self.pairing = false
            if case .failure(.retirement) = result {
                self.failure = .retirement
                return
            }
            guard !self.suspended else { return }
            if self.cancelled || self.refreshAfterClose {
                self.refreshAfterClose = false
                self.run(.listPeers)
                return
            }
            switch result {
            case .success(.peers(let list)): self.directory = list
            case .success(.signal(let summary)): self.summary = summary
            case .success(.success), .success(.paired):
                self.notice = message
                if self.panel == .signal {
                    self.summary = nil
                    self.run(.getSignalConfig)
                } else {
                    self.panel = nil
                    self.run(.listPeers)
                }
            case .success: self.failure = .rejected
            case .failure(let error):
                self.notice = nil
                self.failure = error
                if error == .locked || error == .noSecrets || error == .storage {
                    self.directory = nil
                    self.panel = nil
                    self.summary = nil
                }
            }
        }
    }

    func pathChanged() {
        guard pairing else { return }
        cancelPanel(revokeNetwork: true)
        notice = SessionFailure.pairNetworkDenied.rawValue
    }

    func cancelPanel(revokeNetwork: Bool = false) {
        cancelled = true
        request?.cancel(revokeNetwork: revokeNetwork)
        panel = nil
        notice = nil
        summary = nil
    }

    func suspend() {
        suspended = true
        refreshAfterClose = false
        cancelPanel(revokeNetwork: pairing)
        directory = nil
        failure = nil
    }
}

private struct Workbench: View {
    @Environment(\.scenePhase) private var phase
    @Environment(\.horizontalSizeClass) private var size
    @StateObject private var owner = SceneOwner()
    @StateObject private var devices = Devices()
    @State private var collapsed = false
    @State private var settings = false

    var body: some View {
        VStack(spacing: 0) {
            if !owner.busy || !collapsed { header }
            ZStack {
                if !owner.busy { navigation }
                // This representable never moves between navigation containers.
                RemoteSurface(owner: owner)
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                    .allowsHitTesting(owner.busy)
                    .accessibilityHidden(!owner.busy)
            }
            .clipped()
            .overlay(alignment: .topLeading) {
                if owner.busy && owner.showHUD {
                    NetworkHUD(owner: owner).padding(8).allowsHitTesting(false)
                }
            }
            .overlay(alignment: .topTrailing) {
                if owner.busy && collapsed {
                    Button { collapsed = false } label: {
                        Image(systemName: "ellipsis").frame(width: 44, height: 44)
                            .background(.ultraThinMaterial, in: Circle())
                    }
                    .foregroundStyle(.white).accessibilityLabel("展开控制栏").padding(8)
                }
            }
            if owner.busy && !collapsed {
                ActionBar(owner: owner).padding(.horizontal, 8).padding(.vertical, 4)
            }
        }
        .background(Palette.canvas)
        .onAppear {
            // Cancel immediately on the main actor, even if SwiftUI coalesces
            // multiple path updates or suspends before the next body pass.
            owner.pathInvalidated = { [weak devices] in devices?.pathChanged() }
            owner.suspended = { [weak devices] in devices?.suspend() }
            owner.change(phase)
        }
        .onChange(of: phase) { owner.change($0) }
        .onChange(of: owner.busy) { busy in
            if !busy { settings = false; collapsed = false }
        }
        .onChange(of: owner.active) { active in
            if active && !owner.retiring && !owner.busy { devices.resume() }
        }
        .onChange(of: owner.retiring) { retiring in
            if !retiring && owner.active { devices.resume() }
        }
        .onDisappear { owner.change(.inactive) }
        .sheet(item: $devices.panel) { panel in
            DeviceSheet(panel: panel, devices: devices, owner: owner)
        }
        .sheet(isPresented: $settings, onDismiss: { owner.control?.setLocalPanelOpen(false) }) {
            SessionSettings(owner: owner, showHUD: Binding(get: { owner.showHUD }, set: { owner.setHUD($0) }))
                .presentationDetents([.medium, .large])
                .presentationDragIndicator(.visible)
        }
    }

    private var header: some View {
        HStack(spacing: 6) {
            if owner.busy && !["只读观察", "普通桌面"].contains(owner.status) { ProgressView().controlSize(.small) }
            if owner.display.busy {
                Text("正在切换显示屏…").foregroundStyle(Palette.accent)
            } else if let control = owner.control {
                ControlStatus(control: control)
            } else {
                Text(owner.status).foregroundStyle(Palette.text).lineLimit(1)
            }
            Spacer(minLength: 0)
            if owner.busy {
                if let control = owner.control { TouchModeButton(control: control) }
                Button {
                    guard owner.control?.textBusy != true else { return }
                    owner.control?.setLocalPanelOpen(true)
                    settings = true
                } label: { Image(systemName: "slider.horizontal.3").frame(width: 44, height: 44) }
                .accessibilityLabel("显示与画质、声音和网络状态")
                .disabled(owner.control?.textBusy == true || owner.presentation == nil)
                Button { if owner.control?.textBusy != true { collapsed = true } } label: {
                    Image(systemName: "arrow.up.left.and.arrow.down.right").frame(width: 44, height: 44)
                }
                .accessibilityLabel("收起控制栏")
                .disabled(owner.control?.textBusy == true)
            } else {
                Label(owner.path.label, systemImage: owner.path.permitsLAN ? "network" : "network.slash")
                    .foregroundStyle(owner.path.permitsLAN ? Palette.accent : Palette.muted)
            }
        }
        .font(.subheadline).padding(.horizontal, 12).padding(.vertical, owner.busy ? 0 : 10)
        .tint(Palette.accent)
    }

    @ViewBuilder private var navigation: some View {
        if size == .regular {
            NavigationSplitView {
                connection.navigationTitle("LandRemote")
            } detail: {
                VStack(spacing: 12) {
                    Image(systemName: "desktopcomputer").font(.system(size: 48)).foregroundStyle(Palette.accent)
                    Text("在侧栏选择电脑，进入桌面或仅观看。")
                    Text("每次连接都需单独请求控制，仅限普通桌面。").font(.footnote)
                }
                .foregroundStyle(Palette.muted)
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .background(Palette.canvas)
            }
            .navigationSplitViewStyle(.balanced)
        } else {
            NavigationStack { connection.navigationTitle("LandRemote").navigationBarTitleDisplayMode(.inline) }
        }
    }

    private var connection: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                HStack {
                    Text("我的电脑").font(.headline)
                    Spacer()
                    if devices.request != nil { ProgressView().controlSize(.small) }
                    Button { devices.run(.listPeers) } label: {
                        Image(systemName: "arrow.clockwise").frame(width: 44, height: 44)
                    }
                    .accessibilityLabel("刷新设备列表")
                }
                if owner.path.vpnDetected {
                    Text("已检测到 VPN 或本地代理，优先直连物理局域网")
                        .font(.caption).foregroundStyle(Palette.muted)
                }
                if let failure = devices.failure {
                    Text(failure.rawValue).foregroundStyle(Palette.warning)
                } else if let notice = devices.notice {
                    Text(notice).foregroundStyle(Palette.accent)
                }
                if let list = devices.directory {
                    Text("本机 · \(list.deviceID.prefix(12))").font(.caption.monospaced()).foregroundStyle(Palette.muted)
                    HStack {
                        Button("配对电脑") { devices.open(.pair) }
                            .buttonStyle(.borderedProminent).tint(Palette.blue)
                            .disabled(!owner.path.permitsLAN)
                        Button("信令设置") { devices.open(.signal) }.buttonStyle(.bordered)
                    }
                    .controlSize(.large)
                    if list.peers.isEmpty { Text("暂无已配对的电脑").foregroundStyle(Palette.muted) }
                    ForEach(list.peers, id: \.deviceID) { peer in
                        Divider()
                        peerRow(peer, code: list.pendingSAS[peer.deviceID])
                    }
                }
                Divider()
                Text(condition).font(.footnote).foregroundStyle(Palette.muted)
            }
            .foregroundStyle(Palette.text).tint(Palette.accent)
            .disabled(!owner.active || owner.busy || owner.retiring || devices.request != nil)
            .padding(16)
            .background(Palette.surface, in: RoundedRectangle(cornerRadius: 16))
            .padding(12)
        }
        .background(Palette.canvas)
    }

    private func peerRow(_ peer: PeerRecord, code: String?) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                VStack(alignment: .leading, spacing: 4) {
                    Text(peer.label.flatMap { $0.isEmpty ? nil : $0 } ?? "Windows 电脑")
                        .font(.subheadline.weight(.semibold)).lineLimit(1)
                    Text("主机 · \(peer.deviceID.prefix(12))").font(.caption.monospaced()).foregroundStyle(Palette.muted)
                }
                Spacer()
                if !peer.revoked {
                    Button { devices.open(.rename(peer)) } label: {
                        Image(systemName: "pencil").frame(width: 44, height: 44)
                    }
                    .accessibilityLabel("重命名电脑").disabled(code != nil)
                }
            }
            if peer.revoked {
                Text("配对已撤销").foregroundStyle(Palette.warning)
            } else if let code {
                VStack(alignment: .leading, spacing: 10) {
                    Text("与电脑上的六位安全码逐位核对。如有不同，请撤销配对。").font(.footnote)
                    Text(code).font(.largeTitle.monospaced().weight(.semibold))
                        .foregroundStyle(Palette.accent).privacySensitive()
                        .accessibilityLabel(code.map { String($0) }.joined(separator: " "))
                    Button("确认安全码一致") { devices.run(.confirmPair(peer.deviceID)) }
                        .buttonStyle(.borderedProminent).controlSize(.large).tint(Palette.blue)
                    revoke(peer)
                }
                .padding(12).frame(maxWidth: .infinity, alignment: .leading)
                .background(Palette.canvas, in: RoundedRectangle(cornerRadius: 12))
            } else {
                HStack(spacing: 8) {
                    Button("进入桌面") {
                        owner.peer = peer.deviceID
                        owner.connect(mode: .desktop)
                    }
                    .accessibilityHint("触控与键鼠控制，仅限普通桌面")
                    .buttonStyle(.borderedProminent).tint(Palette.blue)
                    Button("仅观看") {
                        owner.peer = peer.deviceID
                        owner.connect()
                    }
                    .buttonStyle(.bordered)
                }
                .controlSize(.large)
                .disabled(!owner.path.permitsLAN || owner.fps == 0)
                revoke(peer)
            }
        }
    }

    private func revoke(_ peer: PeerRecord) -> some View {
        Button(role: .destructive) {
            devices.run(.revokePeer(peer.deviceID))
        } label: {
            Text("撤销配对").foregroundStyle(Palette.warning).frame(minHeight: 44)
        }
    }

    private var condition: String {
        if owner.fps == 0 { return "设备过热，已暂停。" }
        if !owner.path.permitsLAN { return "请连接非计费的无线或有线局域网。离线时仍可管理配对和信令配置。" }
        if owner.fps < 60 { return "当前上限为每秒 30 帧，网络、温度和电源状态稳定一分钟后可提档。" }
        return "最高每秒 \(owner.fps) 帧 · H.264 · 局域网"
    }
}

private struct TouchModeButton: View {
    @ObservedObject var control: DesktopControl

    var body: some View {
        Button { control.toggleMode() } label: {
            Label(control.directTouch ? "直接触控" : "鼠标指针",
                  systemImage: control.directTouch ? "hand.tap" : "cursorarrow.motionlines")
                .font(.caption.weight(.medium)).lineLimit(1).fixedSize().frame(minHeight: 44)
        }
        .accessibilityHint("切换输入模式，为此设备保存")
        .disabled(control.textBusy)
    }
}

private struct DeviceSheet: View {
    let panel: DevicePanel
    @ObservedObject var devices: Devices
    @ObservedObject var owner: SceneOwner
    @State private var credential = ""
    @State private var hostHint = ""
    @State private var url = ""
    @State private var certPin = ""
    @State private var name = ""
    @State private var bundle = ""
    @State private var importToken = ""
    @State private var clearToken = false

    private func clearFields() {
        credential = ""
        hostHint = ""
        url = ""
        certPin = ""
        bundle = ""
        importToken = ""
        clearToken = false
    }

    private func submit(_ command: ControllerCommand) {
        clearFields()
        devices.run(command, network: owner.path.snapshot)
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    if let failure = devices.failure {
                        Text(failure.rawValue).foregroundStyle(Palette.warning)
                    } else if let notice = devices.notice {
                        Text(notice).foregroundStyle(Palette.accent)
                    }
                    if devices.request != nil { ProgressView() }
                    switch panel {
                    case .rename(let peer):
                        TextField("电脑名称", text: $name).onAppear { name = peer.label ?? "" }
                        Button("保存名称") { submit(.upsertPeer(peer.renamed(name))) }
                            .buttonStyle(.borderedProminent)
                            .disabled(name.unicodeScalars.count > 64 || name == (peer.label ?? ""))
                    case .pair:
                        SecureField("配对码", text: $credential).privacySensitive()
                        TextField("一次性直连地址（可选，主机:端口）", text: $hostHint)
                        Text("直连地址仅用于本次配对。已有内置或自定义信令时，留空并输入配对码即可。可在“信令设置”中查看当前配置。")
                            .font(.footnote).foregroundStyle(Palette.muted)
                        Button("开始配对") { submit(.pair(code: credential, hostHint: hostHint)) }
                            .buttonStyle(.borderedProminent)
                            .disabled(credential.isEmpty || !owner.path.permitsLAN)
                    case .signal:
                        signalSettings
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(20)
                .controlSize(.large)
                .textFieldStyle(.roundedBorder)
                .textInputAutocapitalization(.never)
                .autocorrectionDisabled()
                .disabled(!owner.active || owner.busy || owner.retiring || devices.request != nil)
            }
            .background(Palette.canvas)
            .navigationTitle(panel.id)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("取消") {
                        clearFields()
                        devices.cancelPanel()
                    }.foregroundStyle(Palette.accent)
                }
            }
        }
        .interactiveDismissDisabled(devices.request != nil)
        .onChange(of: owner.active) { if !$0 { clearFields() } }
        .onDisappear { clearFields() }
    }

    @ViewBuilder private var signalSettings: some View {
        if let current = devices.summary {
            VStack(alignment: .leading, spacing: 8) {
                Text("当前配置").font(.headline)
                LabeledContent("来源", value: current.source == "custom" ? "自定义" :
                               current.source == "builtin" ? "默认内测信令" : "未配置")
                LabeledContent("地址", value: current.url.isEmpty ? "未设置" : current.url)
                LabeledContent("指纹", value: current.certPin.isEmpty ? "未设置" : current.certPin)
                LabeledContent("令牌状态", value: current.hasToken ? "已设置" : "未设置")
            }
            .font(.subheadline).padding().background(Palette.surface, in: RoundedRectangle(cornerRadius: 12))
        }
        Text("手动配置").font(.headline)
        TextField("地址（wss://、tcp:// 或 tcp-tls://）", text: $url).keyboardType(.URL)
        TextField("SHA-256 证书指纹（可选）", text: $certPin)
        SecureField("令牌（可选）", text: $credential).privacySensitive()
        Text("仅 wss:// 支持令牌。手动保存时，留空会清除原令牌。tcp:// 不支持证书指纹。")
            .font(.footnote).foregroundStyle(Palette.muted)
        HStack {
            Button("保存") { submit(.configureSignal(url: url, certPin: certPin, token: credential)) }
                .buttonStyle(.borderedProminent).disabled(url.isEmpty)
            Button("恢复默认 / 清除", role: .destructive) {
                submit(.configureSignal(url: "", certPin: "", token: ""))
            }.buttonStyle(.bordered)
        }
        Divider()
        Text("导入电脑端的脱敏 JSON").font(.headline)
        TextEditor(text: $bundle)
            .font(.body.monospaced()).frame(minHeight: 128)
            .scrollContentBackground(.hidden).background(Palette.surface, in: RoundedRectangle(cornerRadius: 10))
            .privacySensitive().accessibilityLabel("粘贴脱敏配置")
        SecureField("导入令牌（可选）", text: $importToken).privacySensitive().disabled(clearToken)
        Toggle("同时清除已保存令牌", isOn: $clearToken)
            .onChange(of: clearToken) { if $0 { importToken = "" } }
        Text("留空且未选择清除时，只有地址和指纹均未变化才会保留原令牌。")
            .font(.footnote).foregroundStyle(Palette.muted)
        Button("导入配置") {
            let token: String? = clearToken ? "" : (importToken.isEmpty ? nil : importToken)
            submit(.importSignalConfig(bundle: bundle, token: token))
        }
        .buttonStyle(.borderedProminent).disabled(bundle.isEmpty)
    }
}
