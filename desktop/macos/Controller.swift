import AppKit
import Network
import SwiftUI

struct Device: Decodable, Identifiable {
    let id: String
    let name: String
    let since: Int64
}

struct Response: Decodable {
    let status: String
    var message: String?
    var network: String?
    var local: String?
    var peers: [Device]?
    var peer: Device?
    var sas: String?
    var builtinSignal: Bool?
    var builtinSignalHost: String?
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
        guard !code.isEmpty, !custom || !endpoint.isEmpty else { return nil }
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

struct ViewerSession: Equatable {
    let deviceID: String
    let mode: SessionMode
    var ended = false
    var retryMode: SessionMode? { ended ? mode : nil }
}

@MainActor
protocol ViewerWindow: AnyObject {
    var hasEnded: Bool { get }
    var disconnected: (() -> Void)? { get set }
    var closed: (() -> Void)? { get set }
    func show()
    func close()
}

@MainActor
final class Controller: ObservableObject {
    @Published var local = ""
    @Published var network = ""
    @Published var builtinSignal = false
    @Published var builtinSignalHost = ""
    @Published var devices = [Device]()
    @Published var busy = false
    @Published var pending: Response?
    var managingDevices: Bool { busy || pending != nil }
    @Published var message = ""
    @Published var failed = false
    private var viewer: (any ViewerWindow)?
    private let createViewer: @MainActor (Device, SessionMode) -> (any ViewerWindow)?
    init(
        createViewer: @escaping @MainActor (Device, SessionMode) -> (any ViewerWindow)? = {
            Viewer($0, mode: $1)
        }
    ) {
        self.createViewer = createViewer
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
        guard !managingDevices, viewer == nil, session == nil else { return }
        guard let next = createViewer(device, mode) else {
            report("此 Mac 无法初始化 Metal。")
            return
        }
        viewer = next
        session = ViewerSession(deviceID: device.id, mode: mode, ended: next.hasEnded)
        next.disconnected = { [weak self, weak next] in
            guard let self, self.viewer === next else { return }
            self.session?.ended = true
        }
        next.closed = { [weak self, weak next] in
            guard let self, self.viewer === next else { return }
            self.viewer = nil
            self.session = nil
        }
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
        clear()
        guard response.status == "ready", let id = response.local else {
            report(response.message ?? "无法读取设备信息。")
            return
        }
        local = id
        network = response.network ?? ""
        builtinSignal = response.builtinSignal ?? false
        builtinSignalHost = response.builtinSignalHost ?? ""
        devices = (response.peers ?? []).sorted { $0.since > $1.since }
        failed = false
        if op == "pair" { message = "Mac 已保存设备。若 Windows 显示待审批，请先在 Windows 完成审批，再尝试只读观察。" }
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
    @AppStorage("viewer.format") private var preference = "auto"
    @State private var pairing = false
    @State private var removing: Device?
    private var direct: Bool { pair.mode == "direct" }
    private var pairRequest: [String: String]? { pair.request(builtinSignal: model.builtinSignal) }
    private let cancelled = "已取消。请在 Windows 检查待审批请求和设备记录。"

    var body: some View {
        HSplitView {
            sidebar.frame(minWidth: 215, idealWidth: 225, maxWidth: 250)
                .background(.regularMaterial)
            ScrollView {
                VStack(alignment: .leading, spacing: 18) {
                    if let pending = model.pending, let device = pending.peer, let sas = pending.sas {
                        verification(device, sas)
                    } else if !model.devices.isEmpty && !pairing {
                        home
                    } else {
                        if !model.devices.isEmpty {
                            Button("返回我的设备") {
                                pairing = false
                                pair.code = ""
                                pair.token = ""
                            }.disabled(model.busy)
                        }
                        form
                    }
                    if !model.message.isEmpty {
                        Label(
                            model.message,
                            systemImage: model.failed ? "exclamationmark.circle" : "checkmark.circle.fill"
                        )
                        .foregroundStyle(model.failed ? Color.orange : Color.green)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityIdentifier("status")
                    }
                }.padding(30).frame(maxWidth: 610, alignment: .leading).frame(maxWidth: .infinity)
            }.frame(minWidth: 465)
        }
        .frame(minWidth: 700, minHeight: 530)
        .onAppear { model.start(["op": "list"]) }
        .onChange(of: model.devices.count) { _ in pairing = false }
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

    private var home: some View {
        VStack(alignment: .leading, spacing: 16) {
            HStack {
                Text("我的电脑").font(.title2.bold())
                Spacer()
                Button {
                    pairing = true
                    model.message = ""
                } label: {
                    Label("配对新设备", systemImage: "plus")
                }.disabled(model.managingDevices || model.viewing != nil)
            }
            ForEach(model.devices) { device in
                Divider()
                HStack(spacing: 14) {
                    Image(systemName: "desktopcomputer").font(.system(size: 32, weight: .light))
                        .foregroundStyle(.secondary)
                    VStack(alignment: .leading, spacing: 4) {
                        Text(device.name).font(.headline).lineLimit(1)
                        Text(model.builtinSignal ? "本机已保存" : "本机已保存 · 局域网").font(.callout).foregroundStyle(.secondary)
                    }
                    Spacer()
                    if model.viewing == device.id {
                        Button("查看窗口") { model.reveal() }
                        if let mode = model.session?.retryMode {
                            Button(mode.retryTitle) { model.retry(device) }.buttonStyle(.borderedProminent)
                        }
                    } else {
                        Button("进入桌面") { model.connect(device, mode: .control) }
                            .buttonStyle(.borderedProminent).controlSize(.large)
                        Button("只读观察") { model.connect(device, mode: .watch) }
                    }
                }.disabled(model.managingDevices || (model.viewing != nil && model.viewing != device.id))
            }
            Divider()
            HStack {
                Text("局域网画质").font(.headline)
                Spacer()
                Picker("视频格式", selection: $preference) {
                    Text("自动 · 优先 HEVC 4:4:4").tag("auto")
                    Text("HEVC 4:2:0 优先").tag("hevc")
                    Text("兼容 · H.264").tag("h264")
                }.frame(maxWidth: 300)
            }
            Text("格式在下次连接生效，窗口标题显示实际协商结果。").font(.caption).foregroundStyle(.secondary)
            Text("目标 60 fps，静止画面会自动降帧。可在远程窗口顶部切换码率，点击「原始像素」查看文字细节，点击「统计」查看帧率和延迟。").foregroundStyle(.secondary)
            Text("键鼠操作").font(.headline)
            Text("点击左侧电脑或「进入桌面」。Windows 允许控制后，鼠标、滚轮和键盘会在远程窗口内生效。")
            Text("Control 对应 Ctrl，Option 对应 Alt，Command 快捷键保留给 Mac。切出窗口暂停输入，关闭窗口断开会话。")
                .foregroundStyle(.secondary)
        }.fixedSize(horizontal: false, vertical: true)
    }

    private var sidebar: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack {
                Text("我的设备").font(.headline)
                Spacer()
                Button {
                    model.start(["op": "list"])
                } label: {
                    Image(systemName: "arrow.clockwise")
                }
                .buttonStyle(.plain).help("刷新设备列表")
            }
            Divider()
            if model.devices.isEmpty {
                Text("还没有已配对的电脑").foregroundStyle(.secondary).font(.callout)
            }
            ScrollView {
                ForEach(model.devices) { device in
                    VStack(alignment: .leading, spacing: 8) {
                        HStack {
                            Button {
                                if model.viewing == device.id {
                                    model.reveal()
                                } else {
                                    model.connect(device, mode: .control)
                                }
                            } label: {
                                HStack(spacing: 9) {
                                    Image(systemName: "desktopcomputer").font(.title2).foregroundStyle(
                                        Color.accentColor)
                                    VStack(alignment: .leading, spacing: 4) {
                                        Text(device.name).fontWeight(.semibold).lineLimit(1)
                                        Text(String(device.id.prefix(12))).font(.caption.monospaced())
                                            .foregroundStyle(.secondary)
                                    }
                                    Spacer()
                                }.contentShape(Rectangle())
                            }.buttonStyle(.plain).help("打开远程桌面")
                            Button {
                                removing = device
                            } label: {
                                Image(systemName: "minus.circle")
                            }
                            .buttonStyle(.plain).foregroundStyle(.secondary).help("从 Mac 移除").disabled(
                                model.viewing != nil)
                        }
                    }.padding(.vertical, 7).disabled(model.viewing != nil && model.viewing != device.id)
                }
            }
            Divider()
            if !model.network.isEmpty {
                Label("本地网络", systemImage: "network").font(.callout)
                Text(model.network).font(.caption.monospaced()).textSelection(.enabled).foregroundStyle(
                    .secondary)
                Divider()
            }
            Label("本机身份", systemImage: "laptopcomputer").font(.callout)
            Text(model.local.isEmpty ? "未就绪" : model.local).font(.caption.monospaced()).textSelection(.enabled)
                .foregroundStyle(.secondary)
        }.padding(18).disabled(model.managingDevices)
    }

