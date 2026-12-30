import AppKit
import Combine
import Network
import SwiftUI

struct Device: Decodable, Identifiable {
    let id: String
    let name: String
    let since: Int64
}

func resolvedDevice(_ selectedID: String?, in devices: [Device]) -> Device? {
    devices.first { $0.id == selectedID } ?? devices.first
}

struct WorkspaceNavigation {
    enum Page { case devices, pairing, assist, settings }
    var page = Page.devices
    private(set) var selectedID: String?

    mutating func refresh(_ devices: [Device]) {
        selectedID = resolvedDevice(selectedID, in: devices)?.id
    }

    mutating func select(_ id: String?) {
        selectedID = id
        page = .devices
    }
}

struct Response: Decodable {
    let status: String
    var message: String?
    var network: String?
    var local: String?
    var localID: String?
    var peers: [Device]?
    var peer: Device?
    var sas: String?
    var builtinSignal: Bool?
    var builtinSignalHost: String?
    var builtinAssist: Bool?
}

struct PairingForm {
    var mode = "direct"
    var address = ""
    var customSignal = false
    var server = ""
    var pin = ""
    var token = ""
    var code = ""
    var label = "Mac"

    func usesBuiltinSignal(_ available: Bool) -> Bool {
        mode == "wss" && available && !customSignal
    }

    func request(builtinSignal: Bool) -> [String: String]? {
        let custom = mode == "wss" && !usesBuiltinSignal(builtinSignal)
        let endpoint = server.trimmingCharacters(in: .whitespacesAndNewlines)
        guard mode == "direct" || mode == "wss", !code.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
            !custom || !endpoint.isEmpty
        else { return nil }
        return [
            "op": "pair", "mode": mode, "label": label, "code": code,
            "address": mode == "direct" ? address : (custom ? endpoint : ""),
            "pin": custom ? pin : "", "token": custom ? token : "",
        ]
    }
}

enum SessionMode: String {
    case watch, control
    var retryTitle: String { self == .watch ? "重新只读观察" : "重新进入桌面" }
}

// Encoded once into the helper's standard input. The session and recent
// history retain only the partner ID, never this payload.
struct AssistLaunch: Encodable, Sendable {
    let code, address, pin: String
}

struct AssistSignal {
    var custom = false
    var address = ""
    var pin = ""

    func problem(builtin: Bool) -> String? {
        if builtin && !custom { return nil }
        let url = address.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !url.isEmpty else { return "请填写与伙伴相同的 WSS 信令地址。" }
        guard let parts = URLComponents(string: url), parts.scheme == "wss", !url.hasSuffix(":"),
            let host = parts.host, !host.isEmpty, parts.user == nil, parts.password == nil,
            (1...65535).contains(parts.port ?? 443),
            parts.query == nil, parts.fragment == nil, ["", "/", "/v1/ws", "/v1/assist/ws"].contains(parts.path)
        else { return "请使用 wss:// 主机地址，不含账号、查询参数或其他路径。" }
        var fingerprint = pin.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if !fingerprint.isEmpty {
            if fingerprint.hasPrefix("sha256:") { fingerprint.removeFirst(7) }
            let hex = fingerprint.filter { $0 != ":" }
            guard hex.count == 64, hex.allSatisfy({ $0.isHexDigit }) else {
                return "证书 SHA-256 指纹应包含 64 个十六进制字符。"
            }
        }
        return nil
    }

    func launch(code: String, builtin: Bool) -> AssistLaunch? {
        guard problem(builtin: builtin) == nil else { return nil }
        if builtin && !custom { return AssistLaunch(code: code, address: "", pin: "") }
        return AssistLaunch(
            code: code, address: address.trimmingCharacters(in: .whitespacesAndNewlines),
            pin: pin.trimmingCharacters(in: .whitespacesAndNewlines))
    }
}

struct ViewerSession: Equatable {
    let deviceID: String
    let mode: SessionMode
    var connected = false
    var ended = false
    var assisting = false
    var retryMode: SessionMode? { ended && !assisting ? mode : nil }
    var status: String { ended ? "已断开" : (connected ? "查看中" : "连接中") }
}

@MainActor
protocol ViewerWindow: AnyObject {
    var hasEnded: Bool { get }
    var connectionChanged: ((Bool) -> Void)? { get set }
    var disconnected: (() -> Void)? { get set }
    var closed: (() -> Void)? { get set }
    func show()
    func close()
}

