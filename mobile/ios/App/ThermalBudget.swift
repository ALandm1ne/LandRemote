import Foundation

struct ThermalBudget {
    private var stableSince: TimeInterval?

    /// Only promote after a continuous minute in the approved state.
    mutating func ceiling(path: NetworkStatus, requested60: Bool,
                          process: ProcessInfo = .processInfo) -> UInt32 {
        let thermal = process.thermalState
        guard requested60, path.permitsLAN, thermal == .nominal, !process.isLowPowerModeEnabled else {
            stableSince = nil
            return thermal == .critical ? 0 : 30
        }
        let now = process.systemUptime
        if stableSince == nil || now < (stableSince ?? now) { stableSince = now }
        return now - (stableSince ?? now) >= 60 ? 60 : 30
    }
}
