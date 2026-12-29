import Foundation
import XCTest
@testable import LandRemoteCore

final class ControlWireTests: XCTestCase {
    private let id = PresentationID(presentId: .max, sourceRevision: 2, displayRevision: 3,
                                    geometryRevision: 4, windowGeneration: 5, visibilityEpoch: 6,
                                    focusGeneration: 7, auSeq: 8)

    private func fields(_ data: Data, _ kind: UInt8) throws -> [String: Any] {
        XCTAssertEqual(Array(data[4..<8]), [kind, 0, 0, 0])
        let length = data.prefix(4).reversed().reduce(0) { $0 * 256 + Int($1) }
        XCTAssertEqual(length, data.count - 8)
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: data.dropFirst(8)) as? [String: Any])
        if kind != 5 {
            XCTAssertEqual(object["presentId"] as? String, String(UInt64.max))
            XCTAssertEqual(object["auSeq"] as? String, "8")
            XCTAssertEqual(object["geometryRevision"] as? String, "4")
        }
        return object
    }

    private func request(_ command: ControllerCommand) throws -> [String: Any] {
        let json = try command.json()
        return try XCTUnwrap(JSONSerialization.jsonObject(with: Data(json.utf8)) as? [String: Any])
    }

    func testControlFrames() throws {
        let receipt = PresentReceipt(shown: true, active: true, tagged: true, width: 1920, height: 1080,
                                     seq: 8, captureNs: .min, receivedNs: .max, epoch: 4, configId: 1)
        let present = try fields(WireCodec.present3(receipt, id: id), 37)
        XCTAssertEqual(present.count, 18)
        XCTAssertEqual(present["captureNs"] as? String, String(Int64.min))
        XCTAssertEqual(present["tagged"] as? Bool, true)
        for button: UInt16 in [0, 1, 2] {
            let move = DesktopInput.pointer(PixelPoint(x: 1, y: 2), button: button, down: button != 0)
            let p = try fields(WireCodec.frame(move, id: id), 56)
            XCTAssertEqual(p.count, 12)
            XCTAssertEqual(p["button"] as? Int, Int(button))
        }
        let key = try fields(WireCodec.frame(.key(0xe0, down: false), id: id), 60)
        XCTAssertEqual(key.count, 13)
        XCTAssertEqual(key["kind"] as? String, "key")
        XCTAssertEqual(key["code"] as? Int, 0xe0)
        let wheel = try fields(WireCodec.frame(.wheel(x: -120, y: 240), id: id), 60)
        XCTAssertEqual(wheel["kind"] as? String, "wheel")
        XCTAssertEqual(wheel["x"] as? Int, -120)
        XCTAssertEqual(wheel["y"] as? Int, 240)
        XCTAssertEqual(WireCodec.clearInput(), Data([2, 0, 0, 0, 5, 0, 0, 0, 123, 125]))
        XCTAssertThrowsError(try WireCodec.frame(.wheel(x: 0, y: 0), id: id))
        XCTAssertThrowsError(try WireCodec.frame(.key(0x39, down: true), id: id))
        XCTAssertThrowsError(try WireCodec.frame(.pointer(.init(x: -1, y: 1), button: 1, down: true), id: id))
    }

    func testCommandsAndBoundDraft() throws {
        let view = try request(.connect("host"))
        XCTAssertEqual(view["read_only"] as? Bool, true)
        XCTAssertNil(view["control_mode"])
        let control = try request(.connect("host", mode: .desktop))
        XCTAssertEqual(control["read_only"] as? Bool, false)
        XCTAssertEqual(control["control_mode"] as? String, "desktop")
        XCTAssertEqual(try request(.setRenderCaps)["supportsReorderID"] as? Bool, true)
        let proof = try request(.submitForeground(9, id))
        XCTAssertEqual(proof.count, 7)
        XCTAssertEqual(proof["visibilityEpoch"] as? String, "6")
        XCTAssertEqual(try request(.bindTextTarget(12, 34))["editorGeneration"] as? String, "12")
        XCTAssertEqual(try request(.cancelTextTarget(12)).count, 2)
        XCTAssertThrowsError(try ControllerCommand.submitForeground(0, id).json())
        var editor = LocalEditor(generation: 12)
        let text = String(repeating: "🙂", count: 32)
        editor.update(text + "a", marked: false)
        XCTAssertFalse(editor.canSend)
        editor.update(text, marked: true)
        editor.done()
        XCTAssertNil(editor.freezeForSend())
        editor.unmark()
        let action = try XCTUnwrap(editor.freezeForSend())
        XCTAssertEqual(editor.claim(action), Array(text.utf8))
        XCTAssertNil(editor.claim(action))
        let requestBody = try request(.submitTextCommit(action, 34))
        XCTAssertEqual(requestBody.count, 6)
        XCTAssertEqual(requestBody["text"] as? String, text)
        XCTAssertEqual(requestBody["actionID"] as? String, "1")
        XCTAssertEqual(requestBody["editorGeneration"] as? String, "12")
        XCTAssertThrowsError(try ControllerCommand.submitTextCommit(action, 0).json())
        XCTAssertFalse(LocalEditor.isSafeUTF8(Array(repeating: 65, count: 257)))
    }

    func testCallbackTypesAndGeometry() throws {
        let raw = #"{"event":"frame_geometry","epoch":"4","configId":1,"auSeq":"8","geometryRevision":"4","provisional":false,"sourceRevision":"2","displayRevision":"3","captureX":-1920,"captureY":0,"captureW":1920,"captureH":1080,"encodedW":1280,"encodedH":720,"videoX":2,"videoY":0,"videoW":1278,"videoH":720}"#
        let event = try XCTUnwrap(WireCodec.controlEvent(raw))
        guard case .geometry(let geometry) = event.body else { return XCTFail("geometry") }
        XCTAssertEqual(geometry.captureX, -1920)
        XCTAssertThrowsError(try WireCodec.controlEvent(raw.replacingOccurrences(of: "1278", with: "1279")))
        XCTAssertThrowsError(try WireCodec.controlEvent(raw.replacingOccurrences(of: #""8""#, with: #""08""#)))
        for phase in ["foreground_challenge", "foreground_verified"] {
            let message = #"{"event":"\#(phase)","epoch":"4","presentId":"2","auSeq":"8","challengeId":"7"}"#
            XCTAssertNotNil(try WireCodec.controlEvent(message))
            XCTAssertThrowsError(try WireCodec.controlEvent(message.replacingOccurrences(of: "}", with: #","auSeq":"9"}"#)))
        }
        XCTAssertNotNil(try WireCodec.controlEvent(#"{"event":"control_state","phase":"active","epoch":"1","textEnabled":true}"#))
        XCTAssertNotNil(try WireCodec.controlEvent(#"{"event":"text_state","phase":"bound","epoch":"1","editorGeneration":"7"}"#))
        XCTAssertThrowsError(try WireCodec.controlEvent(#"{"event":"source_state","phase":"running","epoch":"1","sourceRevision":"0","displayRevision":"1"}"#))
        XCTAssertThrowsError(try WireCodec.controlEvent(#"{"event":"text_state","phase":"ok","epoch":"1","editorGeneration":"7","actionID":"1"}"#))
    }

    func testReleaseLedgerAndShortcuts() {
        var held = HeldInput()
        let p = PixelPoint(x: 30, y: 50)
        held.record(.key(0xe0, down: true))
        held.record(.key(6, down: true))
        held.record(.pointer(.init(x: 1, y: 1), button: 1, down: true))
        held.record(.pointer(p, button: 0, down: false))
        held.record(.wheel(x: 0, y: 120))
        XCTAssertEqual(held.releases, [.pointer(p, button: 1, down: false),
                                       .key(6, down: false), .key(0xe0, down: false)])
        for edge in held.releases { held.record(edge) }
        XCTAssertTrue(held.releases.isEmpty)
        var keyboard = KeyboardMapper()
        XCTAssertNotNil(keyboard.keyDown(0xe7))
        XCTAssertNil(keyboard.keyDown(0x15))
        keyboard.neutralize()
        XCTAssertNotNil(keyboard.keyDown(0x15))
        XCTAssertNil(keyboard.keyDown(0xe3))
        var bar = ShortcutBar()
        XCTAssertTrue(bar.press("Shift").isEmpty)
        XCTAssertEqual(bar.press("Tab"), [.key(0xe1, down: true), .key(0x2b, down: true),
                                          .key(0x2b, down: false), .key(0xe1, down: false)])
        XCTAssertTrue(bar.selected.isEmpty)
        XCTAssertTrue(bar.press("Win+R").isEmpty)
        XCTAssertEqual(bar.press("Alt+Tab").count, 4)
    }

    func testIndirectPointerAndFingerShareOneMapping() throws {
        let visible = PixelRect(x: 2, y: 4, width: 200, height: 100)
        let area = PixelRect(x: 0, y: 0, width: 200, height: 200)
        let video = PixelRect(x: 10, y: 0, width: 180, height: 100)
        let fit = try XCTUnwrap(ViewportGeometry.fit(visible: visible, safeArea: area, revision: 1))
        var pad = TouchMapper()
        pad.bind(fit, scale: 2, video: video)
        XCTAssertNil(pad.hover(x: 0, y: 40))
        XCTAssertNil(pad.hover(x: 10, y: 20))
        XCTAssertEqual(pad.hover(x: 10, y: 30), PixelPoint(x: 20, y: 10))
        pad.down(x: 20, y: 40, at: 1)
        XCTAssertNil(pad.hover(x: 30, y: 45))
        XCTAssertEqual(pad.up(x: 20, y: 40, at: 1.1), .tap)
        XCTAssertEqual(pad.position, PixelPoint(x: 20, y: 10))
    }
}