@MainActor
final class Controller: ObservableObject {
    @Published var local = ""
    @Published var localID = ""
    @Published var network = ""
    @Published var builtinSignal = false
    @Published var builtinSignalHost = ""
    @Published var builtinAssist = false
    @Published var devices = [Device]()
    let didPair = PassthroughSubject<String, Never>()
    @Published var busy = false
    @Published var pending: Response?
    var managingDevices: Bool { busy || pending != nil }
    @Published var message = ""
    @Published var failed = false
    private var viewer: (any ViewerWindow)?
    @Published var recent: AssistRecentStore
    private let makeViewer: @MainActor (Device, SessionMode, AssistLaunch?) -> (any ViewerWindow)?
    init(
        recent: AssistRecentStore = AssistRecentStore(),
        makeViewer: @escaping @MainActor (Device, SessionMode, AssistLaunch?) -> (any ViewerWindow)? = {
            Viewer($0, mode: $1, assist: $2)
        }
    ) {
        self.recent = recent
        self.makeViewer = makeViewer
    }
    convenience init(createViewer: @escaping @MainActor (Device, SessionMode) -> (any ViewerWindow)?) {
        self.init(makeViewer: { device, mode, launch in
            guard launch == nil else { return nil }
            return createViewer(device, mode)
        })
    }
    @Published private(set) var session: ViewerSession?
    var viewing: String? { session?.deviceID }
    func reveal() { viewer?.show() }
    func retry(_ device: Device) {
        guard !managingDevices, session?.deviceID == device.id, let mode = session?.retryMode else { return }
        viewer?.close()
        connect(device, mode: mode)
    }
    func connect(_ device: Device, mode: SessionMode) {
        _ = open(device, mode: mode, assist: nil)
    }
    func assist(_ invite: AssistInvite, mode: SessionMode, signal: AssistSignal) -> Bool {
        guard AssistInviteParser.normalizeID(invite.deviceID) == invite.deviceID,
            AssistInviteParser.normalizeCode(invite.code) == invite.code,
            let launch = signal.launch(code: invite.code, builtin: builtinAssist)
        else { return false }
        let name = "远程协助 · " + AssistInviteParser.formatID(invite.deviceID)
        return open(Device(id: invite.deviceID, name: name, since: 0), mode: mode, assist: launch)
    }
    func closeAssist() {
        if session?.assisting == true { viewer?.close() }
    }
    private func open(_ device: Device, mode: SessionMode, assist: AssistLaunch?) -> Bool {
        guard !managingDevices, viewer == nil, session == nil else { return false }
        message = ""
        guard let next = makeViewer(device, mode, assist) else {
            report("此 Mac 无法初始化 Metal。")
            return false
        }
        viewer = next
        session = ViewerSession(deviceID: device.id, mode: mode, ended: next.hasEnded, assisting: assist != nil)
        next.connectionChanged = { [weak self, weak next] connected in
            guard let self, self.viewer === next, self.session?.ended == false else { return }
            if connected, let current = self.session, current.assisting && !current.connected {
                self.recent.record(current.deviceID)
            }
            self.session?.connected = connected
        }
        next.disconnected = { [weak self, weak next] in
            guard let self, self.viewer === next else { return }
            self.session?.ended = true
        }
        next.closed = { [weak self, weak next] in
            guard let self, self.viewer === next else { return }
            self.viewer = nil
            self.session = nil
        }
        return true
    }
    private var child: Process?
    private var input: FileHandle?
    private var op = ""
    private var stopping = false
    private func waitForExit(_ process: Process) async {
        await Task.detached(priority: .utility) { process.waitUntilExit() }.value
    }

