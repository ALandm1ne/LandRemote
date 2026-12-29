import XCTest
@testable import LandRemoteCore

final class DecodeSelectionTests: XCTestCase {
    func testResolutionBeforeRateAndThermalCap() throws {
        let best = try XCTUnwrap(DecodeSelection.select(ceiling: 60) {
            $0.profile == 100 && $0.level == 52 && ($0.fps == 30 || $0.width <= 1920)
        })
        XCTAssertEqual(best.maxWidth, 3840)
        XCTAssertEqual(best.maxFPS, 30)
        XCTAssertEqual(best.maxMemoryBytes, 87_414_784)
        var checked = [String]()
        XCTAssertNil(DecodeSelection.select(ceiling: 30) {
            checked.append("\($0.width)x\($0.codedHeight)@\($0.fps)")
            return false
        })
        XCTAssertEqual(checked, ["3840x2160@30", "2560x1600@30", "2560x1440@30", "1920x1088@30", "1280x720@30"])
        XCTAssertNil(DecodeSelection.select(ceiling: 29) { _ in XCTFail(); return true })
        XCTAssertNil(DecodeSelection.select(ceiling: 60) { $0.level <= 42 })
    }

    func testCropAndEffectiveBudget() throws {
        let hardware = try XCTUnwrap(DecodeSelection.select(ceiling: 60) { $0.codedHeight == 1088 })
        XCTAssertEqual(hardware.maxHeight, 1080)
        let raw = DecodeBudget(maxWidth: 3840, maxHeight: 2160, maxFPS: 30, maxAU: 2_000_000,
                               maxProfile: 100, maxLevel: 52, maxDPB: 8, maxRefs: 3, maxMemoryBytes: 40_000_000)
        let effective = try DecodeSelection.intersect(hardware, raw)
        XCTAssertEqual(effective.maxWidth, 1920)
        XCTAssertEqual(effective.maxFPS, 30)
        XCTAssertEqual(effective.maxMemoryBytes, 40_000_000)
        XCTAssertEqual(effective.maxRefs, 3)
        XCTAssertFalse(effective.permits(raw))
        XCTAssertTrue(raw.permits(effective))
        let old = DecodeLimits(verified: true, maxWidth: 1280, maxHeight: 720, maxFPS: 30,
                               maxLevel: 42, maxMemoryBytes: 32_000_000)
        XCTAssertThrowsError(try DecodeSelection.intersect(old, raw))
    }
}
