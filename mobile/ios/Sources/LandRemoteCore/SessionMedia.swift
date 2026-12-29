import Foundation

/// Hardware negotiation is fixed for the session. The live cap can fall and recover
/// independently, without advertising a decoder mode that failed the probe.
public struct ThermalPolicy {
    private var stableSince: TimeInterval?
    public init() {}

    public mutating func ceiling(now: TimeInterval, stable: Bool, critical: Bool) -> UInt32 {
        guard stable, !critical else {
            stableSince = nil
            return critical ? 0 : 30
        }
        if stableSince == nil || now < (stableSince ?? now) { stableSince = now }
        return now - (stableSince ?? now) >= 60 ? 60 : 30
    }

    /// nil is the critical shutdown decision. Zero on the wire means automatic.
    public static func liveCap(requested: Int, ceiling: UInt32, hardware: UInt32) -> Int? {
        let cap = min(ceiling, hardware)
        guard cap > 0 else { return nil }
        return cap < 60 ? Int(cap) : requested
    }
}

public struct PresentationStats: Equatable {
    public let fps: Double
    public let meanLatencyMs: Double?
    public let dropped, presented: Int
    public let width, height: UInt32
}

/// Only include frames confirmed by the VT/Metal callback and visible in the
/// current generation. Arrival and presentation share the local monotonic clock.
public struct PresentationMeter {
    private var start: UInt64
    private var elapsed: UInt64 = 0
    private var count = 0
    private var shown = 0
    private var drops = 0

    public init(now: UInt64) { start = now }

    public mutating func present(arrival: UInt64, now: UInt64) {
        guard now >= arrival else { return }
        elapsed += now - arrival
        count += 1
        shown += 1
    }

    public mutating func drop() { drops += 1 }

    public mutating func sample(now: UInt64, width: UInt32, height: UInt32) -> PresentationStats {
        let rate = now > start ? Double(count) * 1e9 / Double(now - start) : 0
        let delay = count > 0 ? Double(elapsed) / Double(count) / 1e6 : nil
        start = now
        count = 0
        elapsed = 0
        return PresentationStats(fps: rate, meanLatencyMs: delay, dropped: drops,
                                 presented: shown, width: width, height: height)
    }
}

public enum TouchMode: String {
    case direct, pointer

    public static func load(peer: String, pad: Bool, defaults: UserDefaults = .standard) -> Self {
        defaults.string(forKey: "input.mode." + peer).flatMap(Self.init(rawValue:)) ?? (pad ? .direct : .pointer)
    }

    public func save(peer: String, defaults: UserDefaults = .standard) {
        defaults.set(rawValue, forKey: "input.mode." + peer)
    }
}

/// Keep the existing per-peer mute key shared by setup and the live player.
public enum RemoteSound {
    public static func enabled(peer: String, defaults: UserDefaults = .standard) -> Bool {
        !defaults.bool(forKey: "session.muted." + peer)
    }

    public static func save(enabled: Bool, peer: String, defaults: UserDefaults = .standard) {
        defaults.set(!enabled, forKey: "session.muted." + peer)
    }
}
