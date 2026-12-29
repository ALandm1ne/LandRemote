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
    @Published var prefer60 = false { didSet { refresh() } }
    @Published var peer = ""
    var pathInvalidated: (() -> Void)?
    var suspended: (() -> Void)?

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
        active = true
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
        let next = thermal.ceiling(path: path, requested60: prefer60)
        if fps != next { fps = next }
        guard let session else { return }
        control?.refresh()
        if session.video.expired() {
            disconnect("画面更新超时，请重新连接。")
        } else if next < session.video.limits.maxFPS {
            // M1 rejects set_budget during streaming. Stop before renegotiation.
            disconnect(next == 0 ? "设备过热，已暂停。" : "功耗限制已变化，请以每秒 30 帧重新连接。")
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
        canvas?.window?.endEditing(true)
        Self.lease = id
        surface += 1
        let ticket = surface
        let ceiling = fps
        busy = true
        started = false
        status = "正在验证硬件解码能力…"
        DispatchQueue.global(qos: .userInitiated).async { [self] in
            let limits = DecodeSelection.select(ceiling: ceiling) { candidate in
                LRVideoDecoderBridge.probe(width: candidate.width, codedHeight: candidate.codedHeight,
                                           fps: candidate.fps)
            }
            DispatchQueue.main.async {
                guard self.surface == ticket, self.busy else {
                    if Self.lease == self.id { Self.lease = nil }
                    self.retiring = false
                    return
                }
                guard self.active, self.path.snapshot == network, let limits,
                      limits.maxFPS <= self.fps, let canvas = self.canvas, mode == .readOnly || canvas.fullWindow,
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
                    self.control = DesktopControl(session: next, canvas: canvas)
                    canvas.accessibilityLabel = "远程桌面，单指触控板"
                }
                self.status = "正在连接…"
                next.connect(peer: self.peer, network: network)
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
        if control != nil { disconnect("检测到多指触控，已停止控制。") }
    }

    func resized(_ view: RemoteCanvas) {
        guard canvas === view else { return }
        if control != nil && !view.fullWindow { disconnect("分屏已停止控制。"); return }
        control?.pause()
        session?.video.resize()
    }

    func reconfiguring(_ video: VideoSink) {
        guard session?.video === video else { return }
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
            if Self.lease == id { Self.lease = nil }
            retiring = false
        }
    }
}
