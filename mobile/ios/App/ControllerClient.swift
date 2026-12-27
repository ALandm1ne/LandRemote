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

#if canImport(Controller)
extension ControllerEventsProxy: ControllerEventsProtocol {}

private final class GoPort: ControllerPort {
    private let client: ControllerClient

    init(directory: String, events: ControllerEventsProxy) throws {
        var error: NSError?
        guard let client = ControllerNewClient(directory, events, &error), error == nil else {
            throw SessionFailure.unavailable
        }
        self.client = client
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
    case locked = "Unlock this device to access the Keychain."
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

    @objc func onError(_ code: String?, message: String?) { session?.fail(.video) }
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
                let directory = try FileManager.default.url(for: .applicationSupportDirectory,
                    in: .userDomainMask, appropriateFor: nil, create: true)
                _ = try KeychainAdapter().load()
                guard video.active else { return }
                let client = try factory(directory.path, events)
                port = client
                try client.setForeground(true)
                guard LRVideoDecoderBridge.hardwareAvailable() else { throw SessionFailure.hardware }
                guard video.active else { return }
                try request(.setBudget(video.limits), using: client)
                try request(.setProfile(profile), using: client)
                let status = try WireCodec.decode(ControllerStatus.self, from: client.request(try ControllerCommand.status.json()))
                guard status.ok, status.foreground, status.readOnly, status.verified, status.profile == profile,
                      video.active else { throw SessionFailure.rejected }
                try request(.connect(peer), using: client)
            } catch KeychainAdapter.Failure.locked {
                fail(.locked)
            } catch {
                fail(error as? SessionFailure ?? .rejected)
            }
        }
    }

    private struct Result: Decodable { let ok: Bool; let error: String? }

    private func request(_ command: ControllerCommand, using client: ControllerPort) throws {
        let response = client.request(try command.json())
        let result = try JSONDecoder().decode(Result.self, from: Data(response.utf8))
        guard result.ok else {
            throw result.error == "platform_unavailable" ? SessionFailure.unavailable : SessionFailure.rejected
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
                try? request(.disconnect, using: port)
                try? port.close()
            }
            port = nil
        }
        group.notify(queue: .main, execute: completion)
    }
}
