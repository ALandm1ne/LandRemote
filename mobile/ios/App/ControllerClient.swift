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
    }

    func request(_ requestJSON: String) -> String { client.request(requestJSON) }
    func sendViewerFrame(_ frame: Data) throws { try client.sendViewerFrame(frame) }
    func setForeground(_ active: Bool) throws { try client.setForeground(active) }
    func close() throws { try client.close() }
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
    case rejected = "控制器拒绝了本次只读连接。"
    case video = "画面已中断，请重新连接。"
    case locked = "请解锁设备后重试，以使用已有的钥匙串身份。"
    case noSecrets = "钥匙串不可用，原有身份已保留。"
    case revoked = "访问权限已撤销，请重新配对。"
    case unknown = "找不到这台电脑，请刷新设备列表。"
    case noSignal = "请检查信令服务地址和配置。"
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
        case .pairFailed: self = .pairFailed
        case .busy: self = .busy
        case .closed: self = .closed
        case .readOnly: self = .readOnly
        case .platformUnavailable: self = .unavailable
        case .invalidRequest: self = .invalid
        case .storeError: self = .storage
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
        guard let stateJSON, let state = try? WireCodec.decode(ControllerStatus.self, from: stateJSON),
              state.ok, state.readOnly else { session?.fail(.rejected); return }
        session?.update(state)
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

    init(video: VideoSink, owner: SceneOwner) {
        self.video = video
        self.owner = owner
        events.session = self
        video.session = self
    }

    func connect(peer: String, network: NetworkConfig) {
        ControllerHandle.queue.async { [self] in
            do {
                let client = try handle.open(events: events)
                transport.async { [self] in
                    do {
                        try handle.lifecycle.view(peer, on: client, network: network,
                                                  limits: video.limits, authorize: video.authorize)
                    } catch { fail(SessionFailure(error)) }
                }
            } catch { fail(SessionFailure(error)) }
        }
    }

    func send(_ frame: Data, ifCurrent: @escaping () -> Bool) {
        ControllerHandle.queue.async { [weak self] in
            guard let self, self.handle.lifecycle.active, let port = self.handle.client,
                  self.video.active, ifCurrent() else { return }
            do { try port.sendViewerFrame(frame) } catch { self.fail(.video) }
        }
    }

    func update(_ state: ControllerStatus) {
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.owner?.update(self, state: state)
        }
    }

    func fail(_ error: SessionFailure) {
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.owner?.failed(self, error: error)
        }
    }

    func close(revokeNetwork: Bool, completion: @escaping @MainActor (Bool) -> Void) {
        handle.lifecycle.fence(revokeNetwork: revokeNetwork)
        let native = DispatchGroup()
        native.enter()
        video.stop { native.leave() }
        ControllerHandle.queue.async { [self] in
            let retired = handle.retire(native: native)
            DispatchQueue.main.async { completion(retired) }
        }
    }
}
