import Foundation
import XCTest
@testable import LandRemoteCore

final class SessionMediaTests: XCTestCase {
    func testThermalThrottleAndRecoveryKeepUserPreference() throws {
        var policy = ThermalPolicy()
        func cap(_ time: TimeInterval, _ stable: Bool, critical: Bool = false, user: Int = 60) -> Int? {
            let ceiling = policy.ceiling(now: time, stable: stable, critical: critical)
            return ThermalPolicy.liveCap(requested: user, ceiling: ceiling, hardware: 60)
        }
        XCTAssertEqual(cap(0, true), 30)
        XCTAssertEqual(cap(59, true), 30)
        XCTAssertEqual(cap(60, true), 60)
        XCTAssertEqual(cap(61, true, user: 0), 0)
        let throttled = try XCTUnwrap(cap(62, false))
        XCTAssertEqual(throttled, 30)
        let raw = try ControllerCommand.setMediaPrefs(maxFPS: throttled).json()
        XCTAssertTrue(raw.contains(#""max_fps":30"#))
        XCTAssertFalse(raw.contains("target_bitrate_mbps"))
        XCTAssertEqual(cap(63, true), 30)
        XCTAssertEqual(cap(122, true), 30)
        XCTAssertEqual(cap(123, true), 60)
        XCTAssertEqual(cap(124, true, user: 30), 30)
        XCTAssertEqual(ThermalPolicy.liveCap(requested: 60, ceiling: 60, hardware: 30), 30)
        XCTAssertNil(cap(125, false, critical: true))
    }

    func testPresentationSampleWindowAndCumulativeLoss() {
        var meter = PresentationMeter(now: 0)
        meter.present(arrival: 2, now: 1)
        meter.present(arrival: 1_000_000, now: 11_000_000)
        meter.present(arrival: 14_000_000, now: 34_000_000)
        meter.drop()
        let sample = meter.sample(now: 1_000_000_000, width: 1920, height: 1080)
        XCTAssertEqual(sample.fps, 2)
        XCTAssertEqual(sample.meanLatencyMs, 15)
        XCTAssertEqual(sample.width, 1920)
        let idle = meter.sample(now: 2_000_000_000, width: 0, height: 0)
        XCTAssertNil(idle.meanLatencyMs)
        XCTAssertEqual(idle.fps, 0)
        XCTAssertEqual(idle.dropped, 1)
        XCTAssertEqual(idle.presented, 2)
    }

    func testFullBudgetRotatesWithoutExpandingNarrowBudget() throws {
        let full = DecodeBudget(maxWidth: 3840, maxHeight: 2160, maxFPS: 60, maxAU: 4194304,
                                maxProfile: 100, maxLevel: 52, maxDPB: 16, maxRefs: 16, maxMemoryBytes: 87414784)
        XCTAssertTrue(full.fitsVideo(width: 2160, height: 3840))
        XCTAssertFalse(full.fitsVideo(width: 2161, height: 3840))
        XCTAssertFalse(full.fitsVideo(width: 0, height: 720))
        let limits = try XCTUnwrap(DecodeSelection.select(ceiling: 30) { $0.width == 1920 })
        let narrow = try DecodeSelection.intersect(limits, full)
        XCTAssertTrue(narrow.fitsVideo(width: 1920, height: 1080))
        XCTAssertFalse(narrow.fitsVideo(width: 1080, height: 1920))
    }

    func testTouchAndScreenChoicesArePerPair() throws {
        let suite = "LandRemote.SessionTests." + UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        XCTAssertEqual(TouchMode.load(peer: "a", pad: true, defaults: defaults), .direct)
        XCTAssertEqual(TouchMode.load(peer: "b", pad: false, defaults: defaults), .pointer)
        TouchMode.pointer.save(peer: "a", defaults: defaults)
        XCTAssertEqual(TouchMode.load(peer: "a", pad: true, defaults: defaults), .pointer)
        XCTAssertEqual(TouchMode.load(peer: "b", pad: true, defaults: defaults), .direct)
        XCTAssertTrue(RemoteSound.enabled(peer: "a", defaults: defaults))
        RemoteSound.save(enabled: false, peer: "a", defaults: defaults)
        XCTAssertTrue(defaults.bool(forKey: "session.muted.a"))
        XCTAssertFalse(RemoteSound.enabled(peer: "a", defaults: defaults))
        XCTAssertTrue(RemoteSound.enabled(peer: "b", defaults: defaults))
        RemoteSound.save(enabled: true, peer: "a", defaults: defaults)
        XCTAssertTrue(RemoteSound.enabled(peer: "a", defaults: defaults))
        var choice = ScreenChoice()
        choice.dpi = 150
        choice.resolution = .qhd
        ScreenChoice.save(choice, peer: "a", defaults: defaults)
        XCTAssertEqual(ScreenChoice.saved(peer: "a", defaults: defaults), choice)
        XCTAssertNil(ScreenChoice.saved(peer: "b", defaults: defaults))
        ScreenChoice.save(nil, peer: "a", defaults: defaults)
        XCTAssertNil(ScreenChoice.saved(peer: "a", defaults: defaults))
    }
}
