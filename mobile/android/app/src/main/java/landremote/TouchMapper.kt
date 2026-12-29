package landremote

import kotlin.math.abs
import kotlin.math.expm1
import kotlin.math.hypot
import kotlin.math.roundToInt

enum class InputMode { POINTER, DIRECT }

/** UI-thread recognizer. Samples use MotionEvent uptime, stable IDs and local pixels. */
class TouchMapper(private val density: Double = 1.0) {
    init {
        require(density.isFinite() && density > 0)
    }

    enum class Action { DOWN, MOVE, UP, POINTER_DOWN, POINTER_UP, CANCEL }
    enum class Kind { ANCHOR, MOVE, TAP, RIGHT_CLICK, LEFT_DOWN, LEFT_UP, WHEEL, PINCH, CANCEL }
    data class Finger(val id: Int, val x: Double, val y: Double) {
        fun distance(other: Finger) = hypot(x - other.x, y - other.y)
    }
    data class Pinch(
        val factor: Double, val fromX: Double, val fromY: Double, val toX: Double, val toY: Double,
    )
    data class Intent(
        val kind: Kind, val point: PixelPoint, val revision: ULong,
        val dx: Double = 0.0, val dy: Double = 0.0, val pinch: Pinch? = null,
    )

    private class Contact(
        val start: Finger, val device: Int, val downMs: Long,
        val doubleTap: Boolean, var held: Boolean,
    ) {
        var previous = start
        var lastMs = downMs
        var velocity = 0.0
        var moving = false
        var dragging = false
        var consumed = false
    }

    private data class Span(val a: Finger, val b: Finger) {
        val x = (a.x + b.x) / 2
        val y = (a.y + b.y) / 2
        val distance = a.distance(b)
    }

    private class Dual(val start: Span, var canTap: Boolean) {
        var previous = start
        var kind: Kind? = null
    }

    private var active: Contact? = null
    private var dual: Dual? = null
    private var tap: Contact? = null
    private var viewport: ViewportGeometry? = null
    private var anchorX = 0.0
    private var anchorY = 0.0
    var mode = InputMode.POINTER
        set(value) {
            if (field != value) cancel()
            field = value
        }
    val inContact get() = active != null
    val pinching get() = dual?.kind == Kind.PINCH
    val anchor: PixelPoint?
        get() = viewport?.let { PixelPoint(anchorX.roundToInt(), anchorY.roundToInt()) }

    /** Prime the trackpad when the first attested frame arrives, before the first tap. */
    fun ensureAnchor(view: ViewportGeometry, previous: PixelPoint? = null): PixelPoint? {
        if (mode != InputMode.POINTER || viewport === view || inContact) return anchor
        cancel()
        if (previous != null && view.overlay(previous) != null) {
            viewport = view
            anchorX = previous.x.toDouble()
            anchorY = previous.y.toDouble()
            return previous
        }
        val d = view.dest
        val x = d.x + (d.width - 1) * 0.5
        val y = d.y + (d.height - 1) * 0.5
        if (view.accepts(x, y, view.revision)) position(view, x, y)
        return anchor
    }

    private fun position(view: ViewportGeometry, x: Double, y: Double) {
        viewport = view
        anchorX = view.sourceX(x)
        anchorY = view.sourceY(y)
    }

    /** Only a fresh DOWN can start a stream after cancellation. */
    fun cancel() {
        active = null
        dual = null
        tap = null
        viewport = null
    }

    /** A thumb press may start and finish without producing a canvas MOVE. */
    fun buttonPressed() {
        active?.held = true
        dual?.canTap = false
        tap = null
    }

    private fun intent(kind: Kind) = Intent(kind, checkNotNull(anchor), checkNotNull(viewport).revision)

    // CANCEL instructs the coordinator to neutralize all holders, including external buttons.
    private fun reject(): List<Intent> {
        val event = Intent(Kind.CANCEL, anchor ?: PixelPoint(0, 0), viewport?.revision ?: 0uL)
        cancel()
        return listOf(event)
    }

