import Foundation

public enum WireError: Error {
    case invalidPacket, invalidRecord, invalidCommand
}

public struct AU2Packet: Sendable {
    public let epoch: UInt64
    public let configId: UInt32
    public let tagged: Bool
    public let isIDR: Bool
    public let seq: UInt64
    public let rawRtp90k: UInt32
    public let receivedNs: Int64
    public let captureNs: Int64
    public let annexB: Data
}

extension AU2Packet {
    /// Parse while the gomobile buffer is borrowed. All metadata is returned by
    /// value, and the sole escaping byte range is copied before returning.
    public init(_ packet: Data) throws {
        let start = WireCodec.headerSize + WireCodec.au2HeaderSize
        guard (start + 4 ... start + WireCodec.maxAU).contains(packet.count) else {
            throw WireError.invalidPacket
        }
        self = try packet.withUnsafeBytes { (bytes: UnsafeRawBufferPointer) in
            func little<T: FixedWidthInteger>(_ type: T.Type, _ offset: Int) -> T {
                T(littleEndian: bytes.loadUnaligned(fromByteOffset: offset, as: type))
            }
            guard let base = bytes.baseAddress,
                  little(UInt32.self, 0) == UInt32(bytes.count - WireCodec.headerSize),
                  little(UInt16.self, 4) == WireCodec.Kind.videoAU2.rawValue,
                  little(UInt16.self, 6) == 0 else { throw WireError.invalidPacket }

            func read<T: FixedWidthInteger>(_ type: T.Type, _ offset: Int) -> T {
                little(type, WireCodec.headerSize + offset)
            }
            let epoch = read(UInt64.self, 0)
            let configId = read(UInt32.self, 8)
            let flags = read(UInt32.self, 12)
            let seq = read(UInt64.self, 16)
            let rawRtp90k = read(UInt32.self, 24)
            let reserved = read(UInt32.self, 28)
            let receivedNs = read(Int64.self, 32)
            let captureNs = read(Int64.self, 40)
            guard epoch != 0, configId != 0, seq != 0, flags & ~3 == 0, reserved == 0 else {
                throw WireError.invalidPacket
            }

            var prefix = start
            while prefix < bytes.count && bytes[prefix] == 0 { prefix += 1 }
            guard prefix >= start + 2, prefix < bytes.count - 1, bytes[prefix] == 1 else {
                throw WireError.invalidPacket
            }
            return AU2Packet(
                epoch: epoch, configId: configId, tagged: flags & 1 != 0, isIDR: flags & 2 != 0,
                seq: seq, rawRtp90k: rawRtp90k, receivedNs: receivedNs, captureNs: captureNs,
                annexB: Data(bytes: base.advanced(by: start), count: bytes.count - start)
            )
        }
    }
}

/// Use WireCodec.decode at the Go boundary. A keyed Decoder alone loses
/// duplicate keys, escaped decimal strings, and integer token spelling.
public protocol WireRecord: Codable, Sendable {
    associatedtype CodingKeys: CodingKey & CaseIterable
    func validate() throws
}

public enum WireCodec {
    public static let headerSize = 8
    public static let au2HeaderSize = 48
    public static let maxAU = 4 << 20
    public static let maxJSON = 65_536
    public enum Kind: UInt16 {
        case videoAU2 = 31, configAck = 32, present2 = 33
    }

    public static func decode<T: WireRecord>(_ type: T.Type, from text: String) throws -> T {
        guard text.utf8.count <= maxJSON else { throw WireError.invalidRecord }
        return try decode(type, from: Data(text.utf8))
    }

    public static func decode<T: WireRecord>(_ type: T.Type, from data: Data) throws -> T {
        guard data.count <= maxJSON, String(data: data, encoding: .utf8) != nil else {
            throw WireError.invalidRecord
        }
        var scanner = FlatRecordScanner(bytes: Array(data))
        try scanner.check(keys: Set(T.CodingKeys.allCases.map(\.stringValue)))
        let value = try JSONDecoder().decode(type, from: data)
        try value.validate()
        return value
    }

    public static func encode<T: WireRecord>(_ record: T) throws -> Data {
        try record.validate()
        let data = try JSONEncoder().encode(record)
        guard data.count <= maxJSON else { throw WireError.invalidRecord }
        return data
    }

    public static func frame(_ ack: ConfigAck) throws -> Data {
        try packet(.configAck, body: encode(ack))
    }

