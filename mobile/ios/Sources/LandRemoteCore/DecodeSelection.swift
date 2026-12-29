import Foundation

public enum DecodeSelection {
    public static let memoryCeiling: UInt64 = 184_320 * 384 + 3840 * 2160 * 3 / 2 + 4_194_304

    public struct Candidate: Equatable, Sendable {
        public let width, codedHeight, fps: UInt32
        public var visibleHeight: UInt32 { codedHeight == 1088 ? 1080 : codedHeight }
        public let profile: UInt32 = 100
        public let level: UInt32 = 52
    }

    public static func select(ceiling: UInt32, supports: (Candidate) -> Bool) -> DecodeLimits? {
        let sizes: [(UInt32, UInt32)] = [(3840, 2160), (2560, 1600), (2560, 1440), (1920, 1088), (1280, 720)]
        for (width, height) in sizes {
            for fps: UInt32 in [60, 30] where fps <= ceiling {
                let test = Candidate(width: width, codedHeight: height, fps: fps)
                if supports(test) {
                    return DecodeLimits(verified: true, maxWidth: width, maxHeight: test.visibleHeight,
                                        maxFPS: fps, maxProfile: test.profile, maxLevel: test.level,
                                        maxMemoryBytes: memoryCeiling)
                }
            }
        }
        return nil
    }

    /// Never let a negotiated callback expand the attested or Go-approved envelope.
    public static func intersect(_ limits: DecodeLimits, _ budget: DecodeBudget) throws -> DecodeBudget {
        try limits.validate()
        try budget.validate()
        let dpb = min(limits.maxDPB, budget.maxDPB)
        let result = DecodeBudget(maxWidth: min(limits.maxWidth, budget.maxWidth),
                                  maxHeight: min(limits.maxHeight, budget.maxHeight),
                                  maxFPS: min(limits.maxFPS, budget.maxFPS),
                                  maxAU: min(limits.maxAU, budget.maxAU),
                                  maxProfile: min(limits.maxProfile, budget.maxProfile),
                                  maxLevel: min(limits.maxLevel, budget.maxLevel),
                                  maxDPB: dpb, maxRefs: min(dpb, limits.maxRefs, budget.maxRefs),
                                  maxMemoryBytes: min(limits.maxMemoryBytes, budget.maxMemoryBytes))
        guard result.maxProfile == 100, result.maxLevel == 52 else { throw ControllerFailure.unverifiedBudget }
        try result.validate()
        return result
    }
}

extension DecodeBudget {
    /// Same long/short edge exception as internal/media.FitsVideoDimensions.
    public func fitsVideo(width: UInt32, height: UInt32) -> Bool {
        guard min(width, height) > 0, max(width, height) <= 3840, min(width, height) <= 2160 else { return false }
        return (width <= maxWidth && height <= maxHeight) || (maxWidth == 3840 && maxHeight == 2160)
    }

    public func permits(_ b: DecodeBudget) -> Bool {
        b.maxWidth <= maxWidth && b.maxHeight <= maxHeight && b.maxFPS <= maxFPS &&
            b.maxAU <= maxAU && b.maxProfile <= maxProfile && b.maxLevel <= maxLevel &&
            b.maxDPB <= maxDPB && b.maxRefs <= maxRefs && b.maxMemoryBytes <= maxMemoryBytes
    }
}
