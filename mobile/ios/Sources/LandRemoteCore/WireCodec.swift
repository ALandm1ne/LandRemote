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
    static var optionalKeys: Set<String> { get }
    func validate() throws
}

extension WireRecord {
    public static var optionalKeys: Set<String> { [] }
}

public enum WireCodec {
    public static let headerSize = 8
    public static let au2HeaderSize = 48
    public static let maxAU = 4 << 20
    public static let maxJSON = 65_536
    public enum Kind: UInt16 {
        case clearInput = 5, videoAU2 = 31, configAck = 32, present2 = 33
        case present3 = 37, mappedPointer = 56, inputEvent2 = 60
    }

    public static func decode<T: WireRecord>(_ type: T.Type, from text: String) throws -> T {
        guard text.utf8.count <= maxJSON else { throw WireError.invalidRecord }
        return try decode(type, from: Data(text.utf8))
    }

    public static func decode<T: WireRecord>(_ type: T.Type, from data: Data) throws -> T {
        try decode(type, from: data, additionalKeys: [])
    }

    static func decode<T: WireRecord>(_ type: T.Type, from data: Data, additionalKeys: Set<String>) throws -> T {
        guard data.count <= maxJSON, String(data: data, encoding: .utf8) != nil else {
            throw WireError.invalidRecord
        }
        var scanner = RecordScanner(bytes: Array(data))
        try scanner.check(keys: additionalKeys.union(T.CodingKeys.allCases.map(\.stringValue)),
                          optional: T.optionalKeys)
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

    static func packet(_ kind: Kind, body: Data) -> Data {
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

/// Check key uniqueness and lexical values before Foundation can coerce them.
struct RecordScanner {
    let bytes: [UInt8]
    var index = 0

    mutating func check(keys: Set<String>, optional: Set<String> = []) throws {
        try record(keys: keys.union(optional), optional: optional)
        skipSpace()
        guard index == bytes.count else { throw WireError.invalidRecord }
    }

    private mutating func record(keys: Set<String>, optional: Set<String> = []) throws {
        var remaining = keys
        skipSpace()
        try expect(0x7b) // {
        repeat {
            skipSpace()
            let token = try quoted()
            let key = try JSONDecoder().decode(String.self, from: Data(token))
            guard key.utf8.allSatisfy({ $0 < 128 }), remaining.remove(key) != nil else {
                throw WireError.invalidRecord
            }
            skipSpace()
            try expect(0x3a) // :
            skipSpace()
            if key == "peers" {
                let keys = Set(PeerRecord.CodingKeys.allCases.map(\.stringValue))
                try array { try $0.record(keys: keys, optional: ["label", "revoked_epoch", "last_lan_ip"]) }
            } else if key == "statuses" {
                let keys = Set(PeerStatusSnapshot.CodingKeys.allCases.map(\.stringValue))
                try array { try $0.record(keys: keys) }
            } else if key == "modes" {
                let keys = Set(DisplayMode.CodingKeys.allCases.map(\.stringValue))
                try array { try $0.record(keys: keys) }
            } else if key == "dpi_options" || key == "refresh_rates_hz" {
                try array { try $0.unsignedInteger() }
            } else if key == "mobile_safe_area" {
                try record(keys: Set(MobileSafeArea.CodingKeys.allCases.map(\.stringValue)))
            } else if key == "pending_sas" {
                try pendingCodes()
            } else if key == "signal" {
                try record(keys: Set(SignalSummary.CodingKeys.allCases.map(\.stringValue)))
            } else if key == "budget" {
                try record(keys: Set(DecodeBudget.CodingKeys.allCases.map(\.stringValue)))
            } else if index < bytes.count && bytes[index] == 0x22 {
                let value = try quoted()
                if ["epoch", "seq", "captureNs", "receivedNs", "presentId", "auSeq", "challengeId",
                    "editorGeneration", "editRevision", "actionID", "sourceRevision", "displayRevision",
                    "geometryRevision"].contains(key),
                   value.contains(0x5c) { throw WireError.invalidRecord }
            } else if bytes[index...].starts(with: "true".utf8) {
                index += 4
            } else if bytes[index...].starts(with: "false".utf8) {
                index += 5
            } else {
                if (key == "captureX" || key == "captureY" || key == "rtt_ms"),
                   index < bytes.count, bytes[index] == 45 {
                    index += 1
                }
                try unsignedInteger()
                // Go rounds these measurements to hundredths and tenths respectively.
                if (key == "loss_pct" || key == "rx_fps"), index < bytes.count, bytes[index] == 46 {
                    index += 1
                    let start = index
                    while index < bytes.count && (48...57).contains(bytes[index]) { index += 1 }
                    guard index > start else { throw WireError.invalidRecord }
                }
            }
            skipSpace()
        } while consumeComma()
        guard remaining.isSubset(of: optional) else { throw WireError.invalidRecord }
        try expect(0x7d) // }
    }

    private mutating func pendingCodes() throws {
        try expect(0x7b)
        skipSpace()
        var ids = Set<String>()
        if index < bytes.count && bytes[index] != 0x7d {
            repeat {
                skipSpace()
                let id = try JSONDecoder().decode(String.self, from: Data(quoted()))
                guard validDeviceID(id), ids.insert(id).inserted else { throw WireError.invalidRecord }
                skipSpace()
                try expect(0x3a)
                skipSpace()
                let code = try quoted().dropFirst().dropLast()
                guard code.count == 6, code.allSatisfy({ (48...57).contains($0) }) else {
                    throw WireError.invalidRecord
                }
                skipSpace()
            } while consumeComma()
        }
        try expect(0x7d)
    }

    private mutating func unsignedInteger() throws {
        let start = index
        while index < bytes.count && (48...57).contains(bytes[index]) { index += 1 }
        guard index > start, index == start + 1 || bytes[start] != 48 else { throw WireError.invalidRecord }
    }

    private mutating func array(_ element: (inout RecordScanner) throws -> Void) throws {
        try expect(0x5b) // [
        skipSpace()
        if index < bytes.count && bytes[index] != 0x5d {
            repeat {
                skipSpace()
                try element(&self)
                skipSpace()
            } while consumeComma()
        }
        try expect(0x5d) // ]
    }

    private mutating func consumeComma() -> Bool {
        guard index < bytes.count, bytes[index] == 0x2c else { return false }
        index += 1
        return true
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
        let states = ["idle", "managing", "authorizing", "negotiating", "connecting", "connected", "await_idr",
                      "configuring", "await_present", "streaming", "closing", "closed"]
        guard ok, states.contains(state), validProfile(profile) else {
            throw WireError.invalidRecord
        }
    }
}

private func validMediaPrefs(_ bitrate: Int, _ fps: Int) -> Bool {
    (0...300).contains(bitrate) && (fps == 0 || (15...60).contains(fps))
}

public struct SessionNetworkStats: WireRecord, Equatable {
    public let ok, active: Bool
    public let durationMs, rttMs, rxBitrateBps: Int64
    public let lossPct, rxFPS: Double
    public let effectiveFPSCap, maxFPSForRes, h264Level: Int
    public let capturePath, codec, transportPath: String
    public let targetBitrateMbps, requestedFPSCap: Int
    public let audioEnabled, audioActive, audioMuted: Bool

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case ok, active, durationMs = "duration_ms", rttMs = "rtt_ms", rxBitrateBps = "rx_bitrate_bps"
        case lossPct = "loss_pct", rxFPS = "rx_fps", effectiveFPSCap = "effective_fps_cap"
        case maxFPSForRes = "max_fps_for_res", h264Level = "h264_level", capturePath = "capture_path"
        case codec, transportPath = "transport_path", targetBitrateMbps = "target_bitrate_mbps"
        case requestedFPSCap = "requested_fps_cap", audioEnabled = "audio_enabled"
        case audioActive = "audio_active", audioMuted = "audio_muted"
    }

    public func validate() throws {
        guard ok, durationMs >= 0, rttMs >= -1, rxBitrateBps >= 0, (0...100).contains(lossPct),
              rxFPS.isFinite, rxFPS >= 0, effectiveFPSCap >= 0, maxFPSForRes >= 0, h264Level >= 0,
              validMediaPrefs(targetBitrateMbps, requestedFPSCap) else { throw WireError.invalidRecord }
    }
}

public enum DisplayOrientation: String, CaseIterable, Codable, Hashable, Sendable {
    case follow, landscape, portrait
}

private func fitsUInt32(_ value: Int) -> Bool { UInt32(exactly: value) != nil }

public struct MobileSafeArea: Codable, Equatable, Sendable {
    public let left, top, right, bottom: Int

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case left, top, right, bottom
    }

    public init(left: Int = 0, top: Int = 0, right: Int = 0, bottom: Int = 0) {
        self.left = left
        self.top = top
        self.right = right
        self.bottom = bottom
    }

    fileprivate var valid: Bool { [left, top, right, bottom].allSatisfy(fitsUInt32) }
}

public struct DisplayMode: Codable, Equatable, Sendable {
    public let width, height: Int
    public let refreshRatesHz: [Int]

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case width, height, refreshRatesHz = "refresh_rates_hz"
    }

