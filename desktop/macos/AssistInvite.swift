import Foundation

struct AssistInvite: Equatable, Sendable {
    let deviceID: String
    let code: String
}

enum AssistInviteParser {
    private static let header = "【LandRemote】"
    private static let space = CharacterSet(charactersIn: " ")
    private static let alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

    static func normalizeID(_ raw: String) -> String? {
        let text = raw.trimmingCharacters(in: space)
        let digits: String
        if text.contains("-") {
            // Also accept 123-456-789, but reject partial or mixed grouping.
            let groups = text.split(separator: "-", omittingEmptySubsequences: false)
            guard groups.count == 3, groups.allSatisfy({ $0.utf8.count == 3 }) else { return nil }
            digits = groups.joined(separator: "")
        } else {
            digits = text.filter { $0 != " " }
        }
        guard digits.utf8.count == 9, digits.utf8.allSatisfy({ (48...57).contains($0) }) else { return nil }
        return digits
    }

    static func formatID(_ raw: String) -> String {
        guard let id = normalizeID(raw) else { return "" }
        return "\(id.prefix(3)) \(id.dropFirst(3).prefix(3)) \(id.suffix(3))"
    }

    static func normalizeCode(_ raw: String) -> String? {
        // Check bytes before case conversion. Unicode lookalikes can fold to ASCII.
        guard raw.utf8.allSatisfy({ $0 < 128 }) else { return nil }
        let code = raw.filter { $0 != " " && $0 != "-" }.uppercased()
        guard code.count == 8, code.allSatisfy({ alphabet.contains($0) }) else { return nil }
        return code
    }

    private static func forbidden(_ scalar: Unicode.Scalar) -> Bool {
        switch scalar.value {
        case 0...8, 11...12, 14...31, 127...159, 0xfeff, 0xfffd,
            0x200b...0x200f, 0x202a...0x202e, 0x2060, 0x2066...0x2069:
            return true
        default:
            return false
        }
    }

    static func parse(_ raw: String) -> AssistInvite? {
        guard raw.utf8.count <= 8192, raw.utf16.count <= 4096,
            !raw.unicodeScalars.contains(where: forbidden),
            raw.components(separatedBy: header).count == 2
        else { return nil }

        var count = 0
        var deviceID: String?
        var code: String?
        for part in raw.split(whereSeparator: { $0.isNewline }) {
            let line = String(part).trimmingCharacters(in: space)
            if line.allSatisfy({ $0.isWhitespace }) { continue }
            count += 1
            guard count <= 6, count > 1 || line.hasPrefix(header) else { return nil }
            let colon = line.firstIndex { $0 == ":" || $0 == "：" } ?? line.endIndex
            let label = String(line[..<colon]).trimmingCharacters(in: space)
            let value = String(line[colon...].dropFirst())
            switch label {
            case "设备ID", "设备 ID", "ID":
                guard deviceID == nil, let id = normalizeID(value) else { return nil }
                deviceID = id
            case "设备验证码", "验证码":
                guard code == nil, let normalized = normalizeCode(value) else { return nil }
                code = normalized
            default:
                // Links are inert. Reject embedded fields in ordinary surrounding prose.
                if line.contains("://") { continue }
                if line.contains("设备ID") || line.contains("设备验证码") || line.hasPrefix("设备 ID ")
                    || line.hasPrefix("ID ") || line.hasPrefix("验证码 ") { return nil }
                if colon != line.endIndex, label.hasSuffix("ID") || label.hasSuffix("验证码") { return nil }
            }
        }
        guard let deviceID, let code else { return nil }
        return AssistInvite(deviceID: deviceID, code: code)
    }
}

struct AssistForm {
    private var lastChange: Int?
    private var edited = false
    private(set) var autofilled = false

    var deviceID = "" {
        didSet {
            let formatted = AssistInviteParser.formatID(deviceID)
            if !formatted.isEmpty { deviceID = formatted }
            edited = true
            autofilled = false
        }
    }

    var code = "" {
        didSet {
            if let normalized = AssistInviteParser.normalizeCode(code) { code = normalized }
            edited = true
            autofilled = false
        }
    }

    var invite: AssistInvite? {
        guard let id = AssistInviteParser.normalizeID(deviceID),
            let normalized = AssistInviteParser.normalizeCode(code)
        else { return nil }
        return AssistInvite(deviceID: id, code: normalized)
    }

    @discardableResult
    mutating func applyClipboard(_ text: @autoclosure () -> String?, changeCount: Int) -> Bool {
        guard lastChange != changeCount else { return false }
        lastChange = changeCount
        guard !edited || (deviceID.isEmpty && code.isEmpty) else { return false }
        guard let raw = text(), let parsed = AssistInviteParser.parse(raw) else { return false }
        deviceID = parsed.deviceID
        code = parsed.code
        edited = false
        autofilled = true
        return true
    }

    mutating func selectRecent(_ id: String) {
        guard let valid = AssistInviteParser.normalizeID(id) else { return }
        deviceID = valid
        code = ""
    }

    mutating func clearCode() {
        code = ""
        edited = false
    }
}

struct AssistRecentStore {
    static let key = "assist.recentIDs"
    private static let limit = 6
    private let defaults: UserDefaults
    private(set) var ids = [String]()

    init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
        let stored = defaults.stringArray(forKey: Self.key) ?? []
        for id in stored where AssistInviteParser.normalizeID(id) == id && !ids.contains(id) {
            ids.append(id)
            if ids.count == Self.limit { break }
        }
        if ids != stored { save() }
    }

    mutating func record(_ id: String) {
        guard let valid = AssistInviteParser.normalizeID(id) else { return }
        ids.removeAll { $0 == valid }
        ids.insert(valid, at: 0)
        if ids.count > Self.limit { ids.removeLast() }
        save()
    }

    mutating func remove(_ id: String) {
        ids.removeAll { $0 == id }
        save()
    }

    mutating func clear() {
        ids.removeAll()
        save()
    }

    private func save() {
        if ids.isEmpty {
            defaults.removeObject(forKey: Self.key)
        } else {
            defaults.set(ids, forKey: Self.key)
        }
    }
}
