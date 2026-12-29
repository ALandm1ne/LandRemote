import Foundation

/// Scene-local editing. UIKit owns selection and deletion. Submit a complete
/// snapshot after each edit, including whether markedTextRange is non-nil.
/// This type has no transport dependency and never enqueues a send.
public struct LocalEditor {
    public struct Action: Equatable, Sendable {
        public let editorGeneration: UInt64
        public let editRevision: UInt64
        public let actionID: UInt64
        public let utf8: [UInt8]
        fileprivate let owner: UUID
    }

    private let owner = UUID()
    private var batchDepth = 0
    private var lastActionID: UInt64 = 0
    private var pending: Action?
    public private(set) var editorGeneration: UInt64 = 1
    public private(set) var editRevision: UInt64 = 0
    public private(set) var text = ""
    public private(set) var marked = false

    public init(generation: UInt64 = 1) { editorGeneration = generation }

    public var canSend: Bool {
        !marked && batchDepth == 0 && pending == nil
            && editorGeneration > 0 && editorGeneration != .max && lastActionID != .max
            && Self.isSafe(text)
    }

    @discardableResult
    public mutating func beginBatch() -> Bool {
        guard batchDepth < 16 else {
            cancel()
            return false
        }
        pending = nil
        batchDepth += 1
        return true
    }

    @discardableResult
    public mutating func endBatch() -> Bool {
        guard batchDepth > 0 else {
            cancel()
            return false
        }
        batchDepth -= 1
        return true
    }

    /// Validate the original UTF-16 before conversion. Literal U+FFFD is legal,
    /// but repairing an isolated surrogate to U+FFFD would change the message.
    @discardableResult
    public mutating func update(utf16: [UInt16], marked: Bool) -> Bool {
        var needsLow = false
        for unit in utf16 {
            let low = (0xDC00...0xDFFF).contains(unit)
            guard low == needsLow else {
                cancel()
                return false
            }
            needsLow = (0xD800...0xDBFF).contains(unit)
        }
        guard !needsLow else {
            cancel()
            return false
        }
        return update(String(decoding: utf16, as: UTF16.self), marked: marked)
    }

    @discardableResult
    public mutating func update(_ text: String, marked: Bool) -> Bool {
        guard editRevision != .max, editorGeneration != .max else {
            cancel()
            return false
        }
        pending = nil
        editRevision += 1
        self.text = text
        self.marked = marked
        return true
    }

    public mutating func unmark() {
        if marked { update(text, marked: false) }
    }

    public mutating func done() {
        // Done only dismisses the editor. UIKit confirms composition changes.
        pending = nil
    }

    public mutating func cancel() {
        pending = nil
        text = ""
        marked = false
        batchDepth = 0
        editRevision = 0
        if editorGeneration != .max { editorGeneration += 1 }
    }

    /// Called exclusively by the explicit Send button. An identical draft
    /// confirmed twice gets two different IDs, even without an intervening edit.
    public mutating func freezeForSend() -> Action? {
        guard canSend else { return nil }
        lastActionID += 1
        let action = Action(editorGeneration: editorGeneration, editRevision: editRevision,
                            actionID: lastActionID, utf8: Array(text.utf8), owner: owner)
        pending = action
        return action
    }

    /// The sender must also pass the live input/target gate.
    /// A mismatch cannot consume a newer user's action.
    public mutating func claim(_ action: Action) -> [UInt8]? {
        guard pending == action else { return nil }
        pending = nil
        return action.utf8
    }

    public static func isSafeUTF8(_ bytes: [UInt8]) -> Bool {
        guard (1...256).contains(bytes.count),
              let text = String(bytes: bytes, encoding: .utf8),
              text.utf8.elementsEqual(bytes) else { return false }
        return isSafe(text)
    }

    /// Mirrors internal/inputwire.ValidateSafeTextInput over the original
    /// sequence. UnicodePolicy pins the same tables on all supported OSes.
    private static func isSafe(_ text: String) -> Bool {
        guard !text.isEmpty, text.utf8.count <= 256, text.utf16.count <= 64 else { return false }
        let scalars = text.unicodeScalars.map(UnicodePolicy.init)
        var visible = false
        var marks = 0
        var cluster = 0
        for (i, current) in scalars.enumerated() {
            if current.value == 0x200C || current.value == 0x200D {
                guard validJoin(scalars, i) else { return false }
            } else if !current.graphic {
                return false
            } else if current.mark {
                marks += 1
                guard i > 0, marks <= 8, !scalars[i - 1].space,
                      !(current.variation && scalars[i - 1].variation) else { return false }
            } else if !current.space {
                visible = true
            }
            if !current.mark { marks = 0 }
            if i == 0 || !continuesCluster(scalars, i) { cluster = 0 }
            cluster += current.value <= 0xFFFF ? 1 : 2
            if cluster > 16 { return false }
        }
        return visible
    }

    private static func validJoin(_ s: [UnicodePolicy], _ i: Int) -> Bool {
        guard i > 0, i + 1 < s.count else { return false }
        let left = s[i - 1].letterScript
        if left != 0 && left == s[i + 1].letterScript { return true }
        guard s[i].value == 0x200D, s[i + 1].pictographic else { return false }
        var j = i - 1
        while j >= 0 && s[j].extending { j -= 1 }
        return j >= 0 && s[j].pictographic
    }

    private static func continuesCluster(_ s: [UnicodePolicy], _ i: Int) -> Bool {
        let a = s[i - 1]
        let b = s[i]
        if b.extending || b.value == 0x200D || b.value == 0xE33 || b.value == 0xEB3
            || (b.spacing && !b.spacingExclusions) || a.prepend { return true }
        if a.value == 0x200D && b.pictographic { return true }
        if b.indicConsonant {
            var j = i - 1
            var linked = false
            while j >= 0 && s[j].value != 0x200C && (s[j].value == 0x200D || s[j].extending) {
                linked = linked || s[j].indicLinker
                j -= 1
            }
            if linked && j >= 0 && s[j].indicConsonant { return true }
        }
        if b.regionalIndicator {
            var j = i - 1
            while j >= 0 && s[j].regionalIndicator { j -= 1 }
            return (i - j - 1) % 2 == 1
        }
        switch (hangulClass(a.value), hangulClass(b.value)) {
        case (.l, .l), (.l, .v), (.l, .lv), (.l, .lvt),
             (.lv, .v), (.lv, .t), (.v, .v), (.v, .t),
             (.lvt, .t), (.t, .t):
            return true
        default:
            return false
        }
    }

    private enum Hangul { case l, v, t, lv, lvt, other }

    private static func hangulClass(_ value: UInt32) -> Hangul {
        switch value {
        case 0x1100...0x115F, 0xA960...0xA97C: return .l
        case 0x1160...0x11A7, 0xD7B0...0xD7C6, 0x16D63, 0x16D67...0x16D6A: return .v
        case 0x11A8...0x11FF, 0xD7CB...0xD7FB: return .t
        case 0xAC00...0xD7A3: return (value - 0xAC00) % 28 == 0 ? .lv : .lvt
        default: return .other
        }
    }
}
