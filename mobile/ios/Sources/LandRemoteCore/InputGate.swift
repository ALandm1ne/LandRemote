/// One main-thread gate per authenticated desktop connection. Only Go can
/// acknowledge a challenge against a retained presentation.
public struct InputGate {
    public struct Binding: Equatable {
        public let inputEpoch, sourceRevision, displayRevision: UInt64
        public let visibilityEpoch, windowGeneration, focusGeneration: UInt64

        public init(inputEpoch: UInt64, sourceRevision: UInt64, displayRevision: UInt64,
                    visibilityEpoch: UInt64, windowGeneration: UInt64, focusGeneration: UInt64) {
            self.inputEpoch = inputEpoch
            self.sourceRevision = sourceRevision
            self.displayRevision = displayRevision
            self.visibilityEpoch = visibilityEpoch
            self.windowGeneration = windowGeneration
            self.focusGeneration = focusGeneration
        }

        fileprivate var valid: Bool {
            [inputEpoch, sourceRevision, displayRevision, visibilityEpoch, windowGeneration,
             focusGeneration].allSatisfy { $0 != 0 }
        }
    }

    public struct Challenge {
        public let binding: Binding
        public let requestSeq, minimumSerial, issuedAt: UInt64

        public init(binding: Binding, requestSeq: UInt64, minimumSerial: UInt64, issuedAt: UInt64) {
            self.binding = binding
            self.requestSeq = requestSeq
            self.minimumSerial = minimumSerial
            self.issuedAt = issuedAt
        }
    }

    private var binding: Binding?
    private var epochFloor: UInt64 = 0
    private var generation: FrameTable.Generation?
    private var shown: FrameTable.Token?
    private var presentID: UInt64 = 0
    private var frameSerial: UInt64 = 0
    private var request: UInt64 = 0
    private var lastReplySerial: UInt64 = 0
    private var lastIssue: UInt64?
    private var pending: (id: UInt64, seq: UInt64)?
    private var verifiedAt: UInt64?
    private var paused = false
    private var lastCheck: UInt64 = 0
    private var beganAt: UInt64 = 0
    public private(set) var foreground = false

    public init() {}

    /// Called directly from lifecycle handlers, before scheduling any transport or GPU work.
    public mutating func setForeground(_ value: Bool) {
        if !value { revoke() }
        foreground = value
    }

    public mutating func revoke() {
        binding = nil
        generation = nil
        shown = nil
        presentID = 0
        frameSerial = 0
        request = 0
        lastReplySerial = 0
        lastIssue = nil
        verifiedAt = nil
        pending = nil
        paused = false
    }

    /// Retain the old progress deadline and verified window binding. Only a
    /// newer AU can reopen input, even when the layout returns to its old size.
    public mutating func pause() {
        paused = true
        pending = nil
    }

    /// A new approved View is required even after focus or geometry returns.
    @discardableResult
    public mutating func begin(_ next: Binding, authorized: Bool, now: UInt64) -> Bool {
        revoke()
        guard foreground, authorized, next.valid, next.inputEpoch > epochFloor,
              now >= lastCheck else { return false }
        binding = next
        epochFloor = next.inputEpoch
        lastCheck = now
        beganAt = now
        return true
    }

    /// Accept only a newly consumed token and Go-confirmed presentation identity.
    @discardableResult
    public mutating func observe(_ token: FrameTable.Token, binding current: Binding,
                                 presentID id: UInt64, verifiedSerial serial: UInt64, now: UInt64) -> Bool {
        guard live(now) else { return false }
        guard binding == current else { revoke(); return false }
        if let shown, token.generation.codecGen != generation?.codecGen ||
            token.generation.surfaceGen != generation?.surfaceGen ||
            (token.generation != generation && (!paused || token.generation.renderGen <= shown.generation.renderGen)) ||
            shown.epoch != token.epoch ||
            shown.configId != token.configId {
            revoke()
            return false
        }
        guard token.seq > (shown?.seq ?? 0), token.arrival >= (shown?.arrival ?? beganAt),
              id > presentID, serial > frameSerial, now >= token.arrival,
              now - token.arrival < FrameTable.freshness else { return false }
        paused = false
        shown = token
        generation = token.generation
        presentID = id
        frameSerial = serial
        return true
    }

    /// Reply eligibility only. This does not serialize a proof or authorize a Go command.
    public mutating func answer(_ challenge: Challenge, observedID: UInt64,
                                checkedAt: UInt64, now: UInt64) -> Bool {
        guard fresh(now), let shown, challenge.binding == binding,
              challenge.requestSeq > request, challenge.minimumSerial != 0,
              frameSerial >= challenge.minimumSerial, frameSerial > lastReplySerial,
              challenge.issuedAt >= beganAt, now >= challenge.issuedAt, now - challenge.issuedAt < 100_000_000,
              observedID == presentID, checkedAt >= challenge.issuedAt, checkedAt >= shown.arrival, checkedAt <= now,
              now - checkedAt < 100_000_000 else { return false }
        if let lastIssue, challenge.issuedAt < lastIssue || challenge.issuedAt - lastIssue < 500_000_000 {
            return false
        }
        request = challenge.requestSeq
        lastReplySerial = frameSerial
        lastIssue = challenge.issuedAt
        pending = (observedID, shown.seq)
        return true
    }

    public mutating func verified(challenge: UInt64, present: UInt64, seq: UInt64, now: UInt64) -> Bool {
        guard fresh(now), request == challenge, let pending, pending.id == present, pending.seq == seq,
              let lastIssue, now >= lastIssue, now - lastIssue < 2_000_000_000 else { return false }
        self.pending = nil
        verifiedAt = lastIssue
        return true
    }

    public mutating func allowsInput(at now: UInt64) -> Bool {
        guard fresh(now), let verifiedAt, now >= verifiedAt, now - verifiedAt < 2_000_000_000 else {
            return false
        }
        return request != 0
    }

    private mutating func fresh(_ now: UInt64) -> Bool {
        guard live(now), !paused, let shown else { return false }
        return now - shown.arrival < FrameTable.freshness
    }

    private mutating func live(_ now: UInt64) -> Bool {
        guard foreground, binding != nil else { return false }
        if now < lastCheck || (shown.map { now < $0.arrival || now - $0.arrival >= FrameTable.revocation } ?? false) {
            revoke()
            return false
        }
        lastCheck = now
        return true
    }
}
