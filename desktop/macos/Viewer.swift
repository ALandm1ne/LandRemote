import AppKit
import CoreImage
import Metal
import QuartzCore

enum LANQuality {
    static let choices = [(20, "办公 20 Mbps"), (40, "高清 ≤40 Mbps"), (65, "超清 65 Mbps"), (0, "自动码率")]
    static func validated(_ rate: Int) -> Int {
        choices.contains(where: { $0.0 == rate }) ? rate : 20
    }
    static var selected: Int {
        validated(UserDefaults.standard.object(forKey: "viewer.lan.rate") as? Int ?? 20)
    }
}

struct LinkStats: Decodable, Sendable {
    let fps, bitrateKbps, rttMs: Double
    let effectiveFpsCap, requestedFpsCap, requestedBitrateMbps, droppedFrames, pipeDrops: Int
    let capturePath: String
    var incoming = 0
    var actualFormat = ""
    enum CodingKeys: String, CodingKey {
        case fps, bitrateKbps, rttMs, effectiveFpsCap, requestedFpsCap, requestedBitrateMbps, droppedFrames,
            pipeDrops, capturePath
    }
    var displayFPS: Int { Int(exactly: fps.rounded()) ?? 0 }
    var roundTrip: String { rttMs > 0 ? String(format: "%.0f ms", rttMs) : "—" }

    func hudText(peakFPS: Int, renderMS: Double?, queueDrops: Int, unavailableSwaps: Int) -> String {
        let rate = String(format: "%.1f", bitrateKbps / 1000)
        let local = renderMS.map { String(format: "%.1f ms", $0) } ?? "—"
        let requested = requestedFpsCap > 0 ? "请求 \(requestedFpsCap)" : "上限 —"
        let cap = effectiveFpsCap > 0 ? "上限 \(effectiveFpsCap)" : requested
        let target = requestedBitrateMbps == 0 ? "自动" : "\(requestedBitrateMbps) Mbps"
        let path = capturePath.isEmpty ? "" : "   " + String(capturePath.prefix(20))
        return """
            显示 \(displayFPS) FPS   \(rate) Mbps   RTT \(roundTrip)
            \(actualFormat)   目标 \(target)\(path)
            收到 \(incoming)   峰值 \(peakFPS)   \(cap)   本机含缓冲 \(local)
            丢帧   上游 \(droppedFrames)   管道 \(pipeDrops)   调度 \(queueDrops)   未显示 \(unavailableSwaps)
            """
    }
}

// The helper consumes exactly one preamble before Viewer Pipe v2 frames.
// Only the public partner ID may appear in the assist process arguments.
struct ViewerLaunch {
    enum Invalid: Error { case invite, signal }
    let arguments: [String]
    let preamble: Data

    init(device: Device, mode: SessionMode, assist: AssistLaunch?, rate: Int, codec: String) throws {
        let bitrate = String(LANQuality.validated(rate))
        if let assist {
            guard AssistInviteParser.normalizeID(device.id) == device.id,
                AssistInviteParser.normalizeCode(assist.code) == assist.code
            else { throw Invalid.invite }
            var line = try JSONEncoder().encode(assist)
            line.append(10)
            guard line.count <= 4096 else { throw Invalid.signal }
            preamble = line
            arguments = ["assist-" + mode.rawValue, device.id, bitrate, "h264"]
        } else {
            preamble = Data(device.id.utf8)
            arguments = [mode.rawValue, bitrate, codec]
        }
    }
}

// Queue admission is synchronous; neither pipe reader nor UI waits for work.
final class BoundedQueue {
    private let slots: DispatchSemaphore
    private let queue: DispatchQueue
    init(_ label: String, capacity: Int) {
        slots = DispatchSemaphore(value: capacity)
        queue = DispatchQueue(label: label, qos: .userInteractive)
    }
    @discardableResult func submit(_ work: @escaping @Sendable () -> Void) -> Bool {
        guard slots.wait(timeout: .now()) == .success else { return false }
        queue.async {
            defer { self.slots.signal() }
            work()
        }
        return true
    }
    // Exactly one teardown barrier is admitted outside the data budget.
    func finish(_ work: @escaping @Sendable () -> Void) { queue.async(execute: work) }
}

final class VideoPump: @unchecked Sendable {
    private let queue = BoundedQueue("landremote.decode", capacity: 6)
    private let decoder = VideoDecoder()
    private let generationLock = NSLock()
    private var currentGeneration = 0
    // VideoDecoder calls back synchronously on the serial decode queue.
    private var installed: Int?
    init(
        frame: @escaping (VideoFrame) -> Void, request: @escaping () -> Void,
        failure: @escaping (String) -> Void
    ) {
        decoder.output = { [weak self] image in
            self?.ifCurrent(image.generation) { frame(image) }
        }
        decoder.requestKey = { [weak self] in
            guard let self else { return }
            self.ifCurrent(self.installed, request)
        }
        decoder.error = { [weak self] message in
            guard let self else { return }
            self.ifCurrent(self.installed) { failure(message) }
        }
    }
    func setGeneration(_ gen: Int) {
        generationLock.withLock { currentGeneration = gen }
    }
    // Serialize callback delivery with generation changes, never with decoding.
    func ifCurrent(_ generation: Int?, _ action: () -> Void) {
        generationLock.withLock {
            if generation == currentGeneration { action() }
        }
    }
    func push(_ data: Data, config: VideoConfig, generation: Int) -> Bool {
        queue.submit { [self] in
            autoreleasepool {
                guard generationLock.withLock({ generation == currentGeneration }) else { return }
                if installed != generation {
                    decoder.reset()
                    decoder.config = config
                    installed = generation
                }
                decoder.push(data, generation: generation)
            }
        }
    }
}

struct FirstFrameTimer {
    private var began: CFTimeInterval?
    private var requested = false
    enum Action { case request, timeout, none }
    mutating func reset() { self = Self() }
    mutating func tick(waiting: Bool, now: CFTimeInterval) -> Action {
        guard waiting else {
            reset()
            return .none
        }
        guard let began else {
            self.began = now
            return .none
        }
        if now - began >= 10 { return .timeout }
        if now - began >= 3 && !requested {
            requested = true
            return .request
        }
        return .none
    }
}

