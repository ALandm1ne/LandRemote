import Foundation

/// Single-interface authority. An unchanged observation must never reach Go,
/// because even an identical set_network retires the active session.
public struct NetworkSnapshot: Sendable {
    public enum Change: Equatable, Sendable {
        case unchanged
        case publish(NetworkConfig?)
    }

    public private(set) var current: NetworkConfig?
    public private(set) var vpnDetected = false
    private var generation: UInt64 = 0
    private var route = ""

    public init() {}

    public static func eligible(_ name: String, up: Bool, loopback: Bool) -> Bool {
        up && !loopback && name.hasPrefix("en") && (3...64).contains(name.utf8.count) &&
            name.utf8.dropFirst(2).allSatisfy { (48...57).contains($0) }
    }

    public enum ProxyPolicy: Equatable { case none, local, blocked }

    // Only loopback proxies may coexist on the physical link. A tunnel's
    // scoped settings never supply a source address or override en* policy.
    public static func proxyPolicy(_ settings: [String: Any], on name: String) -> ProxyPolicy {
        let scoped = settings["__SCOPED__"] as? [String: [String: Any]] ?? [:]
        var local = false
        for config in [settings, scoped[name] ?? [:]] {
            func enabled(_ key: String) -> Bool { (config[key] as? NSNumber)?.boolValue == true }
            if enabled("ProxyAutoConfigEnable") || enabled("ProxyAutoDiscoveryEnable") { return .blocked }
            for kind in ["HTTP", "HTTPS", "SOCKS"] where enabled(kind + "Enable") {
                guard let host = config[kind + "Proxy"] as? String,
                      host.lowercased() == "localhost" || IPLiteral.v4(host)?.first == 127 ||
                      host == "[::1]" || IPLiteral.v6(host).map(IPLiteral.render) == "::1" else { return .blocked }
                local = true
            }
        }
        // An idle utun entry without an enabled proxy is not a VPN signal.
        let tunnelProxy = scoped.contains { name, config in
            name.hasPrefix("utun") && ["HTTPEnable", "HTTPSEnable", "SOCKSEnable",
                                        "ProxyAutoConfigEnable", "ProxyAutoDiscoveryEnable"].contains {
                (config[$0] as? NSNumber)?.boolValue == true
            }
        }
        return local || tunnelProxy ? .local : .none
    }

    public static func prefixLength(_ mask: [UInt8]) -> Int? {
        guard mask.count == 4 || mask.count == 16 else { return nil }
        var prefix = 0
        for (index, byte) in mask.enumerated() {
            let ones = byte.nonzeroBitCount
            guard byte == (UInt8.max << (8 - ones)), ones == 0 || prefix == index * 8 else { return nil }
            prefix += ones
        }
        return prefix
    }

    public static func normalize(_ addresses: [String]) -> [String] {
        let valid = Set(addresses.compactMap(CIDR.init))
        // Prefer private addresses within each family. Keep a ULA even if
        // there are more than sixteen public IPv4 aliases.
        var selected = Array(valid.sorted(by: CIDR.preferred).prefix(16))
        guard let lan = valid.filter({ $0.lan }).min(by: CIDR.preferred) else { return [] }
        if !selected.contains(lan) { selected[15] = lan }
        return selected.map(\.text)
    }

    public mutating func update(interface: String, addresses: [String], route: String,
                                up: Bool = true, loopback: Bool = false, cellular: Bool = false,
                                vpnDetected: Bool = false) -> Change {
        let valid = !cellular && Self.eligible(interface, up: up, loopback: loopback)
        let normalized = valid ? Self.normalize(addresses) : []
        // A change to this UI hint alone must never advance the Go generation.
        self.vpnDetected = vpnDetected && !normalized.isEmpty
        if let current, current.interface == interface, current.addresses == normalized,
           self.route == route { return .unchanged }
        guard !normalized.isEmpty, generation < .max else {
            guard current != nil else { return .unchanged }
            current = nil
            return .publish(nil)
        }
        generation += 1
        self.route = route
        current = NetworkConfig(generation: generation, interface: interface, addresses: normalized)
        return .publish(current)
    }
}

