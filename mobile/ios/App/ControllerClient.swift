import Foundation
import LandRemoteCore
#if canImport(Controller)
import Controller
#elseif REQUIRE_CONTROLLER
#error("Expected Controller.xcframework/ios-arm64 in CONTROLLER_FRAMEWORK_DIR")
#endif

private func stateDirectory() throws -> String {
    try FileManager.default.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                appropriateFor: nil, create: true).path
}

#if canImport(Controller)
extension ControllerEventsProxy: ControllerEventsProtocol {}
extension ControllerEventsProxy: ControllerAudioEventsProtocol {}

private final class GoPort: ControllerPort {
    private let client: ControllerClient
    private let secrets: KeychainAdapter

    init(directory: String, events: ControllerEventsProxy) throws {
        let secrets = KeychainAdapter()
        var error: NSError?
        guard let client = ControllerNewClientWithSecrets(directory, secrets, events, &error), error == nil else {
            if let code = error?.localizedDescription, let failure = ControllerFailure(rawValue: code) {
                throw failure
            }
            if !secrets.available() { throw SessionFailure.locked }
            throw SessionFailure.unavailable
        }
        self.client = client
        self.secrets = secrets
        client.setAudioEvents(events)
    }

    func request(_ requestJSON: String) -> String { client.request(requestJSON) }
    func sendViewerFrame(_ frame: Data) throws { try client.sendViewerFrame(frame) }
    func setForeground(_ active: Bool) throws { try client.setForeground(active) }
    func close() throws {
        client.setAudioEvents(nil)
        try client.close()
    }
}
#else
/// Compile the UI without the binary. This port never simulates a connection.
private final class GoPort: ControllerPort {
    init(directory: String, events: ControllerEventsProxy) throws { throw SessionFailure.missingFramework }
    func request(_ requestJSON: String) -> String { #"{"ok":false,"error":"platform_unavailable"}"# }
    func sendViewerFrame(_ frame: Data) throws { throw SessionFailure.unavailable }
    func setForeground(_ active: Bool) throws { if active { throw SessionFailure.missingFramework } }
    func close() throws {}
}
#endif

enum SessionFailure: String, Error {
    case missingFramework = "此版本未包含控制器组件。"
    case unavailable = "控制器服务暂时不可用。"
    case hardware = "无法验证硬件解码能力。请使用支持 H.264 High 5.2 的 iOS 或 iPadOS 17 及以上设备。"
    case rejected = "控制器拒绝了本次连接。"
    case control = "无法验证控制权限或当前画面，请重新连接。"
    case upgrade = "被控端不支持安全控制，请升级 Windows 被控端。"
    case video = "画面已中断，请重新连接。"
    case locked = "请解锁设备后重试，以使用已有的钥匙串身份。"
    case noSecrets = "钥匙串不可用，原有身份已保留。"
    case revoked = "访问权限已撤销，请重新配对。"
    case unknown = "找不到这台电脑，请刷新设备列表。"
    case noSignal = "请检查信令服务地址和配置。"
    case pairAuthFailed = "信令鉴权失败，请在信令设置中填写或核对鉴权令牌。"
    case pairTLSFailed = "TLS 验证失败，请核对服务器证书、指纹和地址。"
    case pairTimeout = "配对超时或服务器无法连接，请检查网络和服务器地址。"
    case pairCodeInvalid = "配对码无效、已过期或被主机拒绝，请在电脑上生成新码。"
    case pairNetworkDenied = "局域网已切换或访问受限，请检查网络和 VPN 限制后重新配对。"
    case pairFailed = "配对失败，请检查配对码和主机地址。"
    case busy = "正在处理其他请求，请稍后重试。"
    case closed = "控制器已关闭，请回到前台后重试。"
    case readOnly = "只读模式下无法远程输入。"
    case invalid = "请检查输入的内容后重试。"
    case storage = "无法访问本地数据，请稍后重试。"
    case unconfirmed = "请先在两台设备上核对安全码。"
    case notReady = "控制器尚未就绪，请重试。"
    case network = "局域网已更改或不可用，请检查网络后重试。"
    case retirement = "上次连接未能安全结束，请重新启动应用。"
    case displayUnavailable = "被控端暂不支持切换显示屏，请检查桌面授权和 SudoVDA 驱动。"