    /** Single-point callers cannot describe a multi-touch stream. */
    fun onTouch(
        action: Action, view: ViewportGeometry, x: Double, y: Double, atMs: Long,
        pointerId: Int = 0, deviceId: Int = 0, pointerCount: Int = 1,
        revision: ULong = view.revision,
    ): Intent? {
        if (pointerCount != 1 || revision != view.revision) {
            cancel()
            return null
        }
        // An unprimed single-point caller uses its first contact to place the cursor.
        val locate = action == Action.DOWN && viewport !== view && mode == InputMode.POINTER
        return onSample(action, view, listOf(Finger(pointerId, x, y)), atMs, deviceId, held = locate)
            .lastOrNull()?.takeUnless { it.kind == Kind.CANCEL }
    }

    /** POINTER_UP includes both fingers. The remaining finger cannot become a new tap or drag. */
    fun onSample(
        action: Action, view: ViewportGeometry, fingers: List<Finger>, atMs: Long,
        device: Int = 0, held: Boolean = false,
    ): List<Intent> {
        if (action == Action.CANCEL || atMs < 0 || fingers.size !in 1..2) return reject()
        if (action != Action.DOWN && active == null) return emptyList()
        if (fingers.any { it.id < 0 || !it.x.isFinite() || !it.y.isFinite() ||
                !pinching && !view.accepts(it.x, it.y, view.revision) }) return reject()
        if (action == Action.DOWN) {
            if (active != null || fingers.size != 1) return reject()
            val finger = fingers.single()
            val first = viewport !== view
            val second = !first && !held && mode == InputMode.POINTER && tap?.let {
                device == it.device && atMs - it.lastMs in 0L..300L && finger.distance(it.start) <= 28 * density
            } == true
            tap = null
            active = Contact(finger, device, atMs, second, held)
            if (!first && mode == InputMode.POINTER) return emptyList()
            position(view, finger.x, finger.y)
            return listOf(intent(Kind.ANCHOR))
        }
        val c = checkNotNull(active)
        if (c.device != device || atMs < c.lastMs || !pinching && viewport !== view) return reject()
        val finger = fingers.singleOrNull { it.id == c.start.id } ?: return reject()
        c.held = c.held || held
        if (fingers.size == 2) {
            val other = fingers.first { it.id != finger.id }
            c.lastMs = atMs
            return twoFingers(action, c, Span(finger, other))
        }
        if (dual != null || action != Action.MOVE && action != Action.UP) return reject()
        return single(action, c, view, finger, atMs)
    }

    fun longPress(atMs: Long): Intent? {
        val c = active ?: return null
        if (dual != null || c.held || c.consumed || c.moving || c.dragging ||
            atMs < c.lastMs || atMs - c.downMs < HOLD_MS) return null
        if (c.doubleTap) {
            c.dragging = true
            return intent(Kind.LEFT_DOWN)
        }
        c.consumed = true
        return intent(Kind.RIGHT_CLICK)
    }

