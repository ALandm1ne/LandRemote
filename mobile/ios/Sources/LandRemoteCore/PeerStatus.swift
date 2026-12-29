public enum PeerAvailabilityState: String, Codable, CaseIterable, Sendable {
    case ready, busy, restricted, online, offline, unknown

    public var isOnline: Bool {
        switch self {
        case .ready, .busy, .restricted, .online: return true
        case .offline, .unknown: return false
        }
    }
}

extension PeerStatusSnapshot {
    /// Match the controller's lease. Presence-only rows have no signed
    /// timestamp, and clock skew must never extend the local observation.
    public func remainingLifetime(at unixTime: Double) -> Double {
        let age = updatedAt == 0 ? 0 : max(0, unixTime - Double(updatedAt))
        return max(0, 30 - age)
    }

    /// Signaling can be absent for reachable LAN hosts. Only the session
    /// handshake grants control, even when the host reports that it is ready.
    public func allows(_ mode: SessionMode) -> Bool {
        state != .busy && (mode == .readOnly || (state != .restricted && controlMode != "read-only"))
    }
}

public struct DeviceGroup: Equatable, Sendable {
    public let isOnline: Bool
    public let peers: [PeerRecord]
}

extension PeerList {
    public var confirmedHosts: [PeerRecord] {
        peers.filter { $0.role == "host" && !$0.revoked && pendingSAS[$0.deviceID] == nil }
    }

    /// Partition in pairing order. A probe can only annotate existing hosts.
    public func deviceGroups(statuses: [String: PeerStatusSnapshot]) -> [DeviceGroup] {
        let hosts = confirmedHosts
        guard !hosts.isEmpty else { return [] }
        var online: [PeerRecord] = []
        var other: [PeerRecord] = []
        for peer in hosts {
            if statuses[peer.deviceID]?.state.isOnline == true {
                online.append(peer)
            } else {
                other.append(peer)
            }
        }
        return [DeviceGroup(isOnline: true, peers: online), DeviceGroup(isOnline: false, peers: other)]
    }
}
