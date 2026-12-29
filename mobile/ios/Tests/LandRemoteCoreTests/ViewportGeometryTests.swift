import Foundation
import XCTest
import LandRemoteCore

private struct GeometryCase: Decodable {
    struct Sample: Decodable {
        let point: [Double]
        let revision: String
        let expected: [Int]?
    }

    let name: String
    let visible: [Int]
    let source: [Int]
    let dest: [Int]
    let holes: [[Int]]?
    let revision: String
    let samples: [Sample]
}

final class ViewportGeometryTests: XCTestCase {
    func testAllGoldenSamples() throws {
        #if SWIFT_PACKAGE
        let package = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let url = package.appendingPathComponent("../../testdata/viewport-geometry-golden.json")
        #else
        let url = try XCTUnwrap(Bundle(for: Self.self).url(
            forResource: "viewport-geometry-golden", withExtension: "json"
        ))
        #endif
        let fixtures = try JSONDecoder().decode([GeometryCase].self, from: Data(contentsOf: url))
        XCTAssertTrue(Set(fixtures.map(\.name)).isSuperset(of: [
            "fit-in-safe-area", "crop-and-zoom", "obscured-destination", "single-axis"
        ]))

        func rect(_ values: [Int]) throws -> PixelRect {
            _ = try XCTUnwrap(values.count == 4 ? values : nil)
            return PixelRect(x: values[0], y: values[1], width: values[2], height: values[3])
        }

        for fixture in fixtures {
            let view = try ViewportGeometry(
                visible: rect(fixture.visible), source: rect(fixture.source),
                dest: rect(fixture.dest), revision: XCTUnwrap(UInt64(fixture.revision)),
                holes: (fixture.holes ?? []).map(rect)
            )
            XCTAssertFalse(fixture.samples.isEmpty, fixture.name)
            for sample in fixture.samples {
                let p = try XCTUnwrap(sample.point.count == 2 ? sample.point : nil)
                let revision = try XCTUnwrap(UInt64(sample.revision))
                let mapped = view.map(x: p[0], y: p[1], revision: revision)
                XCTAssertEqual(mapped.map { [$0.x, $0.y] }, sample.expected,
                               "\(fixture.name) \(p) rev \(revision)")
            }
        }
    }

    func testSplitViewFitAndFloatingKeyboard() throws {
        let image = PixelRect(x: 4, y: 6, width: 1920, height: 1080)
        let area = PixelRect(x: 20, y: 10, width: 961, height: 681)
        let keyboard = PixelRect(x: 200, y: 200, width: 100, height: 80)
        let fit = try XCTUnwrap(ViewportGeometry.fit(
            visible: image, safeArea: area, revision: 8, holes: [keyboard]
        ))
        XCTAssertEqual(fit.dest, PixelRect(x: 20, y: 80, width: 961, height: 540))
        XCTAssertNil(fit.map(x: 20, y: 79.999, revision: 8))
        XCTAssertNil(fit.map(x: 200, y: 200, revision: 8))
        XCTAssertNotNil(fit.map(x: 300, y: 200, revision: 8))
        XCTAssertNil(fit.map(x: 300, y: 200, revision: 6)) // A → B → A
        let narrow = PixelRect(x: 30, y: 40, width: 1081, height: 540)
        XCTAssertEqual(ViewportGeometry.fit(visible: image, safeArea: narrow, revision: 9)?.dest,
                       PixelRect(x: 90, y: 40, width: 960, height: 540))
    }

    func testRejectMalformedRectsAndNonFiniteSamples() throws {
        let last = Int(Int32.max)
        let rect = PixelRect(x: last - 1, y: last - 1, width: 2, height: 2)
        let fit = try XCTUnwrap(ViewportGeometry.fit(visible: rect, safeArea: rect, revision: .max))
        let p = Double(last) + 0.5
        XCTAssertEqual(fit.map(x: p, y: p, revision: .max), PixelPoint(x: last, y: last))
        for bad in [Double.nan, .infinity, -.infinity, Double(last) + 1] {
            XCTAssertNil(fit.map(x: p, y: bad, revision: .max))
            XCTAssertNil(fit.map(x: bad, y: p, revision: .max))
        }
        for bad in [PixelRect(x: .max, y: 0, width: 1, height: 1),
                    PixelRect(x: last, y: last, width: 2, height: 1),
                    PixelRect(x: -1, y: 0, width: 1, height: 1),
                    PixelRect(x: 0, y: 0, width: 0, height: 1)] {
            XCTAssertNil(ViewportGeometry.fit(visible: bad, safeArea: rect, revision: 1))
            XCTAssertNil(ViewportGeometry.fit(visible: rect, safeArea: rect, revision: 1, holes: [bad]))
        }
        let invalid = ViewportGeometry(visible: rect, source: PixelRect(x: 0, y: 0, width: 1, height: 1),
                                       dest: rect, revision: 1)
        XCTAssertNil(invalid.map(x: p, y: p, revision: 1))
        XCTAssertNil(ViewportGeometry.fit(visible: rect, safeArea: rect, revision: 0))
    }
}