// Binary Viewer Pipe v2 over inherited handles. Only the Go process owns
// peer credentials, signed frame tags, and input authorization.
final class Stream: @unchecked Sendable {
    private let process = Process()
    private let input = Pipe(), output = Pipe(), errors = Pipe()
    private let writer = BoundedQueue("landremote.commands", capacity: 48)
    private let lifecycle = NSLock()
    private var closing = false
    private var failureReason: String?
    private let drained = DispatchGroup()
    private var diagnostic = Data()
    private var isClosing: Bool {
        lifecycle.lock()
        defer { lifecycle.unlock() }
        return closing
    }
    private var lastKey = Date.distantPast
    var onCursor: ((CursorUpdate, Int) -> Void)?
    var onFrame: ((VideoFrame) -> Void)?
    var onState: ((String, Bool, Int) -> Void)?
    var onFailure: ((String) -> Void)?
    var onStats: ((LinkStats) -> Void)?

    func start(_ device: Device, mode: SessionMode, assist: AssistLaunch? = nil) throws {
        guard let path = Bundle.main.url(forAuxiliaryExecutable: "viewer-helper") else {
            throw CocoaError(.fileNoSuchFile)
        }
        process.executableURL = path
        let assisting = assist != nil
        let preference = UserDefaults.standard.string(forKey: "viewer.format") ?? "auto"
        let codec = assisting ? "h264" : VideoDecoder.offer(preference: preference, best: VideoDecoder.best)
        let launch = try ViewerLaunch(device: device, mode: mode, assist: assist, rate: LANQuality.selected, codec: codec)
        process.arguments = launch.arguments
        process.standardOutput = output
        process.standardInput = input
        process.standardError = errors
        try process.run()
        drained.enter()
        DispatchQueue.global(qos: .utility).async { [self] in
            defer { drained.leave() }
            while let bytes = try? errors.fileHandleForReading.read(upToCount: 4096), !bytes.isEmpty {
                diagnostic.append(bytes)
                if diagnostic.count > 8192 { diagnostic = Data(diagnostic.suffix(8192)) }
            }
        }
        writer.submit { [self, preamble = launch.preamble] in
            do { try input.fileHandleForWriting.write(contentsOf: preamble) } catch { stop("无法发送连接请求。") }
        }
        DispatchQueue.global(qos: .userInitiated).async { self.receive(assisting: assisting, offer: codec) }
    }

    private func write(_ kind: UInt16, _ object: [String: Any]) throws {
        let body = try JSONSerialization.data(withJSONObject: object)
        var size = UInt32(body.count).littleEndian
        var packet = withUnsafeBytes(of: &size) { Data($0) }
        var type = UInt32(kind).littleEndian
        withUnsafeBytes(of: &type) { packet.append(contentsOf: $0) }
        packet.append(body)
        try input.fileHandleForWriting.write(contentsOf: packet)
    }

    func send(_ kind: UInt16, _ object: [String: Any] = [:]) {
        lifecycle.lock()
        guard !closing else {
            lifecycle.unlock()
            return
        }
        let accepted = writer.submit { [self] in
            guard !isClosing else { return }
            do { try write(kind, object) } catch { stop("控制管道写入失败，请重试。") }
        }
        lifecycle.unlock()
        // Never silently drop a key-up, control message or receipt.
        if !accepted { stop("控制管道积压，已安全断开。请重试。") }
    }

    func keyframe() {
        lifecycle.lock()
        let due = !closing && Date().timeIntervalSince(lastKey) > 0.6
        if due { lastKey = Date() }
        lifecycle.unlock()
        if due { send(11) }
    }

    func stop(_ reason: String? = nil) {
        lifecycle.lock()
        guard !closing else {
            lifecycle.unlock()
            return
        }
        closing = true
        failureReason = reason
        lifecycle.unlock()
        writer.finish { [self] in
            defer { try? input.fileHandleForWriting.close() }
            do {
                try write(5, [:])
                try write(12, [:])
            } catch { if process.isRunning { process.terminate() } }
        }
        DispatchQueue.global().asyncAfter(deadline: .now() + 2) {
            if self.process.isRunning { self.process.terminate() }
        }
    }

    private func read(_ count: Int) -> Data? {
        var bytes = Data()
        while bytes.count < count {
            guard let next = try? output.fileHandleForReading.read(upToCount: count - bytes.count),
                !next.isEmpty
            else { return nil }
            bytes.append(next)
        }
        return bytes
    }

    private func receive(assisting: Bool, offer: String) {
        var generation = 0
        var previous = ""
        var authorized = false
        var config: VideoConfig?
        let decoder = VideoPump(
            frame: { [weak self] in self?.onFrame?($0) }, request: { [weak self] in self?.keyframe() },
            failure: { [weak self] in self?.stop($0) })
        var frames = 0
        var began = CACurrentMediaTime()
        while let header = read(8) {
            let n = Int(header.withUnsafeBytes { UInt32(littleEndian: $0.loadUnaligned(as: UInt32.self)) })
            let type = header.withUnsafeBytes {
                UInt32(littleEndian: $0.loadUnaligned(fromByteOffset: 4, as: UInt32.self))
            }
            guard n > 0, n <= 4_194_352, let body = read(n) else { break }
            autoreleasepool {
                if type == 30 {
                    guard let cfg = try? JSONDecoder().decode(VideoConfig.self, from: body) else {
                        self.stop()
                        return
                    }
                    config = nil
                    generation += 1
                    decoder.setGeneration(generation)
                    let ok = cfg.accepted(by: offer)
                    if ok { config = cfg }
                    onState?(previous, authorized, generation)
                    send(
                        32,
                        [
                            "configId": cfg.configId, "epoch": cfg.epoch, "ok": ok,
                            "reason": ok ? "" : "unsupported_format",
                        ])
                } else if type == 31 {
                    frames += 1
                    if let config, !decoder.push(body, config: config, generation: generation) { keyframe() }
                } else if type == 17, let update = try? JSONDecoder().decode(CursorUpdate.self, from: body) {
                    onCursor?(update, generation)
                } else if type == 18, let obj = try? JSONSerialization.jsonObject(with: body) as? [String: Any],
                    let phase = obj["phase"] as? String
                {
                    if phase != previous {
                        generation += 1
                        decoder.setGeneration(generation)
                        previous = phase
                        config = nil
                    }
                    authorized = (obj["controlAuthorized"] as? Bool) == true
                    onState?(phase, authorized, generation)
                } else if type == 20, var stats = try? JSONDecoder().decode(LinkStats.self, from: body) {
                    let now = CACurrentMediaTime()
                    stats.incoming = Int((Double(frames) / max(0.01, now - began)).rounded())
                    began = now
                    frames = 0
                    stats.actualFormat = config?.label ?? "协商中"
                    onStats?(stats)
                }
            }
        }
        stop()
        process.waitUntilExit()
        drained.wait()
        lifecycle.lock()
        let reason = failureReason
        lifecycle.unlock()
        if let reason {
            onFailure?(reason)
            return
        }
        onFailure?(Self.failureMessage(String(decoding: diagnostic, as: UTF8.self), assisting: assisting))
    }

