package landremote

import landremote.TouchMapper.Action.*
import landremote.TouchMapper.Kind
import org.junit.Assert.*
import org.junit.Test
import kotlin.math.exp
import kotlin.math.roundToInt

class TouchMapperTest {
    private val rect = PixelRect(0, 0, 500, 500)
    private val view = ViewportGeometry(rect, rect, rect, 20uL)
    private val pad = TouchMapper()

    private fun place() {
        val first = checkNotNull(pad.onTouch(DOWN, view, 100.0, 100.0, 0))
        assertEquals(Kind.ANCHOR, first.kind)
        assertNull(pad.onTouch(UP, view, 100.0, 100.0, 10))
    }

    @Test fun firstGestureOnlyLocatesAndClickUsesAnchor() {
        place()
        assertNull(pad.onTouch(DOWN, view, 200.0, 200.0, 20))
        assertNull(pad.onTouch(MOVE, view, 207.0, 200.0, 30))
        val tap = pad.onTouch(UP, view, 207.0, 200.0, 240)
        assertEquals(TouchMapper.Intent(Kind.TAP, PixelPoint(100, 100), 20uL), tap)
        assertNull(pad.onTouch(UP, view, 207.0, 200.0, 240))
        pad.onTouch(DOWN, view, 200.0, 200.0, 250)
        assertNull(pad.onTouch(UP, view, 200.0, 200.0, 471))
    }

    @Test fun aMoveCannotRevertToATapAndDensityOnlyAffectsGainAndThreshold() {
        val dense = TouchMapper(2.0)
        dense.onTouch(DOWN, view, 10.0, 10.0, 0)
        dense.onTouch(UP, view, 10.0, 10.0, 5)
        dense.onTouch(DOWN, view, 10.0, 10.0, 10)
        assertNull(dense.onTouch(MOVE, view, 24.0, 10.0, 20))
        assertEquals(Kind.MOVE, dense.onTouch(MOVE, view, 24.01, 10.0, 30)?.kind)
        assertEquals(Kind.MOVE, dense.onTouch(UP, view, 10.0, 10.0, 40)?.kind)
    }

    @Test fun exponentialGainAndFractionalAccumulationSurviveSampling() {
        for ((speed, expected) in listOf(
            0.0 to 0.4, 70.0 to 0.4, 327.5 to 0.8375, 585.0 to 1.8, 1100.0 to 3.2, 4000.0 to 3.2,
        )) assertEquals(expected, TouchMapper.gain(speed), 1e-12)
        pad.onTouch(DOWN, view, 100.0, 100.0, 0)
        var x = 100.0
        var y = 100.0
        for (n in 1..2) {
            val sample = pad.onTouch(MOVE, view, 100 + 5.4 * n, 100 - 7.2 * n, 18L * n)
            val gain = TouchMapper.gain(500 * (1 - exp(-n.toDouble())))
            x += 5.4 * gain
            y -= 7.2 * gain
            assertEquals(PixelPoint(x.roundToInt(), y.roundToInt()), sample?.point)
        }
        val before = checkNotNull(pad.onTouch(MOVE, view, 130.0, 100.0, 76)).point
        assertNull(pad.onTouch(MOVE, view, 200.0, 100.0, 117))
        for (n in 1..10) pad.onTouch(MOVE, view, 200.0 + n, 100.0, 117 + 18L * n)
        assertEquals(PixelPoint(before.x + 4, before.y), pad.anchor)
    }

    @Test fun cancellationAndReplacedContactsCannotCommit() {
        for (action in listOf(POINTER_DOWN, POINTER_UP, CANCEL, DOWN)) {
            place()
            pad.onTouch(DOWN, view, 100.0, 100.0, 20)
            assertNull(pad.onTouch(action, view, 100.0, 100.0, 21))
            assertNull(pad.onTouch(UP, view, 100.0, 100.0, 22))
            assertNull(pad.anchor)
        }
        for (fault in 0..5) {
            place()
            pad.onTouch(DOWN, view, 100.0, 100.0, 20)
            val outcome = when (fault) {
                0 -> pad.onTouch(UP, view, 100.0, 100.0, 19)
                1 -> pad.onTouch(UP, view, Double.NaN, 100.0, 21)
                2 -> pad.onTouch(UP, view, 500.0, 100.0, 21)
                3 -> pad.onTouch(UP, view, 100.0, 100.0, 21, pointerId = 2)
                4 -> pad.onTouch(MOVE, view, 100.0, 100.0, 21, pointerCount = 2)
                else -> pad.onTouch(UP, view, 100.0, 100.0, 21, revision = 19uL)
            }
            assertNull(outcome)
            assertNull(pad.anchor)
        }
    }

    @Test fun resizeRequiresNewAnchorAndDropsOldContact() {
        place()
        pad.onTouch(DOWN, view, 20.0, 20.0, 40)
        assertTrue(pad.inContact)
        val resized = checkNotNull(ViewportGeometry.fit(rect, 500, 300, 21uL))
        assertNull(pad.onTouch(UP, resized, 150.0, 30.0, 50))
        assertFalse(pad.inContact)
        assertNull(pad.anchor)
        assertEquals(Kind.ANCHOR, pad.onTouch(DOWN, resized, 150.0, 30.0, 60)?.kind)
    }
}
