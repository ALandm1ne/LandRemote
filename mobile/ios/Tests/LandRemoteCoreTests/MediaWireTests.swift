import Foundation
import XCTest
@testable import LandRemoteCore

final class MediaWireTests: XCTestCase {
    private func assertRequest(_ command: ControllerCommand, _ expected: String,
                               file: StaticString = #filePath, line: UInt = #line) throws {
        func normalized(_ raw: String) throws -> Data {
            let object = try JSONSerialization.jsonObject(with: Data(raw.utf8))
            return try JSONSerialization.data(withJSONObject: object, options: .sortedKeys)
        }
        XCTAssertEqual(try normalized(command.json()), try normalized(expected), file: file, line: line)
    }

    func testLivePreferencesAndAcknowledgements() throws {
        try assertRequest(.stats, #"{"command":"stats"}"#)
        let media = ControllerCommand.setMediaPrefs(targetBitrateMbps: 300, maxFPS: 60)
        try assertRequest(media, #"{"command":"set_media_prefs","target_bitrate_mbps":300,"max_fps":60}"#)
        try assertRequest(.setMediaPrefs(maxFPS: 30), #"{"command":"set_media_prefs","max_fps":30}"#)
        try assertRequest(.setMediaPrefs(targetBitrateMbps: 0), #"{"command":"set_media_prefs","target_bitrate_mbps":0}"#)
        try assertRequest(.setMediaPrefs(maxFPS: 0), #"{"command":"set_media_prefs","max_fps":0}"#)
        let response = #"{"ok":true,"target_bitrate_mbps":300,"requested_fps_cap":60}"#
        XCTAssertEqual(try media.decodeResponse(response), .mediaPrefs(targetBitrateMbps: 300, requestedFPSCap: 60))
        XCTAssertThrowsError(try media.decodeResponse(response.replacingOccurrences(of: "60", with: "14")))
        XCTAssertThrowsError(try media.decodeResponse(response.replacingOccurrences(of: "requested_fps_cap", with: "max_fps")))
        XCTAssertThrowsError(try ControllerCommand.setMediaPrefs().json())
        for fps in [-1, 14, 61] { XCTAssertThrowsError(try ControllerCommand.setMediaPrefs(maxFPS: fps).json()) }
        for rate in [-1, 301] { XCTAssertThrowsError(try ControllerCommand.setMediaPrefs(targetBitrateMbps: rate).json()) }

        let audio = ControllerCommand.setAudio(enabled: true, muted: false)
        try assertRequest(audio, #"{"command":"set_audio","enabled":true,"muted":false}"#)
        try assertRequest(.setAudio(muted: true), #"{"command":"set_audio","muted":true}"#)
        try assertRequest(.setAudio(enabled: false), #"{"command":"set_audio","enabled":false}"#)
        XCTAssertEqual(try audio.decodeResponse(#"{"ok":true,"enabled":true,"muted":false}"#),
                       .audio(enabled: true, muted: false))
        XCTAssertThrowsError(try ControllerCommand.setAudio().json())
        XCTAssertThrowsError(try audio.decodeResponse(#"{"ok":true,"enabled":true,"muted":0}"#))
        XCTAssertThrowsError(try audio.decodeResponse(#"{"ok":true}"#))
    }

    func testStatsPreserveInt64AndFractionsWithoutWeakeningStatus() throws {
        let raw = """
        {"ok":true,"active":true,"duration_ms":9007199254740993,"rtt_ms":-1,"rx_bitrate_bps":8222500,
        "loss_pct":0.03,"rx_fps":59.9,"effective_fps_cap":60,"max_fps_for_res":120,"h264_level":52,
        "capture_path":"wgc-vp","codec":"h264","transport_path":"IPv6","target_bitrate_mbps":8,
        "requested_fps_cap":60,"audio_enabled":true,"audio_active":true,"audio_muted":false}
        """
        let command = ControllerCommand.stats
        guard case .stats(let stats) = try command.decodeResponse(raw) else { return XCTFail("stats reply") }
        XCTAssertTrue(stats.active && stats.audioEnabled && stats.audioActive && !stats.audioMuted)
        XCTAssertEqual(stats.durationMs, 9_007_199_254_740_993)
        XCTAssertEqual(stats.rttMs, -1)
        XCTAssertEqual(stats.rxBitrateBps, 8_222_500)
        XCTAssertEqual(stats.lossPct, 0.03)
        XCTAssertEqual(stats.rxFPS, 59.9)
        XCTAssertEqual(stats.maxFPSForRes, 120)
        XCTAssertEqual(stats.transportPath, "IPv6")
        XCTAssertEqual(stats.capturePath, "wgc-vp")
        XCTAssertNoThrow(try command.decodeResponse(raw.replacingOccurrences(of: "59.9", with: "0")))
        XCTAssertThrowsError(try WireCodec.stateEvent(raw))
        XCTAssertThrowsError(try ControllerCommand.status.decodeResponse(raw))
        for invalid in ["1.0", "1e0", "01", "-2", "null", #""7""#] {
            XCTAssertThrowsError(try command.decodeResponse(raw.replacingOccurrences(of: "-1", with: invalid)))
        }
        for invalid in ["101", "-0.1", "1.", ".1", "01.0", "1e999", "NaN", #"1,"loss_pct":2"#] {
            XCTAssertThrowsError(try command.decodeResponse(raw.replacingOccurrences(of: "0.03", with: invalid)))
        }
        XCTAssertThrowsError(try command.decodeResponse(raw.replacingOccurrences(of: "audio_muted", with: "other")))
    }

    func testDisplayCommandsSeparateNegotiationFromRememberedMode() throws {
        let peer = String(repeating: "b", count: 64)
        try assertRequest(.setDisplayEnabled(enabled: true), #"{"command":"set_display_enabled","enabled":true}"#)
        try assertRequest(.setDisplayEnabled(enabled: false, peerID: peer),
                          #"{"command":"set_display_enabled","enabled":false,"peer_id":"\#(peer)"}"#)
        XCTAssertThrowsError(try ControllerCommand.setDisplayEnabled(enabled: true, peerID: peer.uppercased()).json())
        try assertRequest(.getDisplayState, #"{"command":"get_display_state"}"#)
        try assertRequest(.restoreDisplay, #"{"command":"restore_display"}"#)
        try assertRequest(.setSuperScreen(enabled: false), #"{"command":"set_super_screen","enabled":false}"#)
        try assertRequest(.setSuperScreen(enabled: true, width: 1260, height: 2800, orientation: .portrait), """
            {"command":"set_super_screen","enabled":true,"width":1260,"height":2800,
            "dpi":0,"orientation":"portrait","cutout_avoidance":false}
            """)
        for remember in [true, false] {
            let command = ControllerCommand.setSuperScreen(enabled: true, width: 1260, height: 2800, dpi: 150,
                                                           cutoutAvoidance: true, mobileSafeArea: .init(top: 64, bottom: 8),
                                                           remember: remember)
            try assertRequest(command, """
                {"command":"set_super_screen","enabled":true,"width":1260,"height":2800,"dpi":150,
                "orientation":"follow","cutout_avoidance":true,"remember":\(remember),
                "mobile_safe_area":{"left":0,"top":64,"right":0,"bottom":8}}
                """)
            XCTAssertEqual(try command.decodeResponse(#"{"ok":true}"#), .success)
            XCTAssertThrowsError(try command.decodeResponse(#"{"ok":false,"error":"display_unavailable"}"#)) {
                XCTAssertEqual($0 as? ControllerFailure, .displayUnavailable)
            }
        }
    }

    func testSuperScreenBoundsAfterPhysicalInsetSubtraction() throws {
        func encode(_ width: Int, _ height: Int, _ dpi: Int = 0, orientation: DisplayOrientation = .follow,
                    avoid: Bool = false, area: MobileSafeArea? = nil) throws -> String {
            try ControllerCommand.setSuperScreen(enabled: true, width: width, height: height, dpi: dpi,
                                                 orientation: orientation, cutoutAvoidance: avoid, mobileSafeArea: area).json()
        }
        XCTAssertNoThrow(try encode(3840, 2160, 200, orientation: .landscape))
        XCTAssertNoThrow(try encode(2160, 3840, 125, orientation: .portrait))
        XCTAssertNoThrow(try encode(2160, 3904, avoid: true, area: .init(top: 64)))
        XCTAssertThrowsError(try encode(2160, 3904, area: .init(top: 64)))
        XCTAssertThrowsError(try encode(2160, 3840, orientation: .landscape))
        XCTAssertThrowsError(try encode(1920, 1080, orientation: .portrait))
        XCTAssertThrowsError(try encode(2161, 3840))
        XCTAssertThrowsError(try encode(3841, 2160))
        XCTAssertThrowsError(try encode(1920, 1080, 214))
        XCTAssertThrowsError(try encode(640, 480, avoid: true, area: .init(left: 1)))
        XCTAssertThrowsError(try encode(640, 480, avoid: true, area: .init(bottom: 1)))
        XCTAssertThrowsError(try encode(640, 480, avoid: true, area: .init(top: -1)))
        XCTAssertThrowsError(try encode(640, 480, avoid: true, area: .init(left: .max, right: .max)))
    }

    func testDisplayEventAndQueryHaveDistinctEnvelopes() throws {
        let raw = """
        {"ok":true,"available":true,"super_screen_active":true,"sudovda_installed":true,
        "current_width":1260,"current_height":2800,"current_hz":60,"current_dpi":125,"recommended_dpi":150,
        "modes":[{"width":1260,"height":2800,"refresh_rates_hz":[60, 90]}],"dpi_options":[100,125,150],
        "orientation":"portrait","switching":true,"encoded_width":972,"encoded_height":2160,
        "user_pinned_dpi":125,"cutout_avoidance":true,"mobile_safe_area":{"left":0,"top":64,"right":0,"bottom":8},
        "remembered":true}
        """
        let command = ControllerCommand.getDisplayState
        let event = String(raw.dropLast()) + #","event":"display_state"}"#
        guard case .displayState(let snapshot) = try command.decodeResponse(raw),
              case .displayState(let callback) = try WireCodec.stateEvent(event) else { return XCTFail("display") }
        XCTAssertEqual(snapshot, callback)
        XCTAssertEqual(snapshot.mobileSafeArea, MobileSafeArea(top: 64, bottom: 8))
        XCTAssertEqual(snapshot.modes.first?.refreshRatesHz, [60, 90])
        XCTAssertEqual(snapshot.dpiOptions, [100, 125, 150])
        XCTAssertEqual(snapshot.currentWidth, 1260)
        XCTAssertEqual(snapshot.encodedWidth, 972)
        XCTAssertEqual(snapshot.orientation, .portrait)
        XCTAssertTrue(snapshot.switching && snapshot.remembered && snapshot.sudoVDAInstalled)
        XCTAssertNil(snapshot.lastError)
        let errorEvent = String(event.dropLast()) + #","last_error":"store_error"}"#
        guard case .displayState(let failed) = try WireCodec.stateEvent(errorEvent) else { return XCTFail("error event") }
        XCTAssertEqual(failed.lastError, "store_error")
        XCTAssertThrowsError(try command.decodeResponse(event))
        XCTAssertThrowsError(try WireCodec.stateEvent(raw))
        XCTAssertThrowsError(try ControllerCommand.status.decodeResponse(event))
        for (source, invalid) in [("portrait", "rotate"), ("display_state", "control_state"),
                                  ("60, 90", "60, 90.0"), ("60, 90", "60,"), ("[100,125,150]", "null"),
                                  ("refresh_rates_hz", "refreshRatesHz"), ("bottom", "other"),
                                  (#""top":64"#, #""top":1,"top":2"#), (#""top":64"#, #""top":-1"#),
                                  ("1260", "4294967296"), ("remembered", "unauthorized"),
                                  (#""ok":true"#, #""ok":false"#)] {
            XCTAssertThrowsError(try WireCodec.stateEvent(event.replacingOccurrences(of: source, with: invalid)))
        }
        XCTAssertThrowsError(try WireCodec.stateEvent(String(event.dropLast()) + #","epoch":"1"}"#))
    }

    func testUnavailableDisplayAndOrdinaryStateEvents() throws {
        let raw = """
        {"ok":true,"available":false,"super_screen_active":false,"sudovda_installed":false,
        "current_width":0,"current_height":0,"current_hz":0,"current_dpi":0,"recommended_dpi":0,
        "modes":[],"dpi_options":[],"orientation":"follow","switching":false,"encoded_width":0,
        "encoded_height":0,"user_pinned_dpi":0,"cutout_avoidance":false,
        "mobile_safe_area":{"left":0,"top":0,"right":0,"bottom":0},"remembered":false}
        """
        let display = try WireCodec.decode(DisplayStateSnapshot.self, from: raw)
        XCTAssertFalse(display.available || display.sudoVDAInstalled || display.cutoutAvoidance)
        XCTAssertEqual(display.orientation, .follow)
        XCTAssertTrue(display.modes.isEmpty && display.dpiOptions.isEmpty)
        let status = #"{"ok":true,"state":"idle","read_only":true,"foreground":true,"profile":"","verified":true}"#
        guard case .status(let value) = try WireCodec.stateEvent(status) else { return XCTFail("status") }
        XCTAssertTrue(value.readOnly)
        let switching = #"{"event":"control_state","phase":"display_switching","epoch":"7","textEnabled":false}"#
        guard case .control(let event) = try WireCodec.stateEvent(switching),
              case .state(let phase, let text, _) = event.body else { return XCTFail("switch") }
        XCTAssertEqual(event.epoch, 7)
        XCTAssertEqual(phase, "display_switching")
        XCTAssertFalse(text)
        XCTAssertThrowsError(try WireCodec.stateEvent(switching.replacingOccurrences(of: "display_switching", with: "other")))
    }
}