    static func failureMessage(_ text: String, assisting: Bool) -> String {
        if assisting {
            if text.contains("viewer: assist_config") { return "请在设置中检查协助信令地址（wss://）和证书指纹，或使用带内置信令的版本。" }
            if text.contains("viewer: assist_invalid") { return "请检查伙伴的 9 位设备 ID 和 8 位验证码。" }
            if text.contains("viewer: assist_unavailable") { return "协助设备不可用。请核对设备 ID，并请伙伴开启「允许他人远程协助」。" }
            if text.contains("viewer: assist_unsupported") { return "此信令服务器未启用远程协助。请与伙伴改用支持协助的服务器。" }
            if text.contains("viewer: assist_rate") { return "协助请求过于频繁，请稍后重试。" }
            if text.contains("viewer: assist_auth") { return "协助验证失败。请向伙伴确认设备 ID 和最新验证码。" }
            if text.contains("viewer: assist_connection") { return "协助连接失败。请确认双方使用相同的信令服务器，且网络允许直连。" }
            return "远程协助已结束。如需再次连接，请向伙伴获取新的验证码。"
        }
        var message = "连接已结束。请确认 Windows 在线并允许共享桌面。"
        if text.contains("viewer: busy") { message = "Windows 正在共享或等待旧会话释放。请在被控端断开旧会话后重试。" }
        if text.contains("viewer: discovery") {
            message = "未发现局域网设备。请确认两端在同一局域网，Windows 已批准这台 Mac，且允许局域网发现。"
        }
        if text.contains("viewer: network") { message = "没有可用的局域网路由，请检查 Wi-Fi、以太网或 VPN。" }
        if text.contains("viewer: revoked") { message = "Windows 已撤销授权，请在被控端核对设备权限。" }
        if text.contains("viewer: state_busy") { message = "设备列表正在刷新或配对，请稍后重试。" }
        if text.contains("viewer: unpaired") { message = "配对记录已失效，请刷新设备列表。" }
        if text.contains("viewer: failed_auth") {
            message = "设备认证未通过。请在 Windows 核对设备身份及授权，不要自动重新配对。"
        }
        if text.contains("viewer: mode_mismatch") {
            message = "Windows 不接受当前控制方式。请先尝试只读观察，并在 Windows 核对控制权限。"
        }
        if text.contains("viewer: host_unavailable") {
            message = "被控端暂不可用。请在 Windows 检查服务状态、登录会话和设备审批。"
        }
        if text.contains("viewer: desktop_unavailable") {
            message = "当前 Windows 桌面不可共享，请在被控端确认桌面状态。"
        }
        if text.contains("viewer: reconnect_timeout") { message = "网络恢复超时，请确认两台电脑处于同一局域网后重试。" }
        return message
    }
}

// Keep the overlay out of hit testing, including its text and padding.
private final class StatusHUD: NSVisualEffectView {
    private let label = NSTextField(wrappingLabelWithString: "")
    var text: String {
        get { label.stringValue }
        set { label.stringValue = newValue }
    }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }

    override func viewDidChangeBackingProperties() {
        super.viewDidChangeBackingProperties()
        layer?.borderWidth = 1 / (window?.backingScaleFactor ?? 1)
    }

    func install(on canvas: NSView) {
        material = .hudWindow
        blendingMode = .withinWindow
        state = .active
        appearance = NSAppearance(named: .darkAqua)
        translatesAutoresizingMaskIntoConstraints = false
        canvas.addSubview(self)
        wantsLayer = true
        layer?.masksToBounds = true
        layer?.cornerRadius = Theme.cardRadius
        layer?.borderColor = Theme.glassBorder.cgColor
        layer?.borderWidth = 1 / (window?.backingScaleFactor ?? 1)
        layer?.backgroundColor = Theme.midnight.withAlphaComponent(0.76).cgColor

        text = "等待统计数据…"
        label.font = .monospacedSystemFont(ofSize: 12, weight: .medium)
        label.textColor = .white
        label.maximumNumberOfLines = 4
        label.translatesAutoresizingMaskIntoConstraints = false
        addSubview(label)
        NSLayoutConstraint.activate([
            leadingAnchor.constraint(equalTo: canvas.leadingAnchor, constant: 12),
            topAnchor.constraint(equalTo: canvas.topAnchor, constant: 12),
            trailingAnchor.constraint(lessThanOrEqualTo: canvas.trailingAnchor, constant: -12),
            label.leadingAnchor.constraint(equalTo: leadingAnchor, constant: 12),
            label.trailingAnchor.constraint(equalTo: trailingAnchor, constant: -12),
            label.topAnchor.constraint(equalTo: topAnchor, constant: 8),
            label.bottomAnchor.constraint(equalTo: bottomAnchor, constant: -8),
        ])
    }
}

struct CursorUpdate: Decodable, Sendable {
    let visible: Bool
    let width, height, hotX, hotY: Int
    let reset, inVideo: Bool?
    let system: Int?
    let rgba: Data?
    @MainActor func cursor() -> NSCursor {
        if reset == true { return .arrow }
        if !visible || inVideo == true {
            return NSCursor(image: NSImage(size: NSSize(width: 2, height: 2)), hotSpot: .zero)
        }
        if let bytes = rgba, (1...128).contains(width), (1...128).contains(height),
            (0..<width).contains(hotX), (0..<height).contains(hotY), bytes.count == width * height * 4,
            let rep = NSBitmapImageRep(
                bitmapDataPlanes: nil, pixelsWide: width, pixelsHigh: height, bitsPerSample: 8,
                samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
                bitmapFormat: .alphaNonpremultiplied, bytesPerRow: width * 4, bitsPerPixel: 32),
            let ptr = rep.bitmapData
        {
            bytes.copyBytes(to: ptr, count: bytes.count)
            let image = NSImage(size: NSSize(width: width, height: height))
            image.addRepresentation(rep)
            return NSCursor(image: image, hotSpot: NSPoint(x: hotX, y: hotY))
        }
        switch system {
        case 2: return .iBeam
        case 4: return .crosshair
        case 8: return .resizeLeftRight
        case 9: return .resizeUpDown
        case 10: return .openHand
        case 11: return .operationNotAllowed
        case 12: return .pointingHand
        default: return .arrow
        }
    }
}

