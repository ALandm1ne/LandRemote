import SwiftUI
import UIKit
import LandRemoteCore

/// One instance per WindowGroup root. Ownership passes only after the previous
/// controller and VT/GPU generation have both retired.
@MainActor final class SceneOwner: NSObject, ObservableObject {
    private static var lease: UUID?
    private let id = UUID()
    private var surface: UInt64 = 0
    private var thermal = ThermalBudget()
    @Published private(set) var control: DesktopControl?
    @Published private(set) var mode = SessionMode.readOnly
    private var monitor: NetworkObserver?
    private var session: ControllerSession?
    private var timer: Timer?
    private weak var canvas: RemoteCanvas?
    private let curtain = UIView()
    private var phase: ScenePhase = .inactive
    private var started = false

    @Published private(set) var busy = false
    @Published private(set) var retiring = false
    @Published private(set) var active = false
    @Published private(set) var status = "准备就绪"
    @Published private(set) var path = NetworkStatus()
    @Published private(set) var fps: UInt32 = 30
    @Published private(set) var requestedFPS = 0
    @Published private(set) var bitrate = 0
    @Published private(set) var sound = false
    @Published private(set) var audioUnavailable = false
    @Published private(set) var showHUD = false
    @Published private(set) var stats: SessionNetworkStats?
    @Published private(set) var presentation: PresentationStats?
    @Published private(set) var display = SuperScreenSession()
    @Published private(set) var displayError: String?
    @Published private(set) var mediaError: String?
    private var nextSample: TimeInterval = 0
    private var sampling = false
    private var sentCap: Int?
    private var lastScreen: ScreenPixels?
    private var layoutDeadline: TimeInterval?
    private var displayRevision = 0
    @Published var peer = ""
    var pathInvalidated: (() -> Void)?
    var suspended: (() -> Void)?
    var resumed: (() -> Void)?

