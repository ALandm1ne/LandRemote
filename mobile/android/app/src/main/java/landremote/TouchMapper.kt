package landremote

import kotlin.math.expm1
import kotlin.math.hypot
import kotlin.math.roundToInt

/** UI-thread trackpad. Feed MotionEvent history before the current sample, in local px. */
class TouchMapper(private val density: Double = 1.0) {
    init {
        require(density.isFinite() && density > 0)
    }

    enum class Action { DOWN, MOVE, UP, POINTER_DOWN, POINTER_UP, CANCEL }
    enum class Kind { ANCHOR, MOVE, TAP }
    data class Intent(val kind: Kind, val point: PixelPoint, val revision: ULong)

    private class Contact(
        val id: Int, val device: Int, val first: Boolean,
        val x0: Double, val y0: Double, val downMs: Long,
    ) {
        var x = x0
        var y = y0
        var lastMs = downMs
        var velocity = 0.0
        var moving = false
    }

    private var active: Contact? = null
    private var viewport: ViewportGeometry? = null
    private var anchorX = 0.0
    private var anchorY = 0.0
    val inContact get() = active != null
    val anchor: PixelPoint?
        get() = viewport?.let { PixelPoint(anchorX.roundToInt(), anchorY.roundToInt()) }

    /** Drop all eligibility. Only a fresh single-finger ACTION_DOWN starts a new stream. */
    fun cancel() {
        active = null
        viewport = null
    }

    private fun reject(): Intent? {
        cancel()
        return null
    }

    fun onTouch(
        action: Action, view: ViewportGeometry, x: Double, y: Double, atMs: Long,
        pointerId: Int = 0, deviceId: Int = 0, pointerCount: Int = 1,
        revision: ULong = view.revision,
    ): Intent? {
        if (action == Action.CANCEL || action == Action.POINTER_DOWN || action == Action.POINTER_UP ||
            pointerCount != 1 || atMs < 0 || !view.accepts(x, y, revision)
        ) return reject()
        if (action == Action.DOWN) {
            if (active != null) return reject()
            val first = viewport !== view
            active = Contact(pointerId, deviceId, first, x, y, atMs)
            if (!first) return null
            viewport = view
            anchorX = view.source.x + ViewportGeometry.offset(x - view.dest.x, view.dest.width, view.source.width)
            anchorY = view.source.y + ViewportGeometry.offset(y - view.dest.y, view.dest.height, view.source.height)
            return Intent(Kind.ANCHOR, checkNotNull(anchor), revision)
        }
        val contact = active ?: return null
        if (viewport !== view || contact.id != pointerId || contact.device != deviceId ||
            atMs < contact.lastMs
        ) return reject()
        if (hypot(x - contact.x0, y - contact.y0) / density > 7.0) contact.moving = true
        val dt = atMs - contact.lastMs
        var moved = false
        if (dt > 0) {
            val dx = x - contact.x
            val dy = y - contact.y
            contact.x = x
            contact.y = y
            contact.lastMs = atMs
            if (dt > 40) {
                contact.velocity = 0.0
            } else {
                val speed = hypot(dx, dy) / density * 1000.0 / dt
                if (!speed.isFinite()) return reject()
                contact.velocity += (speed - contact.velocity) * -expm1(-dt.toDouble() / 18.0)
                if (contact.moving && (dx != 0.0 || dy != 0.0)) {
                    if (!integrate(view, dx, dy, gain(contact.velocity))) return reject()
                    moved = true
                }
            }
        }
        if (action == Action.UP) {
            active = null
            if (!contact.first && !contact.moving && atMs - contact.downMs <= 220) {
                return Intent(Kind.TAP, checkNotNull(anchor), revision)
            }
        }
        return if (moved) Intent(Kind.MOVE, checkNotNull(anchor), revision) else null
    }

    // Bound only the integrated pointer. The actual finger has already passed the hit test.
    private fun integrate(v: ViewportGeometry, dx: Double, dy: Double, gain: Double): Boolean {
        fun axis(value: Double, delta: Double, start: Int, s: Int, d: Int): Double {
            if (d == 1 || s == 1) return start.toDouble()
            val next = value + delta * gain * (s - 1) / (d - 1)
            return next.coerceIn(start.toDouble(), start.toDouble() + s - 1)
        }
        val s = v.source
        val d = v.dest
        anchorX = axis(anchorX, dx, s.x, s.width, d.width)
        anchorY = axis(anchorY, dy, s.y, s.height, d.height)
        // The user must still be able to see the pointer, even when the finger is elsewhere.
        val px = d.x + ViewportGeometry.offset(anchorX - s.x, s.width, d.width)
        val py = d.y + ViewportGeometry.offset(anchorY - s.y, s.height, d.height)
        return v.accepts(px, py, v.revision)
    }

    companion object {
        fun gain(speed: Double): Double {
            val t = ((speed - 70.0) / 1030.0).coerceIn(0.0, 1.0)
            return 0.4 + 2.8 * t * t * (3 - 2 * t)
        }
    }
}