    public static func frame(_ receipt: PresentReceipt) throws -> Data {
        try packet(.present2, body: encode(receipt))
    }

    private static func packet(_ kind: Kind, body: Data) -> Data {
        var packet = Data(capacity: headerSize + body.count)
        var length = UInt32(body.count).littleEndian
        var type = kind.rawValue.littleEndian
        withUnsafeBytes(of: &length) { packet.append(contentsOf: $0) }
        withUnsafeBytes(of: &type) { packet.append(contentsOf: $0) }
        packet.append(contentsOf: [0, 0])
        packet.append(body)
        return packet
    }
}

/// These records contain only strings, unsigned integers and booleans.
/// Scan the closed, flat grammar before passing it to Foundation for type
/// and range checks. No recursion or conversion through Double.
private struct FlatRecordScanner {
    let bytes: [UInt8]
    var index = 0

    mutating func check(keys: Set<String>) throws {
        var remaining = keys
        skipSpace()
        try expect(0x7b) // {
        while !remaining.isEmpty {
            skipSpace()
            let token = try quoted()
            let key = try JSONDecoder().decode(String.self, from: Data(token))
            guard key.utf8.allSatisfy({ $0 < 128 }), remaining.remove(key) != nil else {
                throw WireError.invalidRecord
            }
            skipSpace()
            try expect(0x3a) // :
            skipSpace()
            if index < bytes.count && bytes[index] == 0x22 {
                let value = try quoted()
                if ["epoch", "seq", "captureNs", "receivedNs"].contains(key),
                   value.contains(0x5c) { throw WireError.invalidRecord }
            } else if bytes[index...].starts(with: "true".utf8) {
                index += 4
            } else if bytes[index...].starts(with: "false".utf8) {
                index += 5
            } else {
                let start = index
                while index < bytes.count && (48...57).contains(bytes[index]) { index += 1 }
                guard index > start, index == start + 1 || bytes[start] != 48 else {
                    throw WireError.invalidRecord
                }
            }
            skipSpace()
            try expect(remaining.isEmpty ? 0x7d : 0x2c) // } or ,
        }
        skipSpace()
        guard index == bytes.count else { throw WireError.invalidRecord }
    }

    private mutating func quoted() throws -> ArraySlice<UInt8> {
        let start = index
        try expect(0x22)
        while index < bytes.count {
            let byte = bytes[index]
            index += 1
            if byte == 0x22 { return bytes[start..<index] }
            guard byte >= 0x20 else { throw WireError.invalidRecord }
            if byte == 0x5c {
                guard index < bytes.count else { throw WireError.invalidRecord }
                let escape = bytes[index]
                index += 1
                if escape == 0x75 {
                    // Never allow Foundation to substitute U+FFFD for a lone surrogate.
                    let unit = try codeUnit()
                    if (0xd800...0xdbff).contains(unit) {
                        try expect(0x5c)
                        try expect(0x75)
                        let low = try codeUnit()
                        guard (0xdc00...0xdfff).contains(low) else { throw WireError.invalidRecord }
                    } else if (0xdc00...0xdfff).contains(unit) {
                        throw WireError.invalidRecord
                    }
                }
            }
        }
        throw WireError.invalidRecord
    }

    private mutating func codeUnit() throws -> UInt16 {
        guard index + 4 <= bytes.count else { throw WireError.invalidRecord }
        let digits = bytes[index..<(index + 4)]
        guard digits.allSatisfy({ (48...57).contains($0) || (65...70).contains($0) || (97...102).contains($0) }),
              let unit = UInt16(String(decoding: digits, as: UTF8.self), radix: 16) else {
            throw WireError.invalidRecord
        }
        index += 4
        return unit
    }

    private mutating func skipSpace() {
        while index < bytes.count && [9, 10, 13, 32].contains(bytes[index]) { index += 1 }
    }

    private mutating func expect(_ byte: UInt8) throws {
        guard index < bytes.count, bytes[index] == byte else { throw WireError.invalidRecord }
        index += 1
    }
}

@propertyWrapper
public struct WireDecimal<Integer: FixedWidthInteger & Sendable>: Codable, Equatable, Sendable {
    public let wrappedValue: Integer

    public init(wrappedValue: Integer) { self.wrappedValue = wrappedValue }

