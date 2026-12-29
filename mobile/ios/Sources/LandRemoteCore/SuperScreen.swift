import Foundation

public struct ScreenPixels: Equatable {
    public let width, height: Int
    public let insets: MobileSafeArea

    public init(width: Int, height: Int, insets: MobileSafeArea = MobileSafeArea()) {
        self.width = width
        self.height = height
        self.insets = insets
    }
}

public enum ScreenResolution: String, Codable, CaseIterable {
    case device = "跟随当前显示屏", host = "跟随被控端"
    case hd = "1920×1080", wuxga = "1920×1200", qhd = "2560×1440", uhd = "3840×2160"
}

public struct ScreenChoice: Codable, Equatable {
    public var resolution: ScreenResolution = .device
    public var orientation: DisplayOrientation = .follow
    public var dpi = 0
    public var avoidCutout = false
    public static let scales = [100, 125, 150, 175, 200]

    public init() {}

    public func target(device: ScreenPixels, host: ScreenPixels?) -> ScreenPixels? {
        let base: ScreenPixels
        switch resolution {
        case .device: base = device
        case .host:
            guard let host else { return nil }
            base = host
        case .hd: base = ScreenPixels(width: 1920, height: 1080)
        case .wuxga: base = ScreenPixels(width: 1920, height: 1200)
        case .qhd: base = ScreenPixels(width: 2560, height: 1440)
        case .uhd: base = ScreenPixels(width: 3840, height: 2160)
        }
        let upright = device.height > device.width
        let portrait = orientation == .follow ? upright : orientation == .portrait
        let long = max(base.width, base.height), short = min(base.width, base.height)
        let area = device.insets
        let margins: MobileSafeArea
        if !avoidCutout {
            margins = MobileSafeArea()
        } else if portrait == upright {
            margins = area
        } else if portrait {
            margins = MobileSafeArea(left: area.bottom, top: area.left, right: area.top, bottom: area.right)
        } else {
            margins = MobileSafeArea(left: area.top, top: area.right, right: area.bottom, bottom: area.left)
        }
        // The Go controller performs the only inset subtraction.
        return ScreenPixels(width: portrait ? short : long, height: portrait ? long : short, insets: margins)
    }

    public func command(for pixels: ScreenPixels, remember: Bool?) -> ControllerCommand {
        .setSuperScreen(enabled: true, width: pixels.width, height: pixels.height,
                        dpi: dpi, orientation: orientation, cutoutAvoidance: avoidCutout,
                        mobileSafeArea: avoidCutout ? pixels.insets : nil, remember: remember)
    }

    /// The UI only remembers *how* the size was chosen. The authenticated
    /// controller alone persists permission and decides whether to auto-enter.
    public static func saved(peer: String, defaults: UserDefaults = .standard) -> ScreenChoice? {
        guard let data = defaults.data(forKey: "display.choice." + peer),
              let choice = try? JSONDecoder().decode(Self.self, from: data),
              choice.dpi == 0 || scales.contains(choice.dpi) else { return nil }
        return choice
    }

    public static func save(_ choice: ScreenChoice?, peer: String, defaults: UserDefaults = .standard) {
        let key = "display.choice." + peer
        if let choice, let data = try? JSONEncoder().encode(choice) { defaults.set(data, forKey: key) }
        else { defaults.removeObject(forKey: key) }
    }
}

/// Keep the physical desktop dimensions while a virtual display is active.
/// In particular, never feed the already-inset host result back into Go.
public struct SuperScreenSession {
    public private(set) var snapshot: DisplayStateSnapshot?
    public private(set) var host: ScreenPixels?
    public private(set) var choice = ScreenChoice()
    public private(set) var pending = false
    private var applied: ScreenChoice?
    private var lastTarget: ScreenPixels?
    private var restoring = false
    public var busy: Bool { pending || snapshot?.switching == true }
    public var enabled: Bool { snapshot?.superScreenActive == true }
    public var available: Bool { snapshot?.available == true && snapshot?.sudoVDAInstalled == true }

    public init() {}

