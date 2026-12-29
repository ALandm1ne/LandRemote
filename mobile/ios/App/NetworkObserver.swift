import Foundation
import Network
import Darwin
import CFNetwork
import LandRemoteCore

struct NetworkStatus: Equatable {
    let snapshot: NetworkConfig?
    let label: String
    var permitsLAN: Bool { snapshot != nil }

    init(snapshot: NetworkConfig? = nil, label: String = "正在检查网络") {
        self.snapshot = snapshot
        self.label = label
    }
}

final class NetworkObserver {
    private let monitor = NWPathMonitor()
    private let queue = DispatchQueue(label: "landremote.path")
    private var snapshots = NetworkSnapshot()
    private var last: NetworkStatus?

    init(report: @escaping @MainActor (NetworkStatus) -> Void) {
        monitor.pathUpdateHandler = { [weak self] path in
            guard let self else { return }
            let value = self.resolve(path)
            guard value != self.last else { return }
            self.last = value
            DispatchQueue.main.async { report(value) }
        }
        monitor.start(queue: queue)
    }

    deinit { monitor.cancel() }

    private func resolve(_ path: NWPath) -> NetworkStatus {
        func denied(_ label: String) -> NetworkStatus {
            _ = snapshots.update(interface: "", addresses: [], route: "")
            return NetworkStatus(label: label)
        }
        guard path.status == .satisfied else { return denied("网络未连接") }
        guard !path.isConstrained, !path.isExpensive, !path.usesInterfaceType(.cellular) else {
            return denied("蜂窝、计费或低数据模式网络不可用")
        }
        // availableInterfaces is ordered by preference and may include idle
        // tunnels. Veto actual other/loopback routes, not their mere presence.
        guard !path.usesInterfaceType(.other), !path.usesInterfaceType(.loopback),
              let nic = path.availableInterfaces.first(where: {
                  ($0.type == .wifi || $0.type == .wiredEthernet) && path.usesInterfaceType($0.type)
              }), !Self.hasProxy(on: nic.name) else { return denied("请关闭代理或 VPN，使用无线或有线局域网") }
        let gateways = path.gateways.map { String(describing: $0) }.sorted().joined(separator: ",")
        let route = "\(nic.index)/\(nic.type)/\(path.supportsIPv4)/\(path.supportsIPv6)/\(gateways)"
        let addresses = Self.addresses(on: nic.name, path: path)
        _ = snapshots.update(interface: nic.name, addresses: addresses, route: route)
        guard let approved = snapshots.current else { return denied("未找到可用的局域网地址") }
        return NetworkStatus(snapshot: approved, label: nic.type == .wifi ? "无线局域网" : "有线局域网")
    }

    private static func hasProxy(on name: String) -> Bool {
        guard let settings = CFNetworkCopySystemProxySettings()?.takeRetainedValue() as? [String: Any] else {
            return true
        }
        let scoped = settings["__SCOPED__"] as? [String: [String: Any]]
        return ["HTTPEnable", "HTTPSEnable", "SOCKSEnable", "ProxyAutoConfigEnable",
                "ProxyAutoDiscoveryEnable"].contains { key in
            (settings[key] as? NSNumber)?.boolValue == true ||
                (scoped?[name]?[key] as? NSNumber)?.boolValue == true
        }
    }

    // BSD can omit trailing zero bytes in a sockaddr netmask. Copy only
    // the advertised bytes into zero-filled storage before reading the mask.
    private static func maskBytes(_ mask: UnsafeMutablePointer<sockaddr>, ipv6: Bool) -> [UInt8]? {
        let offset = ipv6 ? MemoryLayout<sockaddr_in6>.offset(of: \.sin6_addr) :
            MemoryLayout<sockaddr_in>.offset(of: \.sin_addr)
        guard let offset else { return nil }
        let length = Int(mask.pointee.sa_len)
        guard length >= offset else { return nil }
        let width = ipv6 ? 16 : 4
        let count = min(length - offset, width)
        let start = UnsafeRawPointer(mask).advanced(by: offset)
        let raw = UnsafeRawBufferPointer(start: start, count: count)
        return Array(raw) + [UInt8](repeating: 0, count: width - count)
    }

    private static func addresses(on name: String, path: NWPath) -> [String] {
        var head: UnsafeMutablePointer<ifaddrs>?
        guard getifaddrs(&head) == 0, let first = head else { return [] }
        defer { freeifaddrs(first) }
        var results = [String]()
        var cursor = head
        while let node = cursor {
            let entry = node.pointee
            cursor = entry.ifa_next
            guard String(cString: entry.ifa_name) == name,
                  NetworkSnapshot.eligible(name, up: entry.ifa_flags & UInt32(IFF_UP) != 0,
                                           loopback: entry.ifa_flags & UInt32(IFF_LOOPBACK) != 0),
                  let address = entry.ifa_addr, let mask = entry.ifa_netmask else { continue }
            let family = Int32(address.pointee.sa_family)
            let capacity = socklen_t(INET6_ADDRSTRLEN)
            var buffer = [CChar](repeating: 0, count: Int(capacity))
            if family == AF_INET && path.supportsIPv4 {
                guard Int(address.pointee.sa_len) >= MemoryLayout<sockaddr_in>.size else { continue }
                var ip = UnsafeRawPointer(address).load(as: sockaddr_in.self).sin_addr
                guard inet_ntop(family, &ip, &buffer, capacity) != nil else { continue }
            } else if family == AF_INET6 && path.supportsIPv6 {
                guard Int(address.pointee.sa_len) >= MemoryLayout<sockaddr_in6>.size else { continue }
                var ip = UnsafeRawPointer(address).load(as: sockaddr_in6.self)
                guard ip.sin6_scope_id == 0,
                      inet_ntop(family, &ip.sin6_addr, &buffer, capacity) != nil else { continue }
            } else { continue }
            guard let bytes = maskBytes(mask, ipv6: family == AF_INET6),
                  let prefix = NetworkSnapshot.prefixLength(bytes) else { continue }
            results.append("\(String(cString: buffer))/\(prefix)")
        }
        return results
    }
}