    fileprivate var valid: Bool {
        fitsUInt32(width) && fitsUInt32(height) && refreshRatesHz.allSatisfy(fitsUInt32)
    }
}

public struct DisplayStateSnapshot: WireRecord, Equatable {
    public let ok, available, superScreenActive, sudoVDAInstalled: Bool
    public let currentWidth, currentHeight, currentHz, currentDPI, recommendedDPI: Int
    public let modes: [DisplayMode]
    public let dpiOptions: [Int]
    public let orientation: DisplayOrientation
    public let switching: Bool
    public let encodedWidth, encodedHeight, userPinnedDPI: Int
    public let cutoutAvoidance: Bool
    public let mobileSafeArea: MobileSafeArea
    public let remembered: Bool
    public let lastError: String?

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case ok, available, superScreenActive = "super_screen_active", sudoVDAInstalled = "sudovda_installed"
        case currentWidth = "current_width", currentHeight = "current_height", currentHz = "current_hz"
        case currentDPI = "current_dpi", recommendedDPI = "recommended_dpi", modes, dpiOptions = "dpi_options"
        case orientation, switching, encodedWidth = "encoded_width", encodedHeight = "encoded_height"
        case userPinnedDPI = "user_pinned_dpi", cutoutAvoidance = "cutout_avoidance"
        case mobileSafeArea = "mobile_safe_area", remembered, lastError = "last_error"
    }

    public static var optionalKeys: Set<String> { [CodingKeys.lastError.rawValue] }

    public func validate() throws {
        guard ok, [currentWidth, currentHeight, currentHz, currentDPI, recommendedDPI,
                   encodedWidth, encodedHeight, userPinnedDPI].allSatisfy(fitsUInt32),
              modes.allSatisfy(\.valid), dpiOptions.allSatisfy(fitsUInt32), mobileSafeArea.valid else {
            throw WireError.invalidRecord
        }
        if let lastError, !["display_failed", "display_unavailable", "store_error"].contains(lastError) {
            throw WireError.invalidRecord
        }
    }
}