    init(_ error: Error) {
        if let failure = error as? SessionFailure { self = failure; return }
        if case WireError.invalidCommand = error { self = .invalid; return }
        guard let failure = error as? ControllerFailure else { self = .rejected; return }
        switch failure {
        case .sasUnconfirmed: self = .unconfirmed
        case .unverifiedBudget: self = .hardware
        case .notReady: self = .notReady
        case .invalidPresent: self = .video
        case .sessionFailed: self = .video
        case .networkUnavailable: self = .network
        case .retirementFailed: self = .retirement
        case .storeLocked: self = .locked
        case .secretStoreUnavailable: self = .noSecrets
        case .peerRevoked: self = .revoked
        case .peerUnknown: self = .unknown
        case .signalUnavailable: self = .noSignal
        case .pairAuthFailed: self = .pairAuthFailed
        case .pairTLSFailed: self = .pairTLSFailed
        case .pairTimeout: self = .pairTimeout
        case .pairCodeInvalid: self = .pairCodeInvalid
        case .pairNetworkDenied: self = .pairNetworkDenied
        case .pairFailed: self = .pairFailed
        case .busy: self = .busy
        case .closed: self = .closed
        case .readOnly: self = .readOnly
        case .platformUnavailable: self = .unavailable
        case .invalidRequest: self = .invalid
        case .storeError: self = .storage
        case .controlDenied: self = .control
        case .unsupportedControl: self = .upgrade
        case .uncertifiedRender: self = .hardware
        case .displayUnavailable: self = .displayUnavailable
        }
    }
}

/// Only this serial queue opens, hands out or retires a handle. Keep the
/// owner installed on timeout, including across scene replacement.
private final class ControllerHandle {
    static let queue = DispatchQueue(label: "landremote.owner", qos: .userInitiated)
    private static var owner: ControllerHandle?
    private static var blocked = false
    let lifecycle = ControllerLifecycle()
    private(set) var client: ControllerPort?

    func open(events: ControllerEventsProxy) throws -> ControllerPort {
        guard !Self.blocked else { throw ControllerFailure.retirementFailed }
        guard Self.owner == nil else { throw ControllerFailure.busy }
        guard lifecycle.active else { throw ControllerFailure.closed }
        let port = try GoPort(directory: stateDirectory(), events: events)
        Self.owner = self
        client = port
        return port
    }

    func retire(native: DispatchGroup = DispatchGroup()) -> Bool {
        do {
            try lifecycle.drain(client, native: native)
            client = nil
            if Self.owner === self { Self.owner = nil }
            return !Self.blocked
        } catch {
            Self.blocked = true
            return false
        }
    }
}

final class ManagementRequest {
    private static let worker = DispatchQueue(label: "landremote.devices", qos: .userInitiated)
    private let handle = ControllerHandle()
    private var completion: (@MainActor (Result<ControllerReply, SessionFailure>) -> Void)?

    /// Probes have their own cancellable request, but share the single Go
    /// identity. Cancellation queues retirement before the next open.
    func probePeerStatuses(on network: NetworkConfig,
                           completion: @escaping @MainActor (Result<[String: PeerStatusSnapshot], SessionFailure>) -> Void) {
        start(.probePeerStatuses, network: network) { result in
            completion(result.flatMap { reply in
                guard case .statuses(let rows, _) = reply else { return .failure(.rejected) }
                return .success(Dictionary(uniqueKeysWithValues: rows.map { ($0.peerID, $0) }))
            })
        }
    }

    func start(_ command: ControllerCommand, network: NetworkConfig?,
               completion: @escaping @MainActor (Result<ControllerReply, SessionFailure>) -> Void) {
        ControllerHandle.queue.async { [self] in
            self.completion = completion
            do {
                let client = try handle.open(events: ControllerEventsProxy())
                Self.worker.async { [self] in
                    let result = Result {
                        try handle.lifecycle.manage(command, on: client, network: network)
                    }.mapError(SessionFailure.init)
                    ControllerHandle.queue.async { [self] in finish(result) }
                }
            } catch { finish(.failure(SessionFailure(error))) }
        }
    }

