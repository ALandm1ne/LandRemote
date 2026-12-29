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
class ViewportGeometry private constructor(
    val source: PixelRect,
    val visible: PixelRect,
    val dest: PixelRect,
    val revision: ULong,
    holes: List<PixelRect>,
    private val layout: Layout,
    private val raster: PixelRect,
) {
    // Signed origins are only permitted on the full surface and its video raster.
    // The destination used for hit testing is always clipped to the safe canvas.
    private data class Layout(
        val fit: PixelRect, val canvas: PixelRect, val surface: PixelRect, val zoom: Float,
        val originX: Double = surface.x.toDouble(), val originY: Double = surface.y.toDouble(),
    )

    constructor(
        source: PixelRect, visible: PixelRect, dest: PixelRect, revision: ULong,
        holes: List<PixelRect> = emptyList(),
    ) : this(source, visible, dest, revision, holes, Layout(dest, dest, dest, 1f), dest)

    val zoom get() = layout.zoom
    val surfaceRect get() = layout.surface
    /** Expected SurfaceView.getLocalVisibleRect(), in that view's own pixels. */
    val localClip: PixelRect
        get() {
            val clip = checkNotNull(intersect(layout.surface, layout.canvas))
            return clip.copy(x = clip.x - surfaceRect.x, y = clip.y - surfaceRect.y)
        }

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
            sourceX(x).roundToInt(), sourceY(y).roundToInt(),
        )
    }

    internal fun sourceX(x: Double) =
        source.x + offset(minOf(x, dest.right - 1.0) - raster.x, raster.width, source.width)
    internal fun sourceY(y: Double) =
        source.y + offset(minOf(y, dest.bottom - 1.0) - raster.y, raster.height, source.height)

    // Keep subpixel trackpad movement inside the visible part of a zoomed desktop.
    internal fun moveX(x: Double, dx: Double) = move(x, dx, source.width, raster.width,
        sourceX(dest.x.toDouble()), sourceX(dest.right - 1.0))
    internal fun moveY(y: Double, dy: Double) = move(y, dy, source.height, raster.height,
        sourceY(dest.y.toDouble()), sourceY(dest.bottom - 1.0))

    private fun move(value: Double, delta: Double, extent: Int, pixels: Int, min: Double, max: Double) =
        if (pixels == 1 || extent == 1) min
        else (value + delta * (extent - 1) / (pixels - 1)).coerceIn(min, max)

    fun overlay(point: PixelPoint): PixelPoint? {
        if (!source.contains(point.x.toDouble(), point.y.toDouble())) return null
        // A pixel sampled on the edge may have its center just outside the clipped view.
        val lastX = (dest.right - 1).toInt()
        val lastY = (dest.bottom - 1).toInt()
        if (point.x !in sourceX(dest.x.toDouble()).roundToInt()..sourceX(lastX.toDouble()).roundToInt() ||
            point.y !in sourceY(dest.y.toDouble()).roundToInt()..sourceY(lastY.toDouble()).roundToInt()) return null
        val px = (raster.x + offset((point.x - source.x).toDouble(), source.width, raster.width).roundToInt())
            .coerceIn(dest.x, lastX)
        val py = (raster.y + offset((point.y - source.y).toDouble(), source.height, raster.height).roundToInt())
            .coerceIn(dest.y, lastY)
        return if (accepts(px.toDouble(), py.toDouble(), revision)) PixelPoint(px, py) else null
    }

    /** Crop the encoded canvas to the actual video. Letterbox pixels are never targets. */
    fun video(rect: PixelRect): ViewportGeometry? {
        if (!valid) return null
        val raster = project(rect, surfaceRect) ?: return null
        val dest = intersect(raster, layout.canvas) ?: return null
        return ViewportGeometry(rect, PixelRect(0, 0, visible.width, visible.height),
            dest, revision, excluded, layout, raster)
    }

    private fun project(rect: PixelRect, surface: PixelRect): PixelRect? {
        if (!rect.valid || rect.right > visible.width || rect.bottom > visible.height) return null
        fun inward(x: Int, pixels: Int, extent: Int) = ((x.toLong() * pixels + extent - 1) / extent).toInt()
        val left = inward(rect.x, surface.width, visible.width)
        val top = inward(rect.y, surface.height, visible.height)
        val width = (rect.right * surface.width / visible.width).toInt() - left
        val height = (rect.bottom * surface.height / visible.height).toInt() - top
        if (width <= 0 || height <= 0) return null
        return PixelRect(surface.x + left, surface.y + top, width, height)
    }

    private fun placed(next: Layout, revision: ULong): ViewportGeometry? {
        if (!valid || revision == 0uL || revision == this.revision) return null
        val raster = if (source == visible) next.surface else project(source, next.surface) ?: return null
        val dest = intersect(raster, next.canvas) ?: return null
        return ViewportGeometry(source, visible, dest, revision, excluded, next, raster)
    }

    fun reset(revision: ULong) = placed(Layout(layout.fit, layout.canvas, layout.fit, 1f), revision)

    /** Scale around the previous finger center, then translate to the new center.
     * Only the final placement is quantized. The same integer edges drive layout and input.
     */
    fun transform(
        factor: Double, fromX: Double, fromY: Double, toX: Double, toY: Double,
        revision: ULong, videoRect: PixelRect? = null,
    ): ViewportGeometry? {
        if (!valid || !factor.isFinite() || factor <= 0 || !fromX.isFinite() || !fromY.isFinite() ||
            !toX.isFinite() || !toY.isFinite()) return null
        val z = (zoom * factor).coerceIn(1.0, 4.0)
        if (z == 1.0) return reset(revision)
        val (fit, canvas, old) = layout
        if (maxOf(fit.width, fit.height) * z > Int.MAX_VALUE) return null
        val size = PixelRect(0, 0, (fit.width * z).roundToInt(), (fit.height * z).roundToInt())
        val video = videoRect ?: source.takeIf { it != visible }
        val content = if (video == null) size else project(video, size) ?: return null
        fun axis(
            from: Double, to: Double, previous: Double, oldPixels: Int, pixels: Int,
            start: Int, available: Int, inset: Int, extent: Int,
        ): Double {
            if (pixels <= available) return start.toDouble() + (available - pixels) / 2
            if (extent <= available) return start.toDouble() + ((available - extent) / 2 - inset)
                .coerceIn(available - pixels, 0)
            val next = to - (from - previous) * (pixels - 1) / maxOf(1, oldPixels - 1)
            val limit = start.toDouble() - inset
            return next.coerceIn(limit - (extent - available), limit)
        }
        val x = axis(fromX, toX, layout.originX, old.width, size.width, canvas.x, canvas.width, content.x, content.width)
        val y = axis(fromY, toY, layout.originY, old.height, size.height, canvas.y, canvas.height, content.y, content.height)
        val surface = size.copy(x = x.roundToInt(), y = y.roundToInt())
        if (surface.right > Int.MAX_VALUE || surface.bottom > Int.MAX_VALUE) return null
        return placed(Layout(fit, canvas, surface, z.toFloat(), x, y), revision)
    }

    companion object {
        private fun intersect(a: PixelRect, b: PixelRect): PixelRect? {
            val x = maxOf(a.x, b.x)
            val y = maxOf(a.y, b.y)
            val w = minOf(a.right, b.right) - x
            val h = minOf(a.bottom, b.bottom) - y
            return if (w <= 0 || h <= 0) null else PixelRect(x, y, w.toInt(), h.toInt())
        }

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
            val canvas = PixelRect(insets.left, insets.top, w.toInt(), h.toInt())
            return ViewportGeometry(visible, visible, dest, revision, holes, Layout(dest, canvas, dest, 1f), dest)
        }
    }
}
