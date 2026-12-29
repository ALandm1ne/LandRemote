import Foundation
import XCTest
@testable import LandRemoteCore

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
        let reply = #"{"ok":true,"budget":\#(String(decoding: callback, as: UTF8.self))}"#
        XCTAssertEqual(try ControllerCommand.setBudget(limits).decodeResponse(reply),
                       .budget(try WireCodec.decode(DecodeBudget.self, from: callback)))
        XCTAssertThrowsError(try ControllerCommand.setBudget(limits).decodeResponse(#"{"ok":true}"#))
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
        XCTAssertEqual(try WireCodec.decode(ControllerStatus.self, from:
            text.replacingOccurrences(of: "idle", with: "managing")).state, "managing")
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

    func testNetworkAndSignalCommands() throws {
        let network = NetworkConfig(generation: .max, interface: "en3", addresses: ["10.0.0.2/24"])
        let set = try object(Data(ControllerCommand.setNetwork(network).json().utf8))
        XCTAssertEqual(set["command"] as? String, "set_network")
        let fields = try XCTUnwrap(set["network"] as? [String: Any])
        XCTAssertEqual(fields["generation"] as? UInt64, .max)
        XCTAssertEqual(fields["interface"] as? String, "en3")
        XCTAssertEqual(fields["addresses"] as? [String], network.addresses)
        XCTAssertTrue(try object(Data(ControllerCommand.setNetwork(nil).json().utf8))["network"] is NSNull)
        let get = ControllerCommand.getSignalConfig
        XCTAssertEqual(try get.json(), #"{"command":"get_signal_config"}"#)
        let summary = #"{"ok":true,"signal":{"source":"custom","url":"wss://lan","cert_pin":"","has_token":true}}"#
        XCTAssertEqual(try get.decodeResponse(summary),
                       .signal(SignalSummary(source: "custom", url: "wss://lan", certPin: "", hasToken: true)))
        for bad in [summary.replacingOccurrences(of: "custom", with: "secret"),
                    summary.replacingOccurrences(of: "true}}", with: #"true,"has_token":false}}"#),
                    summary.replacingOccurrences(of: "true}}", with: #"true,"token":"private"}}"#)] {
            XCTAssertThrowsError(try get.decodeResponse(bad))
        }
        for token: String? in [nil, "", "new"] {
            let command = ControllerCommand.importSignalConfig(bundle: "{}", token: token)
            let json = try object(Data(command.json().utf8))
            XCTAssertEqual(json["command"] as? String, "import_signal_config")
            XCTAssertEqual(json["bundle"] as? String, "{}")
            XCTAssertEqual(json.keys.contains("token"), token != nil)
            XCTAssertEqual(json["token"] as? String, token)
        }
        let pin = String(repeating: "a", count: 64)
        for url in ["", "tcp://host.local:8765", "tcp-tls://[fd00::1]:1234"] {
            let command = ControllerCommand.configureSignal(url: url, certPin: "", token: "")
            XCTAssertEqual(try object(Data(command.json().utf8))["url"] as? String, url)
            XCTAssertThrowsError(try ControllerCommand.configureSignal(url: url, certPin: "", token: "x").json())
            if url.hasPrefix("tcp-tls://") {
                XCTAssertNoThrow(try ControllerCommand.configureSignal(url: url, certPin: pin, token: "").json())
            } else {
                XCTAssertThrowsError(try ControllerCommand.configureSignal(url: url, certPin: pin, token: "").json())
            }
        }
        for bad in ["host", "host:0", "host:01", "host:65536", "1.2.3:45", "host:80/", "::1:80",
                    "012.0.0.1:443", "0x1234:80", "bad_host:80", "[fe80::1%en1]:43"] {
            XCTAssertThrowsError(try ControllerCommand.configureSignal(url: "tcp://" + bad, certPin: "", token: "").json())
        }
    }

    func testSignalConfigAndAcknowledgements() throws {
        let url = "wss://signal.example.test/ws"
        let pin = "sha256:" + String(repeating: "d", count: 64)
        let command = ControllerCommand.configureSignal(url: url, certPin: pin, token: "quoted\"example")
        let config = try object(Data(command.json().utf8))
        XCTAssertEqual(config as? [String: String], ["command": "configure_signal", "url": url,
                       "cert_pin": pin, "token": "quoted\"example"])
        XCTAssertEqual(try command.decodeResponse(#"{"ok":true}"#), .success)
        XCTAssertThrowsError(try command.decodeResponse(#"{"ok":true,"peers":[]}"#))
        XCTAssertThrowsError(try command.decodeResponse(#"{"ok":true,"error":"closed"}"#))
        for bad in ["ws://example.test", "wss://example.test?token=example", "wss://user@example.test"] {
            XCTAssertThrowsError(try ControllerCommand.configureSignal(url: bad, certPin: "", token: "").json())
        }
        let clear = ControllerCommand.configureSignal(url: url, certPin: "", token: "")
        XCTAssertEqual(try object(Data(clear.json().utf8))["token"] as? String, "")
    }

    func testPairListUpsertAndRevocation() throws {
        let deviceID = String(repeating: "a", count: 64)
        let host = "4bb06f8e4e3a7715d201d573d0aa423762e55dabd61a2c02278fa56cc6d294e0"
        let pubkey = Data(repeating: 7, count: 32).base64EncodedString()
        let code = "ABCD-EFGH-JKLM-NPQR"
        let pair = ControllerCommand.pair(code: code, hostHint: host)
        XCTAssertEqual(try object(Data(pair.json().utf8)) as? [String: String],
                       ["command": "pair", "code": code, "host_hint": host])
        let reply = #"{"ok":true,"peer_id":"\#(host)","sas":"001234"}"#
        guard case .paired(let result) = try pair.decodeResponse(reply) else { return XCTFail("Missing SAS") }
        XCTAssertEqual(result.peerID, host)
        XCTAssertEqual(result.sas, "001234")
        XCTAssertThrowsError(try pair.decodeResponse(reply.replacingOccurrences(of: "001234", with: "1234")))
        XCTAssertThrowsError(try pair.decodeResponse(#"{"ok":true}"#))

        let list = ControllerCommand.listPeers
        XCTAssertEqual(try list.json(), #"{"command":"list_peers"}"#)
        let response = """
        {"ok":true,"device_id":"\(deviceID)","peers":[{"device_id":"\(host)","pubkey":"\(pubkey)",
        "role":"host","label":"Desk","paired_at":1780000000,"revoked":false,
        "revoked_epoch":9007199254740993,"last_lan_ip":"192.168.1.9"}]}
        """
        guard case .peers(let directory) = try list.decodeResponse(response) else { return XCTFail("Missing peers") }
        XCTAssertEqual(directory.deviceID, deviceID)
        XCTAssertTrue(directory.pendingSAS.isEmpty)
        func pending(_ map: String) -> String {
            String(response.dropLast()) + ",\"pending_sas\":" + map + "}"
        }
        let entry = #""\#(host)":"001234""#
        let saved = pending("{\(entry)}")
        guard case .peers(let recovered) = try list.decodeResponse(saved) else { return XCTFail() }
        XCTAssertEqual(recovered.pendingSAS, [host: "001234"])
        for bad in ["null", "[]", "{\(entry),\(entry)}", "{\"\(host)\":123456}",
                    "{\"\(deviceID)\":\"001234\"}", "{\"\(host.uppercased())\":\"001234\"}",
                    "{\"\(String(repeating: "b", count: 64))\":\"001234\"}"] {
            XCTAssertThrowsError(try list.decodeResponse(pending(bad)))
        }
        for bad in ["12345", "１２３４５６", "0000000", "00123a"] {
            XCTAssertThrowsError(try list.decodeResponse(saved.replacingOccurrences(of: "001234", with: bad)))
        }
        XCTAssertThrowsError(try list.decodeResponse(saved.replacingOccurrences(of: "false", with: "true")))
        let confirm = ControllerCommand.confirmPair(host)
        XCTAssertEqual(try object(Data(confirm.json().utf8)) as? [String: String],
                       ["command": "confirm_pair", "peer_id": host])
        XCTAssertEqual(try confirm.decodeResponse(#"{"ok":true}"#), .success)
        XCTAssertThrowsError(try ControllerCommand.confirmPair(host.uppercased()).json())
        let peer = try XCTUnwrap(directory.peers.first)
        XCTAssertEqual(peer.deviceID, result.peerID)
        XCTAssertFalse(peer.revoked)
        XCTAssertEqual(peer.revokedEpoch, 9_007_199_254_740_993)
        for replacement in ["null", #""false""#] {
            XCTAssertThrowsError(try list.decodeResponse(response.replacingOccurrences(of: "false", with: replacement)))
        }
        XCTAssertThrowsError(try list.decodeResponse(response.replacingOccurrences(of: #""revoked":false,"#, with: "")))
        let upsert = ControllerCommand.upsertPeer(peer.renamed("Office"))
        let request = try object(Data(upsert.json().utf8))
        XCTAssertEqual(request["command"] as? String, "upsert_peer")
        let record = try XCTUnwrap(request["peer"] as? [String: Any])
        XCTAssertEqual(Set(record.keys), ["device_id", "pubkey", "role", "label", "paired_at", "revoked",
                                          "revoked_epoch", "last_lan_ip"])
        XCTAssertEqual(record["device_id"] as? String, host)
        XCTAssertEqual(record["label"] as? String, "Office")
        XCTAssertEqual(record["pubkey"] as? String, pubkey)
        XCTAssertEqual(record["role"] as? String, "host")
        XCTAssertEqual(record["paired_at"] as? Int64, peer.pairedAt)
        XCTAssertEqual(record["last_lan_ip"] as? String, "192.168.1.9")
        XCTAssertEqual(record["revoked"] as? Bool, false)
        XCTAssertEqual(record["revoked_epoch"] as? UInt64, 9_007_199_254_740_993)
        XCTAssertEqual(try upsert.decodeResponse(#"{"ok":true}"#), .success)

        let revoke = ControllerCommand.revokePeer(peer.deviceID)
        XCTAssertEqual(try object(Data(revoke.json().utf8)) as? [String: String],
                       ["command": "revoke_peer", "peer_id": host])
        XCTAssertEqual(try revoke.decodeResponse(#"{"ok":true}"#), .success)
        XCTAssertThrowsError(try ControllerCommand.revokePeer(host.uppercased()).json())
        let revoked = response.replacingOccurrences(of: "false", with: "true")
        guard case .peers(let updated) = try list.decodeResponse(revoked) else { return XCTFail("Missing update") }
        XCTAssertTrue(try XCTUnwrap(updated.peers.first).revoked)
        for command in [upsert, .connect(host)] {
            XCTAssertThrowsError(try command.decodeResponse(#"{"ok":false,"error":"peer_revoked"}"#)) {
                XCTAssertEqual($0 as? ControllerFailure, .peerRevoked)
            }
        }
    }

    func testPairFailureCodes() {
        let pair = ControllerCommand.pair(code: "ABCD-EFGH-JKLM-NPQR", hostHint: "")
        for code in ["pair_auth_failed", "pair_tls_failed", "pair_timeout",
                     "pair_code_invalid", "pair_network_denied", "pair_failed"] {
            let reply = #"{"ok":false,"error":"\#(code)"}"#
            XCTAssertThrowsError(try pair.decodeResponse(reply)) {
                XCTAssertEqual(($0 as? ControllerFailure)?.rawValue, code)
            }
        }
    }

    func testControllerFailuresAndReadOnlyProbes() throws {
        let tap = try object(JSONEncoder().encode(ReadOnlyProbe.touchTap(x: 0.5, y: 0.75)))
        XCTAssertEqual(tap["command"] as? String, "submit_touch_tap")
        XCTAssertEqual(tap["x"] as? Double, 0.5)
        XCTAssertEqual(tap["y"] as? Double, 0.75)
        let commit = try object(JSONEncoder().encode(ReadOnlyProbe.textCommit("hi")))
        XCTAssertEqual(commit as? [String: String], ["command": "submit_text_commit", "text": "hi"])
        for code in ["store_locked", "secret_store_unavailable", "peer_revoked", "peer_unknown",
                     "signal_unavailable", "pair_failed", "busy", "closed", "read_only", "platform_unavailable",
                     "invalid_request", "store_error", "sas_unconfirmed", "unverified_budget", "not_ready",
                     "invalid_present", "session_failed", "network_unavailable", "retirement_failed"] {
            let reply = #"{"ok":false,"error":"\#(code)"}"#
            XCTAssertThrowsError(try ControllerCommand.listPeers.decodeResponse(reply)) {
                XCTAssertEqual(($0 as? ControllerFailure)?.rawValue, code)
            }
        }
        let unknown = #"{"ok":false,"error":"unexpected private diagnostic"}"#
        XCTAssertThrowsError(try ControllerCommand.listPeers.decodeResponse(unknown)) {
            XCTAssertFalse(String(describing: $0).contains("private diagnostic"))
        }
    }

    func testPeerListRejectsAmbiguousTrustData() throws {
        let local = String(repeating: "a", count: 64)
        let host = String(repeating: "b", count: 64)
        let key = Data(repeating: 1, count: 32).base64EncodedString()
        let row = """
        {"device_id":"\(host)","role":"host","pubkey":"\(key)","paired_at":1,"revoked":false}
        """
        func peers(_ rows: String) throws -> [PeerRecord] {
            let raw = #"{"peers":[\#(rows)],"device_id":"\#(local)","ok":true}"#
            guard case .peers(let list) = try ControllerCommand.listPeers.decodeResponse(raw) else {
                throw WireError.invalidRecord
            }
            return list.peers
        }
        XCTAssertTrue(try peers("").isEmpty)
        let minimal = try XCTUnwrap(peers(row).first)
        XCTAssertNil(minimal.label)
        XCTAssertNil(minimal.revokedEpoch)
        XCTAssertNil(minimal.lastLANIP)
        let second = row.replacingOccurrences(of: host, with: String(repeating: "c", count: 64))
        XCTAssertEqual(try peers(row + ", " + second).count, 2)
        for invalid in [row + "," + row, row + ",", "null",
                        row.replacingOccurrences(of: host, with: local),
                        row.replacingOccurrences(of: "false", with: #"false,"rev\u006fked":true"#),
                        row.replacingOccurrences(of: "false", with: #"false,"label":null"#),
                        row.replacingOccurrences(of: "false", with: #"false,"unknown":true"#)] {
            XCTAssertThrowsError(try peers(invalid))
        }
    }

    func testSecretStoreMissingLockedAndRoundTrip() throws {
        final class ProtectedItems: SecretStorage {
            var items: [String: Data] = [:]
            var locked = false
            func read(_ key: String) throws -> Data? {
                if locked { throw ControllerFailure.storeLocked }
                return items[key]
            }
            func write(_ key: String, value: Data) throws {
                if locked { throw ControllerFailure.storeLocked }
                items[key] = value
            }
            func remove(_ key: String) throws {
                if locked { throw ControllerFailure.storeLocked }
                items[key] = nil
            }
        }
        let items = ProtectedItems()
        let store = SecretStoreBridge(items)
        let key = "landremote.controller.ed25519.v1"
        XCTAssertTrue(store.available())
        XCTAssertEqual(try store.get(key), Data())
        XCTAssertTrue(items.items.isEmpty)
        var buffer = [UInt8](repeating: 7, count: 32)
        try buffer.withUnsafeMutableBytes { (bytes: UnsafeMutableRawBufferPointer) in
            let borrowed = Data(bytesNoCopy: try XCTUnwrap(bytes.baseAddress), count: bytes.count, deallocator: .none)
            try store.put(key, value: borrowed)
            bytes[0] = 0
        }
        XCTAssertEqual(try store.get(key), Data(repeating: 7, count: 32))
        try store.put("token", value: Data([1]))
        try store.put("token", value: Data([2]))
        XCTAssertEqual(try store.get("token"), Data([2]))
        items.locked = true
        XCTAssertFalse(store.available())
        XCTAssertThrowsError(try store.get(key))
        XCTAssertThrowsError(try store.get("missing"))
        XCTAssertThrowsError(try store.put(key, value: Data([3])))
        XCTAssertThrowsError(try store.delete(key))
        items.locked = false
        XCTAssertEqual(try SecretStoreBridge(items).get(key), Data(repeating: 7, count: 32))
        try store.delete("token")
        try store.delete("token")
        XCTAssertEqual(try store.get("token"), Data())
        items.items[key] = Data()
        XCTAssertFalse(store.available())
        XCTAssertThrowsError(try store.get(key))
    }

    private func object(_ data: Data) throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    }
}