    private func finish(_ result: Result<ControllerReply, SessionFailure>) {
        guard let completion else { return }
        self.completion = nil
        let retired = handle.retire()
        DispatchQueue.main.async { completion(retired ? result : .failure(.retirement)) }
    }

    func cancel(revokeNetwork: Bool = false) {
        handle.lifecycle.fence(revokeNetwork: revokeNetwork)
        ControllerHandle.queue.async { [self] in finish(.failure(.closed)) }
    }
}

/// Go holds this proxy strongly. It cannot retain a scene, decoder or session.
final class ControllerEventsProxy: NSObject {
    weak var session: ControllerSession?

    @objc func onState(_ stateJSON: String?) {
        guard let session, let stateJSON else { session?.fail(.rejected); return }
        let received = DispatchTime.now().uptimeNanoseconds
        do {
            switch try WireCodec.stateEvent(stateJSON) {
            case .displayState(let snapshot):
                guard session.mode == .desktop else { throw WireError.invalidRecord }
                session.display(snapshot)
            case .control(let event):
                guard session.mode == .desktop else { throw WireError.invalidRecord }
                if case .geometry(let geometry) = event.body {
                    session.video.stage(geometry)
                } else {
                    session.receive(event, at: received)
                }
            case .status(let state):
                guard ["idle", "closing", "closed"].contains(state.state) ||
                    (state.foreground && state.verified && state.readOnly == (session.mode == .readOnly))
                else { throw WireError.invalidRecord }
                session.update(state)
            }
        } catch { session.fail(.rejected) }
    }

    @objc func onVideoConfig(_ configJSON: String?, budgetJSON: String?) {
        guard let configJSON, let budgetJSON,
              let config = try? WireCodec.decode(VideoConfig.self, from: configJSON),
              let budget = try? WireCodec.decode(DecodeBudget.self, from: budgetJSON) else {
            session?.fail(.video)
            return
        }
        session?.video.configure(config, budget: budget)
    }

    @objc func onVideoAU(_ packet: Data?) -> Int32 {
        guard let session, let packet else { return 2 }
        return session.video.accept(packet)
    }

    @objc func onAudioConfig(_ configJSON: String?) {
        guard let session, let configJSON else { return }
        session.audio.configure(configJSON)
    }

    @objc func onAudioPacket(_ packet: Data?) {
        guard let session, let packet, packet.count > OpusPacket.headerSize,
              packet.count <= OpusPacket.headerSize + OpusFormat.maxPayload else { return }
        // gomobile lends a buffer only until the callback returns.
        session.audio.receive(packet.withUnsafeBytes { Data($0) })
    }

    @objc func onError(_ code: String?, message: String?) {
        if let code, let failure = ControllerFailure(rawValue: code) {
            session?.fail(SessionFailure(failure))
        } else {
            session?.fail(.video)
        }
    }
}

/// Session callbacks carry this unique identity all the way to the scene.
final class ControllerSession {
    private let events = ControllerEventsProxy()
    private let handle = ControllerHandle()
    private let transport = DispatchQueue(label: "landremote.controller", qos: .userInitiated)
    weak var owner: SceneOwner?
    let video: VideoSink
    let audio = AudioPlayer()

    let mode: SessionMode
    private let lock = NSLock()
    private var inputGeneration = UUID()
    private var displayGeneration = UUID()
    private var switching = false
    private var awaitingDisplayGrant = false
    private var pendingWrites = 0
    private var pendingEvents = 0
    private var grant: (epoch: UInt64, text: Bool)?
    // Only the serial owner updates successfully submitted frames and holders.
    private var sent: (id: PresentationID, arrival: UInt64)?
    private var held = HeldInput()

    init(video: VideoSink, owner: SceneOwner, mode: SessionMode) {
        self.mode = mode
        self.video = video
        self.owner = owner
        events.session = self
        video.session = self
    }

