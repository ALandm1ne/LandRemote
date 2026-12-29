import XCTest
import LandRemoteCore

final class KeyboardMapperTests: XCTestCase {
    func testPageAndPhysicalLayouts() {
        XCTAssertEqual(KeyboardMapper.page, 0x07)
        for raw in [0x04, 0x1D, 0x31, 0x32, 0x46, 0x48, 0x64, 0x65, 0x68, 0x73,
                    0x7F, 0x81, 0x85, 0x87, 0x88, 0x89, 0x8A, 0x8B] {
            XCTAssertEqual(KeyboardMapper.usage(raw), UInt16(raw))
        }
        for raw in [-1, 0, 3, 0x39, 0x47, 0x53, 0x66, 0x67, 0x74, 0x86, 0x8C, 0xE8, 0xF6, Int.max] {
            XCTAssertNil(KeyboardMapper.usage(raw))
        }
    }

    func testSidedModifiersAndReverseNeutralization() {
        var keyboard = KeyboardMapper()
        for i in 0...7 {
            let edge = keyboard.keyDown(0xE0 + i)
            XCTAssertEqual(edge?.usage, UInt16(0xE0 + i))
            XCTAssertEqual(edge?.modifiers, UInt8((Int(1) << (i + 1)) - 1))
        }
        XCTAssertEqual(keyboard.modifiers, 0xFF)
        XCTAssertNil(keyboard.keyDown(0x4C)) // Ctrl + Alt + Delete
        XCTAssertNotNil(keyboard.keyDown(4))
        let ups = keyboard.neutralize()
        XCTAssertEqual(ups.map(\.usage), [4, 0xE7, 0xE6, 0xE5, 0xE4, 0xE3, 0xE2, 0xE1, 0xE0])
        XCTAssertTrue(ups.allSatisfy { !$0.down })
        XCTAssertTrue(keyboard.neutralize().isEmpty)
        XCTAssertNil(keyboard.keyUp(4))
        XCTAssertEqual(keyboard.modifiers, 0)
    }

    func testRepeatAndMultipleKeyboardOwnership() {
        var keyboard = KeyboardMapper()
        XCTAssertNil(keyboard.keyDown(4, isRepeat: true))
        XCTAssertEqual(keyboard.keyDown(4, device: 1)?.down, true)
        XCTAssertNil(keyboard.keyDown(4, device: 1))
        XCTAssertNil(keyboard.keyDown(4, device: 2))
        XCTAssertNil(keyboard.keyUp(4, device: 3))
        XCTAssertTrue(keyboard.neutralize(device: 1).isEmpty)
        XCTAssertEqual(keyboard.keyUp(4, device: 2)?.down, false)
        XCTAssertTrue(keyboard.neutralize().isEmpty)
    }

    func testPhysicalKeysCannotLockInEitherOrder() {
        for win in [0xe3, 0xe7] {
            for (first, second) in [(win, 0x0f), (0x0f, win)] {
                var keyboard = KeyboardMapper()
                XCTAssertNotNil(keyboard.keyDown(first))
                XCTAssertNil(keyboard.keyDown(second))
                XCTAssertNil(keyboard.keyUp(second))
                XCTAssertEqual(keyboard.neutralize().map(\.usage), [UInt16(first)])
            }
        }
    }
}
