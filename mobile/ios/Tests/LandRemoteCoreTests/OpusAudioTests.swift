import XCTest
import LandRemoteCore

final class OpusAudioTests: XCTestCase {
    private let config = #"{"codec":"opus","sample_rate":48000,"channels":2,"frame_ms":20}"#

    func testAcceptsOnlyNegotiatedStereoOpus() {
        XCTAssertTrue(OpusFormat.accepts(config))
        XCTAssertEqual(OpusFormat.framesPerPacket, 960)
        for (key, replacement) in [("opus", "aac"), ("48000", "44100"),
                                   ("channels", "channel"), ("2,", "1,"), ("20}", "40}")] {
            XCTAssertFalse(OpusFormat.accepts(config.replacingOccurrences(of: key, with: replacement)))
        }
        XCTAssertFalse(OpusFormat.accepts("{}"))
        XCTAssertFalse(OpusFormat.accepts(config + String(repeating: " ", count: 512)))
    }

    func testBigEndianHeaderAndUnalignedSlice() throws {
        var bytes = Data([0, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0xf8, 0xff, 0xfe])
        let packet = try XCTUnwrap(OpusPacket(bytes.dropFirst()))
        bytes[7] = 0
        XCTAssertEqual(packet.sequence, 0xfedc)
        XCTAssertEqual(packet.rtpTimestamp, 0xba987654)
        XCTAssertEqual(packet.payload, Data([0xf8, 0xff, 0xfe]))
    }

    func testPayloadBounds() {
        for size in 0...6 { XCTAssertNil(OpusPacket(Data(count: size))) }
        XCTAssertEqual(OpusPacket(Data(count: 7))?.payload.count, 1)
        XCTAssertEqual(OpusPacket(Data(count: 4_102))?.payload.count, 4_096)
        XCTAssertNil(OpusPacket(Data(count: 4_103)))
    }

    private func packet(_ sequence: UInt16, _ timestamp: UInt32) throws -> OpusPacket {
        func byte(_ value: UInt32) -> UInt8 { UInt8(truncatingIfNeeded: value) }
        return try XCTUnwrap(OpusPacket(Data([
            byte(UInt32(sequence) >> 8), byte(UInt32(sequence)), byte(timestamp >> 24),
            byte(timestamp >> 16), byte(timestamp >> 8), byte(timestamp), 0xf8
        ])))
    }

    func testDropsOldestOnOverflowEvenWithLateArrival() throws {
        var queue = OpusJitterQueue()
        for n in 0..<100 {
            queue.push(try packet(UInt16(n), UInt32(n) * 960))
            XCTAssertLessThanOrEqual(queue.count, 4)
        }
        queue.push(try packet(90, 90 * 960))
        let sequences = (0..<4).compactMap { _ in queue.pop()?.sequence }
        XCTAssertEqual(sequences, [96, 97, 98, 99])
        XCTAssertNil(queue.pop())
    }

    func testReordersDuplicatesLatePacketsAndWrap() throws {
        var queue = OpusJitterQueue()
        queue.push(try packet(0xffff, 0xffff_fc40))
        queue.push(try packet(1, 960))
        queue.push(try packet(0, 0))
        queue.push(try packet(0, 0))
        XCTAssertEqual(queue.count, 3)
        XCTAssertEqual(queue.pop()?.sequence, 0xffff)
        XCTAssertEqual(queue.pop()?.sequence, 0)
        queue.push(try packet(0xffff, 0xffff_fc40))
        queue.push(try packet(2, 960))
        queue.push(try packet(1, 1_920))
        XCTAssertEqual(queue.pop()?.sequence, 1)
        XCTAssertNil(queue.pop())
    }
}