    func connect(peer: String, network: NetworkConfig, bitrate: Int, maxFPS: Int, muted: Bool) {
        audio.setPlayback(!muted)
        ControllerHandle.queue.async { [self] in
            do {
                let client = try handle.open(events: events)
                transport.async { [self] in
                    do {
                        try handle.lifecycle.view(peer, on: client, network: network,
                                                  limits: video.limits, mode: mode, bitrate: bitrate,
                                                  maxFPS: maxFPS, muted: muted, authorize: video.authorize)
                    } catch { fail(SessionFailure(error)) }
                }
            } catch { fail(SessionFailure(error)) }
        }
    }

    /// Serialize settings behind the initial offer, off the presentation and
    /// foreground writer. A slow WebRTC stats sample cannot delay a challenge.
    func request(_ command: ControllerCommand,
                 completion: @escaping @MainActor (Result<ControllerReply, SessionFailure>) -> Void) {
        ControllerHandle.queue.async { [weak self] in
            guard let self, self.handle.lifecycle.active, let port = self.handle.client else { return }
            self.transport.async { [weak self] in
                guard let self, self.handle.lifecycle.active else { return }
                let reply = Result {
                    try command.decodeResponse(port.request(command.json()))
                }.mapError(SessionFailure.init)
                DispatchQueue.main.async { [weak self] in
                    guard let self, self.handle.lifecycle.active, self.owner != nil else { return }
                    completion(reply)
                }
            }
        }
    }

    func display(_ state: DisplayStateSnapshot) {
        lock.withLock {
            if state.switching && !switching { inputGeneration = UUID() }
            switching = state.switching
        }
        DispatchQueue.main.async { [weak self] in
            guard let self, self.handle.lifecycle.active else { return }
            self.owner?.displayChanged(self, snapshot: state)
        }
    }

    func send(_ frame: Data, ifCurrent: @escaping () -> Bool) {
        ControllerHandle.queue.async { [weak self] in
            guard let self, self.handle.lifecycle.active, let port = self.handle.client,
                  self.video.active, ifCurrent() else { return }
            do { try port.sendViewerFrame(frame) } catch { self.fail(.video) }
        }
    }

    func receive(_ event: ControlEvent, at received: UInt64) {
        guard handle.lifecycle.active else { return }
        let allowed = lock.withLock { () -> Bool in
            if case .state(let phase, let text, _) = event.body {
                grant = phase == "active" ? (event.epoch, text) : nil
                if phase == "display_switching" {
                    inputGeneration = UUID()
                    displayGeneration = UUID()
                    awaitingDisplayGrant = true
                } else if phase == "active" {
                    awaitingDisplayGrant = false
                }
                if phase == "revoked" { handle.lifecycle.fence() }
            }
            if case .source(let phase, _, _) = event.body, phase != "running" { handle.lifecycle.fence() }
            guard pendingEvents < 64 else { return false }
            pendingEvents += 1
            return true
        }
        guard allowed else { fail(.control); return }
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.lock.withLock { self.pendingEvents -= 1 }
            self.owner?.receive(self, event: event, at: received)
        }
    }

    private enum Work { case presentation, proof, input, release }

    private func enqueue(_ work: Work, _ operation: @escaping (ControllerPort) throws -> Void) {
        guard mode == .desktop, handle.lifecycle.active else { return }
        let tickets = lock.withLock { () -> (UUID, UUID)? in
            guard pendingWrites < 48 else { return nil }
            pendingWrites += 1
            return (inputGeneration, displayGeneration)
        }
        guard let (ticket, displayTicket) = tickets else { fail(.control); return }
        ControllerHandle.queue.async { [self] in
            defer { lock.withLock { pendingWrites -= 1 } }
            guard handle.lifecycle.active, let port = handle.client else { return }
            let valid = lock.withLock {
                switch work {
                case .presentation: return true  // Verified against the current decoder below.
                case .proof: return displayTicket == displayGeneration && ticket == inputGeneration
                case .input, .release:
                    return displayTicket == displayGeneration && !switching && !awaitingDisplayGrant &&
                        (work == .release || ticket == inputGeneration)
                }
            }
            guard valid else { return }
            do { try operation(port) } catch { fail(.control) }
        }
    }

