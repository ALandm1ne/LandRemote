package landremote

import android.content.Context
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Rect
import android.os.Build
import android.os.Handler
import android.os.HandlerThread
import android.os.Looper
import android.os.SystemClock
import android.view.Gravity
import android.view.SurfaceHolder
import android.view.SurfaceView
import android.view.View
import android.widget.FrameLayout

/** The parent allocates the safe area outside all bars, gestures, cutouts and IME.
 * Only offer() runs off the UI thread. The secure surface stays behind the window
 * so an ordinary opaque sibling covers it, including while the codec drains.
 */
class ViewerSurface(context: Context) : FrameLayout(context), SurfaceHolder.Callback, AutoCloseable {
    var onReady: (Boolean) -> Unit = {}
    var onAck: (ConfigAck) -> Unit = {}
    var onPresent: (PresentReceipt, Long) -> Unit = { _, _ -> }
    var onFailure: (String) -> Unit = {}

    private val main = Handler(Looper.getMainLooper())
    private val codecThread = HandlerThread("viewer-avc").apply { start() }
    private val worker = Handler(codecThread.looper)
    private val table = FrameTable()
    private val video = SurfaceView(context).apply { setSecure(true) }
    private val cover = View(context).apply {
        setBackgroundColor(Color.BLACK)
        importantForAccessibility = IMPORTANT_FOR_ACCESSIBILITY_NO
    }
    val covered: Boolean get() = cover.visibility == VISIBLE
    var ready = false
        private set
    var surfaceGen = 0L
        private set
    private var renderGen = 0L
    private var codecGen = 0L
    private var closed = false

    private class Request(
        val config: VideoConfig,
        val budget: DecodeBudget,
        val geometry: ViewportGeometry,
    ) {
        var ackNs: Long? = null
        var last: FrameIdentity? = null
        var pending: FrameIdentity? = null
        var afterDraw: (() -> Unit)? = null
    }
    private var current: Request? = null
    @Volatile private var decoder: VideoDecoder? = null