    override init() {
        super.init()
        curtain.backgroundColor = UIColor(red: 18/255, green: 19/255, blue: 21/255, alpha: 1)
        curtain.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        curtain.accessibilityViewIsModal = true
        monitor = NetworkObserver { [weak self] next in
            guard let self, next != self.path else { return }
            if self.path.snapshot != next.snapshot {
                self.pathInvalidated?()
                if self.busy { self.disconnect(SessionFailure.network.rawValue, revokeNetwork: true) }
                self.thermal = ThermalBudget()
            }
            self.path = next
            self.refresh()
        }
        let center = NotificationCenter.default
        for name in [UIApplication.protectedDataWillBecomeUnavailableNotification,
                     UIApplication.willResignActiveNotification, UIScene.willDeactivateNotification,
                     UIScene.didDisconnectNotification, UIWindow.didResignKeyNotification] {
            center.addObserver(self, selector: #selector(lostFocus(_:)), name: name, object: nil)
        }
        for name in [UIApplication.protectedDataDidBecomeAvailableNotification,
                     UIApplication.didBecomeActiveNotification, UIWindow.didBecomeKeyNotification] {
            center.addObserver(self, selector: #selector(regainedFocus(_:)), name: name, object: nil)
        }
        for name in [ProcessInfo.thermalStateDidChangeNotification, .NSProcessInfoPowerStateDidChange] {
            center.addObserver(self, selector: #selector(powerChanged(_:)), name: name, object: nil)
        }
    }

    func attach(_ view: RemoteCanvas) {
        if let canvas, canvas !== view, busy { disconnect("查看窗口已更换，请重新连接。") }
        canvas = view
        reconcile()
    }

    func detach(_ view: RemoteCanvas) {
        guard canvas === view else { return }
        suspend()
        canvas = nil
    }

    func change(_ next: ScenePhase) {
        phase = next
        if next == .active { reconcile() } else { suspend() }
    }

    @objc private func lostFocus(_ note: Notification) {
        if let scene = note.object as? UIScene, scene !== canvas?.window?.windowScene { return }
        if let window = note.object as? UIWindow, window !== canvas?.window { return }
        suspend()
    }

    @objc private func regainedFocus(_ note: Notification) { reconcile() }
    @objc private func powerChanged(_ note: Notification) { refresh() }

    private func reconcile() {
        guard phase == .active, UIApplication.shared.isProtectedDataAvailable,
              let window = canvas?.window, window.isKeyWindow,
              window.windowScene?.activationState == .foregroundActive else { return }
        curtain.removeFromSuperview()
        if !active {
            active = true
            // A brief loss of key-window focus can be coalesced by SwiftUI.
            if !busy && !retiring { resumed?() }
        }
        if timer == nil {
            let tick = Timer(timeInterval: 0.1, repeats: true) { [weak self] _ in
                DispatchQueue.main.async { self?.refresh() }
            }
            RunLoop.main.add(tick, forMode: .common)
            timer = tick
        }
        refresh()
    }

    private func suspend() {
        // No IPC, Keychain call or drain on this revocation path.
        session?.fence()
        if let window = canvas?.window {
            curtain.frame = window.bounds
            window.addSubview(curtain)
        }
        if active { suspended?() }
        active = false
        timer?.invalidate()
        timer = nil
        thermal = ThermalBudget()
        disconnect("会话已结束，请重新连接。")
    }

    private func refresh() {
        let next = thermal.ceiling(path: path)
        if fps != next { fps = next }
        guard let session else { return }
        control?.refresh()
        guard let cap = ThermalPolicy.liveCap(requested: requestedFPS, ceiling: next,
                                              hardware: session.video.limits.maxFPS) else {
            disconnect("设备过热，已暂停。")
            return
        }
        if control?.waitingForDisplay != true && !display.busy && session.video.expired() {
            disconnect("画面更新超时，请重新连接。")
            return
        }
        if sentCap != cap { sendMedia(session, cap: cap) }
        guard started, active else { return }
        let now = ProcessInfo.processInfo.systemUptime
        if !sampling && now >= nextSample {
            sampling = true
            nextSample = now - nextSample >= 1 ? now + 1 : nextSample + 1
            audioUnavailable = session.audio.playbackFailed
            presentation = session.video.sample()
            session.request(.stats) { [weak self] result in
                guard let self else { return }
                self.sampling = false
                if case .success(.stats(let stats)) = result, stats.active { self.stats = stats }
                else { self.stats = nil }
            }
        }
        guard mode == .desktop, let pixels = canvas?.screenPixels else { return }
        if pixels != lastScreen {
            lastScreen = pixels
            layoutDeadline = now + 0.3
        }
        if let deadline = layoutDeadline, now >= deadline, !display.busy, display.enabled,
           control?.textBusy != true, control?.waitingForDisplay != true {
            layoutDeadline = nil
            let command = display.layout(pixels)
            sendDisplay(command)
        }
    }

    var canConnect: Bool {
        active && !busy && !retiring && path.permitsLAN && fps > 0 &&
            !peer.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    func connect(mode: SessionMode = .readOnly) {
        refresh()
        guard canConnect, let network = path.snapshot, surface < .max else { return }
        guard Self.lease == nil else { status = "其他窗口正在使用查看器。"; return }
        if mode == .desktop && canvas?.fullWindow != true {
            status = "请全屏打开应用后再请求控制。"
            return
        }
        self.mode = mode
        sound = RemoteSound.enabled(peer: peer)
        showHUD = UserDefaults.standard.bool(forKey: "session.hud." + peer)
        requestedFPS = 0
        bitrate = 0
        canvas?.window?.endEditing(true)
        Self.lease = id
        surface += 1
        let ticket = surface
        busy = true
        started = false
        mediaError = nil
        displayError = nil
        status = "正在验证硬件解码能力…"
        DispatchQueue.global(qos: .userInitiated).async { [self] in
            let limits = DecodeSelection.select(ceiling: 60) { candidate in
                LRVideoDecoderBridge.probe(width: candidate.width, codedHeight: candidate.codedHeight,
                                           fps: candidate.fps)
            }
            DispatchQueue.main.async {
                guard self.surface == ticket, self.busy else {
                    self.finishRetirement()
                    return
                }
                guard self.active, self.path.snapshot == network, let limits,
                      let cap = ThermalPolicy.liveCap(requested: self.requestedFPS, ceiling: self.fps,
                                                      hardware: limits.maxFPS),
                      let canvas = self.canvas, mode == .readOnly || canvas.fullWindow,
                      let layer = canvas.start() else {
                    Self.lease = nil
                    self.busy = false
                    self.mode = .readOnly
                    self.status = SessionFailure.hardware.rawValue
                    return
                }
                let video = VideoSink(layer: layer, surface: ticket, limits: limits)
                let next = ControllerSession(video: video, owner: self, mode: mode)
                self.session = next
                if mode == .desktop {
                    self.control = DesktopControl(session: next, canvas: canvas, peer: self.peer)
                }
                self.status = "正在连接…"
                self.sentCap = cap
                next.connect(peer: self.peer, network: network, bitrate: self.bitrate, maxFPS: cap, muted: !self.sound)
                self.queryDisplay()
            }
        }
    }

    func receive(_ client: ControllerSession, event: ControlEvent, at time: UInt64) {
        guard session === client else { return }
        control?.receive(event, at: time)
    }

    func rendered(_ client: ControllerSession, receipt: PresentReceipt,
                  token: FrameTable.Token, geometry: FrameGeometry) {
        guard session === client else { return }
        control?.rendered(receipt, token: token, geometry: geometry)
    }

    func multipleContacts() {
        if let control, !control.localPanelOpen { disconnect("检测到多指触控，已停止控制。") }
    }

    func resized(_ view: RemoteCanvas) {
        guard canvas === view else { return }
        if control != nil && !view.fullWindow { disconnect("分屏已停止控制。"); return }
        control?.pause()
        session?.video.resize(switching: display.busy || control?.waitingForDisplay == true)
    }

    func reconfiguring(_ video: VideoSink, config: VideoConfig) {
        guard session?.video === video else { return }
        control?.configure(config)
        canvas?.neutralize()
        canvas?.coverSurface()
    }

    func visible(_ video: VideoSink) -> Bool {
        guard active, UIApplication.shared.isProtectedDataAvailable,
              session?.video === video, curtain.superview == nil,
              let canvas, let window = canvas.window, window.isKeyWindow, !window.isHidden,
              window.windowScene?.activationState == .foregroundActive,
              !canvas.isHidden, canvas.alpha == 1, canvas.hasSurface else { return false }
        var ancestor = canvas.superview
        while let view = ancestor {
            guard !view.isHidden, view.alpha == 1 else { return false }
            ancestor = view.superview
        }
        return window.bounds.contains(canvas.convert(canvas.bounds, to: window))
    }

    func presented(_ video: VideoSink, config: VideoConfig, ready: @escaping @MainActor () -> Void) {
        guard visible(video), let canvas else { return }
        canvas.commit(config.visiblePixels) { [weak self, weak video, weak canvas] in
            guard let self, let video, let canvas, self.visible(video), canvas.uncovered else { return }
            let label = self.mode == .desktop ? "普通桌面" : "只读观察"
            if self.status != label { self.status = label }
            self.started = true
            ready()
        }
    }

    func update(_ client: ControllerSession, state: ControllerStatus) {
        guard client === session else { return }
        if state.state == "closed" || state.state == "closing" || (started && state.state == "idle") {
            disconnect("会话已结束。")
        } else if state.state != "idle" {
            started = true
        }
    }

    func failed(_ client: ControllerSession, error: SessionFailure) {
        guard client === session else { return }
        disconnect(error.rawValue)
    }

    func disconnect(_ reason: String = "已断开连接", revokeNetwork: Bool = false) {
        guard busy else { return }
        session?.fence(revokeNetwork: revokeNetwork)
        let uncertain = control?.unresolved == true
        control?.revoke()
        control = nil
        stats = nil
        presentation = nil
        sampling = false
        nextSample = 0
        sentCap = nil
        lastScreen = nil
        layoutDeadline = nil
        display = SuperScreenSession()
        sound = false
        audioUnavailable = false
        mode = .readOnly
        canvas?.coverSurface()
        canvas?.clearSurface()
        busy = false
        retiring = true
        status = uncertain ? DesktopControl.unknown : reason
        // A cancelled probe retains its lease until all trial sessions drain.
        guard let current = session else { return }
        session = nil
        current.close { [self] retired in
            guard retired else {
                status = SessionFailure.retirement.rawValue
                return
            }
            finishRetirement()
        }
    }

    private func finishRetirement() {
        if Self.lease == id { Self.lease = nil }
        retiring = false
        if active && !busy { resumed?() }
    }
}

extension SceneOwner {
    func selectFPS(_ value: Int) {
        guard [0, 30, 60].contains(value) else { return }
        requestedFPS = value
        refresh()
    }

    func selectBitrate(_ value: Int) {
        guard (0...300).contains(value), let session else { return }
        bitrate = value
        sendMedia(session, bitrate: value)
    }

    private func sendMedia(_ session: ControllerSession, bitrate: Int? = nil, cap: Int? = nil) {
        if let cap { sentCap = cap }
        session.request(.setMediaPrefs(targetBitrateMbps: bitrate, maxFPS: cap)) { [weak self] reply in
            if case .failure(let error) = reply { self?.mediaError = error.rawValue }
            else { self?.mediaError = nil }
        }
    }

    func setSound(_ enabled: Bool) {
        guard let session else { return }
        sound = enabled
        audioUnavailable = false
        session.audio.setPlayback(enabled)
        session.request(.setAudio(muted: !enabled)) { [weak self] reply in
            guard let self, self.sound == enabled else { return }
            if case .success(.audio(let negotiated, let muted)) = reply, negotiated && muted == !enabled {
                RemoteSound.save(enabled: enabled, peer: self.peer)
                self.mediaError = nil
            } else {
                self.sound = false
                self.session?.audio.setPlayback(false)
                self.mediaError = "声音暂不可用，视频仍可继续观看。"
            }
        }
    }

    func setHUD(_ enabled: Bool) {
        showHUD = enabled
        UserDefaults.standard.set(enabled, forKey: "session.hud." + peer)
    }

    func queryDisplay() {
        guard mode == .desktop, let session, !display.busy else { return }
        let revision = displayRevision
        session.request(.getDisplayState) { [weak self, weak session] reply in
            guard let self, let session, self.displayRevision == revision else { return }
            switch reply {
            case .success(.displayState(let snapshot)): self.displayChanged(session, snapshot: snapshot)
            case .failure(let error): self.displayError = error.rawValue
            default: break
            }
        }
    }

    func displayChanged(_ client: ControllerSession, snapshot: DisplayStateSnapshot) {
        guard session === client, mode == .desktop else { return }
        displayRevision += 1
        let wasBusy = display.busy
        let wasActive = display.enabled
        display.receive(snapshot, saved: ScreenChoice.saved(peer: peer))
        if snapshot.switching {
            if !wasBusy { control?.displayPending(true) }
            return
        }
        let failed = snapshot.lastError == "display_failed" || snapshot.lastError == "display_unavailable"
        control?.displayPending(false, rejected: failed)
        switch snapshot.lastError {
        case "display_failed": displayError = "切换显示屏失败，请检查被控端的显示设置。"
        case "display_unavailable": displayError = SessionFailure.displayUnavailable.rawValue
        case "store_error": displayError = "未能保存设备设置，请检查钥匙串。"
        default: displayError = nil
        }
        if snapshot.lastError == nil {
            if snapshot.remembered && display.enabled {
                ScreenChoice.save(display.choice, peer: peer)
            } else if !snapshot.remembered {
                ScreenChoice.save(nil, peer: peer)
            }
        }
        if !wasActive && display.enabled { layoutDeadline = ProcessInfo.processInfo.systemUptime + 0.3 }
    }

    func selectScreen(_ choice: ScreenChoice, confirmation: Bool? = nil) {
        guard mode == .desktop, let pixels = canvas?.screenPixels else { return }
        let command = display.select(choice, device: pixels, confirmation: confirmation)
        sendDisplay(command)
    }

    func restoreDisplay() {
        let command = display.restore()
        sendDisplay(command)
    }

    private func sendDisplay(_ command: ControllerCommand?) {
        guard let command, let session, let control else { return }
        displayRevision += 1
        displayError = nil
        control.displayPending(true)
        session.request(command) { [weak self] reply in
            guard let self, case .failure(let error) = reply else { return }
            self.display.reject()
            self.control?.displayPending(false, rejected: true)
            self.displayError = error == .invalid ? "分辨率或缩放不受支持，请改用其他预设。" : error.rawValue
        }
    }
}
