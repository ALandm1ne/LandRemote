import XCTest
@testable import LandRemoteCore

final class NetworkSnapshotTests: XCTestCase {
    func testAddressPolicyAndOrdering() {
        let rejected = ["0.0.0.0/0", "127.8.1.2/8", "169.254.9.3/16", "224.0.0.1/8",
                        "239.255.255.255/4", "255.255.255.255/32", "198.18.1.1/15", "198.19.255.2/24",
                        "::/0", "::1/128", "fe80::1/64", "febf::2/64", "ff01::2/128",
                        "::ffff:192.168.1.2/128", "::ffff:c0a8:1/128", "fd00::2%en2/64",
                        "10.1.2.3/33", "fc00::1/129", "fc00:::1/64", "10.0.01.1/24"]
        let local = ["fd00::2/64", "10.0.0.3/24"]
        let result = NetworkSnapshot.normalize(rejected + local + local + ["FD00:0:0:0:0:0:0:2/64"])
        XCTAssertEqual(result, ["10.0.0.3/24", "fd00::2/64"])
        XCTAssertEqual(NetworkSnapshot.normalize(["8.8.8.8/24", "2001:db8::1/64", "172.32.1.1/16"]), [])
        for ip in ["172.16.1.1/16", "172.31.255.1/16", "192.168.2.3/24", "fc00::1/64", "fdff::1/64"] {
            XCTAssertEqual(NetworkSnapshot.normalize([ip]), [ip])
        }
        let many = (1...30).map { "203.0.113.\($0)/24" } + ["fc00::1/64"]
        let limited = NetworkSnapshot.normalize(many)
        XCTAssertEqual(limited.count, 16)
        XCTAssertTrue(limited.contains("fc00::1/64"))
        XCTAssertEqual(NetworkSnapshot.normalize(Array(many.reversed())), limited)
    }

    func testInterfacesAndMasks() {
        for name in ["lo0", "utun1", "tun2", "ppp9", "ipsec8", "pdp_ip0", "", "bad\n"] {
            XCTAssertFalse(NetworkSnapshot.eligible(name, up: true, loopback: false))
        }
        XCTAssertFalse(NetworkSnapshot.eligible("en7", up: false, loopback: false))
        XCTAssertFalse(NetworkSnapshot.eligible("en7", up: true, loopback: true))
        XCTAssertEqual(NetworkSnapshot.prefixLength([255, 255, 248, 0]), 21)
        XCTAssertEqual(NetworkSnapshot.prefixLength(Array(repeating: 255, count: 16)), 128)
        XCTAssertNil(NetworkSnapshot.prefixLength([255, 224, 128, 0]))
        XCTAssertNil(NetworkSnapshot.prefixLength([255, 253, 0, 0]))
    }

    func testVPNWithPhysicalLANAndCellularRevocation() {
        var state = NetworkSnapshot()
        let ips = ["10.194.234.115/16"]
        let wifi = NetworkConfig(generation: 1, interface: "en0", addresses: ips)
        XCTAssertEqual(state.update(interface: "en0", addresses: ips, route: "A", vpnDetected: true),
                       .publish(wifi))
        XCTAssertTrue(state.vpnDetected)
        XCTAssertEqual(state.update(interface: "en0", addresses: ips, route: "A"), .unchanged)
        XCTAssertFalse(state.vpnDetected)
        XCTAssertEqual(state.update(interface: "en0", addresses: ips, route: "A", vpnDetected: true), .unchanged)
        XCTAssertEqual(state.current, wifi)
        XCTAssertEqual(state.update(interface: "en0", addresses: ips, route: "A",
                                    cellular: true, vpnDetected: true), .publish(nil))
        XCTAssertNil(state.current)
        XCTAssertFalse(state.vpnDetected)
        for name in ["utun2", "pdp_ip0", "bridge0", "en", "en0tun", ""] {
            _ = state.update(interface: name, addresses: ips, route: "A", vpnDetected: true)
            XCTAssertNil(state.current)
        }
        _ = state.update(interface: "en0", addresses: ["198.18.0.1/15"], route: "A", vpnDetected: true)
        XCTAssertNil(state.current)
        _ = state.update(interface: "en7", addresses: ips, route: "B", vpnDetected: true)
        XCTAssertEqual(state.current?.generation, 2)
        XCTAssertEqual(state.update(interface: "en7", addresses: [], route: "B", vpnDetected: true), .publish(nil))
    }

    func testLoopbackAndScopedProxyPolicy() {
        func policy(_ settings: [String: Any]) -> NetworkSnapshot.ProxyPolicy {
            NetworkSnapshot.proxyPolicy(settings, on: "en0")
        }
        XCTAssertEqual(policy([:]), .none)
        XCTAssertEqual(policy(["HTTPEnable": 1, "HTTPProxy": "127.0.0.1"]), .local)
        XCTAssertEqual(policy(["SOCKSEnable": 1, "SOCKSProxy": "::1"]), .local)
        XCTAssertEqual(policy(["HTTPSEnable": 1, "HTTPSProxy": "localhost"]), .local)
        let remote: [String: Any] = ["HTTPEnable": 1, "HTTPProxy": "10.0.1.2"]
        XCTAssertEqual(policy(["__SCOPED__": ["utun4": ["HTTPEnable": 0]]]), .none)
        XCTAssertEqual(policy(["__SCOPED__": ["utun4": remote]]), .local)
        XCTAssertEqual(policy(["__SCOPED__": ["utun4": remote, "en0": remote]]), .blocked)
        XCTAssertEqual(policy(["HTTPEnable": 1, "HTTPProxy": "127.0.0.1.example"]), .blocked)
        XCTAssertEqual(policy(["ProxyAutoConfigEnable": 1]), .blocked)
    }

    func testOnlyChangesPublishAndApprovalAfterLossIsNew() {
        var state = NetworkSnapshot()
        let ips = ["192.168.1.2/24", "fd00::99/64"]
        XCTAssertEqual(state.update(interface: "en9", addresses: ips, route: "A"),
                       .publish(NetworkConfig(generation: 1, interface: "en9", addresses: ips)))
        XCTAssertEqual(state.update(interface: "en9", addresses: Array(ips.reversed()), route: "A"), .unchanged)
        _ = state.update(interface: "en9", addresses: ips, route: "B")
        XCTAssertEqual(state.current?.generation, 2)
        _ = state.update(interface: "en7", addresses: ips, route: "B")
        XCTAssertEqual(state.current?.generation, 3)
        XCTAssertEqual(state.update(interface: "en7", addresses: [], route: "B"), .publish(nil))
        XCTAssertEqual(state.update(interface: "en7", addresses: [], route: "B"), .unchanged)
        _ = state.update(interface: "en7", addresses: ips, route: "B")
        XCTAssertEqual(state.current?.generation, 4)
    }
}