    public mutating func receive(_ next: DisplayStateSnapshot, saved: ScreenChoice?) {
        let wasActive = enabled
        snapshot = next
        if !enabled && next.currentWidth > 0 && next.currentHeight > 0 {
            host = ScreenPixels(width: next.currentWidth, height: next.currentHeight)
        }
        guard !next.switching else { return }
        defer { pending = false; restoring = false }
        if !enabled {
            if wasActive || restoring { choice = ScreenChoice() }
            applied = nil
            lastTarget = nil
            return
        }
        if next.lastError != nil && next.lastError != "store_error" {
            if let applied { choice = applied }
            return
        }
        if applied == nil && !pending && next.remembered, let saved { choice = saved }
        choice.dpi = next.userPinnedDPI
        choice.avoidCutout = next.cutoutAvoidance
        if pending || (next.remembered && saved != nil) { applied = choice }
    }

    public mutating func reject() {
        pending = false
        restoring = false
        if let applied { choice = applied }
    }

    public mutating func restore() -> ControllerCommand? {
        guard enabled, !busy else { return nil }
        pending = true
        restoring = true
        return .restoreDisplay
    }

    /// nil confirmation edits the draft until a user explicitly opts in.
    public mutating func select(_ next: ScreenChoice, device: ScreenPixels,
                                confirmation: Bool? = nil) -> ControllerCommand? {
        guard available, !busy, let pixels = next.target(device: device, host: host) else { return nil }
        choice = next
        guard enabled || confirmation != nil else { return nil }
        lastTarget = pixels
        pending = true
        return next.command(for: pixels, remember: confirmation ?? snapshot?.remembered)
    }

    public mutating func layout(_ device: ScreenPixels) -> ControllerCommand? {
        guard enabled, available, !busy, applied != nil, snapshot?.lastError == nil,
              let pixels = choice.target(device: device, host: host), lastTarget != pixels else { return nil }
        if let snapshot, snapshot.currentWidth == pixels.width - pixels.insets.left - pixels.insets.right,
           snapshot.currentHeight == pixels.height - pixels.insets.top - pixels.insets.bottom,
           snapshot.mobileSafeArea == pixels.insets {
            lastTarget = pixels
            return nil
        }
        return select(choice, device: device)
    }
}

/// A display result and a control phase travel on different channels. A successful
/// result never restores authority. Config may arrive before the queued phase.
public struct DisplayTransition {
    public private(set) var config: UInt32 = 0
    private var requestedAt: UInt32?
    private var pending = false
    private var awaitingPhase = false
    public private(set) var awaitingConfig = false
    private var switchedBootstrap = false
    private var presented = false
    private var active = false

    public init() {}

    public var permitsInput: Bool {
        !pending && !awaitingPhase && !awaitingConfig && presented && active
    }

    public mutating func request() {
        if !pending && !awaitingConfig && requestedAt == nil {
            requestedAt = config
            awaitingPhase = true
        }
        pending = true
    }

    public mutating func result(rejected: Bool) {
        pending = false
        if rejected && (requestedAt == config || requestedAt == 0) {
            if requestedAt == 0 { switchedBootstrap = false }
            requestedAt = nil
            awaitingPhase = false
        }
    }

    /// Returns true when the old input binding and source must be discarded.
    @discardableResult
    public mutating func phase(_ phase: String) -> Bool {
        active = phase == "active" && presented && !awaitingConfig
        // Control phases are ordered, even when decoder callbacks race them.
        // A grant preceding the first switch belongs to the original desktop.
        if active {
            if awaitingPhase && requestedAt == 0 && config == 1 { requestedAt = config }
            switchedBootstrap = false
        }
        guard phase == "display_switching" else { return false }
        let alreadyConfigured = requestedAt.map { $0 < config } ?? false
        requestedAt = nil
        awaitingPhase = false
        awaitingConfig = !alreadyConfigured
        if awaitingConfig { presented = false }
        return awaitingConfig
    }

    public mutating func configure(_ id: UInt32, bootstrapped: Bool) -> Bool {
        guard id > config, config == 0 || awaitingConfig || requestedAt == config || switchedBootstrap
        else { return false }
        switchedBootstrap = !bootstrapped && (awaitingConfig || requestedAt != nil || switchedBootstrap)
        config = id
        awaitingConfig = false
        presented = false
        active = false
        return true
    }

    public mutating func taggedPresentation(config id: UInt32) {
        guard id == config, id != 0, !awaitingConfig else { return }
        // An outgoing frame may finish rendering after the switching phase.
        // Only the ordered grant can settle an ambiguous bootstrap.
        presented = true
    }
}