private func validProfile(_ profile: String) -> Bool {
    profile.utf8.count <= 128 && !profile.utf8.contains { $0 == 0 || $0 == 10 || $0 == 13 }
}

private func validDeviceID(_ value: String) -> Bool {
    value.utf8.count == 64 && value.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
}

public struct PeerRecord: Codable, Equatable, Sendable {
    public let deviceID, pubkey, role: String
    public let label: String?
    public let pairedAt: Int64
    public let revoked: Bool
    public let revokedEpoch: UInt64?
    public let lastLANIP: String?

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case deviceID = "device_id", pubkey, role, label, pairedAt = "paired_at", revoked
        case revokedEpoch = "revoked_epoch", lastLANIP = "last_lan_ip"
    }

    public init(deviceID: String, pubkey: String, role: String = "host", label: String? = nil,
                pairedAt: Int64, revoked: Bool, revokedEpoch: UInt64? = nil, lastLANIP: String? = nil) {
        self.deviceID = deviceID
        self.pubkey = pubkey
        self.role = role
        self.label = label
        self.pairedAt = pairedAt
        self.revoked = revoked
        self.revokedEpoch = revokedEpoch
        self.lastLANIP = lastLANIP
    }

    public func renamed(_ name: String) -> PeerRecord {
        PeerRecord(deviceID: deviceID, pubkey: pubkey, role: role, label: name.isEmpty ? nil : name,
                   pairedAt: pairedAt, revoked: revoked, revokedEpoch: revokedEpoch, lastLANIP: lastLANIP)
    }

    fileprivate var valid: Bool {
        let name = label ?? ""
        guard let key = Data(base64Encoded: pubkey), key.count == 32,
              key.base64EncodedString() == pubkey else { return false }
        return validDeviceID(deviceID) && role == "host" && pairedAt > 0 && name.unicodeScalars.count <= 64 &&
            !name.unicodeScalars.contains { $0.properties.generalCategory == .control }
    }
}

/// Only the six fields projected by the controller are suitable for the directory.
public struct PeerStatusSnapshot: WireRecord, Equatable {
    public let peerID: String
    public let state: PeerAvailabilityState
    public let desktopState, controlMode, appVersion: String
    public let updatedAt: Int64

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case peerID = "peer_id", state, desktopState = "desktop_state", controlMode = "control_mode"
        case appVersion = "app_version", updatedAt = "updated_at"
    }

    public func validate() throws {
        guard validDeviceID(peerID), updatedAt >= 0,
              ["", "ordinary-desktop", "login-screen", "unknown"].contains(desktopState),
              ["", "desktop", "read-only"].contains(controlMode) else { throw WireError.invalidRecord }
        // The host may omit its version by sending an empty string. Only display version labels.
        if !appVersion.isEmpty {
            let version = #"\Av?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?\z"#
            guard appVersion.utf8.count <= 126, appVersion.range(of: version, options: .regularExpression) != nil
            else { throw WireError.invalidRecord }
        }
    }
}