    private fun single(
        action: Action, c: Contact, view: ViewportGeometry, finger: Finger, atMs: Long,
    ): List<Intent> {
        val events = mutableListOf<Intent>()
        val dt = atMs - c.lastMs
        val staleMotion = dt > 40 && c.moving && !c.dragging
        val dx = finger.x - c.previous.x
        val dy = finger.y - c.previous.y
        c.lastMs = atMs
        c.previous = finger
        if (finger.distance(c.start) > 7 * density) c.moving = true
        if (!c.consumed) {
            if (c.moving && !c.held && !c.dragging && (mode == InputMode.DIRECT || c.doubleTap)) {
                c.dragging = true
                events.add(intent(Kind.LEFT_DOWN))
            }
            if (mode == InputMode.DIRECT) {
                val point = view.map(finger.x, finger.y, view.revision) ?: return reject()
                val changed = point != anchor
                if (c.dragging || action == Action.UP) position(view, finger.x, finger.y)
                if (changed && c.dragging) events.add(intent(Kind.MOVE))
            } else if (staleMotion) {
                c.velocity = 0.0
            } else if (dt > 0) {
                val speed = hypot(dx, dy) / density * 1000.0 / dt
                if (!speed.isFinite()) return reject()
                c.velocity += (speed - c.velocity) * -expm1(-dt.toDouble() / 18.0)
                if ((c.moving || c.dragging || c.held) && (dx != 0.0 || dy != 0.0)) {
                    val gain = gain(c.velocity)
                    anchorX = view.moveX(anchorX, dx * gain)
                    anchorY = view.moveY(anchorY, dy * gain)
                    if (view.overlay(checkNotNull(anchor)) == null) return reject()
                    events.add(intent(Kind.MOVE))
                }
            }
        }
        if (action == Action.UP) {
            longPress(atMs)?.let { events.add(it) }
            active = null
            if (c.dragging) events.add(intent(Kind.LEFT_UP))
            else if (!c.held && !c.consumed && !c.moving && atMs - c.downMs <= TAP_MS) {
                if (!c.doubleTap) tap = c
                events.add(intent(Kind.TAP))
            }
        }
        return events
    }

    private fun twoFingers(action: Action, c: Contact, span: Span): List<Intent> {
        if (action == Action.POINTER_DOWN) {
            if (dual != null) return reject()
            dual = Dual(span, !c.moving && !c.dragging && !c.consumed && !c.held &&
                span.a.distance(c.start) <= 7 * density)
            if (!c.dragging) return emptyList()
            c.dragging = false
            return listOf(intent(Kind.LEFT_UP))
        }
        val pair = dual ?: return reject()
        if (span.b.id != pair.start.b.id || action != Action.MOVE && action != Action.POINTER_UP) return reject()
        val slop = 7 * density
        if (span.a.distance(pair.start.a) > slop || span.b.distance(pair.start.b) > slop) pair.canTap = false
        if (pair.kind == null) {
            // Choose a winner once. Translating a pinch pans locally, even at the zoom limits.
            val spread = abs(span.distance - pair.start.distance)
            val travel = hypot(span.x - pair.start.x, span.y - pair.start.y)
            pair.kind = when {
                spread > slop && spread >= travel && pair.start.distance > 0 -> Kind.PINCH
                travel > slop -> Kind.WHEEL
                else -> null
            }
        }
        val previous = pair.previous
        if (pair.kind == Kind.WHEEL || pair.kind == Kind.PINCH && span.distance > 0) pair.previous = span
        val dx = span.x - previous.x
        val dy = span.y - previous.y
        val up = action == Action.POINTER_UP
        if (up) {
            active = null
            dual = null
        }
        val event = when (pair.kind) {
            Kind.PINCH -> if (span.distance > 0 && span != previous) intent(Kind.PINCH).copy(
                pinch = Pinch(span.distance / previous.distance, previous.x, previous.y, span.x, span.y),
            ) else null
            Kind.WHEEL -> if (dx != 0.0 || dy != 0.0) intent(Kind.WHEEL).copy(
                dx = -dx * 3 / density, dy = dy * 3 / density,
            ) else null
            else -> if (up && pair.canTap && c.lastMs - c.downMs <= TAP_MS) intent(Kind.RIGHT_CLICK) else null
        }
        return listOfNotNull(event)
    }

    companion object {
        const val HOLD_MS = 500L
        private const val TAP_MS = 220L

        fun gain(speed: Double): Double {
            val t = ((speed - 70.0) / 1030.0).coerceIn(0.0, 1.0)
            return 0.4 + 2.8 * t * t * (3 - 2 * t)
        }
    }
}
