import Foundation
import XCTest
@testable import LandRemoteCore

final class PeerStatusTests: XCTestCase {
    private let probe = ControllerCommand.probePeerStatuses
    private let host = String(repeating: "b", count: 64)

    private var ready: String {
        """
        {"peer_id":"\(host)","state":"ready","desktop_state":"ordinary-desktop",
         "control_mode":"desktop","app_version":"v0.3.6-beta.1+ios","updated_at":1798570000}
        """
    }

    private func statuses(_ rows: String) throws -> [PeerStatusSnapshot] {
        let response = #"{"ok":true,"statuses":[\#(rows)],"retryable":false}"#
        guard case .statuses(let snapshots, false) = try probe.decodeResponse(response) else {
            throw WireError.invalidRecord
        }
        return snapshots
    }

    func testStatusRequestAndProjection() throws {
        XCTAssertEqual(try probe.json(), #"{"command":"probe_peer_statuses"}"#)
        XCTAssertEqual(try statuses(""), [])
        let row = try XCTUnwrap(statuses(ready).first)
        XCTAssertEqual(try probe.decodeResponse(#"{"ok":true,"statuses":[\#(ready)],"retryable":true}"#),
                       .statuses([row], retryable: true))
        XCTAssertEqual(row.peerID, host)
        XCTAssertEqual(row.state, .ready)
        XCTAssertEqual(row.desktopState, "ordinary-desktop")
        XCTAssertEqual(row.controlMode, "desktop")
        XCTAssertEqual(row.appVersion, "v0.3.6-beta.1+ios")
        XCTAssertEqual(row.updatedAt, 1_798_570_000)
        XCTAssertEqual(try WireCodec.decode(PeerStatusSnapshot.self, from: ready), row)
        XCTAssertThrowsError(try probe.decodeResponse(#"{"ok":false,"error":"store_locked"}"#)) {
            XCTAssertEqual($0 as? ControllerFailure, .storeLocked)
        }
    }

    func testObservationLifetimeIsBoundedEvenWithClockSkewOrNoSignedTimestamp() throws {
        let row = try XCTUnwrap(statuses(ready).first)
        XCTAssertEqual(row.remainingLifetime(at: 1_798_569_990), 30)
        XCTAssertEqual(row.remainingLifetime(at: 1_798_570_015.5), 14.5)
        XCTAssertEqual(row.remainingLifetime(at: 1_798_570_030), 0)
        XCTAssertEqual(row.remainingLifetime(at: 1_798_570_060), 0)
        let presence = ready.replacingOccurrences(of: "1798570000", with: "0")
            .replacingOccurrences(of: "ready", with: "online")
        let unsigned = try XCTUnwrap(statuses(presence).first)
        XCTAssertEqual(unsigned.remainingLifetime(at: 1_798_570_060), 30)
    }

    func testClosedSchemaAndUnambiguousHostIDs() {
        for envelope in [#"{"ok":true}"#, #"{"ok":true,"statuses":[]}"#,
                         #"{"ok":true,"retryable":false}"#,
                         #"{"ok":true,"statuses":{},"retryable":false}"#,
                         #"{"ok":true,"statuses":[],"retryable":false,"other":false}"#,
                         #"{"ok":true,"statuses":[],"statuses":[],"retryable":false}"#,
                         #"{"ok":true,"statuses":[],"retryable":true,"retryable":false}"#,
                         #"{"ok":true,"statuses":[],"retryable":"false"}"#,
                         #"{"ok":true,"statuses":[],"retryable":1}"#,
                         #"{"ok":true,"statuses":[],"retryable":null}"#] {
            XCTAssertThrowsError(try probe.decodeResponse(envelope))
        }
        XCTAssertThrowsError(try ControllerCommand.listPeers.decodeResponse(#"{"ok":true,"statuses":[],"retryable":false}"#))
        XCTAssertThrowsError(try statuses(ready + "," + ready))
        let changes = [
            (host, host.uppercased()), ("ready", "disabled"), ("ordinary-desktop", "other"),
            (#""desktop""#, #""sim""#), ("v0.3.6-beta.1+ios", "192.168.1.1"),
            ("v0.3.6-beta.1+ios", "1.2.3-" + String(repeating: "a", count: 121)),
            ("1798570000", "-1"), ("1798570000", "1.5"), ("1798570000", "1e3"),
            ("1798570000", #""1798570000""#), ("1798570000", "9223372036854775808"),
            ("updated_at", "updatedAt"), (#""control_mode":"desktop","#, ""),
            ("}", #","lan_ip":"10.0.0.1"}"#), ("}", #","st\u0061te":"online"}"#)
        ]
        for (value, replacement) in changes {
            XCTAssertThrowsError(try statuses(ready.replacingOccurrences(of: value, with: replacement)), replacement)
        }
    }

    func testDirectorySizeBudgetForManyHosts() throws {
        let rows = (1...400).map { index -> String in
            let hex = String(index, radix: 16)
            let id = String(repeating: "0", count: 64 - hex.count) + hex
            return ready.replacingOccurrences(of: host, with: id)
        }.joined(separator: ",")
        XCTAssertGreaterThan(rows.utf8.count, WireCodec.maxJSON)
        XCTAssertEqual(try statuses(rows).count, 400)
        XCTAssertThrowsError(try statuses(String(repeating: " ", count: 2 << 20)))
    }

    func testAvailabilityAndConnectionChoices() throws {
        let cases: [(String, PeerAvailabilityState, Bool, Bool, Bool)] = [
            ("ready", .ready, true, true, true),
            ("busy", .busy, true, false, false),
            ("restricted", .restricted, true, false, true),
            ("online", .online, true, true, true),
            ("offline", .offline, false, true, true),
            ("unknown", .unknown, false, true, true)
        ]
        XCTAssertEqual(cases.count, PeerAvailabilityState.allCases.count)
        for (value, state, online, control, watch) in cases {
            let desktop = state == .restricted ? "login-screen" : ""
            let raw = """
            {"peer_id":"\(host)","state":"\(value)","desktop_state":"\(desktop)",
             "control_mode":"","app_version":"","updated_at":0}
            """
            let row = try XCTUnwrap(statuses(raw).first)
            XCTAssertEqual(row.state, state)
            XCTAssertEqual(row.state.isOnline, online)
            XCTAssertEqual(row.allows(.desktop), control)
            XCTAssertEqual(row.allows(.readOnly), watch)
        }
        let readOnly = ready.replacingOccurrences(of: #""desktop""#, with: #""read-only""#)
        let row = try XCTUnwrap(statuses(readOnly).first)
        XCTAssertFalse(row.allows(.desktop))
        XCTAssertTrue(row.allows(.readOnly))
    }

    func testGroupingPreservesDirectoryOrderAndPairingBoundaries() throws {
        let local = String(repeating: "0", count: 64)
        let key = Data(repeating: 7, count: 32).base64EncodedString()
        let ids = (1...9).map { String(repeating: String($0), count: 64) }
        func directory(_ hosts: [String]) throws -> PeerList {
            let peers = hosts.map { id in
                """
                {"device_id":"\(id)","role":"host","pubkey":"\(key)","paired_at":1,"revoked":\(id == ids[8])}
                """
            }.joined(separator: ",")
            let response = """
            {"ok":true,"device_id":"\(local)","peers":[\(peers)],"pending_sas":{"\(ids[7])":"123456"}}
            """
            guard case .peers(let list) = try ControllerCommand.listPeers.decodeResponse(response) else {
                throw WireError.invalidRecord
            }
            return list
        }
        let list = try directory(ids)
        let states = ["offline", "busy", "restricted", "ready", "online", "unknown"]
        var byID = [String: PeerStatusSnapshot]()
        // Include unrelated, pending and revoked hosts and omit one confirmed host.
        for (index, id) in (ids + [host]).enumerated().reversed() where index != 6 {
            let state = index < states.count ? states[index] : "ready"
            let raw = ready.replacingOccurrences(of: host, with: id)
                .replacingOccurrences(of: "ready", with: state)
            byID[id] = try XCTUnwrap(statuses(raw).first)
        }
        XCTAssertEqual(list.confirmedHosts.map(\.deviceID), Array(ids.prefix(7)))
        let groups = list.deviceGroups(statuses: byID)
        XCTAssertEqual(groups.map(\.isOnline), [true, false])
        XCTAssertEqual(groups.map { $0.peers.map(\.deviceID) }, [Array(ids[1...4]), [ids[0], ids[5], ids[6]]])
        XCTAssertEqual(list.deviceGroups(statuses: [:]).map(\.peers), [[], list.confirmedHosts])
        XCTAssertTrue(try directory(Array(ids.suffix(2))).deviceGroups(statuses: byID).isEmpty)
    }
}