public struct NetworkConfig: Codable, Sendable, Equatable {
    public let generation: UInt64
    public let interface: String
    public let addresses: [String]

    public init(generation: UInt64, interface: String, addresses: [String]) {
        self.generation = generation
        self.interface = interface
        self.addresses = addresses
    }
}

public struct SignalSummary: Codable, Sendable, Equatable {
    public let source, url, certPin: String
    public let hasToken: Bool

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case source, url, certPin = "cert_pin", hasToken = "has_token"
    }

    public init(source: String, url: String, certPin: String, hasToken: Bool) {
        self.source = source
        self.url = url
        self.certPin = certPin
        self.hasToken = hasToken
    }
}

private func validToken(_ token: String) -> Bool {
    token.utf8.count <= 4096 && token.trimmingCharacters(in: .whitespacesAndNewlines) == token &&
        !token.unicodeScalars.contains { $0.properties.generalCategory == .control }
}

private func validDirectAddress(_ address: String) -> Bool {
    guard let colon = address.lastIndex(of: ":") else { return false }
    let raw = address[address.index(after: colon)...]
    guard let port = UInt16(raw), port > 0, String(port) == raw else { return false }
    let host = String(address[..<colon])
    if host.hasPrefix("["), host.hasSuffix("]") {
        return IPLiteral.v6(String(host.dropFirst().dropLast())) != nil
    }
    if IPLiteral.v4(host) != nil { return true }
    let name = host.hasSuffix(".") ? String(host.dropLast()) : host
    guard (1...253).contains(name.utf8.count) else { return false }
    let labels = name.split(separator: ".", omittingEmptySubsequences: false)
    return labels.allSatisfy { label in
        (1...63).contains(label.count) && label.first != "-" && label.last != "-" &&
            label.allSatisfy { $0.isASCII && ($0.isLetter || $0.isNumber || $0 == "-") }
    } && !labels.allSatisfy { label in
        label.allSatisfy(\.isNumber) ||
            (label.lowercased().hasPrefix("0x") && label.dropFirst(2).allSatisfy(\.isHexDigit))
    }
}

private func validSignal(_ url: String, pin: String, token: String) -> Bool {
    guard url.utf8.count <= 2048, validToken(token),
          url.rangeOfCharacter(from: .whitespacesAndNewlines.union(.controlCharacters)) == nil,
          pin.utf8.count <= 102 else { return false }
    if !pin.isEmpty {
        let hex = (pin.lowercased().hasPrefix("sha256:") ? String(pin.dropFirst(7)) : pin)
            .replacingOccurrences(of: ":", with: "")
        guard hex.utf8.count == 64, hex.allSatisfy({ $0.isASCII && $0.isHexDigit }) else { return false }
    }
    if url.isEmpty { return pin.isEmpty && token.isEmpty }
    if url.hasPrefix("tcp://") || url.hasPrefix("tcp-tls://") {
        let tls = url.hasPrefix("tcp-tls://")
        return token.isEmpty && (tls || pin.isEmpty) && validDirectAddress(String(url.dropFirst(tls ? 10 : 6)))
    }
    guard url.hasPrefix("wss://"), let parts = URLComponents(string: url) else { return false }
    return parts.host?.isEmpty == false && parts.user == nil && parts.password == nil &&
        parts.query == nil && parts.fragment == nil
}

public struct PeerList: Decodable, Equatable, Sendable {
    public let deviceID: String
    public let peers: [PeerRecord]

    public let pendingSAS: [String: String]

    enum CodingKeys: String, CodingKey { case deviceID = "device_id", peers, pendingSAS = "pending_sas" }

    public init(from decoder: Decoder) throws {
        let fields = try decoder.container(keyedBy: CodingKeys.self)
        deviceID = try fields.decode(String.self, forKey: .deviceID)
        peers = try fields.decode([PeerRecord].self, forKey: .peers)
        pendingSAS = fields.contains(.pendingSAS) ? try fields.decode([String: String].self, forKey: .pendingSAS) : [:]
    }
}

public struct PairResult: Decodable, Equatable, Sendable {
    public let peerID, sas: String

    enum CodingKeys: String, CodingKey { case peerID = "peer_id", sas }
}

public enum ControllerReply: Equatable, Sendable {
    case success
    case status(ControllerStatus)
    case stats(SessionNetworkStats)
    case mediaPrefs(targetBitrateMbps: Int, requestedFPSCap: Int)
    case audio(enabled: Bool, muted: Bool)
    case displayState(DisplayStateSnapshot)
    case peers(PeerList)
    case statuses([PeerStatusSnapshot], retryable: Bool)
    case paired(PairResult)
    case signal(SignalSummary)
    case budget(DecodeBudget)
}