// Parse literals only. No DNS lookup, scope ID, or legacy integer IPv4 spelling.
enum IPLiteral {
    static func v4(_ text: String) -> [UInt8]? {
        let parts = text.split(separator: ".", omittingEmptySubsequences: false)
        guard parts.count == 4 else { return nil }
        let octets = parts.compactMap { part -> UInt8? in
            guard let n = UInt8(part), String(n) == part else { return nil }
            return n
        }
        return octets.count == 4 ? octets : nil
    }

    static func v6(_ text: String) -> [UInt16]? {
        guard text.contains(":"), text.utf8.count <= 45 else { return nil }
        var address = text
        if text.contains("."), let colon = text.lastIndex(of: ":") {
            guard let v = v4(String(text[text.index(after: colon)...])) else { return nil }
            let hi = UInt16(v[0]) << 8 | UInt16(v[1])
            let lo = UInt16(v[2]) << 8 | UInt16(v[3])
            address = String(text[...colon]) + String(hi, radix: 16) + ":" + String(lo, radix: 16)
        }
        func words(_ part: String) -> [UInt16]? {
            if part.isEmpty { return [] }
            var result = [UInt16]()
            for word in part.split(separator: ":", omittingEmptySubsequences: false) {
                guard (1...4).contains(word.count), word.allSatisfy({ $0.isASCII && $0.isHexDigit }),
                      let value = UInt16(word, radix: 16) else { return nil }
                result.append(value)
            }
            return result
        }
        let parts = address.components(separatedBy: "::")
        guard let left = words(parts[0]) else { return nil }
        if parts.count == 1 { return left.count == 8 ? left : nil }
        guard parts.count == 2, let right = words(parts[1]), left.count + right.count < 8 else { return nil }
        return left + Array(repeating: 0, count: 8 - left.count - right.count) + right
    }

    static func render(_ words: [UInt16]) -> String {
        var best = 0..<0, start = 0
        for i in words.indices {
            if words[i] != 0 { start = i + 1 }
            else if i + 1 - start > max(1, best.count) { best = start..<(i + 1) }
        }
        let hex = words.map { String($0, radix: 16) }
        guard !best.isEmpty else { return hex.joined(separator: ":") }
        return hex[..<best.lowerBound].joined(separator: ":") + "::" +
            hex[best.upperBound...].joined(separator: ":")
    }
}

private struct CIDR: Hashable {
    let text: String
    let ipv4, lan: Bool

    static func preferred(_ a: CIDR, _ b: CIDR) -> Bool {
        if a.ipv4 != b.ipv4 { return a.ipv4 }
        if a.lan != b.lan { return a.lan }
        return a.text < b.text
    }

    init?(_ raw: String) {
        let fields = raw.split(separator: "/", omittingEmptySubsequences: false)
        guard fields.count == 2, let prefix = UInt8(fields[1]), String(prefix) == fields[1] else { return nil }
        let ip = String(fields[0])
        if let v = IPLiteral.v4(ip) {
            let a = v[0], b = v[1]
            guard prefix <= 32, a != 127, !(a == 169 && b == 254), !(224...239).contains(a),
                  !(a == 198 && (18...19).contains(b)), ip != "0.0.0.0", ip != "255.255.255.255" else { return nil }
            ipv4 = true
            lan = a == 10 || (a == 172 && (16...31).contains(b)) || (a == 192 && b == 168)
            text = raw
        } else {
            guard prefix <= 128, let v = IPLiteral.v6(ip),
                  v[0] & 0xffc0 != 0xfe80, v[0] & 0xff00 != 0xff00,
                  !(v.prefix(5).allSatisfy { $0 == 0 } && v[5] == 0xffff),
                  !(v.prefix(7).allSatisfy { $0 == 0 } && v[7] <= 1) else { return nil }
            ipv4 = false
            lan = v[0] & 0xfe00 == 0xfc00
            text = IPLiteral.render(v) + "/\(prefix)"
        }
    }
}
