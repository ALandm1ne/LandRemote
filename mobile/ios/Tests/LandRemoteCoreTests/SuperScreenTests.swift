import XCTest
@testable import LandRemoteCore

final class SuperScreenTests: XCTestCase {
    private let phone = ScreenPixels(width: 1260, height: 2800, insets: MobileSafeArea(top: 64, bottom: 8))
    private let rotated = ScreenPixels(width: 2800, height: 1260, insets: MobileSafeArea(left: 64, right: 8))

    private func state(active: Bool = false, switching: Bool = false, driver: Bool = true,
                       remembered: Bool = false, dpi: Int = 0, error: String? = nil) -> DisplayStateSnapshot {
        DisplayStateSnapshot(ok: true, available: true, superScreenActive: active, sudoVDAInstalled: driver,
            currentWidth: active ? 1260 : 2560, currentHeight: active ? 2800 : 1440,
            currentHz: 60, currentDPI: 125, recommendedDPI: 150, modes: [], dpiOptions: ScreenChoice.scales,
            orientation: active ? .portrait : .landscape, switching: switching, encodedWidth: 972,
            encodedHeight: 2160, userPinnedDPI: dpi, cutoutAvoidance: false, mobileSafeArea: .init(),
            remembered: remembered, lastError: error)
    }