// AppKit supplies aggregate flags plus device-dependent left/right masks
// (IOLLEvent.h). Some synthesized events only provide aggregate flags.
func modifierUsages(_ flags: NSEvent.ModifierFlags) -> Set<Int> {
    var down = Set<Int>()
    guard !flags.contains(.command) else { return down }
    let sides: [(NSEvent.ModifierFlags, UInt, UInt, Int)] = [
        (.control, 0x01, 0x2000, 224), (.shift, 0x02, 0x04, 225), (.option, 0x20, 0x40, 226),
    ]
    for (flag, left, right, usage) in sides where flags.contains(flag) {
        if flags.rawValue & left != 0 || flags.rawValue & right == 0 { down.insert(usage) }
        if flags.rawValue & right != 0 { down.insert(usage + 4) }
    }
    return down
}

final class Canvas: NSView {
    var cursorInfo: (() -> (NSRect, NSCursor)?)?
    override func resetCursorRects() {
        super.resetCursorRects()
        if let (rect, cursor) = cursorInfo?() { addCursorRect(rect, cursor: cursor) }
    }
    var event: ((NSEvent) -> Void)?
    var resize: (() -> Void)?
    override var acceptsFirstResponder: Bool { true }
    override func layout() {
        super.layout()
        resize?()
    }
    override func mouseMoved(with e: NSEvent) { event?(e) }
    override func mouseDragged(with e: NSEvent) { event?(e) }
    override func rightMouseDragged(with e: NSEvent) { event?(e) }
    override func otherMouseDragged(with e: NSEvent) { event?(e) }
    override func mouseDown(with e: NSEvent) { event?(e) }
    override func mouseUp(with e: NSEvent) { event?(e) }
    override func rightMouseDown(with e: NSEvent) { event?(e) }
    override func rightMouseUp(with e: NSEvent) { event?(e) }
    override func otherMouseDown(with e: NSEvent) { event?(e) }
    override func otherMouseUp(with e: NSEvent) { event?(e) }
    override func scrollWheel(with e: NSEvent) { event?(e) }
    override func keyDown(with e: NSEvent) { event?(e) }
    override func keyUp(with e: NSEvent) { event?(e) }
    override func flagsChanged(with e: NSEvent) { event?(e) }
}

// Bound frames retained across a busy UI thread. Keep a short burst rather
// than replacing every pending image when the network releases several at once.
final class PendingFrames {
    private let lock = NSLock()
    private var frames: [VideoFrame] = []
    func put(_ frame: VideoFrame) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        let notify = frames.isEmpty
        if frames.count >= 9 { frames.removeFirst() }
        frames.append(frame)
        return notify
    }
    func take() -> [VideoFrame] {
        lock.lock()
        defer { lock.unlock() }
        defer { frames = [] }
        return frames
    }
}

struct PlaybackClock {
    private var lastStamp: UInt32?
    private var origin = 0.0, offset = 0.0
    private var continuous = 0
    mutating func target(stamp: UInt32, arrival: Double, smooth: Bool) -> Double {
        let step = Double(stamp &- (lastStamp ?? stamp)) / 90000
        lastStamp = stamp
        if step <= 0 || step > 0.045 || abs(arrival - origin - offset) > 0.3 {
            continuous = 0
            origin = arrival
            offset = 0
            return arrival
        }
        offset += step
        origin = min(origin + step * 0.001, arrival - offset)
        continuous += 1
        // During screen sharing or video, absorb periodic 80 ms Wi-Fi gaps.
        // The interactive path never delays the first frame of a burst.
        return smooth ? origin + offset + min(0.086, Double(continuous) * 0.004) : arrival
    }
}

@MainActor
final class Viewer: NSObject, NSWindowDelegate, ViewerWindow {
    private let window: NSWindow
    private let canvas = Canvas()
    private var remoteCursor: NSCursor?
    private let hint = NSTextField(wrappingLabelWithString: "正在查找已配对的 Windows 电脑…")
    private let metal = CAMetalLayer()
    private let gpu: MTLCommandQueue
    private let ci: CIContext
    private let stream = Stream()
    private let name: String
    private let observe: Bool
    private let assisting: Bool
    private var timer: Timer?
    private var firstFrame = FirstFrameTimer()
    private var presented = false
    private var current: VideoFrame?
    private var last: VideoFrame?
    private var generation = 0
    private var focusGeneration = 0
    private var connected = false, authorized = false, ended = false
    private var keys = Set<Int>(), buttons = Set<Int>()
    private var modifiers = Set<Int>()
    private var trackingMenu = false
    private var fps = 0
    private var peakFPS = 0
    private var codecLabel = ""
    private var latestMove: [String: Any]?
    private var sendMove: DispatchWorkItem?
    private var lastMove = 0.0
    private let hud = StatusHUD(frame: .zero)
    private let hudButton = NSButton(title: "状态", target: nil, action: nil)
    private let hudItem = NSMenuItem(title: "状态统计", action: nil, keyEquivalent: "")
    private var hudMonitor: Any?
    private let quality = NSPopUpButton()
    private let interactiveItem = NSMenuItem(title: "交互", action: nil, keyEquivalent: "")
    private let smoothItem = NSMenuItem(title: "平稳", action: nil, keyEquivalent: "")
    private var smooth = UserDefaults.standard.bool(forKey: "viewer.smooth")
    private var pending: [(frame: VideoFrame, due: Double)] = []
    private var clock = PlaybackClock()
    private var nextDraw = 0.0
    private var scheduled: DispatchWorkItem?
    private var focusFloor = 0.0
    private var queueDrops = 0
    private var unavailableSwaps = 0
    private var activity: NSObjectProtocol?

    private var scaleMatched = false
    private var latencies: [Double] = []
    private var rtt = ""
    private let colorSpace = CGColorSpace(name: CGColorSpace.sRGB)!

    private var scrollX = 0.0, scrollY = 0.0
    var closed: (() -> Void)?
    var connectionChanged: ((Bool) -> Void)?
    var disconnected: (() -> Void)?
    var hasEnded: Bool { ended }
    var deviceID: String