/// Never forward an unrecognized error payload or a platform diagnostic to the UI.
public enum ControllerFailure: String, Error {
    case sasUnconfirmed = "sas_unconfirmed"
    case unverifiedBudget = "unverified_budget"
    case notReady = "not_ready"
    case invalidPresent = "invalid_present"
    case sessionFailed = "session_failed"
    case networkUnavailable = "network_unavailable"
    case retirementFailed = "retirement_failed"
    case storeLocked = "store_locked"
    case secretStoreUnavailable = "secret_store_unavailable"
    case peerRevoked = "peer_revoked"
    case peerUnknown = "peer_unknown"
    case signalUnavailable = "signal_unavailable"
    case pairAuthFailed = "pair_auth_failed"
    case pairTLSFailed = "pair_tls_failed"
    case pairTimeout = "pair_timeout"
    case pairCodeInvalid = "pair_code_invalid"
    case pairNetworkDenied = "pair_network_denied"
    case pairFailed = "pair_failed"
    case busy, closed
    case readOnly = "read_only"
    case platformUnavailable = "platform_unavailable"
    case invalidRequest = "invalid_request"
    case storeError = "store_error"
    case controlDenied = "control_denied"
    case uncertifiedRender = "uncertified_render"
    case unsupportedControl = "unsupported_control"
    case displayUnavailable = "display_unavailable"
}

public enum SessionMode: Sendable { case readOnly, desktop }

public enum ControllerCommand: Encodable, Sendable {
    case status
    case stats
    case setMediaPrefs(targetBitrateMbps: Int? = nil, maxFPS: Int? = nil)
    case setAudio(enabled: Bool? = nil, muted: Bool? = nil)
    case setDisplayEnabled(enabled: Bool, peerID: String? = nil)
    case getDisplayState
    case setSuperScreen(enabled: Bool, width: Int = 0, height: Int = 0, dpi: Int = 0,
                        orientation: DisplayOrientation = .follow, cutoutAvoidance: Bool = false,
                        mobileSafeArea: MobileSafeArea? = nil, remember: Bool? = nil)
    case restoreDisplay
    case setNetwork(NetworkConfig?)
    case getSignalConfig
    case importSignalConfig(bundle: String, token: String?)
    case confirmPair(String)
    case setBudget(DecodeLimits)
    case setProfile(String)
    case connect(String, mode: SessionMode = .readOnly)
    case setRenderCaps
    case submitForeground(UInt64, PresentationID)
    case bindTextTarget(UInt64, UInt64)
    case cancelTextTarget(UInt64)
    case submitTextCommit(LocalEditor.Action, UInt64)
    case disconnect
    case submitPresent(PresentReceipt)
    case configureSignal(url: String, certPin: String, token: String)
    case listPeers
    case probePeerStatuses
    case upsertPeer(PeerRecord)
    case revokePeer(String)
    case pair(code: String, hostHint: String)

