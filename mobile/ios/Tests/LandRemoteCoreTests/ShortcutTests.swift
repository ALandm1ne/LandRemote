import Foundation
import XCTest
import LandRemoteCore

final class ShortcutTests: XCTestCase {
    private let suite = "LandRemote.ShortcutTests." + UUID().uuidString
    private lazy var storage = UserDefaults(suiteName: suite)!

    override func tearDown() {
        storage.removePersistentDomain(forName: suite)
        super.tearDown()
    }

    func testAddEditDeleteRestoreAndPersistEmptyList() {
        var store = ShortcutStore(storage: storage)
        XCTAssertEqual(store.cards, ShortcutBar.defaults)
        XCTAssertEqual(store.cards.count, 12)
        XCTAssertTrue(store.save(keys: ["S", "Ctrl", "Alt", "Shift"], label: "另存为"))
        XCTAssertEqual(store.cards.first?.combo, "Ctrl+Alt+Shift+S")
        XCTAssertEqual(store.cards.first?.label, "另存为")
        XCTAssertEqual(ShortcutStore(storage: storage).cards, store.cards)
        XCTAssertTrue(store.save(index: 0, keys: ["Tab", "Win"], label: "切换到窗口"))
        XCTAssertEqual(ShortcutStore(storage: storage).cards.first?.keys, ["Win", "Tab"])
        XCTAssertFalse(store.save(index: -1, keys: ["A"], label: "无效"))
        store.delete(at: store.cards.count)
        store.delete(at: 0)
        XCTAssertEqual(store.cards, ShortcutBar.defaults)
        while !store.cards.isEmpty { store.delete(at: 0) }
        XCTAssertTrue(ShortcutStore(storage: storage).cards.isEmpty)
        store.restoreDefaults()
        XCTAssertEqual(ShortcutStore(storage: storage).cards, ShortcutBar.defaults)
    }

    func testLabelIsDisplayOnlyAndLimitedToFiveCharacters() {
        var store = ShortcutStore(storage: storage)
        for bad in ["", "   ", "切换到窗口一", "换\n行", "换\u{2028}行", "🔍搜索文件夹"] {
            XCTAssertFalse(store.save(keys: ["F3"], label: bad), bad)
        }
        XCTAssertTrue(store.save(keys: ["F3"], label: "🔍搜索文件"))
        XCTAssertTrue(store.save(keys: ["F3"], label: "Win+R"))
        let card = ShortcutStore(storage: storage).cards[0]
        XCTAssertEqual(card.command, "F3")
        var bar = ShortcutBar()
        XCTAssertEqual(bar.press(card.command), [.key(0x3c, down: true), .key(0x3c, down: false)])
    }

    func testValidationAtSaveLoadAndDispatch() {
        var store = ShortcutStore(storage: storage)
        var bar = ShortcutBar()
        for combo in ["", "Ctrl+Alt+Del", "Del+Alt+Ctrl", "Ctrl+Alt+Shift+Del", "Esc+Ctrl+Shift",
                      "Win+L", "L+Win", "R+Win", "Ctrl+Win+D", "Ctrl+Alt", "Num Lock", "Scroll Lock",
                      "Reboot", "Shutdown", "Clipboard",
                      "Ctrl+Shift+Alt+A+B", "Ctrl+Ctrl+A", "Ctrl++A", "Unknown"] {
            let names = combo.split(separator: "+", omittingEmptySubsequences: false).map(String.init)
            XCTAssertFalse(store.save(keys: names, label: "测试"), combo)
            XCTAssertTrue(bar.press(combo).isEmpty, combo)
            storage.set([["combo": combo, "label": "测试"]], forKey: "desktop.shortcuts.v1")
            XCTAssertEqual(ShortcutStore(storage: storage).cards, ShortcutBar.defaults, combo)
        }
        XCTAssertFalse(store.save(keys: ["Caps Lock"], label: "锁定"))
        storage.set([["combo": "Ctrl+C", "label": "复制", "command": "Win+R"]],
                    forKey: "desktop.shortcuts.v1")
        XCTAssertEqual(ShortcutStore(storage: storage).cards, ShortcutBar.defaults)
    }

    func testSystemActionsSendOnlyTheFiveFixedChords() throws {
        let expected: [(SystemAction, String, String, [UInt16])] = [
            (.showDesktop, "显示桌面", "Win+D", [0xe3, 0x07]),
            (.taskView, "任务视图", "Win+Tab", [0xe3, 0x2b]),
            (.switchApp, "切换应用", "Alt+Tab", [0xe2, 0x2b]),
            (.screenshot, "区域截图", "Win+Shift+S", [0xe3, 0xe1, 0x16]),
            (.lock, "锁定电脑", "Win+L", [0xe3, 0x0f])
        ]
        XCTAssertEqual(SystemAction.allCases, expected.map { $0.0 })
        var bar = ShortcutBar()
        for (action, label, combo, usages) in expected {
            XCTAssertEqual(action.label, label)
            XCTAssertEqual(action.rawValue, combo)
            XCTAssertTrue(bar.press(ShortcutBar.localCaps).isEmpty)
            XCTAssertTrue(bar.press("Ctrl").isEmpty)
            var edges = bar.systemAction(action)
            XCTAssertTrue(bar.selected.isEmpty)
            if action == .lock {
                XCTAssertTrue(edges.isEmpty)
                let request = try XCTUnwrap(bar.lockRequest)
                edges = bar.confirmLock(request)
            }
            XCTAssertNil(bar.lockRequest)
            XCTAssertEqual(edges, usages.map { DesktopInput.key($0, down: true) } +
                usages.reversed().map { DesktopInput.key($0, down: false) })
        }
    }

