import Foundation

/// The complete identity is echoed on every physical input. Proof stays in Go.
public struct PresentationID: WireRecord, Equatable {
    @WireDecimal public var presentId: UInt64
    @WireDecimal public var sourceRevision: UInt64
    @WireDecimal public var displayRevision: UInt64
    @WireDecimal public var geometryRevision: UInt64
    @WireDecimal public var windowGeneration: UInt64
    @WireDecimal public var visibilityEpoch: UInt64
    @WireDecimal public var focusGeneration: UInt64
    @WireDecimal public var auSeq: UInt64

    public enum CodingKeys: String, CodingKey, CaseIterable {
        case presentId, sourceRevision, displayRevision, geometryRevision
        case windowGeneration, visibilityEpoch, focusGeneration, auSeq
    }

    public func validate() throws {
        guard [presentId, sourceRevision, displayRevision, geometryRevision, windowGeneration,
               visibilityEpoch, focusGeneration, auSeq].allSatisfy({ $0 > 0 }) else { throw WireError.invalidRecord }
    }
}

public struct FrameGeometry: Decodable, Equatable, Sendable {
    public let configId: UInt32
    @WireDecimal public var auSeq: UInt64
    @WireDecimal public var geometryRevision: UInt64
    @WireDecimal public var sourceRevision: UInt64
    @WireDecimal public var displayRevision: UInt64
    public let provisional: Bool
    public let captureX, captureY: Int32
    public let captureW, captureH, encodedW, encodedH, videoX, videoY, videoW, videoH: UInt32

    public var videoRect: PixelRect {
        PixelRect(x: Int(videoX), y: Int(videoY), width: Int(videoW), height: Int(videoH))
    }

    func validate(epoch: UInt64) throws {
        guard configId > 0, auSeq > 0, geometryRevision == epoch, sourceRevision > 0, displayRevision > 0,
              (1...16384).contains(encodedW), (1...16384).contains(encodedH) else { throw WireError.invalidRecord }
        if provisional {
            guard captureW | captureH | videoX | videoY | videoW | videoH == 0,
                  sourceRevision == epoch, displayRevision == epoch else { throw WireError.invalidRecord }
        } else {
            guard captureW > 0, captureH > 0, videoW > 0, videoH > 0,
                  videoW <= encodedW, videoH <= encodedH, videoX <= encodedW - videoW,
                  videoY <= encodedH - videoH else { throw WireError.invalidRecord }
        }
    }

    public func sameMapping(as other: FrameGeometry) -> Bool {
        var copy = self
        copy._auSeq = other._auSeq
        return copy == other
    }

    public func identity(for token: FrameTable.Token) throws -> PresentationID {
        try validate(epoch: token.epoch)
        guard token.configId == configId, token.seq == auSeq else { throw WireError.invalidRecord }
        // Render generation changes on resize. Window/focus ownership is fixed for the entire SID.
        let surface = token.generation.surfaceGen
        let id = PresentationID(presentId: token.serial, sourceRevision: sourceRevision,
                                displayRevision: displayRevision, geometryRevision: geometryRevision,
                                windowGeneration: surface, visibilityEpoch: surface,
                                focusGeneration: surface, auSeq: auSeq)
        try id.validate()
        return id
    }
}

public struct ControlEvent: Sendable {
    public enum Body: Sendable {
        case state(String, Bool, String)
        case geometry(FrameGeometry)
        case source(String, UInt64, UInt64)
        case foreground(verified: Bool, challenge: UInt64, present: UInt64, seq: UInt64)
        case text(phase: String, editor: UInt64, revision: UInt64?, action: UInt64?)
    }
    public let epoch: UInt64
    public let body: Body
}

public enum ControllerStateEvent: Sendable {
    case status(ControllerStatus)
    case control(ControlEvent)
    case displayState(DisplayStateSnapshot)
}

public enum DesktopInput: Equatable, Sendable {
    case pointer(PixelPoint, button: UInt16, down: Bool)
    case key(UInt16, down: Bool)
    case wheel(x: Int32, y: Int32)
}

extension WireCodec {
    private struct Header: Decodable {
        let event, phase, reason: String?
        let epoch, sourceRevision, displayRevision, challengeId, presentId, auSeq: WireDecimal<UInt64>?
        let editorGeneration, editRevision, actionID: WireDecimal<UInt64>?
        let textEnabled: Bool?
    }

    public static func controlEvent(_ raw: String) throws -> ControlEvent? {
        if case .control(let event) = try stateEvent(raw) { return event }
        return nil
    }

