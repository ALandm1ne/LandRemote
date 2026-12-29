/// Times are local monotonic nanoseconds. Media clocks are opaque wire echoes.
public struct FrameTable {
    public static let capacity = 64
    public static let freshness: UInt64 = 500_000_000
    public static let revocation: UInt64 = 1_500_000_000

    public static func fresh(_ arrival: UInt64, at now: UInt64) -> Bool {
        now >= arrival && now - arrival < freshness
    }

    public struct Generation: Equatable, Sendable {
        public let codecGen, surfaceGen, renderGen: UInt64

        public init(codecGen: UInt64, surfaceGen: UInt64, renderGen: UInt64) {
            self.codecGen = codecGen
            self.surfaceGen = surfaceGen
            self.renderGen = renderGen
        }

        var valid: Bool { codecGen != 0 && surfaceGen != 0 && renderGen != 0 }
    }

    public struct Token: Equatable, Sendable {
        public let epoch: UInt64
        public let configId: UInt32
        public let seq: UInt64
        public let generation: Generation
        public let serial: UInt64
        public let arrival: UInt64
    }

    public enum Age: Equatable { case empty, fresh, stale, revoked }

    private var slots = [Token?](repeating: nil, count: capacity)
    private var serial: UInt64 = 0
    private var highestSequence: UInt64 = 0
    private var latestArrival: UInt64?
    private var firstArrival: UInt64?
    private var epoch: UInt64 = 0
    private var configId: UInt32 = 0
    private var generation: Generation?
    public private(set) var shown: Token?
    public private(set) var revoked = false

    public init() {}

    /// The owner serializes all operations, including generation changes.
    public mutating func begin(epoch: UInt64, configId: UInt32, generation: Generation) {
        let previousProgress = shown?.arrival ?? firstArrival
        invalidate()
        guard epoch != 0, configId != 0, generation.valid else { return }
        // A layout change clears eligibility but cannot restart the deadline
        // or turn a replay of the last AU into fresh progress.
        if self.epoch != epoch || self.configId != configId {
            latestArrival = nil
            highestSequence = 0
        } else {
            firstArrival = previousProgress
        }
        self.epoch = epoch
        self.configId = configId
        self.generation = generation
        revoked = false
    }

    public mutating func invalidate() {
        generation = nil
        shown = nil
        firstArrival = nil
        slots = Array(repeating: nil, count: Self.capacity)
        revoked = true
        // The token serial survives even a layout A -> B -> A.
    }

    public mutating func reserve(epoch: UInt64, configId: UInt32, seq: UInt64,
                                 generation: Generation, arrival: UInt64) -> Token? {
        guard self.generation == generation, self.epoch == epoch, self.configId == configId,
              seq > highestSequence, serial < .max, arrival >= (latestArrival ?? 0) else { return nil }
        serial += 1
        highestSequence = seq
        latestArrival = arrival
        if firstArrival == nil { firstArrival = arrival }
        let token = Token(epoch: epoch, configId: configId, seq: seq,
                          generation: generation, serial: serial, arrival: arrival)
        slots[index(token)] = token
        return token
    }

    private func index(_ token: Token) -> Int { Int(token.serial % UInt64(Self.capacity)) }

    public mutating func age(at now: UInt64) -> Age {
        guard !revoked else { return .revoked }
        guard let baseline = shown?.arrival ?? firstArrival else { return .empty }
        guard now >= baseline, now - baseline < Self.revocation else {
            invalidate()
            return .revoked
        }
        guard shown != nil else { return .empty }
        return now - baseline < Self.freshness ? .fresh : .stale
    }

    /// Consume even on a failed render. A second callback can never turn failure into success.
    @discardableResult
    public mutating func consume(_ token: Token, presented: Bool, now: UInt64) -> Bool {
        let slot = index(token)
        guard slots[slot] == token, generation == token.generation else { return false }
        slots[slot] = nil
        guard age(at: now) != .revoked, presented, Self.fresh(token.arrival, at: now),
              token.seq > (shown?.seq ?? 0) else { return false }
        shown = token
        return true
    }
}