    func present(_ receipt: PresentReceipt, id: PresentationID, arrival: UInt64) {
        enqueue(.presentation) { [self] port in
            guard video.isCurrent(receipt) else { return }
            guard FrameTable.fresh(arrival, at: DispatchTime.now().uptimeNanoseconds) else {
                throw ControllerFailure.invalidPresent
            }
            do { try port.sendViewerFrame(WireCodec.present3(receipt, id: id)) }
            catch {
                if video.isCurrent(receipt) { throw error }
                return
            }
            sent = (id, arrival)
        }
    }

    private func granted(_ id: PresentationID, at issued: UInt64, text: Bool) -> Bool {
        let now = DispatchTime.now().uptimeNanoseconds
        guard let sent, sent.id == id, FrameTable.fresh(sent.arrival, at: now),
              now >= issued, now - issued < 250_000_000, handle.lifecycle.active else { return false }
        return lock.withLock { grant?.epoch == id.geometryRevision && (!text || grant?.text == true) }
    }

    func input(_ event: DesktopInput, id: PresentationID) {
        let issued = DispatchTime.now().uptimeNanoseconds
        enqueue(.input) { [self] port in
            guard granted(id, at: issued, text: false) else { throw ControllerFailure.controlDenied }
            try port.sendViewerFrame(WireCodec.frame(event, id: id))
            held.record(event)
        }
    }

    func command(_ command: ControllerCommand, id: PresentationID? = nil,
                 challengeReceived: UInt64? = nil) {
        let issued = DispatchTime.now().uptimeNanoseconds
        let work: Work = challengeReceived != nil ? .proof : (id == nil ? .release : .input)
        enqueue(work) { [self] port in
            if let received = challengeReceived {
                let now = DispatchTime.now().uptimeNanoseconds
                guard let sent, sent.id == id, FrameTable.fresh(sent.arrival, at: now),
                      now >= received, now - received < 100_000_000 else { return }
            } else if let id, !granted(id, at: issued, text: true) {
                throw ControllerFailure.controlDenied
            }
            let json = try command.json()
            guard handle.lifecycle.active else { return }
            _ = try command.decodeResponse(port.request(json))
        }
    }

    /// The host neutralizes held edges before display_switching. Do not replay
    /// releases or a pending text operation against a replacement display.
    func discardDisplayInput() {
        lock.withLock { inputGeneration = UUID() }
        ControllerHandle.queue.async { [self] in
            held = HeldInput()
            sent = nil
        }
    }

    /// Invalidate queued edges before returning. A write already inside Go
    /// completes before this block, so its actual holder is released too.
    func pauseInput() {
        lock.withLock { inputGeneration = UUID() }
        enqueue(.release) { [self] port in
            guard let sent else { return }
            for edge in held.releases {
                try port.sendViewerFrame(WireCodec.frame(edge, id: sent.id))
                held.record(edge)
            }
        }
    }

    func update(_ state: ControllerStatus) {
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.owner?.update(self, state: state)
        }
    }

    func fail(_ error: SessionFailure) {
        handle.lifecycle.fence()
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.owner?.failed(self, error: error)
        }
    }

    func fence(revokeNetwork: Bool = false) {
        handle.lifecycle.fence(revokeNetwork: revokeNetwork)
        audio.stop()
    }

    func close(completion: @escaping @MainActor (Bool) -> Void) {
        fence()
        let native = DispatchGroup()
        native.enter()
        video.stop { native.leave() }
        ControllerHandle.queue.async { [self] in
            // Kind 5 is terminal in Wave B2. Close also neutralizes if the channel is gone.
            if mode == .desktop { try? handle.client?.sendViewerFrame(WireCodec.clearInput()) }
            let retired = handle.retire(native: native)
            DispatchQueue.main.async { completion(retired) }
        }
    }
}
