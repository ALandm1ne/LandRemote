import Foundation
import LandRemoteCore
#if canImport(Controller)
import Controller
#elseif REQUIRE_CONTROLLER
#error("Expected Controller.xcframework/ios-arm64 in CONTROLLER_FRAMEWORK_DIR")
#endif

protocol ControllerPort: AnyObject {
    func request(_ requestJSON: String) -> String
    func sendViewerFrame(_ frame: Data) throws
    func setForeground(_ active: Bool) throws
    func close() throws
}

private extension ControllerPort {
    @discardableResult
    func perform(_ command: ControllerCommand) throws -> ControllerReply {
        try command.decodeResponse(request(command.json()))
    }
}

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
    init(directory: String, events: ControllerEventsProxy) {}
    func request(_ requestJSON: String) -> String { #"{"ok":false,"error":"platform_unavailable"}"# }
    func sendViewerFrame(_ frame: Data) throws { throw SessionFailure.unavailable }
    func setForeground(_ active: Bool) throws { if active { throw SessionFailure.missingFramework } }
    func close() throws {}
}
#endif

enum SessionFailure: String, Error {
    case missingFramework = "Controller framework unavailable."
    case unavailable = "Platform services unavailable (platform_unavailable)."
    case hardware = "Hardware H.264 decoding unavailable. Requires iOS 17 or later."
    case rejected = "The controller declined this read-only session."
    case video = "Display interrupted. Reconnect to start a new session."
    case locked = "Unlock this device and retry to use the existing Keychain identity."
    case noSecrets = "Keychain is unavailable. No identity was replaced."
    case revoked = "Access revoked. Pair this computer again to connect."
    case unknown = "Computer not found. Refresh the device list."
    case noSignal = "Check the signal server and profile."
    case pairFailed = "Pairing failed. Check the code and host, then retry."
    case busy = "Controller busy. Try again after the current operation."
    case closed = "Controller closed. Retry when the app is active."
    case readOnly = "Remote input is unavailable in read-only mode."
    case invalid = "Check the entered values and try again."
    case storage = "Could not access controller data. Retry without resetting the device."

    init(_ error: Error) {
        if let failure = error as? SessionFailure { self = failure; return }
        if case WireError.invalidCommand = error { self = .invalid; return }
        guard let failure = error as? ControllerFailure else { self = .rejected; return }
        switch failure {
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

/// A short-lived client shares the viewer's trust store without starting a
/// decoder. Close cancels a blocking pair even when its request queue is busy.
final class ManagementRequest {
    private static let queue = DispatchQueue(label: "landremote.devices", qos: .userInitiated)
    private let lock = NSLock()
    private var cancelled = false
    private var port: ControllerPort?

    func start(_ command: ControllerCommand, profile: String,
               completion: @escaping @MainActor (Result<ControllerReply, SessionFailure>) -> Void) {
        Self.queue.async { [self] in
            let result = Result { try execute(command, profile: profile) }.mapError(SessionFailure.init)
            DispatchQueue.main.async { completion(result) }
        }
    }

    private func execute(_ command: ControllerCommand, profile: String) throws -> ControllerReply {
        guard !lock.withLock({ cancelled }) else { throw SessionFailure.closed }
        let client = try GoPort(directory: stateDirectory(), events: ControllerEventsProxy())
        let accepted = lock.withLock {
            if cancelled { return false }
            port = client
            return true
        }
        guard accepted else { try? client.close(); throw SessionFailure.closed }
        defer { try? takePort()?.close() }
        if case .pair = command { try client.perform(.setProfile(profile)) }
        return try client.perform(command)
    }

    private func takePort() -> ControllerPort? {
        lock.withLock {
            cancelled = true
            defer { port = nil }
            return port
        }
    }

    func cancel() {
        if let client = takePort() {
            DispatchQueue.global(qos: .userInitiated).async { try? client.close() }
        }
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

/// Each explicit Connect gets a new proxy and sink. Only this queue calls Go.
/// The scene and transport never synchronously wait for each other's queues.
final class ControllerSession {
    typealias Factory = (String, ControllerEventsProxy) throws -> ControllerPort
    private let events = ControllerEventsProxy()
    private let transport = DispatchQueue(label: "landremote.controller", qos: .userInitiated)
    private var port: ControllerPort?
    private let factory: Factory
    weak var owner: SceneOwner?
    let video: VideoSink

    init(video: VideoSink, owner: SceneOwner, factory: @escaping Factory = {
        try GoPort(directory: $0, events: $1)
    }) {
        self.video = video
        self.owner = owner
        self.factory = factory
        events.session = self
        video.session = self
    }

    func connect(peer: String, profile: String) {
        transport.async { [self] in
            do {
                guard video.active else { return }
                let client = try factory(stateDirectory(), events)
                port = client
                try client.setForeground(true)
                guard LRVideoDecoderBridge.hardwareAvailable() else { throw SessionFailure.hardware }
                guard video.active else { return }
                try client.perform(.setBudget(video.limits))
                try client.perform(.setProfile(profile))
                guard case .status(let status) = try client.perform(.status),
                      status.ok, status.foreground, status.readOnly, status.verified, status.profile == profile,
                      video.active else { throw SessionFailure.rejected }
                try client.perform(.connect(peer))
            } catch {
                fail(SessionFailure(error))
            }
        }
    }

    func send(_ frame: Data, ifCurrent: @escaping () -> Bool) {
        transport.async { [weak self] in
            guard let self, let port = self.port, self.video.active, ifCurrent() else { return }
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

    func close(completion: @escaping () -> Void) {
        let group = DispatchGroup()
        group.enter()
        video.stop { group.leave() }
        transport.async(group: group) { [self] in
            if let port {
                try? port.setForeground(false)
                _ = try? port.perform(.disconnect)
                try? port.close()
            }
            port = nil
        }
        group.notify(queue: .main, execute: completion)
    }
}