    public init(from decoder: Decoder) throws {
        let text = try decoder.singleValueContainer().decode(String.self)
        guard let value = Integer(text, radix: 10), String(value) == text else {
            throw WireError.invalidRecord
        }
        wrappedValue = value
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        try container.encode(String(wrappedValue))
    }
}

public struct VideoConfig: WireRecord, Equatable {
    public let configId: UInt32
    @WireDecimal public var epoch: UInt64
    public let codec, profile: String
    public let level: Int
    public let tier, framing: String
    public let codedW, codedH, visibleX, visibleY, visibleW, visibleH: UInt32
    public let chroma: String
    public let bitDepth: Int
    public let primaries, transfer, matrix, range: String
    public let maxAU: UInt32

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case configId, epoch, codec, profile, level, tier, framing
        case codedW, codedH, visibleX, visibleY, visibleW, visibleH
        case chroma, bitDepth, primaries, transfer, matrix, range, maxAU
    }

    public func validate() throws {
        guard configId > 0, epoch > 0, maxAU > 0, maxAU <= UInt32(WireCodec.maxAU),
              !codec.isEmpty, !profile.isEmpty, !framing.isEmpty, (0...62).contains(level),
              bitDepth == 8 || bitDepth == 10 else { throw WireError.invalidRecord }
        if codedW | codedH | visibleX | visibleY | visibleW | visibleH == 0 { return }
        guard visibleW > 0, visibleH > 0, visibleW <= codedW, visibleH <= codedH,
              visibleX <= codedW - visibleW, visibleY <= codedH - visibleH else {
            throw WireError.invalidRecord
        }
    }
}

public struct ConfigAck: WireRecord, Equatable {
    public let configId: UInt32
    @WireDecimal public var epoch: UInt64
    public let ok: Bool
    public let reason: String

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case configId, epoch, ok, reason
    }

    public init(configId: UInt32, epoch: UInt64, ok: Bool, reason: String = "") {
        self.configId = configId
        _epoch = WireDecimal(wrappedValue: epoch)
        self.ok = ok
        self.reason = reason
    }

    public func validate() throws {
        guard configId > 0, epoch > 0, reason.utf8.count <= 128 else { throw WireError.invalidRecord }
    }
}

public struct PresentReceipt: WireRecord, Equatable {
    public let shown, active, tagged: Bool
    public let width, height: UInt32
    @WireDecimal public var seq: UInt64
    @WireDecimal public var captureNs: Int64
    @WireDecimal public var receivedNs: Int64
    @WireDecimal public var epoch: UInt64
    public let configId: UInt32

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case shown, active, tagged, width, height, seq, captureNs, receivedNs, epoch, configId
    }

    public init(shown: Bool, active: Bool, tagged: Bool, width: UInt32, height: UInt32,
                seq: UInt64, captureNs: Int64, receivedNs: Int64, epoch: UInt64, configId: UInt32) {
        self.shown = shown
        self.active = active
        self.tagged = tagged
        self.width = width
        self.height = height
        _seq = WireDecimal(wrappedValue: seq)
        _captureNs = WireDecimal(wrappedValue: captureNs)
        _receivedNs = WireDecimal(wrappedValue: receivedNs)
        _epoch = WireDecimal(wrappedValue: epoch)
        self.configId = configId
    }

    public func validate() throws {
        guard epoch > 0, configId > 0, seq > 0, shown ? (width > 0 && height > 0) : !active else {
            throw WireError.invalidRecord
        }
    }
}

/// The hardware report in a set_budget request includes positive verification.
public struct DecodeLimits: WireRecord, Equatable {
    public let verified: Bool
    public let maxWidth, maxHeight, maxFPS, maxAU, maxProfile, maxLevel, maxDPB, maxRefs: UInt32
    public let maxMemoryBytes: UInt64

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case verified
        case maxWidth = "max_width", maxHeight = "max_height", maxFPS = "max_fps"
        case maxAU = "max_au", maxProfile = "max_profile", maxLevel = "max_level"
        case maxDPB = "max_dpb", maxRefs = "max_refs", maxMemoryBytes = "max_memory_bytes"
    }

    public init(verified: Bool, maxWidth: UInt32, maxHeight: UInt32, maxFPS: UInt32,
                maxAU: UInt32 = 4_194_304, maxProfile: UInt32 = 100, maxLevel: UInt32 = 52,
                maxDPB: UInt32 = 16, maxRefs: UInt32 = 16, maxMemoryBytes: UInt64) {
        self.verified = verified
        self.maxWidth = maxWidth
        self.maxHeight = maxHeight
        self.maxFPS = maxFPS
        self.maxAU = maxAU
        self.maxProfile = maxProfile
        self.maxLevel = maxLevel
        self.maxDPB = maxDPB
        self.maxRefs = maxRefs
        self.maxMemoryBytes = maxMemoryBytes
    }

    public func validate() throws {
        guard verified, maxWidth >= 2, maxHeight >= 2, maxFPS > 0, maxAU > 0, maxProfile >= 100,
              maxLevel >= 10, maxDPB > 0, maxRefs > 0, maxMemoryBytes > 0 else {
            throw WireError.invalidRecord
        }
    }
}