    private enum CodingKeys: String, CodingKey {
        case command, network, bundle, budget, profile, peer, present, url, certPin = "cert_pin", token
        case targetBitrateMbps = "target_bitrate_mbps", maxFPS = "max_fps", enabled, muted
        case width, height, dpi, orientation, cutoutAvoidance = "cutout_avoidance"
        case mobileSafeArea = "mobile_safe_area", remember
        case peerID = "peer_id", code, hostHint = "host_hint"
        case readOnly = "read_only", controlMode = "control_mode", reliableRenderReceipt, supportsReorderID
        case challengeId, presentId, auSeq, visibilityEpoch, windowGeneration, focusGeneration
        case editorGeneration, editRevision, actionID, text
    }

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
        case .stats:
            try object.encode("stats", forKey: .command)
        case .setMediaPrefs(let bitrate, let fps):
            guard bitrate != nil || fps != nil, validMediaPrefs(bitrate ?? 0, fps ?? 0) else {
                throw WireError.invalidCommand
            }
            try object.encode("set_media_prefs", forKey: .command)
            try object.encodeIfPresent(bitrate, forKey: .targetBitrateMbps)
            try object.encodeIfPresent(fps, forKey: .maxFPS)
        case .setAudio(let enabled, let muted):
            guard enabled != nil || muted != nil else { throw WireError.invalidCommand }
            try object.encode("set_audio", forKey: .command)
            try object.encodeIfPresent(enabled, forKey: .enabled)
            try object.encodeIfPresent(muted, forKey: .muted)
        case .setDisplayEnabled(let enabled, let peerID):
            if let peerID, !validDeviceID(peerID) { throw WireError.invalidCommand }
            try object.encode("set_display_enabled", forKey: .command)
            try object.encode(enabled, forKey: .enabled)
            try object.encodeIfPresent(peerID, forKey: .peerID)
        case .getDisplayState:
            try object.encode("get_display_state", forKey: .command)
        case .setSuperScreen(let enabled, let width, let height, let dpi, let orientation,
                             let avoid, let area, let remember):
            try object.encode("set_super_screen", forKey: .command)
            try object.encode(enabled, forKey: .enabled)
            if enabled || width != 0 || height != 0 || dpi != 0 || avoid || area != nil || orientation != .follow {
                let insets = area ?? MobileSafeArea()
                guard fitsUInt32(width), fitsUInt32(height), insets.valid,
                      insets.left + insets.right < width, insets.top + insets.bottom < height,
                      orientation != .portrait || height >= width,
                      orientation != .landscape || width >= height else { throw WireError.invalidCommand }
                // The core subtracts these physical pixels once, before validating the output size.
                let w = avoid ? width - insets.left - insets.right : width
                let h = avoid ? height - insets.top - insets.bottom : height
                guard w >= 640, h >= 480, max(w, h) <= 3840, min(w, h) <= 2160,
                      [0, 100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500].contains(dpi) else {
                    throw WireError.invalidCommand
                }
                try object.encode(width, forKey: .width)
                try object.encode(height, forKey: .height)
                try object.encode(dpi, forKey: .dpi)
                try object.encode(orientation, forKey: .orientation)
                try object.encode(avoid, forKey: .cutoutAvoidance)
            }
            try object.encodeIfPresent(remember, forKey: .remember)
            try object.encodeIfPresent(area, forKey: .mobileSafeArea)
        case .restoreDisplay:
            try object.encode("restore_display", forKey: .command)
        case .setNetwork(let network):
            try object.encode("set_network", forKey: .command)
            if let network {
                guard network.generation > 0, !network.addresses.isEmpty,
                      NetworkSnapshot.eligible(network.interface, up: true, loopback: false),
                      NetworkSnapshot.normalize(network.addresses).count == network.addresses.count else {
                    throw WireError.invalidCommand
                }
                try object.encode(network, forKey: .network)
            } else {
                try object.encodeNil(forKey: .network)
            }
        case .getSignalConfig:
            try object.encode("get_signal_config", forKey: .command)
        case .importSignalConfig(let bundle, let token):
            guard !bundle.isEmpty, bundle.utf8.count <= WireCodec.maxJSON, validToken(token ?? "") else {
                throw WireError.invalidCommand
            }
            try object.encode("import_signal_config", forKey: .command)
            try object.encode(bundle, forKey: .bundle)
            try object.encodeIfPresent(token, forKey: .token)
        case .confirmPair(let id):
            guard validDeviceID(id) else { throw WireError.invalidCommand }
            try object.encode("confirm_pair", forKey: .command)
            try object.encode(id, forKey: .peerID)
        case .setBudget(let budget):
            try budget.validate()
            try object.encode("set_budget", forKey: .command)
            try object.encode(budget, forKey: .budget)
        case .setProfile(let profile):
            guard validProfile(profile) else { throw WireError.invalidCommand }
            try object.encode("set_profile", forKey: .command)
            try object.encode(profile, forKey: .profile)
        case .connect(let peer, let mode):
            guard !peer.isEmpty else { throw WireError.invalidCommand }
            try object.encode("connect", forKey: .command)
            try object.encode(peer, forKey: .peer)
            try object.encode(mode == .readOnly, forKey: .readOnly)
            if mode == .desktop { try object.encode("desktop", forKey: .controlMode) }
        case .setRenderCaps:
            try object.encode("set_render_caps", forKey: .command)
            try object.encode(true, forKey: .reliableRenderReceipt)
            try object.encode(true, forKey: .supportsReorderID)
        case .submitForeground(let challenge, let id):
            guard challenge > 0 else { throw WireError.invalidCommand }
            try id.validate()
            try object.encode("submit_foreground", forKey: .command)
            try object.encode(String(challenge), forKey: .challengeId)
            try object.encode(String(id.presentId), forKey: .presentId)
            try object.encode(String(id.auSeq), forKey: .auSeq)
            try object.encode(String(id.visibilityEpoch), forKey: .visibilityEpoch)
            try object.encode(String(id.windowGeneration), forKey: .windowGeneration)
            try object.encode(String(id.focusGeneration), forKey: .focusGeneration)
        case .bindTextTarget(let editor, let present):
            guard editor > 0, present > 0 else { throw WireError.invalidCommand }
            try object.encode("bind_text_target", forKey: .command)
            try object.encode(String(editor), forKey: .editorGeneration)
            try object.encode(String(present), forKey: .presentId)
        case .cancelTextTarget(let editor):
            guard editor > 0 else { throw WireError.invalidCommand }
            try object.encode("cancel_text_target", forKey: .command)
            try object.encode(String(editor), forKey: .editorGeneration)
        case .submitTextCommit(let action, let present):
            guard present > 0, action.editorGeneration > 0, action.editRevision > 0,
                  action.actionID > 0, LocalEditor.isSafeUTF8(action.utf8) else { throw WireError.invalidCommand }
            try object.encode("submit_text_commit", forKey: .command)
            try object.encode(String(action.editorGeneration), forKey: .editorGeneration)
            try object.encode(String(action.editRevision), forKey: .editRevision)
            try object.encode(String(action.actionID), forKey: .actionID)
            try object.encode(String(present), forKey: .presentId)
            try object.encode(String(decoding: action.utf8, as: UTF8.self), forKey: .text)
        case .disconnect:
            try object.encode("disconnect", forKey: .command)
        case .submitPresent(let receipt):
            try receipt.validate()
            try object.encode("submit_present", forKey: .command)
            try object.encode(receipt, forKey: .present)
        case .configureSignal(let url, let certPin, let token):
            guard validSignal(url, pin: certPin, token: token) else { throw WireError.invalidCommand }
            try object.encode("configure_signal", forKey: .command)
            try object.encode(url, forKey: .url)
            try object.encode(certPin, forKey: .certPin)
            try object.encode(token, forKey: .token)
        case .listPeers:
            try object.encode("list_peers", forKey: .command)
        case .probePeerStatuses:
            try object.encode("probe_peer_statuses", forKey: .command)
        case .upsertPeer(let peer):
            guard peer.valid else { throw WireError.invalidCommand }
            try object.encode("upsert_peer", forKey: .command)
            try object.encode(peer, forKey: .peer)
        case .revokePeer(let peerID):
            guard validDeviceID(peerID) else { throw WireError.invalidCommand }
            try object.encode("revoke_peer", forKey: .command)
            try object.encode(peerID, forKey: .peerID)
        case .pair(let code, let hostHint):
            guard !code.isEmpty, code.utf8.count <= 64, hostHint.utf8.count <= 260,
                  hostHint.isEmpty || validDeviceID(hostHint) || validDirectAddress(hostHint) else {
                throw WireError.invalidCommand
            }
            try object.encode("pair", forKey: .command)
            try object.encode(code, forKey: .code)
            try object.encode(hostHint, forKey: .hostHint)
        }
    }

    private struct ResultHeader: Decodable { let ok: Bool; let error: String? }
    private struct StatusesReply: Decodable {
        let statuses: [PeerStatusSnapshot]
        let retryable: Bool
    }
    private struct SignalReply: Decodable { let signal: SignalSummary }
    private struct BudgetReply: Decodable { let budget: DecodeBudget }
    private struct MediaReply: Decodable {
        let bitrate, fps: Int
        enum CodingKeys: String, CodingKey {
            case bitrate = "target_bitrate_mbps", fps = "requested_fps_cap"
        }
    }
    private struct AudioReply: Decodable { let enabled, muted: Bool }

    public func decodeResponse(_ text: String) throws -> ControllerReply {
        // Reserve room for extra JSON escaping in a response from the 1 MiB peer store.
        let limit: Int
        switch self {
        case .listPeers, .probePeerStatuses: limit = 2 << 20
        default: limit = WireCodec.maxJSON
        }
        guard text.utf8.count <= limit else { throw WireError.invalidRecord }
        let data = Data(text.utf8)
        let decoder = JSONDecoder()
        var scanner = RecordScanner(bytes: Array(data))
        let result = try decoder.decode(ResultHeader.self, from: data)
        guard result.ok else {
            try scanner.check(keys: ["ok", "error"])
            guard let code = result.error, let failure = ControllerFailure(rawValue: code) else {
                throw WireError.invalidRecord
            }
            throw failure
        }
        guard result.error == nil else { throw WireError.invalidRecord }
        switch self {
        case .status:
            return .status(try WireCodec.decode(ControllerStatus.self, from: data))
        case .stats:
            return .stats(try WireCodec.decode(SessionNetworkStats.self, from: data))
        case .setMediaPrefs:
            try scanner.check(keys: ["ok", "target_bitrate_mbps", "requested_fps_cap"])
            let prefs = try decoder.decode(MediaReply.self, from: data)
            guard validMediaPrefs(prefs.bitrate, prefs.fps) else { throw WireError.invalidRecord }
            return .mediaPrefs(targetBitrateMbps: prefs.bitrate, requestedFPSCap: prefs.fps)
        case .setAudio:
            try scanner.check(keys: ["ok", "enabled", "muted"])
            let prefs = try decoder.decode(AudioReply.self, from: data)
            return .audio(enabled: prefs.enabled, muted: prefs.muted)
        case .getDisplayState:
            return .displayState(try WireCodec.decode(DisplayStateSnapshot.self, from: data))
        case .listPeers:
            try scanner.check(keys: ["ok", "device_id", "peers"], optional: ["pending_sas"])
            let list = try decoder.decode(PeerList.self, from: data)
            guard validDeviceID(list.deviceID), list.peers.allSatisfy({ $0.valid && $0.deviceID != list.deviceID }),
                  Set(list.peers.map(\.deviceID)).count == list.peers.count else { throw WireError.invalidRecord }
            let active = Set(list.peers.filter { !$0.revoked }.map(\.deviceID))
            guard active.isSuperset(of: list.pendingSAS.keys) else { throw WireError.invalidRecord }
            return .peers(list)
        case .probePeerStatuses:
            try scanner.check(keys: ["ok", "statuses", "retryable"])
            let reply = try decoder.decode(StatusesReply.self, from: data)
            var ids = Set<String>()
            for row in reply.statuses {
                try row.validate()
                guard ids.insert(row.peerID).inserted else { throw WireError.invalidRecord }
            }
            return .statuses(reply.statuses, retryable: reply.retryable)
        case .getSignalConfig:
            try scanner.check(keys: ["ok", "signal"])
            let signal = try decoder.decode(SignalReply.self, from: data).signal
            guard ["none", "builtin", "custom"].contains(signal.source),
                  (signal.source == "none") == signal.url.isEmpty,
                  validSignal(signal.url, pin: signal.certPin, token: signal.hasToken ? "present" : "") else {
                throw WireError.invalidRecord
            }
            return .signal(signal)
        case .pair:
            try scanner.check(keys: ["ok", "peer_id", "sas"])
            let paired = try decoder.decode(PairResult.self, from: data)
            guard validDeviceID(paired.peerID), paired.sas.utf8.count == 6,
                  paired.sas.utf8.allSatisfy({ (48...57).contains($0) }) else { throw WireError.invalidRecord }
            return .paired(paired)
        case .setBudget:
            try scanner.check(keys: ["ok", "budget"])
            let budget = try decoder.decode(BudgetReply.self, from: data).budget
            try budget.validate()
            return .budget(budget)
        default:
            try scanner.check(keys: ["ok"])
            return .success
        }
    }
}

