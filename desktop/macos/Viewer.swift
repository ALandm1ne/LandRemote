import AppKit
import CoreImage
import Metal
import QuartzCore

enum LANQuality {
    static let choices = [(20, "流畅 20 Mbps"), (40, "高清 ≤40 Mbps"), (65, "超清 65 Mbps"), (0, "自动码率")]
    static var selected: Int {
        let n = UserDefaults.standard.object(forKey: "viewer.lan.rate") as? Int ?? 40
        return choices.contains(where: { $0.0 == n }) ? n : 40
    }
}

struct LinkStats: Decodable {
    let fps, bitrateKbps, rttMs: Double
    let effectiveFpsCap, requestedFpsCap, requestedBitrateMbps, droppedFrames, pipeDrops: Int
    let capturePath: String
    var incoming = 0
    var actualFormat = ""
    enum CodingKeys: String, CodingKey {
        case fps, bitrateKbps, rttMs, effectiveFpsCap, requestedFpsCap, requestedBitrateMbps, droppedFrames,
            pipeDrops, capturePath
    }
}

// Binary Viewer Pipe v2 over inherited handles. Only the Go process owns
// peer credentials, signed frame tags, and input authorization.
final class Stream {
    private let process = Process()
    private let input = Pipe(), output = Pipe(), errors = Pipe()
    private let writer = DispatchQueue(label: "landremote.commands", qos: .userInteractive)
    private var lastKey = Date.distantPast
    var onFrame: ((VideoFrame) -> Void)?
    var onState: ((String, Bool, Int) -> Void)?
    var onFailure: ((String) -> Void)?
    var onStats: ((LinkStats) -> Void)?

    func start(_ device: Device, observe: Bool) throws {
        guard let path = Bundle.main.url(forAuxiliaryExecutable: "viewer-helper") else {
            throw CocoaError(.fileNoSuchFile)
        }
        process.executableURL = path
        let preference = UserDefaults.standard.string(forKey: "viewer.format") ?? "auto"
        let best = VideoDecoder.best
        let codec = preference == "h264" ? "h264" : (preference == "hevc" && best == "hevc444" ? "hevc" : best)
        process.arguments = [observe ? "watch" : "control", String(LANQuality.selected), codec]
        process.standardOutput = output
        process.standardInput = input
        process.standardError = errors
        try process.run()
        try input.fileHandleForWriting.write(contentsOf: Data(device.id.utf8))
        DispatchQueue.global(qos: .userInitiated).async { self.receive() }
    }

    func send(_ kind: UInt16, _ object: [String: Any] = [:]) {
        writer.async {
            guard let body = try? JSONSerialization.data(withJSONObject: object) else { return }
            var size = UInt32(body.count).littleEndian
            var packet = withUnsafeBytes(of: &size) { Data($0) }
            var type = UInt32(kind).littleEndian
            withUnsafeBytes(of: &type) { packet.append(contentsOf: $0) }
            packet.append(body)
            try? self.input.fileHandleForWriting.write(contentsOf: packet)
        }
    }

    func keyframe() {
        writer.async {
            if Date().timeIntervalSince(self.lastKey) > 0.6 {
                self.lastKey = Date()
                self.send(11)
            }
        }
    }

