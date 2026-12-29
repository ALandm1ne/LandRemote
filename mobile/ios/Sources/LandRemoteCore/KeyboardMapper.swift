import Foundation

/// Translate physical UIKeyboardHIDUsage.rawValue. Never infer keys from
/// localized characters, modifierFlags, or the current keyboard layout.
public struct KeyboardMapper {
    public static let page: UInt16 = 0x07

    public struct Edge: Equatable, Sendable {
        public let usage: UInt16
        public let down: Bool
        /// Sided modifier snapshot after the transition.
        public let modifiers: UInt8
    }

    // The device ID identifies a physical producer, when known. Zero is
    // UIKit's single logical keyboard when it cannot disambiguate devices.
    private var owners: [UInt16: Set<UInt64>] = [:]
    private var order: [UInt16] = []
    private let confirmedLock: Bool
    public private(set) var modifiers: UInt8 = 0

    public init() { self.init(confirmedLock: false) }
    fileprivate init(confirmedLock: Bool) { self.confirmedLock = confirmedLock }
    public var holding: Bool { !order.isEmpty }

    /// internal/hid.KeyboardUsage, excluding the three lock-state keys.
    /// Raw edges cannot represent a known Caps/Num/Scroll snapshot.
    public static func usage(_ rawValue: Int) -> UInt16? {
        switch rawValue {
        case 0x39, 0x47, 0x53:
            return nil
        case 0x04...0x65, 0x68...0x73, 0x7F...0x81, 0x85, 0x87...0x8B, 0xE0...0xE7:
            return UInt16(rawValue)
        default:
            return nil // Includes private consumer aliases 0xE8...0xF6.
        }
    }

    private static func modifier(_ usage: UInt16) -> UInt8 {
        // Left Ctrl/Shift/Option/Command occupy bits 0–3, right occupy 4–7.
        guard (0xE0...0xE7).contains(usage) else { return 0 }
        return 1 << (usage - 0xE0)
    }

    @discardableResult
    public mutating func keyDown(_ rawValue: Int, device: UInt64 = 0, isRepeat: Bool = false) -> Edge? {
        guard !isRepeat, let usage = Self.usage(rawValue) else { return nil }
        let next = modifiers | Self.modifier(usage)
        if (usage == 0x4C || owners[0x4C] != nil) && next & 0x11 != 0 && next & 0x44 != 0 {
            return nil // Never synthesize Ctrl + Alt + Delete.
        }
        if next & 0x88 != 0 {
            if usage == 0x15 || owners[0x15] != nil { return nil } // Win+R
            if !confirmedLock && (usage == 0x0f || owners[0x0f] != nil) { return nil } // Win+L
        }
        if (usage == 0x29 || owners[0x29] != nil) && next & 0x11 != 0 && next & 0x22 != 0 {
            return nil // Ctrl+Shift+Esc
        }
        let first = owners[usage] == nil
        owners[usage, default: []].insert(device)
        guard first else { return nil }
        order.append(usage)
        modifiers = next
        return Edge(usage: usage, down: true, modifiers: modifiers)
    }

    @discardableResult
    public mutating func keyUp(_ rawValue: Int, device: UInt64 = 0) -> Edge? {
        guard let usage = Self.usage(rawValue),
              owners[usage]?.remove(device) != nil,
              owners[usage]?.isEmpty == true else { return nil }
        return release(usage)
    }

    private mutating func release(_ usage: UInt16) -> Edge {
        owners.removeValue(forKey: usage)
        order.removeAll { $0 == usage }
        modifiers &= ~Self.modifier(usage)
        return Edge(usage: usage, down: false, modifiers: modifiers)
    }

    /// Call on hotkey interception, blur or background. The gate decides
    /// whether releases may still be sent in the original generation.
    @discardableResult
    public mutating func neutralize(device: UInt64? = nil) -> [Edge] {
        var edges: [Edge] = []
        for usage in order.reversed() {
            if let device {
                if let edge = keyUp(Int(usage), device: device) { edges.append(edge) }
            } else {
                edges.append(release(usage))
            }
        }
        return edges
    }
}