    func start(_ request: [String: String]) {
        guard child == nil, let executable = Bundle.main.url(forAuxiliaryExecutable: "pair-helper") else {
            report("无法启动配对助手。请检查应用包是否完整。")
            return
        }
        let process = Process()
        let stdin = Pipe()
        let stdout = Pipe()
        process.executableURL = executable
        process.standardInput = stdin
        process.standardOutput = stdout
        process.standardError = FileHandle.nullDevice
        stopping = false
        child = process
        op = request["op"] ?? ""
        message = ""
        busy = true
        input = stdin.fileHandleForWriting
        do {
            try process.run()
        } catch {
            clear()
            report("配对助手启动失败，请重新打开应用。")
            return
        }
        do { try write(request) } catch {
            stop("请求写入失败，请重试。")
            return
        }
        let reader = stdout.fileHandleForReading
        Task {
            do {
                for try await line in reader.bytes.lines {
                    guard child === process, !stopping else { return }
                    let response = try JSONDecoder().decode(Response.self, from: Data(line.utf8))
                    if response.status == "verify", response.peer != nil, response.sas?.count == 6 {
                        pending = response
                        busy = false
                    } else {
                        // The helper releases its state lock before another operation starts.
                        await waitForExit(process)
                        guard child === process, !stopping else { return }
                        finish(response)
                        return
                    }
                }
            } catch {}
            if child === process && !stopping { stop("配对助手意外退出。请刷新设备列表并核对 Windows 端记录。") }
        }
    }

    private func write(_ request: [String: String]) throws {
        var data = try JSONEncoder().encode(request)
        data.append(10)
        try input?.write(contentsOf: data)
    }

    func confirm() {
        guard !busy, let peer = pending?.peer, let sas = pending?.sas else { return }
        busy = true
        do { try write(["op": "confirm", "id": peer.id, "sas": sas]) } catch {
            stop("保存失败。请刷新列表，并在 Windows 端核对设备记录。")
        }
    }

    func stop(_ reason: String) {
        guard let process = child, !stopping else { return }
        stopping = true
        busy = true
        try? input?.close()
        input = nil
        if process.isRunning { process.terminate() }
        Task {
            await waitForExit(process)
            guard child === process else { return }
            clear()
            report(reason)
        }
    }

    private func clear() {
        try? input?.close()
        input = nil
        child = nil
        stopping = false
        pending = nil
        busy = false
    }

    private func report(_ text: String) {
        failed = true
        message = text
    }

    private func finish(_ response: Response) {
        let verifiedID = pending?.peer?.id
        clear()
        guard response.status == "ready", let id = response.local else {
            report(response.message ?? "无法读取设备信息。")
            return
        }
        local = id
        localID = response.localID ?? id
        network = response.network ?? ""
        builtinSignal = response.builtinSignal ?? false
        builtinSignalHost = response.builtinSignalHost ?? ""
        builtinAssist = response.builtinAssist ?? false
        devices = (response.peers ?? []).sorted { $0.since > $1.since }
        failed = false
        if op == "pair" {
            if let verifiedID { didPair.send(verifiedID) }
            message = "Mac 已保存设备。若 Windows 显示待审批，请先在 Windows 完成审批，再尝试只读观察。"
        }
        if op == "remove" { message = "已从 Mac 移除。请同时在 Windows 端解除配对。" }
    }
}

struct Workspace: View {
    @StateObject private var model = Controller()
    @State private var pair = PairingForm(address: {
        let args = CommandLine.arguments
        guard let i = args.firstIndex(of: "--windows"), args.indices.contains(i + 1),
            IPv4Address(args[i + 1]) != nil
        else { return "" }
        return args[i + 1]
    }())
    @AppStorage("ui.appearance") private var appearance = Appearance.system
    @State private var navigation = WorkspaceNavigation()
    @State private var assistForm = AssistForm()
    @State private var assistSignal = AssistSignal()
    @State private var removing: Device?
    private var direct: Bool { pair.mode == "direct" }
    private var pairRequest: [String: String]? { pair.request(builtinSignal: model.builtinSignal) }
    private let cancelled = "已取消。请在 Windows 检查待审批请求和设备记录。"

