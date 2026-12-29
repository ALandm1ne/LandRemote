import Foundation
import XCTest
import LandRemoteCore

final class EditorTests: XCTestCase {
    func testCompositionAndDoneDoNotProduceActions() throws {
        var editor = LocalEditor()
        XCTAssertFalse(editor.canSend)
        editor.update("ni", marked: true)
        editor.done()
        XCTAssertNil(editor.freezeForSend())
        editor.update("你", marked: true)
        XCTAssertNil(editor.freezeForSend())
        editor.unmark()
        editor.done()
        XCTAssertTrue(editor.canSend)

        let action = try XCTUnwrap(editor.freezeForSend())
        XCTAssertEqual(action.actionID, 1)
        XCTAssertEqual(action.editRevision, editor.editRevision)
        XCTAssertEqual(action.editorGeneration, editor.editorGeneration)
        XCTAssertNil(editor.freezeForSend())
        XCTAssertEqual(editor.claim(action), Array("你".utf8))
        XCTAssertNil(editor.claim(action))

        let second = try XCTUnwrap(editor.freezeForSend())
        XCTAssertEqual(second.utf8, action.utf8)
        XCTAssertEqual(second.actionID, 2)
        XCTAssertNil(editor.claim(action))
        XCTAssertEqual(editor.claim(second), action.utf8)
    }

    func testEditAndSceneABAInvalidateFrozenAction() throws {
        var editor = LocalEditor()
        let decomposed = "e\u{301}"
        editor.update(decomposed, marked: false)
        let first = try XCTUnwrap(editor.freezeForSend())
        XCTAssertEqual(first.utf8, [0x65, 0xCC, 0x81])
        editor.update("é", marked: false)
        editor.update(decomposed, marked: false)
        XCTAssertNil(editor.claim(first))
        let second = try XCTUnwrap(editor.freezeForSend())
        XCTAssertGreaterThan(second.editRevision, first.editRevision)
        editor.cancel()
        XCTAssertTrue(editor.text.isEmpty)
        XCTAssertGreaterThan(editor.editorGeneration, first.editorGeneration)
        XCTAssertNil(editor.claim(second))
    }

    func testRejectRawMalformedSurrogatesWithoutRepairOrStaleDraft() throws {
        var editor = LocalEditor()
        for units: [UInt16] in [[0xD800], [0xDC00], [0xD800, 0x61], [0xD800, 0xD800, 0xDC00]] {
            editor.update("valid", marked: false)
            XCTAssertFalse(editor.update(utf16: units, marked: false))
            XCTAssertNil(editor.freezeForSend())
        }
        XCTAssertTrue(editor.update(utf16: [0xD83D, 0xDE42, 0xFFFD], marked: false))
        let action = try XCTUnwrap(editor.freezeForSend())
        XCTAssertEqual(action.utf8, Array("🙂�".utf8))
    }

    func testBatchMustCloseBeforeConfirmation() {
        var editor = LocalEditor()
        for _ in 1...16 { XCTAssertTrue(editor.beginBatch()) }
        editor.update("valid", marked: false)
        for _ in 1...16 {
            XCTAssertNil(editor.freezeForSend())
            XCTAssertTrue(editor.endBatch())
        }
        XCTAssertTrue(editor.canSend)
        XCTAssertFalse(editor.endBatch())
        XCTAssertFalse(editor.canSend)
        for _ in 1...16 { XCTAssertTrue(editor.beginBatch()) }
        XCTAssertFalse(editor.beginBatch())
    }

    func testWireLimitsAndJoinRules() {
        let valid = ["✈️", "ک\u{200C}ک", "a\u{200D}z", String(repeating: "你", count: 64),
                     String(repeating: "क्", count: 7) + "क"]
        let invalid = ["", "\u{FEFF}", " \u{301}", "a\u{034F}", "a\u{200C}ب", "a\u{200D}🙂",
                       "a\u{FE0F}\u{FE0E}", String(repeating: "x", count: 257),
                       String(repeating: "क्", count: 8) + "क",
                       "x" + String(repeating: "\u{1D165}", count: 8)]
        for text in valid { XCTAssertTrue(LocalEditor.isSafeUTF8(Array(text.utf8))) }
        for text in invalid { XCTAssertFalse(LocalEditor.isSafeUTF8(Array(text.utf8))) }
    }

    func testUnicodePolicyGolden() throws {
        struct Vector: Decodable {
            let name: String
            let hex: String
        }
        struct Cases: Decodable {
            let unicodeVersion: String
            let valid: [Vector]
            let invalid: [Vector]
        }
        #if SWIFT_PACKAGE
        let package = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let url = package.appendingPathComponent("../../testdata/unicode-policy-golden.json")
        #else
        let url = try XCTUnwrap(Bundle(for: Self.self).url(
            forResource: "unicode-policy-golden", withExtension: "json"
        ))
        #endif
        let cases = try JSONDecoder().decode(Cases.self, from: Data(contentsOf: url))
        XCTAssertEqual(cases.unicodeVersion, "17.0.0")
        for (vectors, allowed) in [(cases.valid, true), (cases.invalid, false)] {
            XCTAssertFalse(vectors.isEmpty)
            for vector in vectors {
                let hex = Array(vector.hex.utf8)
                XCTAssertTrue(hex.count.isMultiple(of: 2))
                let bytes = try stride(from: 0, to: hex.count, by: 2).map { offset in
                    let pair = String(decoding: hex[offset...].prefix(2), as: UTF8.self)
                    return try XCTUnwrap(UInt8(pair, radix: 16))
                }
                XCTAssertEqual(LocalEditor.isSafeUTF8(bytes), allowed, vector.name)
            }
        }
    }
}