/// One-shot modifiers never produce a remote down until the whole named chord validates.
public struct ShortcutBar {
    public static let labels = ["Esc", "Tab", "Backspace", "Enter", "←", "↑", "↓", "→",
                                "Ctrl", "Alt", "Shift", "Win"]
    public static let localCaps = "Caps Lock"
    public static let defaults: [ShortcutCard] = [
        .init(combo: localCaps, label: "大小写锁定"),
        .init(combo: "Ctrl+C", label: "复制"),
        .init(combo: "Ctrl+V", label: "粘贴"),
        .init(combo: "Ctrl+X", label: "剪切"),
        .init(combo: "Ctrl+A", label: "全选"),
        .init(combo: "Ctrl+Z", label: "撤销"),
        .init(combo: "Ctrl+S", label: "保存"),
        .init(combo: "Win", label: "开始"),
        .init(combo: "Win+D", label: "显示桌面"),
        .init(combo: "Win+Tab", label: "切换窗口"),
        .init(combo: "Win+Shift+S", label: "截图"),
        .init(combo: "Alt+Tab", label: "切换应用")
    ]
    private static let modifiers = ["Ctrl": 0xe0, "Alt": 0xe2, "Shift": 0xe1, "Win": 0xe3]
    private static let usages: [String: Int] = {
        var result = modifiers
        func row(_ names: [String], _ start: Int) {
            for (offset, name) in names.enumerated() { result[name] = start + offset }
        }
        row("ABCDEFGHIJKLMNOPQRSTUVWXYZ".map(String.init), 0x04)
        row("1234567890".map(String.init), 0x1e)
        row(["Enter", "Esc", "Backspace", "Tab", "Space"], 0x28)
        row("-=[]\\".map(String.init), 0x2d)
        row(";'`,./".map(String.init), 0x33)
        row((1...12).map { "F\($0)" }, 0x3a)
        result["PrtScr"] = 0x46
        row(["Ins", "Home", "PgUp", "Del", "End", "PgDn", "→", "←", "↓", "↑"], 0x49)
        return result
    }()
    // Only these explicit desktop actions may use the Windows key.
    private static let windowsActions: [Set<Int>] = [
        [0xe3], [0xe3, 0x07], [0xe3, 0x2b], [0xe3, 0xe1, 0x16]
    ]

    public private(set) var selected = Set<String>()
    public private(set) var lockRequest: UUID?
    public init() {}
    public mutating func cancel() {
        selected.removeAll()
        lockRequest = nil
    }

    public mutating func systemAction(_ action: SystemAction) -> [DesktopInput] {
        guard lockRequest == nil else { return [] }
        selected.removeAll()
        if action == .lock {
            lockRequest = UUID()
            return []
        }
        return Self.edges(action.keys) ?? []
    }

    /// Consume only the exact prompt that was shown, even after cancellation
    /// and a second lock request. Never add Win+L to the editable allowlist.
    public mutating func confirmLock(_ request: UUID) -> [DesktopInput] {
        guard lockRequest == request else { return [] }
        lockRequest = nil
        return Self.edges(SystemAction.lock.keys, confirmedLock: true) ?? []
    }

    public static func ordered(_ names: [String]) -> [String] {
        names.filter { modifiers[$0] != nil } + names.filter { modifiers[$0] == nil }
    }

    /// Build every edge locally before returning any. Storage, the visual
    /// editor and dispatch all use this path, including the hardware filters.
    private static func edges(_ names: [String], confirmedLock: Bool = false) -> [DesktopInput]? {
        guard (1...4).contains(names.count) else { return nil }
        let keys = ordered(names).compactMap { usages[$0] }
        guard keys.count == names.count, Set(keys).count == keys.count else { return nil }
        if keys.contains(0xe3) {
            guard windowsActions.contains(Set(keys)) || (confirmedLock && keys == [0xe3, 0x0f]) else { return nil }
        } else if keys.allSatisfy({ $0 >= 0xe0 }) { return nil }
        var keyboard = KeyboardMapper(confirmedLock: confirmedLock)
        var result: [DesktopInput] = []
        for code in keys {
            guard let edge = keyboard.keyDown(code) else { return nil }
            result.append(.key(edge.usage, down: true))
        }
        return result + keyboard.neutralize().map { DesktopInput.key($0.usage, down: false) }
    }

    public static func chordError(_ names: [String]) -> String? {
        if names.isEmpty { return "请选择按键" }
        if names.count > 4 { return "最多选择 4 个按键" }
        if names != ["Win"], names.allSatisfy({ modifiers[$0] != nil }) { return "请再选择一个普通按键" }
        return edges(names) == nil ? "为保护远端电脑，不能使用此组合键" : nil
    }

    public mutating func press(_ name: String) -> [DesktopInput] {
        guard lockRequest == nil else { return [] }
        if Self.modifiers[name] != nil {
            if !selected.insert(name).inserted { selected.remove(name) }
            return []
        }
        let caps = selected.contains(Self.localCaps)
        var pending = selected.subtracting([Self.localCaps])
        selected = caps ? [Self.localCaps] : []
        if name == Self.localCaps {
            selected = caps ? [] : [Self.localCaps]
            return []
        }
        // A local Caps latch inverts Shift for individual letters only.
        if caps, let code = Self.usages[name], (0x04...0x1d).contains(code), pending.isSubset(of: ["Shift"]) {
            pending = pending.isEmpty ? ["Shift"] : []
        }
        let action = name == "Start" ? ["Win"] :
            name.split(separator: "+", omittingEmptySubsequences: false).map(String.init)
        let extra = Self.labels.filter { pending.contains($0) && !action.contains($0) }
        return Self.edges(extra + action) ?? []
    }
}
