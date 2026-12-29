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
    public private(set) var modifiers: UInt8 = 0

    public init() {}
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
        if (usage == 0x15 || owners[0x15] != nil) && next & 0x88 != 0 { return nil } // Win+R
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
                                "Ctrl", "Alt", "Shift", "Win", "Ctrl+C", "Ctrl+V", "Ctrl+Z", "Alt+Tab"]
    private static let modifiers = ["Ctrl": 0xe0, "Alt": 0xe2, "Shift": 0xe1, "Win": 0xe3]
    private static let actions = [
        "Esc": [0x29], "Tab": [0x2b], "Backspace": [0x2a], "Enter": [0x28],
        "←": [0x50], "↑": [0x52], "↓": [0x51], "→": [0x4f],
        "Ctrl+C": [0xe0, 6], "Ctrl+V": [0xe0, 0x19], "Ctrl+Z": [0xe0, 0x1d], "Alt+Tab": [0xe2, 0x2b]
    ]
    public private(set) var selected = Set<String>()
    public init() {}
    public mutating func cancel() { selected.removeAll() }

    public mutating func press(_ name: String) -> [DesktopInput] {
        if Self.modifiers[name] != nil {
            if !selected.insert(name).inserted { selected.remove(name) }
            return []
        }
        defer { cancel() }
        guard let action = Self.actions[name] else { return [] }
        var keyboard = KeyboardMapper()
        let keys = selected.compactMap { Self.modifiers[$0] }.sorted().filter { !action.contains($0) } + action
        var result: [DesktopInput] = []
        for code in keys {
            guard let edge = keyboard.keyDown(code) else { return [] }
            result.append(.key(edge.usage, down: true))
        }
        return result + keyboard.neutralize().map { DesktopInput.key($0.usage, down: false) }
    }
}