    func stop() {
        send(5)
        send(12)
        writer.async { try? self.input.fileHandleForWriting.close() }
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

    private func receive() {
        var generation = 0
        var previous = ""
        var authorized = false
        let decoder = VideoDecoder()
        decoder.output = { [weak self] in self?.onFrame?($0) }
        decoder.requestKey = { [weak self] in self?.keyframe() }
        decoder.error = { [weak self] text in
            self?.onFailure?(text)
            self?.stop()
        }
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
                    decoder.reset()
                    generation += 1
                    let ok =
                        cfg.supported
                        && (!cfg.hevc
                            || (VideoDecoder.best != "h264"
                                && (cfg.chroma != "4:4:4" || VideoDecoder.best == "hevc444")))
                    if ok { decoder.config = cfg }
                    onState?(previous, authorized, generation)
                    send(
                        32,
                        [
                            "configId": cfg.configId, "epoch": cfg.epoch, "ok": ok,
                            "reason": ok ? "" : "unsupported_format",
                        ])
                } else if type == 31 {
                    frames += 1
                    decoder.push(body, generation: generation)
                } else if type == 18, let obj = try? JSONSerialization.jsonObject(with: body) as? [String: Any],
                    let phase = obj["phase"] as? String
                {
                    if phase != previous {
                        generation += 1
                        previous = phase
                        decoder.reset()
                    }
                    authorized = (obj["controlAuthorized"] as? Bool) == true
                    onState?(phase, authorized, generation)
                } else if type == 20, var stats = try? JSONDecoder().decode(LinkStats.self, from: body) {
                    let now = CACurrentMediaTime()
                    stats.incoming = Int((Double(frames) / max(0.01, now - began)).rounded())
                    began = now
                    frames = 0
                    stats.actualFormat = decoder.config?.label ?? "协商中"
                    onStats?(stats)
                }
            }
        }
        process.waitUntilExit()
        let text = String(data: errors.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
        var message = "连接已结束。请确认 Windows 在线并允许共享桌面。"
        if text.contains("viewer: busy") { message = "Windows 正在共享或等待旧会话释放。请在被控端断开旧会话后重试。" }
        if text.contains("viewer: discovery") {
            message = "未发现局域网设备。请确认两端在同一局域网，Windows 已批准这台 Mac，且允许局域网发现。"
        }
        if text.contains("viewer: network") { message = "没有可用的局域网路由，请检查 Wi-Fi、以太网或 VPN。" }
        if text.contains("viewer: revoked") { message = "Windows 已撤销授权，请在被控端核对设备权限。" }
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
        onFailure?(message)
    }
}

final class Readout: NSTextField {
    override func hitTest(_ point: NSPoint) -> NSView? { nil }
}

final class Canvas: NSView {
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
final class Viewer: NSObject, NSWindowDelegate {
    private let window: NSWindow
    private let canvas = Canvas()
    private let hint = NSTextField(wrappingLabelWithString: "正在查找已配对的 Windows 电脑…")
    private let metal = CAMetalLayer()
    private let gpu: MTLCommandQueue
    private let ci: CIContext
    private let stream = Stream()
    private let name: String
    private let observe: Bool
    private var timer: Timer?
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
    private let statsLabel = Readout(labelWithString: "")
    private let quality = NSPopUpButton()
    private var smooth = false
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
    private var renderMS: Double?
    private var rtt = ""
    private let colorSpace = CGColorSpace(name: CGColorSpace.sRGB)!

    private var scrollX = 0.0, scrollY = 0.0
    var closed: (() -> Void)?
    var hasEnded: Bool { ended }
    var deviceID: String