/// Legacy unbound probes for read_only response tests only.
enum ReadOnlyProbe: Encodable {
    case touchTap(x: Double, y: Double)
    case textCommit(String)

    private enum CodingKeys: String, CodingKey { case command, x, y, text }

    func encode(to encoder: Encoder) throws {
        var object = encoder.container(keyedBy: CodingKeys.self)
        switch self {
        case .touchTap(let x, let y):
            guard x >= 0, y >= 0, x.isFinite, y.isFinite else { throw WireError.invalidCommand }
            try object.encode("submit_touch_tap", forKey: .command)
            try object.encode(x, forKey: .x)
            try object.encode(y, forKey: .y)
        case .textCommit(let text):
            guard LocalEditor.isSafeUTF8(Array(text.utf8)) else { throw WireError.invalidCommand }
            try object.encode("submit_text_commit", forKey: .command)
            try object.encode(text, forKey: .text)
        }
    }
}

/// This is the synchronous platform boundary. Only a missing item returns nil.
public protocol SecretStorage {
    func read(_ key: String) throws -> Data?
    func write(_ key: String, value: Data) throws
    func remove(_ key: String) throws
}

public struct SecretStoreBridge {
    private let storage: SecretStorage

    public init(_ storage: SecretStorage) { self.storage = storage }

    public func available() -> Bool {
        // Probe the same protected account, including on a first launch with no seed.
        (try? get("landremote.controller.ed25519.v1")) != nil
    }

    public func get(_ key: String?) throws -> Data {
        guard let key, !key.isEmpty else { throw ControllerFailure.invalidRequest }
        guard let value = try storage.read(key) else { return Data() }
        guard !value.isEmpty else { throw ControllerFailure.storeLocked }
        return value
    }

    public func put(_ key: String?, value: Data?) throws {
        guard let key, !key.isEmpty, let value, !value.isEmpty else { throw ControllerFailure.invalidRequest }
        // Gomobile can lend the backing buffer only until this callback returns.
        let copy = value.withUnsafeBytes { (bytes: UnsafeRawBufferPointer) in Data(bytes) }
        try storage.write(key, value: copy)
    }

    public func delete(_ key: String?) throws {
        guard let key, !key.isEmpty else { throw ControllerFailure.invalidRequest }
        try storage.remove(key)
    }
}
