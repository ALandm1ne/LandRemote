package landremote

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class InputGateTest {
    private val binding = InputGate.Binding(1uL, 2uL, 3uL, 4uL, 5uL, 6uL)
    private val verified = InputGate.VerifiedChallenge(binding, 1uL, 9uL, 10uL, 2uL, 7uL, 0, 0)
    private val receipt = PresentReceipt(true, true, true, 10, 10, 7uL, -8, Long.MAX_VALUE, 3uL, 4)

    @Test fun m1ReadOnlyEvenOnTaggedVideo() {
        val gate = InputGate()
        val view = gate.beginView(3uL, 4, binding)
        assertTrue(gate.presented(view, receipt, 0, 1))
        assertFalse(gate.acceptChallenge(view, verified, 1))
        assertFalse(gate.mayAct(view, 7uL, 1))
    }

    @Test fun originalArrivalNeverRenewsOnRedraw() {
        val gate = InputGate(true)
        val view = gate.beginView(3uL, 4, binding)
        assertTrue(gate.presented(view, receipt, 0, 0))
        assertFalse(gate.mayAct(view, 7uL, 0))
        assertTrue(gate.acceptChallenge(view, verified, 1))
        assertFalse(gate.acceptChallenge(view, verified, 2))
        assertFalse(gate.presented(view, receipt, 400_000_000, 400_000_000))
        assertTrue(gate.mayAct(view, 7uL, 499_999_999))
        assertFalse(gate.mayAct(view, 7uL, 500_000_000))
        assertTrue(gate.current(view, 1_499_999_999))
        assertFalse(gate.presented(view, receipt.copy(seq = 8uL), 1_500_000_000, 1_500_000_000))
        assertFalse(gate.current(view, 1_500_000_001))
        val next = gate.beginView(3uL, 4, binding)
        assertFalse(gate.presented(view, receipt, 0, 0))
        assertFalse(gate.presented(next, receipt, 0, 500_000_000))
    }

    @Test fun checksIdentityUiTimeAndForeground() {
        val gate = InputGate(true)
        val view = gate.beginView(3uL, 4, binding)
        assertFalse(gate.presented(view, receipt.copy(configId = 2), 0, 0))
        assertTrue(gate.presented(view, receipt, 0, 0))
        assertFalse(gate.acceptChallenge(view, verified.copy(binding = binding.copy(focusGeneration = 7uL)), 1))
        assertFalse(gate.acceptChallenge(view, verified.copy(minimumSerial = 11uL), 1))
        assertFalse(gate.acceptChallenge(view, verified.copy(auSeq = 8uL), 1))
        assertFalse(gate.acceptChallenge(view, verified, 100_000_000))
        assertTrue(gate.acceptChallenge(view, verified.copy(checkedNs = 1), 100_000_000))
        assertFalse(gate.mayAct(view, 6uL, 100_000_000))
        gate.revoke()
        assertFalse(gate.mayAct(view, 7uL, 100_000_001))
    }

    @Test fun staleChallengeCannotAuthorizeARecentFrame() {
        val gate = InputGate(true)
        val token = gate.beginView(3uL, 4, binding)
        val now = 2_000_000_000L
        assertTrue(gate.presented(token, receipt, now, now))
        assertFalse(gate.acceptChallenge(token, verified.copy(checkedNs = now), now))
        assertFalse(gate.fresh(token, now - 1))
        assertFalse(gate.current(token, now))
    }

    @Test fun losingTagsAfterAGrantRequiresNewBinding() {
        val gate = InputGate(true)
        val token = gate.beginView(3uL, 4, binding)
        assertTrue(gate.presented(token, receipt, 0, 0))
        assertTrue(gate.acceptChallenge(token, verified, 0))
        assertTrue(gate.presented(token, receipt.copy(tagged = false, seq = 8uL), 1, 1))
        assertTrue(gate.presented(token, receipt.copy(seq = 9uL), 2, 2))
        val next = verified.copy(auSeq = 9uL, checkedNs = 2, requestSeq = 2uL, presentId = 3uL, presentedSerial = 11uL)
        assertFalse(gate.acceptChallenge(token, next, 2))
        assertFalse(gate.mayAct(token, 9uL, 2))
    }

    @Test fun goProofIsCorrelatedAndSingleUse() {
        val gate = InputGate(true)
        val token = gate.beginView(3uL, 4, binding.copy(inputEpoch = 3uL))
        val id = PresentationId(2uL, 2uL, 3uL, 3uL, 5uL, 4uL, 6uL, 7uL)
        val event = ForegroundVerifiedEvent(3uL, 1uL, 2uL, 7uL)
        assertTrue(gate.presented(token, receipt, 0, 0))
        assertFalse(gate.verified(token, event.copy(auSeq = 6uL), id, 0, 1, 2))
        assertFalse(gate.verified(token, event, id, 0, 1, 100_000_000))
        assertTrue(gate.verified(token, event, id, 1, 2, 100_000_000))
        assertFalse(gate.verified(token, event, id, 1, 2, 100_000_000))
        assertTrue(gate.mayAct(token, 7uL, 100_000_001))
    }
}
