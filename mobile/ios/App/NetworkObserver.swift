import Foundation
import Network
import Darwin
import CFNetwork
import LandRemoteCore

struct NetworkStatus: Equatable {
    let snapshot: NetworkConfig?
    let label: String
    let vpnDetected: Bool
    var permitsLAN: Bool { snapshot != nil }

    init(snapshot: NetworkConfig? = nil, label: String = "正在检查网络", vpnDetected: Bool = false) {
        self.snapshot = snapshot
        self.label = label
        self.vpnDetected = vpnDetected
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
        let cellular = path.usesInterfaceType(.cellular)
        guard !path.isConstrained, !path.isExpensive, !cellular else {
            return denied("蜂窝、计费或低数据模式网络不可用")
        }
        guard !path.usesInterfaceType(.loopback),
              let settings = CFNetworkCopySystemProxySettings()?.takeRetainedValue() as? [String: Any] else {
            return denied("无法验证局域网路径")
        }
        let tunnel = path.usesInterfaceType(.other)
        let gateways = path.gateways.map { String(describing: $0) }.sorted().joined(separator: ",")
        for nic in path.availableInterfaces {
            guard nic.type == .wifi || nic.type == .wiredEthernet,
                  path.usesInterfaceType(nic.type) || tunnel,
                  NetworkSnapshot.eligible(nic.name, up: true, loopback: false) else { continue }
            let addresses = Self.addresses(on: nic.name, path: path)
            guard !NetworkSnapshot.normalize(addresses).isEmpty else { continue }
            let proxy = NetworkSnapshot.proxyPolicy(settings, on: nic.name)
            guard proxy != .blocked else { return denied("请检查局域网代理设置") }
            let route = "\(nic.index)/\(nic.type)/\(path.supportsIPv4)/\(path.supportsIPv6)/\(gateways)"
            _ = snapshots.update(interface: nic.name, addresses: addresses, route: route,
                                 cellular: cellular, vpnDetected: tunnel || proxy == .local)
            guard let approved = snapshots.current else { break }
            return NetworkStatus(snapshot: approved, label: nic.type == .wifi ? "无线局域网" : "有线局域网",
                                 vpnDetected: snapshots.vpnDetected)
        }
        return denied("未找到可用的无线或有线局域网地址")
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
                  entry.ifa_flags & UInt32(IFF_RUNNING) != 0,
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