    func testScreenPresetsNativeInsetsAndOrientation() throws {
        var choice = ScreenChoice()
        XCTAssertFalse(choice.avoidCutout)
        XCTAssertEqual(choice.dpi, 0)
        XCTAssertEqual(choice.target(device: phone, host: nil), ScreenPixels(width: 1260, height: 2800))
        choice.avoidCutout = true
        XCTAssertEqual(choice.target(device: phone, host: nil), phone)
        choice.orientation = .landscape
        XCTAssertEqual(choice.target(device: phone, host: nil), rotated)
        choice.orientation = .portrait
        XCTAssertEqual(choice.target(device: rotated, host: nil), phone)
        choice.resolution = .host
        XCTAssertNil(choice.target(device: phone, host: nil))
        let physical = ScreenPixels(width: 1920, height: 1080)
        let presets: [(ScreenResolution, Int, Int)] = [(.host, 1080, 1920), (.hd, 1080, 1920),
            (.wuxga, 1200, 1920), (.qhd, 1440, 2560), (.uhd, 2160, 3840)]
        for (resolution, width, height) in presets {
            choice.resolution = resolution
            let size = try XCTUnwrap(choice.target(device: phone, host: physical))
            XCTAssertEqual(size, ScreenPixels(width: width, height: height, insets: phone.insets))
            let json = try choice.command(for: size, remember: nil).json()
            XCTAssertTrue(json.contains(#""mobile_safe_area""#))
            XCTAssertTrue(json.contains("\"height\":\(height)"))
        }
    }

    func testOptInApplyRejectAndRestore() throws {
        var model = SuperScreenSession()
        var choice = ScreenChoice()
        choice.dpi = 150
        model.receive(state(driver: false), saved: choice)
        XCTAssertNil(model.select(choice, device: phone, confirmation: true))
        model.receive(state(), saved: choice)
        XCTAssertEqual(model.choice.dpi, 0)
        XCTAssertNil(model.select(choice, device: phone))
        XCTAssertNil(model.layout(rotated))
        let enter = try XCTUnwrap(model.select(choice, device: phone, confirmation: true))
        XCTAssertTrue(try enter.json().contains(#""remember":true"#))
        model.receive(state(switching: true), saved: nil)
        XCTAssertTrue(model.busy)
        XCTAssertNil(model.restore())
        model.receive(state(active: true, remembered: true, dpi: 150), saved: nil)
        XCTAssertEqual(model.host, ScreenPixels(width: 2560, height: 1440))
        XCTAssertEqual(model.choice.dpi, 150)
        XCTAssertEqual(model.snapshot?.currentDPI, 125)
        XCTAssertEqual(model.snapshot?.encodedHeight, 2160)
        XCTAssertNil(model.layout(phone))
        let follow = try XCTUnwrap(model.layout(rotated))
        XCTAssertTrue(try follow.json().contains(#""width":2800"#))
        XCTAssertNil(model.layout(rotated))
        model.reject()
        choice.dpi = 200
        XCTAssertNotNil(model.select(choice, device: phone))
        model.receive(state(active: true, remembered: true, dpi: 150, error: "display_failed"), saved: nil)
        XCTAssertEqual(model.choice.dpi, 150)
        XCTAssertEqual(try model.restore()?.json(), try ControllerCommand.restoreDisplay.json())
        model.receive(state(), saved: nil)
        XCTAssertFalse(model.enabled)
        XCTAssertEqual(model.choice, ScreenChoice())
        XCTAssertNil(model.layout(phone))
    }

    func testRememberedFollowDoesNotConfuseActualOrientationWithChoice() throws {
        var model = SuperScreenSession()
        model.receive(state(active: true, remembered: true, dpi: 125), saved: ScreenChoice())
        XCTAssertEqual(model.choice.orientation, .follow)
        XCTAssertEqual(model.choice.dpi, 125)
        XCTAssertNil(model.layout(phone))
        XCTAssertNotNil(model.layout(rotated))
    }

    func testRememberedPresetSurvivesIntermediateReadbackAndCutoutReapply() throws {
        var model = SuperScreenSession()
        var saved = ScreenChoice()
        saved.orientation = .landscape
        saved.resolution = .wuxga
        model.receive(state(active: true, switching: true, remembered: true), saved: saved)
        model.receive(state(active: true, remembered: true), saved: saved)
        XCTAssertEqual(model.choice, saved)
        var edited = model.choice
        edited.avoidCutout = true
        let request = try XCTUnwrap(model.select(edited, device: phone))
        let raw = try request.json()
        XCTAssertTrue(raw.contains(#""left":64"#))
        XCTAssertTrue(raw.contains(#""remember":true"#))
        XCTAssertTrue(raw.contains(#""width":1920"#))
        model.reject()
        XCTAssertEqual(model.choice, saved)
    }

    private func activeSession() -> DisplayTransition {
        var gate = DisplayTransition()
        XCTAssertTrue(gate.configure(1, bootstrapped: false))
        gate.taggedPresentation(config: 1)
        gate.phase("active")
        XCTAssertTrue(gate.permitsInput)
        return gate
    }

    func testDisplayResultAloneNeverReopensInput() {
        var gate = activeSession()
        XCTAssertFalse(gate.configure(2, bootstrapped: true))
        gate.request()
        gate.result(rejected: false)
        XCTAssertFalse(gate.permitsInput)
        XCTAssertTrue(gate.phase("display_switching"))
        XCTAssertTrue(gate.awaitingConfig)
        XCTAssertFalse(gate.configure(1, bootstrapped: true))
        gate.phase("waiting_visible_frame")
        XCTAssertTrue(gate.configure(2, bootstrapped: true))
        gate.taggedPresentation(config: 1)
        gate.phase("active")
        XCTAssertFalse(gate.permitsInput)
        gate.taggedPresentation(config: 2)
        XCTAssertFalse(gate.permitsInput)
        gate.phase("active")
        XCTAssertTrue(gate.permitsInput)
        gate.request()
        gate.result(rejected: true)
        XCTAssertTrue(gate.permitsInput)
    }

    func testConfigMayBeatQueuedSwitchPhaseAndRememberedBootstrap() {
        var gate = activeSession()
        gate.request()
        XCTAssertTrue(gate.configure(2, bootstrapped: true))
        XCTAssertFalse(gate.phase("display_switching"))
        gate.taggedPresentation(config: 2)
        gate.phase("active")
        XCTAssertFalse(gate.permitsInput)
        gate.result(rejected: false)
        XCTAssertTrue(gate.permitsInput)

        gate = DisplayTransition()
        gate.request()
        gate.phase("display_switching")
        gate.result(rejected: false)
        XCTAssertTrue(gate.configure(1, bootstrapped: false))
        XCTAssertTrue(gate.configure(2, bootstrapped: true))
        gate.taggedPresentation(config: 2)
        gate.phase("active")
        XCTAssertTrue(gate.permitsInput)
        XCTAssertFalse(gate.configure(3, bootstrapped: true))
    }

    func testRememberedRequestOverlapsOriginalDesktopBootstrap() {
        for rejected in [true, false] {
            var gate = DisplayTransition()
            gate.request()
            XCTAssertTrue(gate.configure(1, bootstrapped: false))
            gate.taggedPresentation(config: 1)
            gate.phase("active")
            XCTAssertFalse(gate.permitsInput)
            gate.result(rejected: rejected)
            if rejected {
                XCTAssertTrue(gate.permitsInput)
                XCTAssertFalse(gate.configure(2, bootstrapped: true))
            } else {
                XCTAssertFalse(gate.permitsInput)
                XCTAssertTrue(gate.phase("display_switching"))
                gate.taggedPresentation(config: 1)
                gate.phase("active")
                XCTAssertFalse(gate.permitsInput)
                XCTAssertTrue(gate.configure(2, bootstrapped: true))
                gate.taggedPresentation(config: 2)
                XCTAssertFalse(gate.permitsInput)
                gate.phase("active")
                XCTAssertTrue(gate.permitsInput)
            }
        }
    }

    func testLateOriginalPresentationCannotBlockReplacementDuringRememberedEntry() {
        var gate = DisplayTransition()
        gate.request()
        XCTAssertTrue(gate.configure(1, bootstrapped: false))
        gate.phase("display_switching")
        gate.result(rejected: false)
        gate.taggedPresentation(config: 1)
        XCTAssertFalse(gate.permitsInput)
        XCTAssertTrue(gate.configure(2, bootstrapped: true))
        gate.taggedPresentation(config: 1)
        gate.phase("active")
        XCTAssertFalse(gate.permitsInput)
        gate.taggedPresentation(config: 2)
        gate.phase("active")
        XCTAssertTrue(gate.permitsInput)
        XCTAssertFalse(gate.configure(3, bootstrapped: true))
    }
}
