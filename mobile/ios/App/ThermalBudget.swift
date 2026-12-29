import Foundation
import LandRemoteCore

struct ThermalBudget {
    private var policy = ThermalPolicy()

    /// Only promote after a continuous minute in the approved state.
    mutating func ceiling(path: NetworkStatus,
                          process: ProcessInfo = .processInfo) -> UInt32 {
        let thermal = process.thermalState
        return policy.ceiling(now: process.systemUptime,
                              stable: path.permitsLAN && thermal == .nominal && !process.isLowPowerModeEnabled,
                              critical: thermal == .critical)
    }
}
