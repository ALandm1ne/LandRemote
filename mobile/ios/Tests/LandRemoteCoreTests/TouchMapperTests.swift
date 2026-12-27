import Foundation
import XCTest
import LandRemoteCore

final class TouchMapperTests: XCTestCase {
    func testFirstGestureOnlyAnchorsAndTapBoundariesAreInclusive() {
        var pad = TouchMapper()
        pad.down(x: 1, y: 1, at: 0)
        XCTAssertEqual(pad.up(x: 1, y: 1, at: 0.01), .anchor)
        pad.down(x: 0, y: 0, at: 1)
        pad.move(x: 0, y: 7, at: 1.001)
        XCTAssertEqual(pad.takeMotion().dy, 0)
        XCTAssertEqual(pad.up(x: 0, y: 7, at: 1.220), .tap)
        XCTAssertNil(pad.up(x: 0, y: 7, at: 1.220))
        pad.down(x: 0, y: 0, at: 2)
        XCTAssertNil(pad.up(x: 0, y: 0, at: 2.220000001))
        pad.down(x: 0, y: 0, at: 3)
        pad.move(x: 5, y: 5, at: 3.010)
        XCTAssertNil(pad.up(x: 0, y: 0, at: 3.020)) // returning cannot unlock
    }

    func testGoVelocityVectorsAndPausedSampleReset() {
        for (speed, expected) in [(0.0, 0.4), (70, 0.4), (327.5, 0.8375),
                                  (585, 1.8), (1100, 3.2), (4000, 3.2)] {
            XCTAssertEqual(TouchMapper.gain(speed), expected, accuracy: 1e-12)
        }
        var pad = TouchMapper()
        pad.down(x: 0, y: 0, at: 0)
        for n in [1.0, 2.0] {
            pad.move(x: n * 5.4, y: n * -7.2, at: n * 0.018)
            let motion = pad.takeMotion()
            let gain = TouchMapper.gain(500 * (1 - exp(-n)))
            XCTAssertEqual(motion.dx, 5.4 * gain, accuracy: 1e-10)
            XCTAssertEqual(motion.dy, -7.2 * gain, accuracy: 1e-10)
        }
        pad.move(x: 30, y: 0, at: 0.076)
        XCTAssertGreaterThan(pad.takeMotion().dx, 0)
        pad.move(x: 100, y: 0, at: 0.117)
        XCTAssertEqual(pad.takeMotion().dx, 0)
        pad.move(x: 101, y: 0, at: 0.135)
        XCTAssertEqual(pad.takeMotion().dx, 0.4)
        XCTAssertEqual(pad.takeMotion().dx, 0)
    }

    func testAnchorTracksFloatingMotionAndInvalidatesOnResize() throws {
        let safe = PixelRect(x: 0, y: 0, width: 200, height: 100)
        let source = PixelRect(x: 10, y: 5, width: 399, height: 199)
        var pad = TouchMapper()
        pad.bind(try XCTUnwrap(ViewportGeometry.fit(visible: source, safeArea: safe, revision: 1)), scale: 2)
        pad.down(x: 10, y: 10, at: 0)
        XCTAssertEqual(pad.position, PixelPoint(x: 50, y: 45))
        pad.move(x: 18, y: 10, at: 0.050) // lock Move, reset speed
        for n in 1...3 {
            pad.move(x: 18 + 0.25 * Double(n), y: 10, at: 0.050 + 0.018 * Double(n))
        }
        XCTAssertEqual(pad.takeMotion().dx, 0.3, accuracy: 1e-12)
        XCTAssertEqual(pad.position, PixelPoint(x: 51, y: 45))
        XCTAssertEqual(pad.up(x: 18.75, y: 10, at: 0.110), .anchor)
        pad.down(x: 40, y: 30, at: 1)
        XCTAssertEqual(pad.up(x: 40, y: 30, at: 1.001), .tap)
        XCTAssertEqual(pad.position, PixelPoint(x: 51, y: 45))
        pad.bind(try XCTUnwrap(ViewportGeometry.fit(visible: source, safeArea: safe, revision: 2)), scale: 2)
        XCTAssertNil(pad.position)
        pad.down(x: 99, y: 40, at: 2)
        XCTAssertNil(pad.up(x: 100, y: 40, at: 2.01)) // far edge excluded
        XCTAssertNil(pad.position)
    }

    func testMultiTouchSystemCancelAndBadSamplesInvalidateAnchor() {
        var pad = TouchMapper()
        pad.down(x: 0, y: 0, at: 0)
        pad.down(x: 1, y: 1, at: 0.01)
        XCTAssertNil(pad.up(x: 0, y: 0, at: 0.02))
        pad.down(x: 0, y: 0, at: 0.03)
        XCTAssertNil(pad.up(x: 0, y: 0, at: 0.04))
        pad.allTouchesEnded()
        pad.down(x: 0, y: 0, at: 1)
        XCTAssertEqual(pad.up(x: 0, y: 0, at: 1.01), .anchor)
        for (x, t) in [(0.0, 1.99), (.nan, 2.01), (0, Double.infinity)] {
            pad.down(x: 0, y: 0, at: 2)
            pad.move(x: x, y: 0, at: t)
            XCTAssertNil(pad.up(x: 0, y: 0, at: 2.02))
            pad.allTouchesEnded()
        }
        pad.down(x: 0, y: 0, at: 3)
        pad.cancelUntilAllUp()
        XCTAssertNil(pad.up(x: 0, y: 0, at: 3.01))
    }
}
