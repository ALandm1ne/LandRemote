import Network
import Foundation

struct NetworkStatus: Equatable {
    let online, wifi, cellular, wired, expensive, constrained: Bool
    let interfaces: [Int]

    init(_ path: NWPath? = nil) {
        online = path?.status == .satisfied
        wifi = path?.usesInterfaceType(.wifi) == true
        cellular = path?.usesInterfaceType(.cellular) == true
        wired = path?.usesInterfaceType(.wiredEthernet) == true
        expensive = path?.isExpensive ?? true
        constrained = path?.isConstrained ?? true
        interfaces = path?.availableInterfaces.map { $0.index }.sorted() ?? []
    }

    var permitsLAN: Bool {
        online && (wifi || wired) && !cellular && !expensive && !constrained
    }

    var label: String {
        guard online else { return "Offline" }
        var labels = [cellular ? "Cellular" : wifi ? "Wi-Fi" : wired ? "Ethernet" : "Other"]
        if expensive { labels.append("Metered") }
        if constrained { labels.append("Low Data Mode") }
        return labels.joined(separator: " · ")
    }
}

/// A veto on use of a path. Actual socket routing remains a Go port responsibility.
final class NetworkObserver {
    private let monitor = NWPathMonitor()
    init(report: @escaping @MainActor (NetworkStatus) -> Void) {
        monitor.pathUpdateHandler = { path in
            let value = NetworkStatus(path)
            DispatchQueue.main.async { report(value) }
        }
        monitor.start(queue: DispatchQueue(label: "landremote.path"))
    }
    deinit { monitor.cancel() }
}