    private var form: some View {
        Group {
            Text("配对 Windows 电脑").font(.title2.bold())
            Text(
                direct
                    ? "在 Windows 点击「＋」→「生成配对码」，选择「局域网 / 直连（免服务器）」，生成后保持窗口打开。"
                    : "请在 Windows 选择「信令服务器」，使用相同的信令配置生成配对码。"
            )
            .foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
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
                    .font(.caption).foregroundStyle(.secondary)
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
                        .foregroundStyle(.secondary)
                    Spacer()
                    Button("取消") { model.stop(cancelled) }.keyboardShortcut(.cancelAction)
                } else {
                    Spacer()
                    Button("开始配对") {
                        guard let request = pairRequest else { return }
                        model.start(request)
                        pair.token = ""
                        pair.code = ""
                    }.buttonStyle(.borderedProminent).keyboardShortcut(.defaultAction)
                        .disabled(pairRequest == nil || model.local.isEmpty)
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
            Text("已内置默认内测信令\(host)，只需输入配对码即可配对。").font(.caption).foregroundStyle(.secondary)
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
            Text("核对安全码").font(.title2.bold())
            Label(device.name, systemImage: "desktopcomputer").lineLimit(2)
            Text(String(device.id.prefix(12))).font(.body.monospaced()).foregroundStyle(.secondary)
            Text(sas).font(.system(size: 44, weight: .semibold, design: .monospaced))
                .tracking(5).frame(maxWidth: .infinity).padding(.vertical, 26)
                .background(Color.accentColor.opacity(0.08), in: RoundedRectangle(cornerRadius: 12))
            Text("请在两分钟内核对 Windows 上的六位安全码。只有完全一致时才保存。若不一致，取消并在 Windows 检查记录。若 Windows 要求审批，请在那台电脑上完成。")
                .fixedSize(horizontal: false, vertical: true)
            HStack {
                Button("取消配对") { model.stop(cancelled) }.keyboardShortcut(.cancelAction)
                Spacer()
                Button("两端一致，保存到 Mac") { model.confirm() }.buttonStyle(.borderedProminent)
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
                .defaultSize(width: 805, height: 600)
                .commands { CommandGroup(replacing: .newItem) {} }
        }
    }

#endif