    init?(_ device: Device, observe: Bool) {
        guard let gpuDevice = MTLCreateSystemDefaultDevice(), let q = gpuDevice.makeCommandQueue() else {
            return nil
        }
        gpu = q
        ci = CIContext(mtlDevice: gpuDevice, options: [.cacheIntermediates: false])
        name = device.name
        deviceID = device.id
        self.observe = observe
        smooth = observe
        let screen = NSScreen.main?.visibleFrame.size ?? CGSize(width: 1280, height: 800)
        let width = min(1280, screen.width * 0.84, screen.height * 1.42)
        window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: width, height: width * 9 / 16),
            styleMask: [.titled, .closable, .miniaturizable, .resizable], backing: .buffered, defer: false)
        super.init()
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
        canvas.event = { [weak self] in self?.handle($0) }
        canvas.resize = { [weak self] in self?.redraw() }
        let mailbox = PendingFrames()
        activity = ProcessInfo.processInfo.beginActivity(
            options: [.userInitiated, .latencyCritical], reason: "Interactive LAN desktop viewing")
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
        do { try stream.start(device, observe: observe) } catch { failure("无法启动视频助手，请检查应用包。") }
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
    @objc private func switchPacing(_ sender: NSButton) {
        smooth.toggle()
        metal.displaySyncEnabled = !smooth
        sender.title = smooth ? "平稳" : "交互"
        resetPlayback()
        resume()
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
        let native = NSButton(title: "原始像素", target: self, action: #selector(matchPixels))
        let data = NSButton(title: "统计", target: self, action: #selector(toggleData))
        native.toolTip = "按屏幕实际像素匹配窗口。屏幕空间不足时放大到可用尺寸。"
        let pacing = NSButton(title: smooth ? "平稳" : "交互", target: self, action: #selector(switchPacing(_:)))
        pacing.toolTip = "点击切换。交互优先降低延迟，平稳通过短缓冲吸收 Wi-Fi 抖动。"
        for control in [native, data, pacing] {
            control.controlSize = .small
            control.bezelStyle = .rounded
        }
        let tools = NSStackView(views: [quality, pacing, native, data])
        tools.spacing = 5
        tools.edgeInsets = NSEdgeInsets(top: 0, left: 2, bottom: 0, right: 10)
        tools.setFrameSize(NSSize(width: tools.fittingSize.width, height: 26))
        let accessory = NSTitlebarAccessoryViewController()
        accessory.layoutAttribute = .right
        accessory.view = tools
        window.addTitlebarAccessoryViewController(accessory)
        statsLabel.isHidden = true
        statsLabel.font = NSFont.monospacedSystemFont(ofSize: 12, weight: .medium)
        statsLabel.textColor = .white
        statsLabel.drawsBackground = true
        statsLabel.backgroundColor = NSColor.black.withAlphaComponent(0.8)
        statsLabel.translatesAutoresizingMaskIntoConstraints = false
        statsLabel.maximumNumberOfLines = 4
        canvas.addSubview(statsLabel)
        NSLayoutConstraint.activate([
            statsLabel.leadingAnchor.constraint(equalTo: canvas.leadingAnchor, constant: 12),
            statsLabel.topAnchor.constraint(equalTo: canvas.topAnchor, constant: 12),
        ])
    }

    @objc private func changeQuality() {
        guard let rate = quality.selectedItem?.tag else { return }
        UserDefaults.standard.set(rate, forKey: "viewer.lan.rate")
        stream.send(
            13,
            [
                "bitrateMbps": rate, "fpsCap": 60, "encoderMode": "auto", "audioBitrateKbps": 128,
                "audioJitterMode": "balanced",
            ])
        resume()
    }
    @objc private func toggleData() {
        statsLabel.isHidden.toggle()
        resume()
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
        fps = Int(stats.fps.rounded())
        peakFPS = max(peakFPS, fps)
        codecLabel = stats.actualFormat
        rtt = stats.rttMs > 0 ? String(format: "  RTT %.0f ms", stats.rttMs) : ""
        renderMS = nil
        if !latencies.isEmpty {
            renderMS = latencies.sorted()[latencies.count / 2]
            latencies.removeAll(keepingCapacity: true)
        }
        let local = renderMS.map { String(format: "%.1f ms", $0) } ?? "—"
        let cap = stats.effectiveFpsCap > 0 ? String(stats.effectiveFpsCap) : "—"
        let target = stats.requestedBitrateMbps == 0 ? "自动" : "\(stats.requestedBitrateMbps) Mbps"
        let path = stats.capturePath.isEmpty ? "" : "  " + stats.capturePath
        let rate = String(format: "%.1f", stats.bitrateKbps / 1000)
        statsLabel.stringValue =
            "  收到 \(stats.incoming)   显示 \(fps)   峰值 \(peakFPS)   上限 \(cap) fps  \n  \(codecLabel)   \(rate) Mbps   目标 \(target)\(path)  \n  本机含缓冲 \(local)\(rtt)  \n  累计丢帧  上游 \(stats.droppedFrames)   管道 \(stats.pipeDrops)   调度 \(queueDrops)   未显示 \(unavailableSwaps)  "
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
        }
        connected = phase == "connected"
        authorized = auth
        if !connected {
            hint.isHidden = false
            hint.stringValue = phase == "reconnecting" ? "网络中断，正在重新连接…" : "正在连接 Windows…"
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
        timer?.invalidate()
        hint.stringValue = text
        hint.isHidden = false
        hint.drawsBackground = true
        hint.backgroundColor = .black
        window.title = name + " · 已断开（关闭后可重连）"
    }
    private func heartbeat() {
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
                    self.hint.isHidden = true
                    if owns {
                        if !f.tagged && self.last?.tagged == true {
                            self.keys.removeAll()
                            self.buttons.removeAll()
                            self.modifiers.removeAll()
                        }
                        self.last = f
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
        if e.type == .flagsChanged || e.type == .keyDown || e.type == .keyUp {
            for (flag, usage) in [(NSEvent.ModifierFlags.control, 224), (.shift, 225), (.option, 226)] {
                let down = flags.contains(flag) && !flags.contains(.command)
                if down != modifiers.contains(usage) {
                    if down { modifiers.insert(usage) } else { modifiers.remove(usage) }
                    key(usage, down)
                }
            }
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
