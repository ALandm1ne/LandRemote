import Foundation
import XCTest
import LandRemoteCore

final class WireCodecTests: XCTestCase {
    // TestMobileAU2Golden in internal/viewerwire/golden_test.go.
    private let mobileAU = Data([
        0x36, 0, 0, 0, 0x1f, 0, 0, 0,
        1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 3, 0, 0, 0,
        0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0, 0, 0, 0,
        0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0xfe, 255, 255, 255, 255, 255, 255, 255,
        0, 0, 0, 1, 0x65, 0x80
    ])

    func testBorrowedAU2IsCopiedSynchronously() throws {
        var backing = Array(mobileAU)
        let au = try backing.withUnsafeMutableBytes { (bytes: UnsafeMutableRawBufferPointer) -> AU2Packet in
            let borrowed = Data(bytesNoCopy: try XCTUnwrap(bytes.baseAddress),
                                count: bytes.count, deallocator: .none)
            let result = try AU2Packet(borrowed)
            bytes[60] = 0
            return result
        }
        XCTAssertEqual(au.epoch, 0x0807060504030201)
        XCTAssertEqual(au.configId, 0x0c0b0a09)
        XCTAssertEqual(au.seq, 0x1817161514131211)
        XCTAssertTrue(au.isIDR && au.tagged)
        XCTAssertEqual(au.rawRtp90k, 0x1c1b1a19)
        XCTAssertEqual(au.receivedNs, 0x2827262524232221)
        XCTAssertEqual(au.captureNs, -2)
        XCTAssertEqual(au.annexB, Data([0, 0, 0, 1, 0x65, 0x80]))
    }

    func testMalformedAU2() throws {
        for count in 0..<mobileAU.count {
            XCTAssertThrowsError(try AU2Packet(mobileAU.prefix(count)))
        }
        XCTAssertThrowsError(try AU2Packet(mobileAU + Data([0])))
        XCTAssertThrowsError(try AU2Packet(Data(count: 56 + WireCodec.maxAU + 1)))
        for index in [0, 4, 5, 6, 7, 20, 23, 36, 39, 56, 59] {
            var bad = mobileAU
            bad[index] ^= 4
            XCTAssertThrowsError(try AU2Packet(bad), "corrupt byte \(index)")
        }
        for range in [8..<16, 16..<20, 24..<32] {
            var bad = mobileAU
            bad.resetBytes(in: range)
            XCTAssertThrowsError(try AU2Packet(bad), "zero identity at \(range)")
        }
        var threeByte = mobileAU
        threeByte.remove(at: 56)
        threeByte[0] -= 1
        threeByte[20] = 0
        let au = try AU2Packet(threeByte)
        XCTAssertFalse(au.isIDR || au.tagged)
        XCTAssertEqual(au.annexB, Data([0, 0, 1, 0x65, 0x80]))
    }

    private struct Corpus: Decodable {
        struct Record: Decodable {
            let type: UInt16
            let json: String?
            let wireBase64: Data
        }
        struct Invalid: Decodable {
            let name: String
            let wireBase64: Data
        }
        let cases: [String: Record]
        let invalidFrames: [Invalid]
    }

    func testViewerPipeV2Golden() throws {
        #if SWIFT_PACKAGE
        let package = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let url = package.appendingPathComponent("../../testdata/viewer-pipe-v2-golden.json")
        #else
        let url = try XCTUnwrap(Bundle(for: Self.self).url(
            forResource: "viewer-pipe-v2-golden", withExtension: "json"
        ))
        #endif
        let corpus = try JSONDecoder().decode(Corpus.self, from: Data(contentsOf: url))
        XCTAssertGreaterThanOrEqual(corpus.cases.count, 6)
        XCTAssertGreaterThanOrEqual(corpus.invalidFrames.count, 11)
        for (name, record) in corpus.cases {
            let raw = record.wireBase64
            let body = raw.dropFirst(8)
            if let json = record.json { XCTAssertEqual(body, Data(json.utf8), name) }
            switch record.type {
            case 30:
                let config = try WireCodec.decode(VideoConfig.self, from: body)
                XCTAssertEqual(config.epoch, 9_007_199_254_740_999)
                XCTAssertEqual(try WireCodec.decode(VideoConfig.self, from: WireCodec.encode(config)), config)
            case 31:
                // Desktop AU2 has a different 48-byte prefix.
                XCTAssertThrowsError(try AU2Packet(raw))
            case 32:
                let ack = try WireCodec.decode(ConfigAck.self, from: body)
                let frame = try WireCodec.frame(ack)
                XCTAssertEqual(frame.prefix(8), raw.prefix(8))
                XCTAssertEqual(try WireCodec.decode(ConfigAck.self, from: frame.dropFirst(8)), ack)
            case 33:
                let receipt = try WireCodec.decode(PresentReceipt.self, from: body)
                let frame = try WireCodec.frame(receipt)
                XCTAssertEqual(frame.prefix(8), raw.prefix(8))
                XCTAssertEqual(try WireCodec.decode(PresentReceipt.self, from: frame.dropFirst(8)), receipt)
            case 34:
                XCTAssertThrowsError(try AU2Packet(raw)) // PathStats is outside the mobile subset.
            default: XCTFail("Unexpected fixture \(name)")
            }
        }
        for invalid in corpus.invalidFrames {
            XCTAssertThrowsError(try AU2Packet(invalid.wireBase64), invalid.name)
            XCTAssertThrowsError(
                try WireCodec.decode(PresentReceipt.self, from: invalid.wireBase64.dropFirst(8)), invalid.name
            )
        }
    }