    init {
        setBackgroundColor(Color.BLACK)
        video.holder.addCallback(this)
        addView(video, LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.MATCH_PARENT))
        addView(cover, LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.MATCH_PARENT))
    }

    override fun surfaceCreated(holder: SurfaceHolder) {
        if (holder !== video.holder || closed) return
        surfaceGen = Math.incrementExact(surfaceGen)
    }

    override fun surfaceChanged(holder: SurfaceHolder, format: Int, width: Int, height: Int) {
        if (holder !== video.holder || closed) return
        surfaceGen = Math.incrementExact(surfaceGen)
        if (decoder != null) fail("surface_changed")
        ready = width > 0 && height > 0 && holder.surface.isValid
        onReady(ready)
        current?.let { request -> main.post { prepareIfReady(request) } }
    }

    override fun surfaceDestroyed(holder: SurfaceHolder) {
        if (holder !== video.holder) return
        surfaceGen = Math.incrementExact(surfaceGen)
        ready = false
        val active = current != null
        retire()
        if (!closed) {
            onReady(false)
            if (active) onFailure("surface_destroyed")
        }
    }

    override fun onSizeChanged(w: Int, h: Int, oldw: Int, oldh: Int) {
        super.onSizeChanged(w, h, oldw, oldh)
        if (current != null && (w != oldw || h != oldh)) fail("viewport_changed")
    }

    override fun onWindowFocusChanged(hasWindowFocus: Boolean) {
        super.onWindowFocusChanged(hasWindowFocus)
        if (!hasWindowFocus && current != null) fail("surface_hidden")
    }

    fun configure(config: VideoConfig, budget: DecodeBudget) {
        if (closed) return
        retire()
        val visible = PixelRect(config.visibleX, config.visibleY, config.visibleW, config.visibleH)
        val geometry = ViewportGeometry.fit(visible, width, height, renderGen.toULong())
        if (!ready || geometry == null) {
            onAck(ConfigAck(config.configId, config.epoch, false, "surface_unavailable"))
            return
        }
        val request = Request(config, budget, geometry)
        current = request
        val d = geometry.dest
        if (!laidOut(d)) {
            video.layoutParams = LayoutParams(d.width, d.height, Gravity.TOP or Gravity.LEFT).apply {
                leftMargin = d.x
                topMargin = d.y
            }
            video.addOnLayoutChangeListener(object : View.OnLayoutChangeListener {
                override fun onLayoutChange(
                    v: View, l: Int, t: Int, r: Int, b: Int,
                    oldL: Int, oldT: Int, oldR: Int, oldB: Int,
                ) {
                    v.removeOnLayoutChangeListener(this)
                    main.post { prepareIfReady(request) }
                }
            })
        } else {
            prepareIfReady(request)
        }
        main.postDelayed({
            if (current === request && request.ackNs == null) fail("decoder_timeout")
        }, 1_800)
    }

    private fun laidOut(d: PixelRect) = video.left == d.x && video.top == d.y &&
        video.width == d.width && video.height == d.height

    private fun fits(d: PixelRect): Boolean {
        val buffer = video.holder.surfaceFrame
        return ready && video.holder.surface.isValid && laidOut(d) &&
            buffer.width() == d.width && buffer.height() == d.height
    }

    private fun prepareIfReady(request: Request) {
        if (current !== request || decoder != null || !fits(request.geometry.dest)) return
        codecGen = Math.incrementExact(codecGen)
        val generation = FrameGeneration(codecGen, surfaceGen, renderGen)
        val active = VideoDecoder(
            worker, main, video.holder.surface, table, generation, request.config, request.budget,
            onPrepared = {
                if (current === request && visible(request, generation)) {
                    request.ackNs = SystemClock.elapsedRealtimeNanos()
                    onAck(ConfigAck(request.config.configId, request.config.epoch, true))
                    watchdog(request, generation)
                } else if (current === request) fail("surface_hidden")
            },
            onRendered = { frame -> rendered(request, generation, frame) },
            onFailure = { if (current === request) fail("hardware_decoder_failed") },
        )
        decoder = active
        active.prepare()
    }

    fun offer(packet: AU2Packet, arrivalNs: Long): Int = decoder?.offer(packet, arrivalNs) ?: 2

    private fun visible(request: Request, key: FrameGeneration): Boolean {
        if (surfaceGen != key.surfaceGen || renderGen != key.renderGen || codecGen != key.codecGen ||
            !video.isShown || windowVisibility != VISIBLE || !hasWindowFocus() ||
            !fits(request.geometry.dest)
        ) return false
        var view: View? = video
        while (view != null) {
            if (view.alpha != 1f || !view.matrix.isIdentity) return false
            view = view.parent as? View
        }
        val local = Rect()
        return video.getLocalVisibleRect(local) &&
            local == Rect(0, 0, video.width, video.height)
    }

    private fun rendered(request: Request, key: FrameGeneration, frame: FrameIdentity) {
        if (current !== request || request.ackNs == null) return
        val now = SystemClock.elapsedRealtimeNanos()
        if (!visible(request, key) || expired(request, now)) return fail("surface_hidden")
        val previous = request.pending ?: request.last
        if (!FrameTable.fresh(frame.arrivalNs, now) || frame.seq <= (previous?.seq ?: 0uL)) return
        if (request.last != null) return present(request, frame)

        // The video buffer may render while still completely hidden. Keep
        // only the latest eligible frame until the window removes the cover.
        request.pending = frame
        if (!covered) return
        if (Build.VERSION.SDK_INT >= 29 && isHardwareAccelerated) {
            viewTreeObserver.registerFrameCommitCallback {
                main.post { uncovered(request, key) }
            }
        } else {
            request.afterDraw = { uncovered(request, key) }
        }
        cover.visibility = INVISIBLE
        invalidate()
    }

    override fun dispatchDraw(canvas: Canvas) {
        super.dispatchDraw(canvas)
        // Older APIs expose traversal, not compositor completion.
        val request = current ?: return
        val complete = request.afterDraw ?: return
        request.afterDraw = null
        main.post { complete() }
    }

    private fun uncovered(request: Request, key: FrameGeneration) {
        if (current !== request) return
        val frame = request.pending ?: return
        request.pending = null
        val now = SystemClock.elapsedRealtimeNanos()
        if (covered || !visible(request, key) || expired(request, now) ||
            !FrameTable.fresh(frame.arrivalNs, now)
        ) return fail("presentation_expired")
        present(request, frame)
    }

    private fun present(request: Request, frame: FrameIdentity) {
        request.last = frame
        // A redraw alone cannot produce another read-only Present2.
        onPresent(frame.receipt(request.config), frame.arrivalNs)
    }

    private fun expired(request: Request, now: Long): Boolean {
        val last = request.last?.arrivalNs
        val since = last ?: request.ackNs ?: return false
        val limit = if (last == null) 3_000_000_000L else FrameTable.REVOKE_NS
        return now < since || now - since >= limit
    }

    private fun watchdog(request: Request, key: FrameGeneration) {
        if (current !== request) return
        if (!visible(request, key)) return fail("surface_hidden")
        if (expired(request, SystemClock.elapsedRealtimeNanos())) return fail("presentation_expired")
        main.postDelayed({ watchdog(request, key) }, 50)
    }

    private fun fail(reason: String) {
        val request = current ?: return
        mask()
        if (request.ackNs == null) {
            onAck(ConfigAck(request.config.configId, request.config.epoch, false, reason))
        } else {
            onFailure(reason)
        }
    }

    /** Put the cover up and retire the entire render generation before any
     * asynchronous work. A delayed callback can never remove this cover. */
    fun mask() {
        val hadVideo = decoder != null
        retire()
        if (hadVideo && !closed && ready) {
            // Stop the producer surface itself even if the activity will not
            // draw another frame before suspension. Recreate only under cover.
            video.visibility = INVISIBLE
            video.postOnAnimation { if (!closed) video.visibility = VISIBLE }
        }
    }

    private fun retire() {
        cover.visibility = VISIBLE
        invalidate()
        renderGen = Math.incrementExact(renderGen)
        current = null
        val previous = decoder
        decoder = null
        previous?.retire()
        main.removeCallbacksAndMessages(null)
    }

    override fun close() {
        if (closed) return
        closed = true
        ready = false
        mask()
        video.holder.removeCallback(this)
        video.visibility = INVISIBLE
        codecThread.quitSafely()
    }
}
