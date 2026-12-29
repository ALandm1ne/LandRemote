import XCTest
@testable import LandRemoteCore

private final class FakeHandle: ControllerPort {
    private let lock = NSLock()
    private var history = [String]()
    var commands: [String] { lock.withLock { history } }
    var closingPolls = 0
    var blockPair = false
    let pairing = DispatchSemaphore(value: 0)
    let cancelled = DispatchSemaphore(value: 0)
    var ready = true
    private var closing = false

    func request(_ requestJSON: String) -> String {
        guard let fields = try? JSONSerialization.jsonObject(with: Data(requestJSON.utf8)) as? [String: Any],
              let command = fields["command"] as? String else { return "" }
        lock.withLock { history.append(fields["network"] is NSNull ? "revoke" : command) }
        switch command {
        case "set_media_prefs":
            return #"{"ok":true,"target_bitrate_mbps":0,"requested_fps_cap":0}"#
        case "set_audio":
            XCTAssertEqual(fields["enabled"] as? Bool, true)
            XCTAssertEqual(fields["muted"] as? Bool, true)
            return #"{"ok":true,"enabled":true,"muted":true}"#
        case "pair":
            pairing.signal()
            if blockPair { _ = cancelled.wait(timeout: .now() + 3) }
            let id = String(repeating: "b", count: 64)
            return #"{"ok":true,"peer_id":"\#(id)","sas":"000001"}"#
        case "status":
            let state = closing ? (closingPolls > 0 ? "closing" : "closed") : (ready ? "idle" : "managing")
            if closing && closingPolls > 0 { closingPolls -= 1 }
            return #"{"ok":true,"state":"\#(state)","read_only":true,"foreground":true,"profile":"","verified":true}"#
        case "set_budget":
            return """
            {"ok":true,"budget":{"max_width":1280,"max_height":720,"max_fps":30,"max_au":4194304,
            "max_profile":100,"max_level":52,"max_dpb":16,"max_refs":16,"max_memory_bytes":87414784}}
            """
        default: return #"{"ok":true}"#
        }
    }

    func setForeground(_ active: Bool) { lock.withLock { history.append(active ? "on" : "off") } }
    func sendViewerFrame(_ frame: Data) { XCTFail("Unexpected submission") }
    func close() {
        closing = true
        lock.withLock { history.append("close") }
        cancelled.signal()
    }
}

final class ControllerLifecycleTests: XCTestCase {
    private let network = NetworkConfig(generation: 1, interface: "en8", addresses: ["10.0.0.4/24"])
    private let pair = ControllerCommand.pair(code: "ABCD-EFGH-JKLM-NPQR", hostHint: "10.0.0.1:8900")

    func testPairAndOfflineManagement() throws {
        let op = ControllerLifecycle(), client = FakeHandle()
        XCTAssertThrowsError(try op.manage(pair, on: client, network: nil))
        _ = try op.manage(pair, on: client, network: network)
        try op.drain(client, native: DispatchGroup())
        XCTAssertEqual(client.commands, ["set_network", "set_profile", "pair", "off", "disconnect", "close", "status"])
        let local = ControllerLifecycle(), other = FakeHandle()
        _ = try local.manage(.confirmPair(String(repeating: "b", count: 64)), on: other, network: nil)
        XCTAssertEqual(other.commands, ["confirm_pair"])
        try local.drain(other, native: DispatchGroup())
    }

    func testViewRetainsBudgetAndWaitsForClosed() throws {
        let op = ControllerLifecycle(), client = FakeHandle()
        let limits = try XCTUnwrap(DecodeSelection.select(ceiling: 60) { _ in true })
        try op.view("peer", on: client, network: network, limits: limits) {
            XCTAssertEqual($0.maxFPS, 30)
            XCTAssertEqual($0.maxWidth, 1280)
        }
        client.closingPolls = 2
        op.fence(revokeNetwork: true)
        try op.drain(client, native: DispatchGroup())
        XCTAssertEqual(client.commands, ["set_network", "on", "set_budget", "set_profile", "status",
                                         "set_media_prefs", "set_audio", "connect",
                                         "revoke", "off", "disconnect", "close", "status", "status", "status"])
        XCTAssertFalse(op.active)
        XCTAssertThrowsError(try op.manage(pair, on: client, network: network))
        XCTAssertEqual(client.commands.last, "status")
    }

    func testControlRequiresExplicitIntentAndRenderCaps() throws {
        let op = ControllerLifecycle(), client = FakeHandle()
        let limits = try XCTUnwrap(DecodeSelection.select(ceiling: 30) { _ in true })
        try op.view("peer", on: client, network: network, limits: limits, mode: .desktop) { _ in }
        XCTAssertEqual(client.commands.suffix(5), ["set_media_prefs", "set_audio", "set_render_caps",
                                                   "set_display_enabled", "connect"])
        XCTAssertFalse(client.commands.contains("set_super_screen"))
        try op.drain(client, native: DispatchGroup())
    }

    func testNotReadyAndRetirementTimeouts() throws {
        let op = ControllerLifecycle(), client = FakeHandle()
        client.ready = false
        let limits = try XCTUnwrap(DecodeSelection.select(ceiling: 30) { _ in true })
        XCTAssertThrowsError(try op.view("peer", on: client, network: network, limits: limits) { _ in }) {
            XCTAssertEqual($0 as? ControllerFailure, .notReady)
        }
        XCTAssertFalse(client.commands.contains("connect"))
        client.closingPolls = 100
        XCTAssertThrowsError(try op.drain(client, native: DispatchGroup(), timeout: 0.05)) {
            XCTAssertEqual($0 as? ControllerFailure, .retirementFailed)
        }
        let gpu = DispatchGroup()
        gpu.enter()
        defer { gpu.leave() }
        XCTAssertThrowsError(try ControllerLifecycle().drain(nil, native: gpu, timeout: 0.01)) {
            XCTAssertEqual($0 as? ControllerFailure, .retirementFailed)
        }
    }

    func testCancellationFencesLatePairResult() throws {
        let op = ControllerLifecycle(), client = FakeHandle()
        let finished = expectation(description: "late pairing result ignored")
        client.blockPair = true
        DispatchQueue.global().async { [pair, network] in
            do {
                _ = try op.manage(pair, on: client, network: network)
                XCTFail("stale pairing result")
            } catch { XCTAssertEqual(error as? ControllerFailure, .closed) }
            finished.fulfill()
        }
        XCTAssertEqual(client.pairing.wait(timeout: .now() + 1), .success)
        op.fence(revokeNetwork: true)
        try op.drain(client, native: DispatchGroup())
        wait(for: [finished], timeout: 1)
        XCTAssertEqual(client.commands.suffix(5), ["revoke", "off", "disconnect", "close", "status"])
    }
}
