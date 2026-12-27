import XCTest
import LandRemoteCore

final class FrameTableTests: XCTestCase {
    let gen = FrameTable.Generation(codecGen: 1, surfaceGen: 1, renderGen: 1)

    func testRingOverwriteOneShotAndOrder() throws {
        var table = FrameTable()
        table.begin(epoch: 8, configId: 3, generation: gen)
        let tokens = try (1...65).map { seq in
            try XCTUnwrap(table.reserve(epoch: 8, configId: 3, seq: UInt64(seq),
                                        generation: gen, arrival: UInt64(seq)))
        }
        XCTAssertFalse(table.consume(tokens[0], presented: true, now: 70))
        XCTAssertTrue(table.consume(tokens[1], presented: true, now: 70))
        XCTAssertFalse(table.consume(tokens[1], presented: true, now: 71))
        XCTAssertFalse(table.consume(tokens[3], presented: false, now: 71))
        XCTAssertFalse(table.consume(tokens[3], presented: true, now: 72))
        XCTAssertTrue(table.consume(tokens[64], presented: true, now: 73))
        XCTAssertFalse(table.consume(tokens[2], presented: true, now: 74))
        XCTAssertNil(table.reserve(epoch: 8, configId: 3, seq: 65, generation: gen, arrival: 75))
    }

    func testGenerationsAndReusedLayout() throws {
        var table = FrameTable()
        table.begin(epoch: 1, configId: 2, generation: gen)
        let token = try XCTUnwrap(table.reserve(epoch: 1, configId: 2, seq: 1, generation: gen, arrival: 1))
        for other in [FrameTable.Generation(codecGen: 1, surfaceGen: 2, renderGen: 1),
                      .init(codecGen: 2, surfaceGen: 1, renderGen: 1),
                      .init(codecGen: 1, surfaceGen: 1, renderGen: 2)] {
            table.begin(epoch: 1, configId: 2, generation: other)
            XCTAssertNil(table.reserve(epoch: 1, configId: 2, seq: 1, generation: gen, arrival: 1))
        }
        table.begin(epoch: 1, configId: 2, generation: gen)
        XCTAssertNil(table.reserve(epoch: 2, configId: 2, seq: 1, generation: gen, arrival: 1))
        XCTAssertNil(table.reserve(epoch: 1, configId: 1, seq: 1, generation: gen, arrival: 1))
        XCTAssertNil(table.reserve(epoch: 1, configId: 2, seq: 1, generation: gen, arrival: 2))
        let next = try XCTUnwrap(table.reserve(epoch: 1, configId: 2, seq: 2, generation: gen, arrival: 2))
        XCTAssertFalse(table.consume(token, presented: true, now: 2))
        XCTAssertTrue(table.consume(next, presented: true, now: 2))
        table.invalidate()
        XCTAssertNil(table.shown)
    }

    func testMissingPresentationDoesNotRenewOnArrival() throws {
        var table = FrameTable()
        table.begin(epoch: 1, configId: 1, generation: gen)
        XCTAssertNotNil(table.reserve(epoch: 1, configId: 1, seq: 1, generation: gen, arrival: 0))
        let token = try XCTUnwrap(table.reserve(epoch: 1, configId: 1, seq: 2,
                                                 generation: gen, arrival: 1_499_999_999))
        XCTAssertEqual(table.age(at: 1_499_999_999), .empty)
        XCTAssertFalse(table.consume(token, presented: true, now: 1_500_000_000))
        XCTAssertTrue(table.revoked)
    }

    func testResizeDoesNotExtendLastProgressDeadline() throws {
        var table = FrameTable()
        table.begin(epoch: 1, configId: 2, generation: gen)
        let token = try XCTUnwrap(table.reserve(epoch: 1, configId: 2, seq: 1, generation: gen, arrival: 10))
        XCTAssertTrue(table.consume(token, presented: true, now: 11))
        let resized = FrameTable.Generation(codecGen: 1, surfaceGen: 1, renderGen: 2)
        table.begin(epoch: 1, configId: 2, generation: resized)
        XCTAssertNil(table.shown)
        XCTAssertEqual(table.age(at: 1_500_000_009), .empty)
        table.begin(epoch: 1, configId: 2, generation: gen)
        XCTAssertEqual(table.age(at: 1_500_000_010), .revoked)
    }

    func testReceiveClockAndRedraw() throws {
        var table = FrameTable()
        table.begin(epoch: 1, configId: 2, generation: gen)
        let first = try XCTUnwrap(table.reserve(epoch: 1, configId: 2, seq: 5, generation: gen, arrival: 0))
        XCTAssertTrue(table.consume(first, presented: true, now: 499_999_999))
        for _ in 0..<513 {
            XCTAssertFalse(table.consume(first, presented: true, now: 500_000_000))
        }
        XCTAssertEqual(table.age(at: 500_000_000), .stale)
        let late = try XCTUnwrap(table.reserve(epoch: 1, configId: 2, seq: 6, generation: gen, arrival: 1))
        XCTAssertFalse(table.consume(late, presented: true, now: 500_000_001))
        XCTAssertEqual(table.age(at: 1_499_999_999), .stale)
        XCTAssertEqual(table.age(at: 1_500_000_000), .revoked)
        XCTAssertNil(table.reserve(epoch: 1, configId: 2, seq: 7, generation: gen, arrival: 1_500_000_001))
    }
}
