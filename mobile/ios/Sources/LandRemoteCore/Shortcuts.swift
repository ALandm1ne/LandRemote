import Foundation

/// Fixed settings actions. A saved shortcut label can never select a system action.
public enum SystemAction: String, CaseIterable, Sendable {
    case showDesktop = "Win+D"
    case taskView = "Win+Tab"
    case switchApp = "Alt+Tab"
    case screenshot = "Win+Shift+S"
    case lock = "Win+L"

    var keys: [String] { rawValue.split(separator: "+").map(String.init) }

    public var label: String {
        switch self {
        case .showDesktop: return "显示桌面"
        case .taskView: return "任务视图"
        case .switchApp: return "切换应用"
        case .screenshot: return "区域截图"
        case .lock: return "锁定电脑"
        }
    }
}

public extension ShortcutBar {
    /// Both layouts expose the same HID keys. Small screens put the longer
    /// keycaps on separate rows so every letter remains visible.
    static func keyboardRows(compact: Bool) -> [[String]] {
        let function = (1...12).map { "F\($0)" }
        let digits = "1234567890".map(String.init)
        let top = "QWERTYUIOP".map(String.init)
        let home = "ASDFGHJKL".map(String.init)
        let bottom = "ZXCVBNM".map(String.init)
        let navigation = ["Ins", "Home", "PgUp", "Del", "End", "PgDn"]
        let arrows = ["←", "↑", "↓", "→"]
        let modifiers = ["Ctrl", "Win", "Alt", "Shift"]
        if compact {
            return [
                modifiers, digits, top, home, bottom,
                ["Esc", "Tab", "Space", "Enter", "Backspace"],
                ["`", "-", "=", "[", "]", "\\"], [";", "'", ",", ".", "/"],
                Array(function.prefix(6)), Array(function.suffix(6)),
                navigation, ["PrtScr"] + arrows
            ]
        }
        return [
            ["Esc"] + function + ["PrtScr"],
            ["`"] + digits + ["-", "=", "Backspace"],
            ["Tab"] + top + ["[", "]", "\\"],
            home + [";", "'", "Enter"],
            ["Shift"] + bottom + [",", ".", "/"],
            ["Ctrl", "Win", "Alt", "Space"] + arrows, navigation
        ]
    }
}

public struct ShortcutCard: Equatable, Sendable {
    public let combo: String
    public let label: String

    public var keys: [String] {
        combo.split(separator: "+", omittingEmptySubsequences: false).map(String.init)
    }

    /// The bar's Win button arms a modifier. A card with just Win opens Start.
    public var command: String { combo == "Win" ? "Start" : combo }
}

/// Persist only visible key names and labels. Reconstruct the action from the
/// local HID table on every load. The empty list is a valid user preference.
public struct ShortcutStore {
    private static let storageKey = "desktop.shortcuts.v1"
    private let storage: UserDefaults
    public private(set) var cards = ShortcutBar.defaults

    public init(storage: UserDefaults = .standard) {
        self.storage = storage
        guard let entries = storage.array(forKey: Self.storageKey) as? [[String: String]] else { return }
        var valid: [ShortcutCard] = []
        for entry in entries {
            guard entry.count == 2, let combo = entry["combo"], let label = entry["label"] else { return }
            let card = ShortcutCard(combo: combo, label: label)
            if combo == ShortcutBar.localCaps {
                guard ShortcutBar.defaults.contains(card) else { return }
            } else {
                let keys = card.keys
                guard Self.validLabel(label), ShortcutBar.chordError(keys) == nil,
                      ShortcutBar.ordered(keys) == keys else { return }
            }
            valid.append(card)
        }
        cards = valid
    }

    public static func validLabel(_ label: String) -> Bool {
        (1...5).contains(label.unicodeScalars.count) &&
            !label.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty &&
            label.rangeOfCharacter(from: .controlCharacters.union(.newlines)) == nil
    }

    @discardableResult
    public mutating func save(index: Int? = nil, keys: [String], label: String) -> Bool {
        guard Self.validLabel(label), ShortcutBar.chordError(keys) == nil else { return false }
        let card = ShortcutCard(combo: ShortcutBar.ordered(keys).joined(separator: "+"),
                                label: label.trimmingCharacters(in: .whitespaces))
        if let index {
            guard cards.indices.contains(index) else { return false }
            cards[index] = card
        } else {
            cards.insert(card, at: 0)
        }
        persist()
        return true
    }

    public mutating func delete(at index: Int) {
        guard cards.indices.contains(index) else { return }
        cards.remove(at: index)
        persist()
    }

    public mutating func restoreDefaults() {
        cards = ShortcutBar.defaults
        storage.removeObject(forKey: Self.storageKey)
    }

    private func persist() {
        storage.set(cards.map { ["combo": $0.combo, "label": $0.label] }, forKey: Self.storageKey)
    }
}
