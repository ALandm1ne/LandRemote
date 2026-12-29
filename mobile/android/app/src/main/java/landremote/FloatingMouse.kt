package landremote

import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Paint
import android.graphics.RectF
import android.os.SystemClock
import android.view.MotionEvent
import android.view.View
import kotlin.math.abs

/** Shares the secure canvas's MotionEvent stream. A button finger never counts as
 * a desktop contact, irrespective of which thumb touched the screen first. */
internal class FloatingMouse(private val host: View, private val owner: () -> ControlCoordinator?) {
    private val dp = host.resources.displayMetrics.density
    private val paint = Paint(Paint.ANTI_ALIAS_FLAG).apply { textAlign = Paint.Align.CENTER }
    private val left = RectF()
    private val right = RectF()
    private val thumb = RectF()
    private val strip = RectF()
    private var enabled = false
    private var leftHanded = false
    private var captured = -1
    private var button = 0
    private var offset = 0f
    private var lastTick = 0L
    private val tick = object : Runnable {
        override fun run() {
            if (captured < 0 || button != 0) return
            val now = SystemClock.uptimeMillis()
            val elapsed = (now - lastTick).coerceIn(0, 50)
            lastTick = now
            // ±12 notches/second at full throw. The coordinator carries fractional ticks.
            val amount = ((abs(offset) - .08f) / .92f).coerceAtLeast(0f)
            if (amount > 0) owner()?.scroll(0.0, -Math.signum(offset) * amount * elapsed * 1.44)
            host.postOnAnimation(this)
        }
    }

    fun configure(show: Boolean, onLeft: Boolean) {
        if (enabled == show && leftHanded == onLeft) return
        if (captured >= 0) {
            clear()
            owner()?.cancel()
        }
        enabled = show
        leftHanded = onLeft
        host.invalidate()
    }

    fun clear() {
        host.removeCallbacks(tick)
        captured = -1
        button = 0
        offset = 0f
        host.invalidate()
    }

    private fun layout() {
        val w = host.width.toFloat()
        val h = host.height.toFloat()
        val d = minOf(dp, w / 260f, h / 218f)
        left.set(w / 2 - 63 * d, h - 68 * d, w / 2 - 7 * d, h - 12 * d)
        right.set(w / 2 + 7 * d, left.top, w / 2 + 63 * d, left.bottom)
        val x = if (leftHanded) 8 * d else w - 56 * d
        val y = (h - 52 * d) / 2
        strip.set(x, y - 76 * d, x + 48 * d, y + 76 * d)
        val tx = x + (if (leftHanded) 54 else -54) * d
        thumb.set(tx, y - 24 * d, tx + 48 * d, y + 24 * d)
        paint.textSize = 15 * d
    }

    fun draw(canvas: Canvas) {
        if (!enabled || owner()?.ui?.inputReady != true) return
        layout()
        fun pad(rect: RectF, active: Boolean) {
            paint.color = if (active) 0xD23166C7.toInt() else 0x98202C43.toInt()
            val radius = rect.width() / 2
            canvas.drawRoundRect(rect, radius, radius, paint)
            paint.color = Color.WHITE
        }
        fun drawButton(rect: RectF) {
            val primary = rect !== right
            pad(rect, button == if (primary) 1 else 2)
            canvas.drawText(if (primary) "左键" else "右键", rect.centerX(),
                rect.centerY() - (paint.ascent() + paint.descent()) / 2, paint)
        }
        drawButton(left)
        drawButton(right)
        drawButton(thumb)
        pad(strip, captured >= 0 && button == 0)
        val x = strip.centerX()
        canvas.drawText("▲", x, strip.top + strip.height() * .16f, paint)
        canvas.drawText("▼", x, strip.bottom - strip.height() * .09f, paint)
        canvas.drawCircle(x, strip.centerY() + offset * strip.height() * .24f, strip.width() * .19f, paint)
    }

    /** Returns true when the changed pointer belongs to a control. */
    fun route(event: MotionEvent): Boolean {
        if (!enabled) return false
        val i = event.actionIndex
        val id = event.getPointerId(i)
        val owner = owner() ?: return false
        when (event.actionMasked) {
            MotionEvent.ACTION_DOWN, MotionEvent.ACTION_POINTER_DOWN -> {
                if (!owner.ui.inputReady) return false
                layout()
                val x = event.getX(i)
                val y = event.getY(i)
                val target = when {
                    left.contains(x, y) || thumb.contains(x, y) -> 1
                    right.contains(x, y) -> 2
                    strip.contains(x, y) -> 0
                    else -> return false
                }
                if (captured >= 0) {
                    // The remote button ledger has a single holder. Never turn a
                    // simultaneous second button into a desktop contact.
                    clear()
                    owner.cancel()
                    return true
                }
                button = target
                captured = id
                if (button != 0) owner.floatingButton(button, true) else {
                    deflect(y)
                    lastTick = SystemClock.uptimeMillis()
                    host.postOnAnimation(tick)
                }
                host.invalidate()
                return true
            }
            MotionEvent.ACTION_MOVE -> {
                if (captured >= 0 && button == 0) {
                    val index = event.findPointerIndex(captured)
                    if (index >= 0) deflect(event.getY(index))
                }
            }
            MotionEvent.ACTION_UP, MotionEvent.ACTION_POINTER_UP -> if (captured == id) {
                if (button != 0) owner.floatingButton(button, false)
                clear()
                return true
            }
        }
        return false
    }

    fun owns(id: Int) = captured == id

    private fun deflect(y: Float) {
        offset = ((y - strip.centerY()) / (strip.height() * .32f)).coerceIn(-1f, 1f)
        host.invalidate()
    }
}