    func testClosedSchemaAndCanonicalTokens() throws {
        let valid = #"{"configId":7,"epoch":"9","ok":true,"reason":""}"#
        let ack = ConfigAck(configId: 7, epoch: 9, ok: true)
        XCTAssertEqual(try WireCodec.decode(ConfigAck.self, from: valid), ack)
        let pair = #"{"configId":7,"epoch":"9","o\u006b":true,"reason":"\ud83d\ude42"}"#
        XCTAssertEqual(try WireCodec.decode(ConfigAck.self, from: pair).reason, "🙂")
        let malformed = [
            valid + " {}", valid + String(repeating: " ", count: WireCodec.maxJSON), "[]",
            #"{"configId":7,"epoch":"9","ok":true}"#,
            #"{"configId":7,"epoch":"9","ok":true,"reason":null}"#,
            #"{"configId":7,"epoch":"9","ok":true,"o\u006b":false}"#,
            #"{"configId":7,"epoch":"9","ok":true,"reason":"","extra":1}"#,
            #"{"configId":7,"epoch":"9","OK":true,"reason":""}"#,
            #"{"configId":7,"epoch":"9","ok":true,"reason":"\ud800"}"#,
            #"{"configId":7,"epoch":"9","ok":true,"reason":"\ud800\u0001"}"#,
            #"{"configId":7,"epoch":"9","ok":true,"reason":"\udfff"}"#
        ]
        for bad in malformed { XCTAssertThrowsError(try WireCodec.decode(ConfigAck.self, from: bad)) }
        for number in ["0", "-1", "7.0", "7e0", "4294967296", #""7""#] {
            let bad = valid.replacingOccurrences(of: "7", with: number)
            XCTAssertThrowsError(try WireCodec.decode(ConfigAck.self, from: bad), number)
        }
        for token in ["9", #""0""#, #""09""#, #""+9""#, #""9.0""#, #""9e0""#,
                      #""\u0039""#, #""18446744073709551616""#] {
            let bad = valid.replacingOccurrences(of: #""9""#, with: token)
            XCTAssertThrowsError(try WireCodec.decode(ConfigAck.self, from: bad), token)
        }
        var invalidUTF8 = Data(valid.utf8)
        invalidUTF8.insert(0xff, at: invalidUTF8.count - 2)
        XCTAssertThrowsError(try WireCodec.decode(ConfigAck.self, from: invalidUTF8))
        for count in 0..<valid.utf8.count {
            XCTAssertThrowsError(try WireCodec.decode(ConfigAck.self, from: Data(valid.utf8.prefix(count))))
        }
        let reason = String(repeating: "é", count: 65)
        XCTAssertThrowsError(try WireCodec.frame(ConfigAck(configId: 1, epoch: 1, ok: false, reason: reason)))
    }

    func testVisibleRectangle() throws {
        let text = """
        {"configId":7,"epoch":"9007199254740999","codec":"h264","profile":"high","level":52,
         "tier":"","framing":"annexb","codedW":1920,"codedH":1088,"visibleX":0,"visibleY":8,
         "visibleW":1920,"visibleH":1080,"chroma":"4:2:0","bitDepth":8,"primaries":"bt709",
         "transfer":"bt709","matrix":"bt709","range":"limited","maxAU":4194304}
        """
        let config = try WireCodec.decode(VideoConfig.self, from: text)
        XCTAssertEqual(config.visibleH, 1080)
        XCTAssertEqual(config.visibleY, 8)
        for change in [("1088", "1087"), ("1080", "4294967295"), ("4194304", "4194305"),
                       (#""tier":"","#, ""), ("bitDepth", "bitdepth")] {
            let invalid = text.replacingOccurrences(of: change.0, with: change.1)
            XCTAssertThrowsError(try WireCodec.decode(VideoConfig.self, from: invalid))
        }
    }

    func testPresentExtremesAndValidity() throws {
        let record = PresentReceipt(shown: true, active: true, tagged: true, width: 64, height: 64,
                                    seq: .max, captureNs: .min, receivedNs: .max, epoch: .max, configId: .max)
        let wire = try WireCodec.frame(record)
        XCTAssertEqual(wire[4], 33)
        XCTAssertEqual(wire[5...7], Data([0, 0, 0]))
        let body = wire.dropFirst(8)
        let json = try object(body)
        XCTAssertEqual(json.count, 10)
        XCTAssertEqual(json["epoch"] as? String, String(UInt64.max))
        XCTAssertEqual(json["seq"] as? String, String(UInt64.max))
        XCTAssertEqual(json["captureNs"] as? String, String(Int64.min))
        XCTAssertEqual(json["receivedNs"] as? String, String(Int64.max))
        XCTAssertEqual(try WireCodec.decode(PresentReceipt.self, from: body), record)
        let text = String(decoding: body, as: UTF8.self)
        for change in [(String(Int64.min), "-0"), (#""shown":true"#, #""shown":false"#),
                       (#""height":64"#, #""height":0"#), (String(UInt64.max), "0")] {
            let invalid = text.replacingOccurrences(of: change.0, with: change.1)
            XCTAssertThrowsError(try WireCodec.decode(PresentReceipt.self, from: invalid))
        }
        let request = try object(Data(ControllerCommand.submitPresent(record).json().utf8))
        XCTAssertEqual(request["command"] as? String, "submit_present")
        let present = try XCTUnwrap(request["present"] as? [String: Any])
        XCTAssertEqual(present["captureNs"] as? String, String(Int64.min))
    }

    func testBudgetStatusAndRequests() throws {
        let limits = DecodeLimits(verified: true, maxWidth: 1920, maxHeight: 1080, maxFPS: 60,
                                  maxDPB: 8, maxRefs: 6, maxMemoryBytes: 64_000_000)
        let encoded = try WireCodec.encode(limits)
        XCTAssertEqual(try WireCodec.decode(DecodeLimits.self, from: encoded), limits)
        XCTAssertThrowsError(try WireCodec.decode(DecodeBudget.self, from: encoded))
        let request = try object(Data(ControllerCommand.setBudget(limits).json().utf8))
        XCTAssertEqual(request["command"] as? String, "set_budget")
        var budget = try XCTUnwrap(request["budget"] as? [String: Any])
        XCTAssertEqual(budget.removeValue(forKey: "verified") as? Bool, true)
        XCTAssertEqual(budget["max_memory_bytes"] as? Int, 64_000_000)
        let callback = try JSONSerialization.data(withJSONObject: budget)
        XCTAssertEqual(try WireCodec.decode(DecodeBudget.self, from: callback).maxRefs, 6)
        XCTAssertThrowsError(try WireCodec.decode(DecodeLimits.self, from: callback))
        for value in [#""64000000""#, "0", "87414785"] {
            let invalid = String(decoding: callback, as: UTF8.self)
                .replacingOccurrences(of: "64000000", with: value)
            XCTAssertThrowsError(try WireCodec.decode(DecodeBudget.self, from: invalid))
        }
        let text = """
        {"ok":true,"state":"idle","read_only":true,"foreground":true,"profile":"wifi","verified":true}
        """
        let status = try WireCodec.decode(ControllerStatus.self, from: text)
        XCTAssertEqual(status.state, "idle")
        XCTAssertTrue(status.readOnly && status.foreground && status.verified)
        XCTAssertThrowsError(try WireCodec.decode(ControllerStatus.self, from:
            text.replacingOccurrences(of: "read_only", with: "readOnly")))
        XCTAssertEqual(try ControllerCommand.status.json(), #"{"command":"status"}"#)
        XCTAssertEqual(try ControllerCommand.disconnect.json(), #"{"command":"disconnect"}"#)
        XCTAssertThrowsError(try ControllerCommand.setProfile("wifi\n").json())
        XCTAssertThrowsError(try ControllerCommand.connect("").json())
        XCTAssertThrowsError(try ControllerCommand.connect(String(repeating: "a", count: 65_536)).json())
        let profile = try object(Data(ControllerCommand.setProfile("wifi").json().utf8))
        XCTAssertEqual(profile["command"] as? String, "set_profile")
        XCTAssertEqual(profile["profile"] as? String, "wifi")
        let connect = try object(Data(ControllerCommand.connect("paired-host").json().utf8))
        XCTAssertEqual(connect["command"] as? String, "connect")
        XCTAssertEqual(connect["peer"] as? String, "paired-host")
    }

    private func object(_ data: Data) throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    }
}
