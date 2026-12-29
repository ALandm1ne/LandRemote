package landremote

import kotlin.math.roundToInt

data class PixelPoint(val x: Int, val y: Int)

data class PixelRect(val x: Int, val y: Int, val width: Int, val height: Int) {
    val right get() = x.toLong() + width
    val bottom get() = y.toLong() + height
    val valid get() = x >= 0 && y >= 0 && width > 0 && height > 0 &&
        right <= Int.MAX_VALUE + 1L && bottom <= Int.MAX_VALUE + 1L

    fun contains(px: Double, py: Double): Boolean =
        px >= x && py >= y && px - x < width && py - y < height
}

data class SafeInsets(
    val left: Int = 0, val top: Int = 0, val right: Int = 0, val bottom: Int = 0,
) {
    /** System bars, display cutouts, mandatory gestures and the IME may overlap. */
    fun union(other: SafeInsets) = SafeInsets(
        maxOf(left, other.left), maxOf(top, other.top),
        maxOf(right, other.right), maxOf(bottom, other.bottom),
    )
}

/** A committed physical-pixel transform. Allocate a new revision even on layout A → B → A. */
class ViewportGeometry(
    val source: PixelRect,
    val visible: PixelRect,
    val dest: PixelRect,
    val revision: ULong,
    holes: List<PixelRect> = emptyList(),
) {
    private val excluded = holes.toList()
    private val valid = source.valid && visible.valid && dest.valid &&
        source.x >= visible.x && source.y >= visible.y &&
        source.right <= visible.right && source.bottom <= visible.bottom &&
        excluded.all { it.valid }

    internal fun accepts(x: Double, y: Double, revision: ULong): Boolean =
        valid && revision != 0uL && revision == this.revision &&
            dest.contains(x, y) && excluded.none { it.contains(x, y) }

    fun map(x: Double, y: Double, revision: ULong): PixelPoint? {
        if (!accepts(x, y, revision)) return null
        return PixelPoint(
            source.x + offset(x - dest.x, dest.width, source.width).roundToInt(),
            source.y + offset(y - dest.y, dest.height, source.height).roundToInt(),
        )
    }

    fun overlay(point: PixelPoint): PixelPoint? {
        if (!source.contains(point.x.toDouble(), point.y.toDouble())) return null
        val px = dest.x + offset((point.x - source.x).toDouble(), source.width, dest.width).roundToInt()
        val py = dest.y + offset((point.y - source.y).toDouble(), source.height, dest.height).roundToInt()
        return if (accepts(px.toDouble(), py.toDouble(), revision)) PixelPoint(px, py) else null
    }

    /** Crop the encoded canvas to the actual video. Letterbox pixels are never targets. */
    fun video(rect: PixelRect): ViewportGeometry? {
        if (!valid || !rect.valid || rect.right > visible.width || rect.bottom > visible.height) return null
        fun inward(x: Int, pixels: Int, extent: Int) = ((x.toLong() * pixels + extent - 1) / extent).toInt()
        val left = inward(rect.x, dest.width, visible.width)
        val top = inward(rect.y, dest.height, visible.height)
        val width = (rect.right * dest.width / visible.width).toInt() - left
        val height = (rect.bottom * dest.height / visible.height).toInt() - top
        if (width <= 0 || height <= 0) return null
        return ViewportGeometry(rect, PixelRect(0, 0, visible.width, visible.height),
            PixelRect(dest.x + left, dest.y + top, width, height), revision, excluded)
    }

    companion object {
        // Call only after the half-open hit test. The final pixel has a fractional tail.
        internal fun offset(p: Double, d: Int, s: Int): Double =
            if (d == 1 || s == 1) 0.0 else minOf(p, d - 1.0) * (s - 1) / (d - 1)

        /** Fit inward, assigning any odd spare pixel to the right or bottom. */
        fun fit(
            visible: PixelRect, canvasWidth: Int, canvasHeight: Int, revision: ULong,
            insets: SafeInsets = SafeInsets(), holes: List<PixelRect> = emptyList(),
        ): ViewportGeometry? {
            if (!visible.valid || revision == 0uL || holes.any { !it.valid }) return null
            if (minOf(insets.left, insets.top, insets.right, insets.bottom) < 0) return null
            val w = canvasWidth.toLong() - insets.left - insets.right
            val h = canvasHeight.toLong() - insets.top - insets.bottom
            if (w <= 0 || h <= 0) return null
            val width = minOf(w, h * visible.width / visible.height)
            val height = minOf(h, w * visible.height / visible.width)
            if (width == 0L || height == 0L) return null
            val dest = PixelRect(
                insets.left + ((w - width) / 2).toInt(),
                insets.top + ((h - height) / 2).toInt(),
                width.toInt(), height.toInt(),
            )
            return ViewportGeometry(visible, visible, dest, revision, holes)
        }
    }
}