    func testLockRequiresOneCurrentConfirmationAndCannotBeSaved() throws {
        var bar = ShortcutBar()
        XCTAssertTrue(bar.confirmLock(UUID()).isEmpty)
        XCTAssertTrue(bar.systemAction(.lock).isEmpty)
        let cancelled = try XCTUnwrap(bar.lockRequest)
        XCTAssertTrue(bar.systemAction(.lock).isEmpty)
        XCTAssertTrue(bar.systemAction(.screenshot).isEmpty)
        XCTAssertTrue(bar.press("Ctrl+C").isEmpty)
        XCTAssertEqual(bar.lockRequest, cancelled)
        bar.cancel()
        XCTAssertNil(bar.lockRequest)
        XCTAssertTrue(bar.confirmLock(cancelled).isEmpty)
        XCTAssertTrue(bar.systemAction(.lock).isEmpty)
        let current = try XCTUnwrap(bar.lockRequest)
        XCTAssertTrue(bar.confirmLock(cancelled).isEmpty)
        XCTAssertEqual(bar.confirmLock(current), [
            .key(0xe3, down: true), .key(0x0f, down: true),
            .key(0x0f, down: false), .key(0xe3, down: false)
        ])
        XCTAssertTrue(bar.confirmLock(current).isEmpty)
        XCTAssertTrue(bar.press("Win+L").isEmpty)
        XCTAssertTrue(bar.press("Ctrl+Alt+Del").isEmpty)
        var store = ShortcutStore(storage: storage)
        XCTAssertFalse(store.save(keys: ["Win", "L"], label: "锁定电脑"))
    }

    func testModifiersCannotBypassValidationOrLeavePartialEdges() {
        var bar = ShortcutBar()
        for names in [["Ctrl", "Alt", "Del"], ["Shift", "Ctrl+Esc"], ["Win", "R"],
                      ["Win", "L"], ["Ctrl", "Win+D"], ["Shift", "Ctrl+Alt+A+B"]] {
            for name in names { XCTAssertTrue(bar.press(name).isEmpty, name) }
            XCTAssertTrue(bar.selected.isEmpty)
        }
        XCTAssertTrue(bar.press("Ctrl").isEmpty)
        XCTAssertEqual(bar.press("S+Ctrl+Alt+Shift"), [
            .key(0xe0, down: true), .key(0xe2, down: true), .key(0xe1, down: true), .key(0x16, down: true),
            .key(0x16, down: false), .key(0xe1, down: false), .key(0xe2, down: false), .key(0xe0, down: false)
        ])
        XCTAssertTrue(bar.selected.isEmpty)
    }

    func testStarterCardsAndLocalCapsLatch() {
        var bar = ShortcutBar()
        for card in ShortcutBar.defaults where card.combo != ShortcutBar.localCaps {
            XCTAssertEqual(bar.press(card.command).count, 2 * card.keys.count, card.combo)
        }
        XCTAssertTrue(bar.press(ShortcutBar.localCaps).isEmpty)
        XCTAssertEqual(bar.press("A"), [.key(0xe1, down: true), .key(4, down: true),
                                        .key(4, down: false), .key(0xe1, down: false)])
        XCTAssertEqual(bar.press("1").count, 2)
        XCTAssertEqual(bar.press("Ctrl+C").count, 4)
        XCTAssertTrue(bar.press("Shift").isEmpty)
        XCTAssertEqual(bar.press("A").count, 2)
        bar.cancel()
        XCTAssertEqual(bar.press("A").count, 2)
    }

    func testBothPCLayoutsMapEverySupportedKey() {
        var expected = Array(0x04...0x31) + Array(0x33...0x38)
        expected += Array(0x3a...0x46) + Array(0x49...0x52)
        for compact in [true, false] {
            let names = ShortcutBar.keyboardRows(compact: compact).flatMap { $0 }
            XCTAssertEqual(names.count, Set(names).count)
            XCTAssertTrue(Set(["Ctrl", "Alt", "Shift", "Win"]).isSubset(of: names))
            var codes = [Int]()
            for name in names where !["Ctrl", "Alt", "Shift", "Win"].contains(name) {
                var bar = ShortcutBar()
                let edges = bar.press(name)
                guard case .key(let code, true)? = edges.first else { XCTFail(name); continue }
                XCTAssertEqual(edges, [.key(code, down: true), .key(code, down: false)])
                codes.append(Int(code))
            }
            XCTAssertEqual(codes.sorted(), expected)
        }
    }
}