    init?(_ device: Device, mode: SessionMode, assist: AssistLaunch? = nil) {
        guard let gpuDevice = MTLCreateSystemDefaultDevice(), let q = gpuDevice.makeCommandQueue() else {
            return nil
        }
        gpu = q
        ci = CIContext(mtlDevice: gpuDevice, options: [.cacheIntermediates: false])
        name = device.name
        deviceID = device.id
        self.observe = mode == .watch
        assisting = assist != nil
        let screen = NSScreen.main?.visibleFrame.size ?? CGSize(width: 1280, height: 800)
        let width = min(1280, screen.width * 0.84, screen.height * 1.42)
        window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: width, height: width * 9 / 16),
            styleMask: [.titled, .closable, .miniaturizable, .resizable], backing: .buffered, defer: false)
        super.init()
        let appearance = UserDefaults.standard.string(forKey: "ui.appearance") ?? "system"
        window.appearance = (Appearance(rawValue: appearance) ?? .system).appKit
        if assisting { hint.stringValue = "正在连接远程协助…" }
        window.contentMinSize = NSSize(width: 580, height: 270)
        window.title = name + " · 正在连接"
        window.isReleasedWhenClosed = false
        window.acceptsMouseMovedEvents = true
        window.backgroundColor = .black
        window.delegate = self
        metal.device = gpuDevice
        metal.pixelFormat = .bgra8Unorm
        metal.framebufferOnly = false
        metal.maximumDrawableCount = 2
        metal.displaySyncEnabled = !smooth
        metal.colorspace = colorSpace
        metal.contentsScale = NSScreen.main?.backingScaleFactor ?? 1
        metal.backgroundColor = NSColor.black.cgColor
        canvas.layer = metal
        canvas.wantsLayer = true
        window.contentView = canvas
        hint.textColor = .white
        hint.font = .systemFont(ofSize: 16, weight: .medium)
        hint.alignment = .center
        hint.translatesAutoresizingMaskIntoConstraints = false
        canvas.addSubview(hint)
        NSLayoutConstraint.activate([
            hint.centerXAnchor.constraint(equalTo: canvas.centerXAnchor),
            hint.centerYAnchor.constraint(equalTo: canvas.centerYAnchor),
            hint.widthAnchor.constraint(lessThanOrEqualTo: canvas.widthAnchor, multiplier: 0.8),
        ])
        installControls()
        canvas.cursorInfo = { [weak self] in
            guard let self, self.active, let f = self.last, let cursor = self.remoteCursor else { return nil }
            return (self.picture(f), cursor)
        }
        stream.onCursor = { [weak self] update, gen in
            DispatchQueue.main.async {
                guard let self, self.generation == gen, !self.ended else { return }
                self.remoteCursor = update.cursor()
                self.window.invalidateCursorRects(for: self.canvas)
            }
        }
        canvas.event = { [weak self] in self?.handle($0) }
        canvas.resize = { [weak self] in self?.redraw() }
        let mailbox = PendingFrames()
        activity = ProcessInfo.processInfo.beginActivity(
            options: [.userInitiated, .latencyCritical], reason: "Remote desktop viewing")
        stream.onFrame = { [weak self] f in
            if mailbox.put(f) {
                DispatchQueue.main.async {
                    self?.enqueue(mailbox.take())
                }
            }
        }
        stream.onState = { [weak self] phase, auth, gen in
            DispatchQueue.main.async { self?.state(phase, auth, gen) }
        }
        stream.onStats = { [weak self] stats in
            DispatchQueue.main.async { self?.updateStats(stats) }
        }
        stream.onFailure = { [weak self] text in DispatchQueue.main.async { self?.failure(text) } }
        window.center()
        show()
        let nc = NotificationCenter.default
        nc.addObserver(
            self, selector: #selector(appExiting), name: NSApplication.willTerminateNotification, object: nil)
        nc.addObserver(
            self, selector: #selector(menuStart), name: NSMenu.didBeginTrackingNotification, object: nil)
        nc.addObserver(self, selector: #selector(menuEnd), name: NSMenu.didEndTrackingNotification, object: nil)
        timer = Timer.scheduledTimer(withTimeInterval: 0.16, repeats: true) { [weak self] _ in
            Task { @MainActor in self?.heartbeat() }
        }
        do {
            try stream.start(device, mode: mode, assist: assist)
        } catch ViewerLaunch.Invalid.invite {
            failure("请检查伙伴的 9 位设备 ID 和 8 位验证码。")
        } catch ViewerLaunch.Invalid.signal {
            failure("协助信令配置过长，请检查服务器地址和证书指纹。")
        } catch {
            failure("无法启动视频助手，请检查应用包。")
        }
    }

    private func resetPlayback() {
        pending.removeAll()
        scheduled?.cancel()
        scheduled = nil
        nextDraw = 0
        clock = PlaybackClock()
    }
    private func enqueue(_ batch: [VideoFrame]) {
        guard !ended, connected, visible else { return }
        for f in batch where f.generation == generation && f.arrived >= focusFloor {
            let due = clock.target(stamp: f.stamp, arrival: f.arrived, smooth: smooth)
            pending.append((f, due))
        }
        let limit = smooth ? 9 : 5
        if pending.count > limit {
            queueDrops += pending.count - limit
            pending.removeFirst(pending.count - limit)
        }
        if scheduled == nil { drain() }
    }
    private func drain() {
        guard !pending.isEmpty, !ended, connected, visible else { return }
        let now = CACurrentMediaTime()
        let tolerance = smooth ? 0.020 : 0.056
        while pending.count > 1 && now - pending.first!.due > tolerance {
            pending.removeFirst()
            queueDrops += 1
        }
        let due = max(pending.first!.due, nextDraw)
        if due > now + 0.00025 {
            let task = DispatchWorkItem { [weak self] in
                self?.scheduled = nil
                self?.drain()
            }
            scheduled = task
            DispatchQueue.main.asyncAfter(deadline: .now() + (due - now), execute: task)
            return
        }
        let next = pending.removeFirst()
        nextDraw = now + (smooth ? 0.011 : 0.0115)
        draw(next.frame)
        if !pending.isEmpty && scheduled == nil { drain() }
    }
    private func updatePacingChecks() {
        interactiveItem.state = smooth ? .off : .on
        smoothItem.state = smooth ? .on : .off
    }
    @objc private func switchPacing(_ sender: NSMenuItem) {
        let wantsSmooth = sender === smoothItem
        guard wantsSmooth != smooth else { return }
        smooth = wantsSmooth
        metal.displaySyncEnabled = !smooth
        updatePacingChecks()
        resetPlayback()
        resume()
    }
    private func makeViewMenu() -> NSPopUpButton {
        let button = NSPopUpButton(frame: .zero, pullsDown: true)
        button.controlSize = .small
        button.addItem(withTitle: "视图")
        interactiveItem.toolTip = "优先降低键鼠操作延迟。"
        smoothItem.toolTip = "通过短缓冲吸收 Wi-Fi 抖动。"
        for item in [interactiveItem, smoothItem] {
            item.target = self
            item.action = #selector(switchPacing(_:))
            button.menu?.addItem(item)
        }
        updatePacingChecks()
        button.menu?.addItem(.separator())
        let native = NSMenuItem(title: "原始像素", action: #selector(matchPixels), keyEquivalent: "")
        native.toolTip = "按屏幕实际像素匹配窗口。屏幕空间不足时缩小到可用尺寸。"
        native.target = self
        button.menu?.addItem(native)
        hudItem.target = self
        hudItem.action = #selector(toggleHUD)
        button.menu?.addItem(hudItem)
        return button
    }
    private func installControls() {
        for (rate, label) in LANQuality.choices {
            quality.addItem(withTitle: label)
            quality.lastItem?.tag = rate
        }
        quality.selectItem(withTag: LANQuality.selected)
        quality.target = self
        quality.action = #selector(changeQuality)
        quality.controlSize = .small
        quality.toolTip = "动态调整 Windows 目标码率，目标帧率 60 fps"
        hudButton.target = self
        hudButton.action = #selector(toggleHUD)
        hudButton.setButtonType(.toggle)
        hudButton.controlSize = .small
        hudButton.toolTip = "显示或隐藏状态浮层（⌥⌘H）"
        hudButton.setAccessibilityLabel("状态浮层")
        // Assistance uses a fixed H.264 stream without paired media controls.
        let tools = NSStackView(views: [hudButton, makeViewMenu()])
        if !assisting { tools.insertArrangedSubview(quality, at: 0) }
        tools.spacing = 5
        tools.edgeInsets = NSEdgeInsets(top: 0, left: 2, bottom: 0, right: 10)
        tools.setFrameSize(NSSize(width: tools.fittingSize.width, height: 26))
        let accessory = NSTitlebarAccessoryViewController()
        accessory.layoutAttribute = .right
        accessory.view = tools
        window.addTitlebarAccessoryViewController(accessory)
        hud.install(on: canvas)
        setHUD(UserDefaults.standard.bool(forKey: "viewer.hud"))
        // Intercept before AppKit's Hide Others shortcut, only in the active viewer.
        hudMonitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
            guard let self, self.window.isKeyWindow, !self.ended,
                event.modifierFlags.intersection([.option, .command, .control, .shift]) == [.option, .command],
                event.charactersIgnoringModifiers?.lowercased() == "h"
            else { return event }
            if !event.isARepeat { self.toggleHUD() }
            return nil
        }
    }

    @objc private func changeQuality() {
        guard !assisting, let rate = quality.selectedItem?.tag else { return }
        UserDefaults.standard.set(rate, forKey: "viewer.lan.rate")
        stream.send(
            13,
            [
                "bitrateMbps": rate, "fpsCap": 60, "encoderMode": "auto", "audioBitrateKbps": 128,
                "audioJitterMode": "balanced",
            ])
        resume()
    }
    private func setHUD(_ shown: Bool) {
        hud.isHidden = !shown
        hudButton.state = shown ? .on : .off
        hudItem.state = hudButton.state
    }
    @objc private func toggleHUD() {
        guard !ended else { return }
        setHUD(hud.isHidden)
        if window.firstResponder !== canvas { window.makeFirstResponder(canvas) }
    }
    @objc private func matchPixels() {
        guard let f = current else { return }
        resizeForPixels(f)
        resume()
    }
    private func resizeForPixels(_ f: VideoFrame) {
        guard !window.styleMask.contains(.fullScreen), let screen = window.screen else { return }
        let limit = window.contentRect(forFrameRect: screen.visibleFrame)
        let scale = min(
            1 / window.backingScaleFactor, limit.width / CGFloat(f.width), limit.height / CGFloat(f.height))
        let content = NSSize(width: floor(CGFloat(f.width) * scale), height: floor(CGFloat(f.height) * scale))
        guard content.width >= window.contentMinSize.width, content.height >= window.contentMinSize.height
        else { return }
        var frame = window.frameRect(forContentRect: NSRect(origin: .zero, size: content))
        frame.origin = NSPoint(
            x: floor(screen.visibleFrame.midX - frame.width / 2),
            y: floor(screen.visibleFrame.midY - frame.height / 2))
        window.setFrame(frame, display: true)
    }
    private func updateStats(_ stats: LinkStats) {
        guard connected, !ended else { return }
        fps = stats.displayFPS
        peakFPS = max(peakFPS, fps)
        codecLabel = stats.actualFormat
        rtt = stats.rttMs > 0 ? "  RTT " + stats.roundTrip : ""
        var renderMS: Double?
        if !latencies.isEmpty {
            renderMS = latencies.sorted()[latencies.count / 2]
            latencies.removeAll(keepingCapacity: true)
        }
        hud.text = stats.hudText(
            peakFPS: peakFPS, renderMS: renderMS, queueDrops: queueDrops, unavailableSwaps: unavailableSwaps)
        title()
    }

    func show() {
        NSApp.activate(ignoringOtherApps: true)
        window.makeKeyAndOrderFront(nil)
        window.makeFirstResponder(canvas)
    }
    func close() { window.close() }
    private var visible: Bool {
        window.isVisible && !window.isMiniaturized && window.occlusionState.contains(.visible)
    }
    private var focused: Bool {
        visible && window.isKeyWindow && NSApp.isActive && !trackingMenu && window.firstResponder === canvas
    }
    private var active: Bool {
        focused && authorized && !observe && connected && last?.tagged == true && !ended
    }

    private func title() {
        guard !ended, connected else { return }
        let mode: String
        if observe {
            mode = "只读观察"
        } else if !authorized {
            mode = "仅观看 · Windows 未授权键鼠"
        } else if !focused {
            mode = "输入暂停 · 点击窗口激活"
        } else if active {
            mode = "键鼠控制"
        } else {
            mode = "等待 Windows 授权帧"
        }
        let size = current.map { "   \($0.width) × \($0.height)   \(codecLabel)   \(fps) fps\(rtt)" } ?? ""
        let next = "\(name)   ·   \(mode)\(size)"
        if window.title != next { window.title = next }
    }
    private func endActivity() {
        if let activity {
            ProcessInfo.processInfo.endActivity(activity)
            self.activity = nil
        }
    }
    func windowWillClose(_ n: Notification) {
        endActivity()
        timer?.invalidate()
        if let hudMonitor {
            NSEvent.removeMonitor(hudMonitor)
            self.hudMonitor = nil
        }
        NotificationCenter.default.removeObserver(self)
        if !ended {
            clear()
            stream.stop()
        }
        ended = true
        closed?()
    }
    func windowDidResignKey(_ n: Notification) { clear() }
    func windowWillEnterFullScreen(_ n: Notification) { clear() }
    func windowDidEnterFullScreen(_ n: Notification) { resume() }
    func windowWillExitFullScreen(_ n: Notification) { clear() }
    func windowDidExitFullScreen(_ n: Notification) { resume() }
    func windowDidBecomeKey(_ n: Notification) { resume() }
    func windowDidMiniaturize(_ n: Notification) { clear() }
    func windowDidChangeOcclusionState(_ n: Notification) { if visible { resume() } else { clear() } }
    func windowDidChangeBackingProperties(_ n: Notification) { redraw() }
    @objc private func appExiting() {
        if !ended {
            clear()
            stream.stop()
        }
    }
    @objc private func menuStart() {
        trackingMenu = true
        clear()
    }
    @objc private func menuEnd() {
        trackingMenu = false
        resume()
    }

    private func resume() {
        guard connected, !ended else { return }
        focusFloor = CACurrentMediaTime()
        resetPlayback()
        window.makeFirstResponder(canvas)
        stream.keyframe()
        title()
    }
    private func clear() {
        focusGeneration += 1
        focusFloor = CACurrentMediaTime()
        resetPlayback()
        sendMove?.cancel()
        sendMove = nil
        latestMove = nil
        keys.removeAll()
        modifiers.removeAll()
        buttons.removeAll()
        last = nil
        window.invalidateCursorRects(for: canvas)
        scrollX = 0
        scrollY = 0
        if connected && !ended { stream.send(5) }
        title()
    }
    private func state(_ phase: String, _ auth: Bool, _ gen: Int) {
        guard !ended else { return }
        if generation != gen || (authorized && !auth) {
            clear()
            generation = gen
            current = nil
            remoteCursor = nil
            firstFrame.reset()
            presented = false
            hud.text = "等待统计数据…"
            fps = 0
            codecLabel = ""
            rtt = ""
            latencies.removeAll(keepingCapacity: true)
        }
        let wasConnected = connected
        connected = phase == "connected"
        authorized = auth
        if connected != wasConnected { connectionChanged?(connected) }
        if !connected {
            hint.isHidden = false
            let connecting = assisting ? "正在连接远程协助…" : "正在连接 Windows…"
            hint.stringValue = phase == "reconnecting" ? "网络中断，正在重新连接…" : connecting
            window.title = name + " · " + hint.stringValue
        } else if current == nil {
            hint.stringValue = "正在等待首帧…"
        }
        title()
    }
    private func failure(_ text: String) {
        endActivity()
        guard !ended else { return }
        clear()
        ended = true
        setHUD(false)
        hudButton.isEnabled = false
        stream.stop()
        timer?.invalidate()
        hint.stringValue = text
        hint.isHidden = false
        hint.drawsBackground = true
        hint.backgroundColor = .black
        window.title = name + " · 已断开（回到工作台重试）"
        disconnected?()
    }
    private func heartbeat() {
        switch firstFrame.tick(waiting: connected && visible && !ended && !presented, now: CACurrentMediaTime())
        {
        case .request: stream.keyframe()
        case .timeout:
            failure(assisting ? "首帧显示超时。请检查直连网络并重新发起协助。" : "首帧显示超时。请重试或切换到兼容 H.264。")
            return
        case .none: break
        }
        if let last, focused, connected, !ended {
            stream.send(33, last.receipt(active: true))
        } else if last != nil {
            clear()
        }
    }

    private func picture(_ f: VideoFrame) -> CGRect {
        let size = CGSize(width: f.width, height: f.height)
        let scale = min(canvas.bounds.width / size.width, canvas.bounds.height / size.height)
        let w = size.width * scale
        let h = size.height * scale
        return CGRect(x: (canvas.bounds.width - w) / 2, y: (canvas.bounds.height - h) / 2, width: w, height: h)
    }
    private func redraw() { if let current { draw(current, refresh: true) } }
    private func draw(_ f: VideoFrame, refresh: Bool = false) {
        guard !ended, connected, f.generation == generation, visible else { return }
        if !scaleMatched && !refresh {
            scaleMatched = true
            resizeForPixels(f)
        }
        if metal.contentsScale != window.backingScaleFactor { metal.contentsScale = window.backingScaleFactor }
        let size = canvas.convertToBacking(canvas.bounds).size
        guard size.width > 0, size.height > 0 else { return }
        if metal.drawableSize != size { metal.drawableSize = size }
        guard let drawable = metal.nextDrawable(), let buffer = gpu.makeCommandBuffer() else { return }
        let w = CGFloat(drawable.texture.width)
        let h = CGFloat(drawable.texture.height)
        let image = CIImage(cvPixelBuffer: f.pixel)
        let scale = min(w / image.extent.width, h / image.extent.height)
        let fit: CIImage
        if abs(scale - 1) < 0.0001 {
            fit = image
        } else {
            fit = image.applyingFilter(
                "CILanczosScaleTransform", parameters: [kCIInputScaleKey: scale, kCIInputAspectRatioKey: 1.0]
            )
            .applyingFilter("CISharpenLuminance", parameters: [kCIInputSharpnessKey: 0.25])
        }
        let output = fit.transformed(
            by: .init(translationX: floor((w - fit.extent.width) / 2), y: floor((h - fit.extent.height) / 2))
        )
        .composited(over: CIImage(color: .black))
        ci.render(
            output, to: drawable.texture, commandBuffer: buffer,
            bounds: CGRect(x: 0, y: 0, width: w, height: h),
            colorSpace: colorSpace)
        let focus = focusGeneration
        let wasFocused = focused
        if !refresh {
            current = f
            drawable.addPresentedHandler { [weak self] d in
                let presented = d.presentedTime
                guard presented > 0 else {
                    DispatchQueue.main.async { self?.unavailableSwaps += 1 }
                    return
                }
                DispatchQueue.main.async {
                    guard let self, !self.ended, self.connected, self.generation == f.generation, self.visible,
                        self.focusGeneration == focus, f.seq > (self.last?.seq ?? 0)
                    else { return }
                    let latency = 1000 * (presented - f.arrived)
                    if latency >= 0 && latency < 5000 && self.latencies.count < 240 {
                        self.latencies.append(latency)
                    }
                    let owns = self.focused && wasFocused
                    self.presented = true
                    self.hint.isHidden = true
                    if owns {
                        if !f.tagged && self.last?.tagged == true {
                            self.keys.removeAll()
                            self.buttons.removeAll()
                            self.modifiers.removeAll()
                        }
                        let changed =
                            self.last?.tagged != f.tagged || self.last?.width != f.width
                            || self.last?.height != f.height
                        self.last = f
                        if changed { self.window.invalidateCursorRects(for: self.canvas) }
                    }
                    self.stream.send(33, f.receipt(active: owns))
                    self.title()
                }
            }
        }
        buffer.present(drawable)
        buffer.commit()
    }

    // macOS virtual key codes -> USB HID keyboard usages. Command shortcuts
    // remain local. Physical Control and Option are remote Ctrl and Alt.
    static let usages: [UInt16: Int] = [
        0: 4, 1: 22, 2: 7, 3: 9, 4: 11, 5: 10, 6: 29, 7: 27, 8: 6, 9: 25, 10: 100, 11: 5,
        12: 20, 13: 26, 14: 8, 15: 21, 16: 28, 17: 23, 18: 30, 19: 31, 20: 32, 21: 33, 22: 35, 23: 34,
        24: 46, 25: 38, 26: 36, 27: 45, 28: 37, 29: 39, 30: 48, 31: 18, 32: 24, 33: 47, 34: 12,
        35: 19, 36: 40, 37: 15, 38: 13, 39: 52, 40: 14, 41: 51, 42: 49, 43: 54, 44: 56, 45: 17,
        46: 16, 47: 55, 48: 43, 49: 44, 50: 53, 51: 42, 53: 41, 65: 99, 67: 85, 69: 87, 75: 84,
        76: 88, 78: 86, 82: 98, 83: 89, 84: 90, 85: 91, 86: 92, 87: 93, 88: 94, 89: 95, 91: 96, 92: 97,
        96: 62, 97: 63, 98: 64, 99: 60, 100: 65, 101: 66, 103: 68, 109: 67, 111: 69, 114: 73,
        115: 74, 116: 75, 117: 76, 118: 61, 119: 77, 120: 59, 121: 78, 122: 58, 123: 80, 124: 79, 125: 81,
        126: 82,
    ]
    // Coalesce motion only. Never discard the final position or reorder a
    // key, click, wheel or drag edge relative to the last pointer sample.
    private func flushMove() {
        sendMove?.cancel()
        sendMove = nil
        guard let move = latestMove else { return }
        latestMove = nil
        if active {
            lastMove = CACurrentMediaTime()
            stream.send(4, move)
        }
    }
    private func queueMove(_ move: [String: Any]) {
        latestMove = move
        let delay = 1.0 / 240.0 - (CACurrentMediaTime() - lastMove)
        if delay <= 0 {
            flushMove()
            return
        }
        guard sendMove == nil else { return }
        let task = DispatchWorkItem { [weak self] in self?.flushMove() }
        sendMove = task
        DispatchQueue.main.asyncAfter(deadline: .now() + delay, execute: task)
    }
    private func key(_ usage: Int, _ down: Bool) {
        flushMove()
        stream.send(3, ["usage": usage, "down": down])
    }
    private func handle(_ e: NSEvent) {
        guard active, let frame = last else { return }
        let flags = e.modifierFlags
        let down = modifierUsages(flags)
        for usage in modifiers.subtracting(down).sorted() { key(usage, false) }
        for usage in down.subtracting(modifiers).sorted() { key(usage, true) }
        modifiers = down
        if e.type == .flagsChanged || e.type == .keyDown || e.type == .keyUp {
            guard let code = Self.usages[e.keyCode] else { return }
            if e.type == .keyUp {
                if keys.remove(code) != nil { key(code, false) }
            } else if e.type == .keyDown && !flags.contains(.command) && !e.isARepeat
                && keys.insert(code).inserted
            {
                key(code, true)
            }
            return
        }
        let rect = picture(frame)
        let p = canvas.convert(e.locationInWindow, from: nil)
        guard rect.width > 0, rect.height > 0, rect.contains(p) || !buttons.isEmpty else { return }
        let x = min(1, max(0, (p.x - rect.minX) / rect.width))
        let y = min(
            1, max(0, canvas.isFlipped ? (p.y - rect.minY) / rect.height : (rect.maxY - p.y) / rect.height))
        var body: [String: Any] = ["x": Double(x), "y": Double(y)]
        switch e.type {
        case .leftMouseDown, .leftMouseUp, .rightMouseDown, .rightMouseUp, .otherMouseDown, .otherMouseUp:
            let button = e.buttonNumber + 1
            guard (1...5).contains(button) else { return }
            let down = [.leftMouseDown, .rightMouseDown, .otherMouseDown].contains(e.type)
            if down { buttons.insert(button) } else if buttons.remove(button) == nil { return }
            body["kind"] = "button"
            body["button"] = button
            body["down"] = down
        case .scrollWheel:
            let scale: Double = e.hasPreciseScrollingDeltas ? 3 : 120
            scrollX -= Double(e.scrollingDeltaX) * scale
            scrollY += Double(e.scrollingDeltaY) * scale
            let dx = Int(scrollX)
            let dy = Int(scrollY)
            scrollX -= Double(dx)
            scrollY -= Double(dy)
            guard dx != 0 || dy != 0 else { return }
            body["kind"] = "wheel"
            body["wheelX"] = min(1200, max(-1200, dx))
            body["wheelY"] = min(1200, max(-1200, dy))
        default:
            body["kind"] = "move"
            queueMove(body)
            return
        }
        flushMove()
        stream.send(4, body)
    }
}