    /// Display snapshots share the status callback, but never carry an input lease or epoch.
    public static func stateEvent(_ raw: String) throws -> ControllerStateEvent {
        guard raw.utf8.count <= maxJSON else { throw WireError.invalidRecord }
        let data = Data(raw.utf8)
        let h = try JSONDecoder().decode(Header.self, from: data)
        guard let event = h.event else {
            return .status(try decode(ControllerStatus.self, from: data))
        }
        if event == "display_state" {
            return .displayState(try decode(DisplayStateSnapshot.self, from: data, additionalKeys: ["event"]))
        }
        var scanner = RecordScanner(bytes: Array(data))
        func check(_ keys: Set<String>, reason: Bool = false) throws {
            try scanner.check(keys: keys.union(["event", "epoch"]), optional: reason ? ["reason"] : [])
        }
        func id(_ field: WireDecimal<UInt64>?, zero: Bool = false) throws -> UInt64 {
            guard let n = field?.wrappedValue, zero || n > 0 else { throw WireError.invalidRecord }
            return n
        }
        let epoch = try id(h.epoch)
        let phase = h.phase ?? ""
        let body: ControlEvent.Body
        switch event {
        case "control_state":
            try check(["phase", "textEnabled"], reason: true)
            guard let enabled = h.textEnabled,
                  ["disabled", "waiting_focus", "waiting_visible_frame", "waiting_tagged_frame",
                   "waiting_foreground", "display_switching", "active", "revoked"].contains(phase) else {
                throw WireError.invalidRecord
            }
            body = .state(phase, enabled, h.reason ?? "")
        case "frame_geometry":
            try check(["configId", "auSeq", "geometryRevision", "provisional", "sourceRevision", "displayRevision",
                       "captureX", "captureY", "captureW", "captureH", "encodedW", "encodedH",
                       "videoX", "videoY", "videoW", "videoH"])
            let geometry = try JSONDecoder().decode(FrameGeometry.self, from: data)
            try geometry.validate(epoch: epoch)
            body = .geometry(geometry)
        case "source_state":
            try check(["phase", "sourceRevision", "displayRevision"], reason: true)
            guard ["running", "expired", "revoked"].contains(phase) else { throw WireError.invalidRecord }
            body = try .source(phase, id(h.sourceRevision, zero: phase != "running"),
                              id(h.displayRevision, zero: phase != "running"))
        case "foreground_challenge", "foreground_verified":
            try check(["challengeId", "presentId", "auSeq"])
            body = try .foreground(verified: event == "foreground_verified", challenge: id(h.challengeId),
                                   present: id(h.presentId), seq: id(h.auSeq))
        case "text_state":
            var keys: Set<String> = ["phase", "editorGeneration"]
            if h.actionID != nil { keys.formUnion(["editRevision", "actionID"]) }
            try check(keys, reason: true)
            guard ["binding", "bound", "preparing", "ready", "sent", "ok", "committed", "denied",
                   "expired", "target_changed", "restricted", "unknown", "cancelled"].contains(phase),
                  h.actionID?.wrappedValue != 0, h.editRevision?.wrappedValue != 0 else { throw WireError.invalidRecord }
            body = try .text(phase: phase, editor: id(h.editorGeneration),
                             revision: h.editRevision?.wrappedValue, action: h.actionID?.wrappedValue)
        default: throw WireError.invalidRecord
        }
        return .control(ControlEvent(epoch: epoch, body: body))
    }

    /// Go embeds the identity at the top level. Both records contain only ASCII scalars.
    private static func controlFrame(_ kind: Kind, _ id: PresentationID, _ fields: Data) throws -> Data {
        var body = try encode(id)
        body.removeLast()
        body.append(0x2c)
        body.append(contentsOf: fields.dropFirst())
        guard body.count <= (kind == .mappedPointer ? 512 : 1024) else { throw WireError.invalidPacket }
        return packet(kind, body: body)
    }

    public static func present3(_ receipt: PresentReceipt, id: PresentationID) throws -> Data {
        guard receipt.seq == id.auSeq, receipt.epoch == id.geometryRevision, receipt.shown, receipt.active,
              receipt.width <= 16384, receipt.height <= 16384 else { throw WireError.invalidRecord }
        return try controlFrame(.present3, id, encode(receipt))
    }

    public static func frame(_ input: DesktopInput, id: PresentationID) throws -> Data {
        let fields: [String: Any]
        let kind: Kind
        switch input {
        case .pointer(let p, let button, let down):
            guard (0..<16384).contains(p.x), (0..<16384).contains(p.y), button <= 5,
                  button != 0 || !down else { throw WireError.invalidRecord }
            kind = .mappedPointer
            fields = ["x": p.x, "y": p.y, "button": button, "down": down]
        case .key(let code, let down):
            guard KeyboardMapper.usage(Int(code)) != nil else { throw WireError.invalidRecord }
            kind = .inputEvent2
            fields = ["kind": "key", "code": code, "down": down, "x": 0, "y": 0]
        case .wheel(let x, let y):
            guard x != 0 || y != 0 else { throw WireError.invalidRecord }
            kind = .inputEvent2
            fields = ["kind": "wheel", "code": 0, "down": false, "x": x, "y": y]
        }
        return try controlFrame(kind, id, JSONSerialization.data(withJSONObject: fields))
    }

    public static func clearInput() -> Data { packet(.clearInput, body: Data("{}".utf8)) }
}

/// Serial writer ledger. Record only after a successful native write.
public struct HeldInput {
    private var keys = [UInt16]()
    private var button: UInt16?
    private var position: PixelPoint?

    public init() {}
    public mutating func record(_ event: DesktopInput) {
        switch event {
        case .key(let code, let down):
            if down { keys.append(code) } else { keys.removeAll { $0 == code } }
        case .pointer(let point, let code, let down):
            position = point
            if code != 0 { button = down ? code : nil }
        case .wheel: break
        }
    }

    public var releases: [DesktopInput] {
        var result = [DesktopInput]()
        if let button, let position { result.append(.pointer(position, button: button, down: false)) }
        return result + keys.reversed().map { DesktopInput.key($0, down: false) }
    }
}
