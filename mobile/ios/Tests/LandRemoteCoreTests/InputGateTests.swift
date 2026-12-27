import XCTest
import LandRemoteCore

final class InputGateTests: XCTestCase {
    let view = InputGate.Binding(inputEpoch: 4, sourceRevision: 2, displayRevision: 1,
                                 visibilityEpoch: 1, windowGeneration: 8, focusGeneration: 1)

    private func frame(_ seq: UInt64 = 1, arrival: UInt64 = 0) throws -> FrameTable.Token {
        let gen = FrameTable.Generation(codecGen: 1, surfaceGen: 1, renderGen: 1)
        var frames = FrameTable()
        frames.begin(epoch: 1, configId: 2, generation: gen)
        let token = try XCTUnwrap(frames.reserve(epoch: 1, configId: 2, seq: seq,
                                                  generation: gen, arrival: arrival))
        XCTAssertTrue(frames.consume(token, presented: true, now: arrival))
        return token
    }

    private func active() throws -> InputGate {
        var gate = InputGate()
        gate.setForeground(true)
        XCTAssertTrue(gate.begin(view, authorized: true, now: 0))
        XCTAssertTrue(gate.observe(try frame(), binding: view, presentID: 1, verifiedSerial: 2, now: 1))
        XCTAssertFalse(gate.allowsInput(at: 2))
        let challenge = InputGate.Challenge(binding: view, requestSeq: 1, minimumSerial: 2, issuedAt: 1)
        XCTAssertFalse(gate.answer(challenge, observedID: 2, checkedAt: 2, now: 2))
        XCTAssertTrue(gate.answer(challenge, observedID: 1, checkedAt: 2, now: 2))
        XCTAssertFalse(gate.answer(challenge, observedID: 1, checkedAt: 2, now: 3))
        return gate
    }

    func testReadOnlyAndSynchronousRevocation() throws {
        var gate = InputGate()
        XCTAssertFalse(gate.begin(view, authorized: true, now: 0))
        gate.setForeground(true)
        XCTAssertFalse(gate.begin(view, authorized: false, now: 0))
        XCTAssertFalse(gate.allowsInput(at: 0))
        gate = try active()
        XCTAssertTrue(gate.allowsInput(at: 3))
        gate.setForeground(false)
        XCTAssertFalse(gate.allowsInput(at: 3))
        gate.setForeground(true)
        XCTAssertFalse(gate.begin(view, authorized: true, now: 3))
        XCTAssertFalse(gate.allowsInput(at: 4))
    }

    func testNoRenewalOnRedrawOrLateArrival() throws {
        var gate = try active()
        XCTAssertTrue(gate.allowsInput(at: 499_999_999))
        XCTAssertFalse(gate.observe(try frame(), binding: view, presentID: 2, verifiedSerial: 3, now: 500_000_000))
        XCTAssertFalse(gate.allowsInput(at: 500_000_000))
        XCTAssertFalse(gate.observe(try frame(2, arrival: 1_500_000_000), binding: view,
                                    presentID: 3, verifiedSerial: 4, now: 1_500_000_000))
    }

    func testChallengeAgeAndSerial() throws {
        var gate = try active()
        XCTAssertTrue(gate.observe(try frame(2, arrival: 500_000_001), binding: view,
                                   presentID: 2, verifiedSerial: 3, now: 500_000_001))
        let early = InputGate.Challenge(binding: view, requestSeq: 2, minimumSerial: 4, issuedAt: 500_000_001)
        XCTAssertFalse(gate.answer(early, observedID: 2, checkedAt: 500_000_001, now: 500_000_001))
        let valid = InputGate.Challenge(binding: view, requestSeq: 2, minimumSerial: 3, issuedAt: 500_000_001)
        XCTAssertFalse(gate.answer(valid, observedID: 2, checkedAt: 500_000_001, now: 600_000_001))
        XCTAssertTrue(gate.answer(valid, observedID: 2, checkedAt: 600_000_001, now: 600_000_002))
        XCTAssertFalse(gate.allowsInput(at: 600_000_001))
        XCTAssertFalse(gate.allowsInput(at: 600_000_003))
    }

    func testFocusChangeAndExpiredChallenge() throws {
        var gate = try active()
        let changed = InputGate.Binding(inputEpoch: 4, sourceRevision: 2, displayRevision: 1,
                                        visibilityEpoch: 1, windowGeneration: 8, focusGeneration: 2)
        XCTAssertFalse(gate.observe(try frame(2, arrival: 4), binding: changed,
                                    presentID: 2, verifiedSerial: 3, now: 4))
        XCTAssertFalse(gate.allowsInput(at: 4))
        var next = InputGate()
        next.setForeground(true)
        XCTAssertTrue(next.begin(view, authorized: true, now: 0))
        let token = try frame(2, arrival: 2_000_000_000)
        XCTAssertTrue(next.observe(token, binding: view, presentID: 1, verifiedSerial: 1, now: token.arrival))
        let expired = InputGate.Challenge(binding: view, requestSeq: 1, minimumSerial: 1, issuedAt: 0)
        XCTAssertFalse(next.answer(expired, observedID: 1, checkedAt: token.arrival, now: token.arrival))
        XCTAssertFalse(next.allowsInput(at: token.arrival))
    }
}
