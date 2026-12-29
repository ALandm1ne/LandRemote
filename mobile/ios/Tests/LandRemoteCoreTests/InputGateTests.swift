import XCTest
import LandRemoteCore

final class InputGateTests: XCTestCase {
    let view = InputGate.Binding(inputEpoch: 4, sourceRevision: 2, displayRevision: 1,
                                 visibilityEpoch: 1, windowGeneration: 8, focusGeneration: 1)

    private func frame(_ seq: UInt64 = 1, arrival: UInt64 = 0, render: UInt64 = 1) throws -> FrameTable.Token {
        let gen = FrameTable.Generation(codecGen: 1, surfaceGen: 1, renderGen: render)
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
        XCTAssertFalse(gate.allowsInput(at: 3))
        XCTAssertFalse(gate.verified(challenge: 1, present: 2, seq: 1, now: 3))
        XCTAssertFalse(gate.verified(challenge: 1, present: 1, seq: 2, now: 3))
        XCTAssertTrue(gate.verified(challenge: 1, present: 1, seq: 1, now: 3))
        XCTAssertFalse(gate.verified(challenge: 1, present: 1, seq: 1, now: 3))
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
        let newer = InputGate.Challenge(binding: view, requestSeq: 3, minimumSerial: 3, issuedAt: 600_000_001)
        XCTAssertTrue(gate.answer(newer, observedID: 2, checkedAt: 600_000_001, now: 600_000_002))
        XCTAssertFalse(gate.allowsInput(at: 600_000_001))
        XCTAssertFalse(gate.allowsInput(at: 600_000_003))
    }

    func testResizeRequiresNewRenderWithoutRenewingTheLease() throws {
        var gate = try active()
        gate.pause()
        XCTAssertFalse(gate.allowsInput(at: 4))
        XCTAssertFalse(gate.observe(try frame(), binding: view, presentID: 2, verifiedSerial: 3, now: 5))
        XCTAssertTrue(gate.observe(try frame(2, arrival: 6, render: 2), binding: view,
                                   presentID: 2, verifiedSerial: 3, now: 6))
        XCTAssertTrue(gate.allowsInput(at: 6))
        gate.pause()
        XCTAssertFalse(gate.observe(try frame(3, arrival: 7), binding: view,
                                    presentID: 3, verifiedSerial: 4, now: 7))
        XCTAssertFalse(gate.allowsInput(at: 7))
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

    func testUnconfirmedRenewalAndResizeCannotExtendProof() throws {
        var gate = try active()
        for step in 1...4 {
            let time = UInt64(step) * 450_000_000
            XCTAssertTrue(gate.observe(try frame(UInt64(step + 1), arrival: time), binding: view,
                                       presentID: UInt64(step + 1), verifiedSerial: UInt64(step + 2), now: time))
        }
        let challenge = InputGate.Challenge(binding: view, requestSeq: 2, minimumSerial: 6, issuedAt: 1_800_000_000)
        XCTAssertTrue(gate.answer(challenge, observedID: 5, checkedAt: 1_800_000_001, now: 1_800_000_001))
        gate.pause()
        XCTAssertTrue(gate.observe(try frame(6, arrival: 1_900_000_000, render: 2), binding: view,
                                   presentID: 6, verifiedSerial: 7, now: 1_900_000_000))
        XCTAssertFalse(gate.verified(challenge: 2, present: 5, seq: 5, now: 1_900_000_001))
        XCTAssertTrue(gate.allowsInput(at: 2_000_000_000))
        XCTAssertFalse(gate.allowsInput(at: 2_000_000_001))
    }
}
