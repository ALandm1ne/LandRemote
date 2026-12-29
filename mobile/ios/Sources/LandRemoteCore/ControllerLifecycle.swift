import Foundation

public protocol ControllerPort: AnyObject {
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

/// One irreversible fence per authenticated handle. Calls into Go never
/// hold the lock, so cancellation can interrupt a probe, pair or connect.
public final class ControllerLifecycle {
    private let lock = NSLock()
    private var stopped = false
    private var revoked = false
    public init() {}

    public var active: Bool { lock.withLock { !stopped } }

    public func fence(revokeNetwork: Bool = false) {
        lock.withLock {
            stopped = true
            revoked = revoked || revokeNetwork
        }
    }

    @discardableResult
    private func submit(_ command: ControllerCommand, to client: ControllerPort) throws -> ControllerReply {
        guard active else { throw ControllerFailure.closed }
        let reply = try client.perform(command)
        guard active else { throw ControllerFailure.closed }
        return reply
    }

    public func manage(_ command: ControllerCommand, on client: ControllerPort,
                       network: NetworkConfig?) throws -> ControllerReply {
        switch command {
        case .pair, .probePeerStatuses:
            guard let network else { throw ControllerFailure.networkUnavailable }
            try submit(.setNetwork(network), to: client)
            try submit(.setProfile(""), to: client)
        default: break
        }
        return try submit(command, to: client)
    }

    public func view(_ peer: String, on client: ControllerPort, network: NetworkConfig,
                     limits: DecodeLimits, mode: SessionMode = .readOnly,
                     bitrate: Int = 0, maxFPS: Int = 0, muted: Bool = true,
                     authorize: (DecodeBudget) throws -> Void) throws {
        try submit(.setNetwork(network), to: client)
        try client.setForeground(true)
        guard case .budget(let budget) = try submit(.setBudget(limits), to: client) else {
            throw ControllerFailure.unverifiedBudget
        }
        try authorize(DecodeSelection.intersect(limits, budget))
        try submit(.setProfile(""), to: client)
        guard case .status(let status) = try submit(.status, to: client),
              status.state == "idle", status.ok, status.readOnly, status.foreground,
              status.verified, status.profile.isEmpty else { throw ControllerFailure.notReady }
        try submit(.setMediaPrefs(targetBitrateMbps: bitrate, maxFPS: maxFPS), to: client)
        // Audio has to be negotiated before the offer. Muting is live afterwards.
        _ = try? submit(.setAudio(enabled: true, muted: muted), to: client)
        if mode == .desktop {
            try submit(.setRenderCaps, to: client)
            // One negotiation only. Go replays a mode only after remembered consent.
            try submit(.setDisplayEnabled(enabled: true), to: client)
        }
        try submit(.connect(peer, mode: mode), to: client)
    }

    /// Called once on the ownership queue. Close itself can wait on Go work,
    /// or return early inside a callback. Bound both paths with one deadline.
    public func drain(_ client: ControllerPort?, native: DispatchGroup,
                      timeout: TimeInterval = 2.5) throws {
        fence()
        let deadline = DispatchTime.now() + timeout
        if let client {
            let revoke = lock.withLock { revoked }
            let closed = DispatchSemaphore(value: 0)
            DispatchQueue.global(qos: .userInitiated).async {
                if revoke { _ = try? client.perform(.setNetwork(nil)) }
                try? client.setForeground(false)
                _ = try? client.perform(.disconnect)
                do {
                    try client.close()
                    repeat {
                        if case .status(let status) = try client.perform(.status), status.state == "closed" {
                            closed.signal()
                            return
                        }
                        Thread.sleep(forTimeInterval: 0.020)
                    } while DispatchTime.now() < deadline
                } catch {
                    // No proof of closure. The owner will remain quarantined.
                }
            }
            guard closed.wait(timeout: deadline) == .success else { throw ControllerFailure.retirementFailed }
        }
        guard native.wait(timeout: deadline) == .success else { throw ControllerFailure.retirementFailed }
    }
}