/// The intersected internal/media.DecodeBudget callback omits "verified".
public struct DecodeBudget: WireRecord, Equatable {
    public let maxWidth, maxHeight, maxFPS, maxAU, maxProfile, maxLevel, maxDPB, maxRefs: UInt32
    public let maxMemoryBytes: UInt64

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case maxWidth = "max_width", maxHeight = "max_height", maxFPS = "max_fps"
        case maxAU = "max_au", maxProfile = "max_profile", maxLevel = "max_level"
        case maxDPB = "max_dpb", maxRefs = "max_refs", maxMemoryBytes = "max_memory_bytes"
    }

    public func validate() throws {
        // media.ProductBudget caps the DPB, one NV12 surface and one compressed AU.
        let memoryLimit = UInt64(184_320 * 384 + 3_840 * 2_160 * 3 / 2 + WireCodec.maxAU)
        guard (2...3840).contains(maxWidth), (2...2160).contains(maxHeight), (1...60).contains(maxFPS),
              maxAU > 0, maxAU <= UInt32(WireCodec.maxAU), maxProfile == 100, (10...52).contains(maxLevel),
              (1...16).contains(maxDPB), maxRefs > 0, maxRefs <= maxDPB,
              maxMemoryBytes > 0, maxMemoryBytes <= memoryLimit else {
            throw WireError.invalidRecord
        }
    }
}

public struct ControllerStatus: WireRecord, Equatable {
    public let ok: Bool
    public let state: String
    public let readOnly, foreground: Bool
    public let profile: String
    public let verified: Bool

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case ok, state, readOnly = "read_only", foreground, profile, verified
    }

    public func validate() throws {
        // status() also forwards the intermediate states of clientcore.Session.
        let states = ["idle", "authorizing", "negotiating", "connecting", "connected", "await_idr",
                      "configuring", "await_present", "streaming", "closing", "closed"]
        guard ok, readOnly, states.contains(state), validProfile(profile) else {
            throw WireError.invalidRecord
        }
    }
}

private func validProfile(_ profile: String) -> Bool {
    profile.utf8.count <= 128 && !profile.utf8.contains { $0 == 0 || $0 == 10 || $0 == 13 }
}

/// Only read-only controller commands are representable.
public enum ControllerCommand: Encodable, Sendable {
    case status
    case setBudget(DecodeLimits)
    case setProfile(String)
    case connect(String)
    case disconnect
    case submitPresent(PresentReceipt)

    private enum CodingKeys: String, CodingKey { case command, budget, profile, peer, present }

    public func json() throws -> String {
        let data = try JSONEncoder().encode(self)
        guard data.count <= WireCodec.maxJSON else { throw WireError.invalidCommand }
        return String(decoding: data, as: UTF8.self)
    }

    public func encode(to encoder: Encoder) throws {
        var object = encoder.container(keyedBy: CodingKeys.self)
        switch self {
        case .status:
            try object.encode("status", forKey: .command)
        case .setBudget(let budget):
            try budget.validate()
            try object.encode("set_budget", forKey: .command)
            try object.encode(budget, forKey: .budget)
        case .setProfile(let profile):
            guard validProfile(profile) else { throw WireError.invalidCommand }
            try object.encode("set_profile", forKey: .command)
            try object.encode(profile, forKey: .profile)
        case .connect(let peer):
            guard !peer.isEmpty else { throw WireError.invalidCommand }
            try object.encode("connect", forKey: .command)
            try object.encode(peer, forKey: .peer)
        case .disconnect:
            try object.encode("disconnect", forKey: .command)
        case .submitPresent(let receipt):
            try receipt.validate()
            try object.encode("submit_present", forKey: .command)
            try object.encode(receipt, forKey: .present)
        }
    }
}
