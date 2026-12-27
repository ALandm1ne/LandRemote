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
    private var gate = InputGate()
    private var monitor: NetworkObserver?
    private var session: ControllerSession?
    private var timer: Timer?
    private weak var canvas: RemoteCanvas?
    private let curtain = UIView()
    private var phase: ScenePhase = .inactive
    private var started = false
    // M1 exposes no target authorization or foreground-proof exchange.
    var permitsText: Bool { false }

    @Published private(set) var busy = false
    @Published private(set) var retiring = false
    @Published private(set) var active = false
    @Published private(set) var status = "Ready to view"
    @Published private(set) var path = NetworkStatus()
    @Published private(set) var fps: UInt32 = 30
    @Published var prefer60 = false { didSet { refresh() } }
    @Published var editing = false { didSet { neutralize() } }
    @Published var peer = ""
    @Published var profile = ""

    override init() {
        super.init()
        curtain.backgroundColor = UIColor(red: 18/255, green: 19/255, blue: 21/255, alpha: 1)
        curtain.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        curtain.accessibilityViewIsModal = true
        monitor = NetworkObserver { [weak self] next in
            guard let self, next != self.path else { return }
            if self.busy { self.disconnect("Network changed. Reconnect on an unmetered LAN.") }
            self.path = next
            self.thermal = ThermalBudget()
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
        if let canvas, canvas !== view, busy { disconnect("Viewer replaced. Reconnect to continue.") }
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
        gate.setForeground(true)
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
        gate.setForeground(false)
        if let window = canvas?.window {
            curtain.frame = window.bounds
            window.addSubview(curtain)
        }
        active = false
        editing = false
        timer?.invalidate()
        timer = nil
        thermal = ThermalBudget()
        disconnect("Session ended. Reconnect when ready.")
    }

    private func refresh() {
        let next = thermal.ceiling(path: path, requested60: prefer60)
        if fps != next { fps = next }
        guard let session else { return }
        if session.video.expired() {
            disconnect("No fresh presentation. Reconnect to continue.")
        } else if next < session.video.limits.maxFPS {
            // M1 rejects set_budget during streaming. Stop before renegotiation.
            disconnect(next == 0 ? "Paused for cooling." : "Power limit changed. Reconnect at 30 fps.")
        }
    }

    var canConnect: Bool {
        active && !busy && !retiring && path.permitsLAN && fps > 0 &&
            !peer.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    func connect() {
        refresh()
        guard canConnect, let canvas, surface < .max else { return }
        guard Self.lease == nil else { status = "Another window is using the viewer."; return }
        canvas.window?.endEditing(true)
        guard let layer = canvas.start() else { status = SessionFailure.hardware.rawValue; return }
        Self.lease = id
        surface += 1
        let video = VideoSink(layer: layer, surface: surface, fps: fps)
        let next = ControllerSession(video: video, owner: self)
        session = next
        started = false
        busy = true
        status = "Connecting…"
        next.connect(peer: peer.trimmingCharacters(in: .whitespacesAndNewlines), profile: profile)
    }

    func neutralize() {
        gate.revoke()
        canvas?.neutralize()
    }

    func resized(_ view: RemoteCanvas) {
        guard canvas === view else { return }
        neutralize()
        session?.video.resize()
    }

    func reconfiguring(_ video: VideoSink) {
        guard session?.video === video else { return }
        neutralize()
        canvas?.coverSurface()
    }

    func visible(_ video: VideoSink) -> Bool {
        guard active, UIApplication.shared.isProtectedDataAvailable,
              session?.video === video, curtain.superview == nil,
              let canvas, let window = canvas.window, window.isKeyWindow,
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
            if !self.started || self.status != "Viewing" { self.status = "Viewing" }
            self.started = true
            ready()
        }
    }

    func update(_ client: ControllerSession, state: ControllerStatus) {
        guard client === session else { return }
        if state.state == "closed" || state.state == "closing" || (started && state.state == "idle") {
            disconnect("Session ended.")
        } else if state.state != "idle" {
            started = true
        }
    }

    func failed(_ client: ControllerSession, error: SessionFailure) {
        guard client === session else { return }
        disconnect(error.rawValue)
    }

    func disconnect(_ reason: String = "Disconnected") {
        neutralize()
        editing = false
        guard let current = session else { return }
        session = nil
        canvas?.clearSurface()
        busy = false
        retiring = true
        status = reason
        current.close { [self] in
            if Self.lease == id { Self.lease = nil }
            retiring = false
        }
    }
}