    var body: some View {
        HSplitView {
            sidebar.frame(minWidth: 176, idealWidth: 204, maxWidth: 280)
                .background(Theme.sidebar)
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    detail
                    if !model.message.isEmpty {
                        Label(
                            model.message,
                            systemImage: model.failed ? "exclamationmark.circle" : "checkmark.circle.fill"
                        )
                        .foregroundColor(model.failed ? Theme.danger : Theme.online)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityIdentifier("status")
                    }
                }
                .frame(maxWidth: 720, alignment: .leading)
                .padding(24)
                .frame(maxWidth: .infinity, alignment: .topLeading)
            }
            .frame(minWidth: 480, maxWidth: .infinity, maxHeight: .infinity)
            .background(Theme.surface)
        }
        .frame(minWidth: 720, minHeight: 520)
        .font(Theme.body)
        .foregroundColor(Theme.ink)
        .tint(Theme.primary)
        .background(Theme.canvas)
        .preferredColorScheme(appearance.scheme)
        .onAppear {
            if model.local.isEmpty && !model.managingDevices { model.start(["op": "list"]) }
        }
        .onReceive(model.$devices) { devices in
            navigation.refresh(devices)
        }
        .onReceive(model.didPair) { id in
            navigation.select(resolvedDevice(id, in: model.devices)?.id)
        }
        .alert(
            "从 Mac 移除此设备？", isPresented: Binding(get: { removing != nil }, set: { if !$0 { removing = nil } }),
            presenting: removing
        ) { device in
            Button("移除", role: .destructive) { model.start(["op": "remove", "id": device.id]) }
            Button("取消", role: .cancel) {}
        } message: { device in
            Text("将移除 \(device.name)（\(device.id.prefix(12))）。Windows 上的记录需另行解除。")
        }
    }

    @ViewBuilder private var detail: some View {
        if let pending = model.pending, let device = pending.peer, let sas = pending.sas {
            verification(device, sas)
        } else {
            switch navigation.page {
            case .assist:
                AssistView(model: model, form: $assistForm, signal: $assistSignal)
            case .settings:
                SettingsView(model: model, appearance: $appearance, signal: $assistSignal)
            case .devices, .pairing:
                if navigation.page == .devices, let device = resolvedDevice(navigation.selectedID, in: model.devices) {
                    deviceDetail(device)
                } else if model.viewing != nil {
                    Text("请先关闭当前远程窗口，再配对新设备。")
                    Button("返回当前远程窗口") { model.reveal() }.buttonStyle(ActionStyle(primary: true))
                } else {
                    if !model.devices.isEmpty {
                        Button("返回我的设备") { navigate(.devices) }.disabled(model.busy)
                    }
                    form
                }
            }
        }
    }

    private func navigate(_ page: WorkspaceNavigation.Page) {
        if navigation.page != page {
            pair.code = ""
            pair.token = ""
            model.message = ""
        }
        navigation.page = page
    }

    private func deviceDetail(_ device: Device) -> some View {
        VStack(alignment: .leading, spacing: 20) {
            HStack(spacing: 12) {
                Image(systemName: "desktopcomputer").font(.system(size: 30, weight: .light))
                    .foregroundColor(Theme.secondary)
                VStack(alignment: .leading, spacing: 4) {
                    HStack {
                        Text(device.name).font(Theme.heading).lineLimit(2)
                        deviceStatus(device)
                    }
                    Text("配对 ID  " + device.id).font(Theme.mono).lineLimit(1).truncationMode(.middle)
                        .foregroundColor(Theme.secondary).textSelection(.enabled).help(device.id)
                }
            }
            HStack(spacing: 8) {
                if let session = model.session, session.deviceID == device.id {
                    if let mode = session.retryMode {
                        Button(mode.retryTitle) { model.retry(device) }.buttonStyle(ActionStyle(primary: true))
                        Button("查看窗口") { model.reveal() }
                    } else {
                        Button("查看窗口") { model.reveal() }.buttonStyle(ActionStyle(primary: true))
                    }
                } else {
                    Button("进入桌面") { model.connect(device, mode: .control) }
                        .buttonStyle(ActionStyle(primary: true))
                    Button("只读观察") { model.connect(device, mode: .watch) }
                }
                Spacer()
                Button("移除设备…") { removing = device }
                    .buttonStyle(.plain).font(Theme.compact).foregroundColor(Theme.secondary)
                    .disabled(model.viewing != nil)
            }
            .buttonStyle(ActionStyle())
            .disabled(model.managingDevices || (model.viewing != nil && model.viewing != device.id))

            if let viewing = model.viewing, viewing != device.id {
                Button("返回当前远程窗口") { model.reveal() }.buttonStyle(.link)
                Text("请先关闭当前远程窗口，再连接其他设备。").foregroundColor(Theme.secondary)
            }
            InsetGroup("连接偏好") {
                VideoPreferences()
                Hairline()
                Text("下次连接生效。实际格式显示在远程窗口标题栏。")
                    .font(Theme.caption).foregroundColor(Theme.secondary).padding(.vertical, 10)
            }
            KeyboardHint()
        }
    }

    private func deviceStatus(_ device: Device) -> some View {
        let current = model.viewing == device.id ? model.session : nil
        let color = current?.ended == true ? Theme.warning
            : (current?.connected == true ? Theme.online : (current == nil ? Theme.secondary : Theme.primary))
        return HStack(spacing: 5) {
            Circle().fill(color).frame(width: 6, height: 6)
            Text(current?.status ?? "已配对").font(Theme.caption).foregroundColor(Theme.secondary)
        }.fixedSize()
    }

    private var sidebar: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 4) {
                Button("我的设备") { navigate(.devices) }.font(Theme.compact.weight(.semibold))
                Spacer(minLength: 0)
                Button {
                    navigate(.pairing)
                } label: {
                    Image(systemName: "plus").frame(width: 24, height: 28)
                }
                .accessibilityLabel("配对新设备").help("配对新设备")
                .disabled(navigation.page == .pairing || model.viewing != nil
                          || (model.devices.isEmpty && navigation.page == .devices))
                Button {
                    model.start(["op": "list"])
                } label: {
                    Image(systemName: "arrow.clockwise").frame(width: 24, height: 28)
                }.accessibilityLabel("刷新设备列表").help("刷新设备列表")
            }
            .buttonStyle(.plain).padding(.horizontal, 8)
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 3) {
                    if model.devices.isEmpty {
                        Text(model.busy ? "正在读取设备…" : "暂无已配对设备")
                            .font(Theme.caption).foregroundColor(Theme.secondary).padding(8)
                    }
                    ForEach(model.devices) { device in
                        Button {
                            navigate(.devices)
                            navigation.select(device.id)
                        } label: {
                            HStack(spacing: 10) {
                                Image(systemName: "desktopcomputer").font(Theme.title)
                                VStack(alignment: .leading, spacing: 3) {
                                    Text(device.name).font(Theme.compact.weight(.medium)).lineLimit(1)
                                    deviceStatus(device)
                                }
                            }.frame(height: 50)
                        }
                        .buttonStyle(SidebarStyle(selected: navigation.page == .devices && navigation.selectedID == device.id))
                        .help(device.name + " · " + String(device.id.prefix(12)))
                    }
                }
            }.frame(maxHeight: CGFloat(max(1, model.devices.count)) * 53)
            Hairline()
            Text("远程协助").font(Theme.compact.weight(.semibold)).padding(.leading, 8).padding(.top, 4)
            Button {
                navigate(.assist)
            } label: {
                Label("开始协助", systemImage: "person.2").frame(height: 34)
            }.buttonStyle(SidebarStyle(selected: navigation.page == .assist))
            Spacer(minLength: 0)
            Button {
                navigate(.settings)
            } label: {
                Label("设置", systemImage: "gearshape").frame(height: 34)
            }.buttonStyle(SidebarStyle(selected: navigation.page == .settings))
            Hairline()
            VStack(alignment: .leading, spacing: 6) {
                Label(model.network.isEmpty ? "网络未就绪" : model.network, systemImage: "network")
                    .lineLimit(1).help(model.network)
                Label(model.local.isEmpty ? "本机未就绪" : model.local, systemImage: "laptopcomputer")
                    .font(Theme.mono).lineLimit(1).textSelection(.enabled)
            }
            .font(Theme.caption).foregroundColor(Theme.secondary)
            .padding(.horizontal, 8)
        }
        .padding(.horizontal, 8).padding(.vertical, 14)
        .disabled(model.managingDevices)
    }

    private var form: some View {
        Group {
            Text("配对 Windows 电脑").font(Theme.heading)
            Text(
                direct
                    ? "在 Windows 点击「＋」→「生成配对码」，选择「局域网 / 直连（免服务器）」，生成后保持窗口打开。"
                    : "请在 Windows 选择「信令服务器」，使用相同的信令配置生成配对码。"
            )
            .foregroundColor(Theme.secondary).fixedSize(horizontal: false, vertical: true)
            VStack(alignment: .leading, spacing: 14) {
                Picker("配对方式", selection: $pair.mode) {
                    Text("局域网 / 直连").tag("direct")
                    Text("信令服务器").tag("wss")
                }.pickerStyle(.segmented).labelsHidden().onChange(of: pair.mode) { _ in
                    pair.code = ""
                    pair.token = ""
                    model.message = ""
                }
                if direct {
                    field("Windows 地址（可选）", "留空自动发现，或输入 IP、IP:端口", $pair.address)
                    Text(
                        pair.address.isEmpty
                            ? "用配对码在本地子网内查找设备。"
                            : pair.address.contains(":") ? "将直接连接指定端口。请使用本次配对生成的地址。" : "仅查找这个 IP 的配对端口。找不到时可补填端口。"
                    )
                    .font(Theme.caption).foregroundColor(Theme.secondary)
                } else {
                    signalFields
                }
                field("本机名称", "Mac", $pair.label)
                field("一次性配对码", "XXXX-XXXX-XXXX-XXXX", $pair.code)
            }.disabled(model.busy).textFieldStyle(.roundedBorder).controlSize(.large)
            HStack {
                if model.busy {
                    ProgressView().controlSize(.small)
                    Text(!model.local.isEmpty && direct && !pair.address.contains(":") ? "查找配对设备中…" : "处理中…")
                        .foregroundColor(Theme.secondary)
                    Spacer()
                    Button("取消") { model.stop(cancelled) }.keyboardShortcut(.cancelAction)
                } else {
                    Spacer()
                    Button("开始配对") {
                        guard let request = pairRequest else { return }
                        model.start(request)
                        pair.token = ""
                        pair.code = ""
                    }.buttonStyle(ActionStyle(primary: true)).keyboardShortcut(.defaultAction)
                        .disabled(pairRequest == nil || model.local.isEmpty || model.viewing != nil)
                }
            }.controlSize(.large)
        }
    }

    @ViewBuilder private var signalFields: some View {
        if model.builtinSignal {
            Toggle("使用自定义信令服务器", isOn: $pair.customSignal)
                .toggleStyle(.checkbox)
                .onChange(of: pair.customSignal) { _ in pair.token = "" }
        }
        if pair.usesBuiltinSignal(model.builtinSignal) {
            let host = model.builtinSignalHost.isEmpty ? "" : "（\(model.builtinSignalHost)）"
            Text("已内置默认内测信令\(host)，只需输入配对码即可配对。").font(Theme.caption).foregroundColor(Theme.secondary)
        } else {
            field("信令地址", "wss://signal.example.com:8443/v1/ws", $pair.server)
            field("证书 SHA-256 指纹", "留空使用系统信任，使用自签名证书时必填", $pair.pin)
            SecureField("访问令牌（可选，仅本次使用）", text: $pair.token)
        }
    }

    private func field(_ title: String, _ hint: String, _ value: Binding<String>) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            Text(title).font(.callout.weight(.medium))
            TextField(hint, text: value).accessibilityLabel(title)
        }
    }

    private func verification(_ device: Device, _ sas: String) -> some View {
        VStack(alignment: .leading, spacing: 20) {
            Text("核对安全码").font(Theme.heading)
            Label(device.name, systemImage: "desktopcomputer").lineLimit(2)
            Text(String(device.id.prefix(12))).font(Theme.mono).foregroundColor(Theme.secondary)
            Text(sas).font(.system(size: 44, weight: .semibold, design: .monospaced))
                .tracking(5).frame(maxWidth: .infinity).padding(.vertical, 26)
                .background(Theme.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: Theme.largeRadius))
            Text("请在两分钟内核对 Windows 上的六位安全码。只有完全一致时才保存。若不一致，取消并在 Windows 检查记录。若 Windows 要求审批，请在那台电脑上完成。")
                .fixedSize(horizontal: false, vertical: true)
            HStack {
                Button("取消配对") { model.stop(cancelled) }.keyboardShortcut(.cancelAction)
                Spacer()
                Button("两端一致，保存到 Mac") { model.confirm() }.buttonStyle(ActionStyle(primary: true))
            }.controlSize(.large).disabled(model.busy)
        }
    }
}

final class Delegate: NSObject, NSApplicationDelegate {
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { true }
    func applicationDidFinishLaunching(_ notification: Notification) {
        signal(SIGPIPE, SIG_IGN)
        NSApp.activate(ignoringOtherApps: true)
    }
}

#if !MAC_CONTROLLER_TESTS
    @main struct LandRemote: App {
        @NSApplicationDelegateAdaptor(Delegate.self) var delegate
        var body: some Scene {
            Window("LandRemote · Mac 预览版", id: "pair") { Workspace() }
                .defaultSize(width: 900, height: 640)
                .commands { CommandGroup(replacing: .newItem) {} }
        }
    }

#endif
