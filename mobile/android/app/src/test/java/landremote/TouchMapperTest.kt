package landremote

import landremote.TouchMapper.Action.*
import landremote.TouchMapper.Finger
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

    private val a = Finger(3, 100.0, 100.0)
    private val b = Finger(9, 200.0, 100.0)
    private fun sample(action: TouchMapper.Action, ms: Long, vararg fingers: Finger) =
        pad.onSample(action, view, fingers.toList(), ms)

    @Test fun pointerTapsUseCurrentPositionAndLongPressFiresOnlyOnce() {
        val center = checkNotNull(pad.ensureAnchor(view))
        assertEquals(PixelPoint(250, 250), center)
        assertTrue(sample(DOWN, 10, a).isEmpty())
        assertEquals(center, sample(UP, 90, a).single().point)
        sample(DOWN, 130, a)
        assertEquals(Kind.TAP, sample(UP, 170, a).single().kind)
        sample(DOWN, 800, b)
        assertNull(pad.longPress(1299))
        assertEquals(Kind.RIGHT_CLICK, pad.longPress(1300)?.kind)
        assertNull(pad.longPress(1600))
        assertTrue(sample(UP, 1700, b).isEmpty())
        sample(DOWN, 1800, a)
        assertEquals(Kind.RIGHT_CLICK, sample(UP, 2450, a).single().kind)
    }

    @Test fun doubleTapHoldDragsAndExternalHoldNeverSynthesizesASecondClick() {
        pad.ensureAnchor(view)
        sample(DOWN, 0, a)
        assertEquals(Kind.TAP, sample(UP, 20, a).single().kind)
        sample(DOWN, 100, a)
        assertEquals(Kind.LEFT_DOWN, pad.longPress(600)?.kind)
        val moved = a.copy(x = 140.0)
        assertEquals(Kind.MOVE, sample(MOVE, 630, moved).single().kind)
        assertEquals(Kind.LEFT_UP, sample(UP, 650, moved).single().kind)
        assertFalse(pad.inContact)
        pad.onSample(DOWN, view, listOf(a), 700, held = true)
        assertEquals(Kind.MOVE, sample(MOVE, 720, moved).single().kind)
        assertTrue(sample(UP, 730, moved).isEmpty())
        sample(DOWN, 800, a)
        pad.buttonPressed()
        assertTrue(sample(UP, 870, a).isEmpty())
        sample(DOWN, 900, a)
        pad.buttonPressed()
        assertNull(pad.longPress(1400))
        assertTrue(sample(UP, 1410, a).isEmpty())
    }

    @Test fun directTouchPlacesClicksAndDragsFromThePressedPixel() {
        pad.mode = InputMode.DIRECT
        assertEquals(PixelPoint(100, 100), sample(DOWN, 0, a).single().point)
        val click = sample(UP, 10, a).single()
        assertEquals(Kind.TAP, click.kind)
        assertEquals(PixelPoint(100, 100), click.point)
        sample(DOWN, 100, b)
        val moved = b.copy(x = 280.0, y = 250.0)
        val updates = sample(MOVE, 150, moved)
        assertEquals(listOf(Kind.LEFT_DOWN, Kind.MOVE), updates.map { it.kind })
        assertEquals(PixelPoint(200, 100), updates.first().point)
        assertEquals(PixelPoint(280, 250), updates.last().point)
        assertEquals(Kind.LEFT_UP, sample(UP, 200, moved).single().kind)
        sample(DOWN, 250, b)
        sample(MOVE, 275, moved)
        assertEquals(Kind.CANCEL, sample(CANCEL, 280).single().kind)
        assertFalse(pad.inContact)
        assertNull(pad.anchor)
        assertTrue(sample(UP, 300, moved).isEmpty())
    }

    @Test fun dualAxisScrollLocksOutPinchAndRemainingFingerCannotClick() {
        for (mode in InputMode.entries) {
            pad.mode = mode
            pad.ensureAnchor(view)
            sample(DOWN, 0, a)
            assertTrue(sample(POINTER_DOWN, 5, a, b).isEmpty())
            val movedA = a.copy(x = 114.5, y = 91.0)
            val movedB = b.copy(x = 214.5, y = 91.0)
            val scroll = sample(MOVE, 22, movedB, movedA).single()
            assertEquals(Kind.WHEEL, scroll.kind)
            assertEquals(-43.5, scroll.dx, 0.0)
            assertEquals(-27.0, scroll.dy, 0.0)
            val wide = movedB.copy(x = 280.0)
            assertEquals(Kind.WHEEL, sample(MOVE, 34, movedA, wide).single().kind)
            assertTrue(sample(POINTER_UP, 40, wide, movedA).isEmpty())
            assertTrue(sample(MOVE, 50, movedA).isEmpty())
            assertTrue(sample(UP, 60, movedA).isEmpty())
            assertFalse(pad.pinching)
            assertFalse(pad.inContact)
        }
    }

    @Test fun pinchThenPanStaysLocalAcrossLayoutRevisionsInBothModes() {
        for (mode in InputMode.entries) {
            pad.mode = mode
            pad.ensureAnchor(view)
            sample(DOWN, 0, a)
            sample(POINTER_DOWN, 1, b, a)
            val wideA = a.copy(x = 60.0)
            val wideB = b.copy(x = 260.0)
            val start = sample(MOVE, 15, wideA, wideB).single()
            assertEquals(Kind.PINCH, start.kind)
            assertEquals(TouchMapper.Pinch(2.0, 150.0, 100.0, 160.0, 100.0), start.pinch)
            assertTrue(pad.pinching)
            val zoom = checkNotNull(view.transform(2.0, 150.0, 100.0, 160.0, 100.0, 21uL))
            val pan = listOf(wideB.copy(y = 135.0), wideA.copy(y = 135.0))
            val move = pad.onSample(MOVE, zoom, pan, 30).single()
            assertEquals(TouchMapper.Pinch(1.0, 160.0, 100.0, 160.0, 135.0), move.pinch)
            assertTrue(pad.onSample(POINTER_UP, zoom, pan, 40).isEmpty())
            assertFalse(pad.pinching)
            assertTrue(sample(UP, 45, a).isEmpty())
        }
    }

    @Test fun twoFingerTapDragInterruptionAndInvalidIdsHaveDistinctOutcomes() {
        pad.mode = InputMode.DIRECT
        sample(DOWN, 50, a)
        sample(POINTER_DOWN, 55, b, a)
        assertEquals(Kind.RIGHT_CLICK, sample(POINTER_UP, 130, b, a).single().kind)
        assertTrue(sample(UP, 140, b).isEmpty())
        sample(DOWN, 200, a)
        val moved = a.copy(y = 130.0)
        sample(MOVE, 215, moved)
        assertEquals(Kind.LEFT_UP, sample(POINTER_DOWN, 230, moved, b).single().kind)
        assertTrue(sample(POINTER_UP, 260, moved, b).isEmpty())
        sample(DOWN, 300, a)
        sample(POINTER_DOWN, 315, a, b)
        assertEquals(Kind.CANCEL, sample(MOVE, 330, a, b.copy(id = 77)).single().kind)
        assertNull(pad.anchor)
        assertFalse(pad.inContact)
        sample(DOWN, 400, a)
        assertEquals(Kind.CANCEL, sample(POINTER_DOWN, 420, a, b.copy(x = 500.0)).single().kind)
        assertNull(pad.anchor)
    }
}
