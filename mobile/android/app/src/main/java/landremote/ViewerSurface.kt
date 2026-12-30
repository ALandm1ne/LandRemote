package landremote

import android.content.Context
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Rect
import android.graphics.Paint
import android.hardware.input.InputManager
import android.view.InputDevice
import android.view.KeyEvent
import android.view.MotionEvent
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
import androidx.compose.ui.geometry.Offset

internal fun FrameIdentity.canPresentAfter(previous: FrameIdentity?, nowNs: Long): Boolean =
    seq > (previous?.seq ?: 0uL) && FrameTable.fresh(arrivalNs, nowNs)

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
    private val inputDevices = object : InputManager.InputDeviceListener {
        override fun onInputDeviceAdded(deviceId: Int) = Unit
        override fun onInputDeviceChanged(deviceId: Int) = onInputDeviceRemoved(deviceId)
        override fun onInputDeviceRemoved(deviceId: Int) {
            control?.deviceRemoved(deviceId)
        }
    }
    internal var control: ControlCoordinator? = null
        set(value) {
            if (field === value) return
            val manager = context.getSystemService(InputManager::class.java)
            if (field != null) manager?.unregisterInputDeviceListener(inputDevices)
            field = value
            if (value != null) manager?.registerInputDeviceListener(inputDevices, main)
        }
    val shown: ShownFrame? get() = control?.shown
    private val readOnlyFrames = FrameTable()
    private val controlFrames = FrameTable(strictCapacity = true)
    private val paint = Paint(Paint.ANTI_ALIAS_FLAG)
    internal val mouse = FloatingMouse(this) { control }
    private val hold = Runnable { control?.longPress(SystemClock.uptimeMillis()) }
    private var stats = PresentationStats(0L)
    fun startSession() { stats = PresentationStats(SystemClock.elapsedRealtimeNanos()) }
    internal fun snapshot(network: SessionNetworkStats? = null) =
        stats.snapshot(SystemClock.elapsedRealtimeNanos(), network)
    var onZoom: (Float) -> Unit = {}
    private var origin: Offset? = null
    internal fun windowPosition(next: Offset) {
        val previous = origin
        origin = next
        if (previous != null && previous != next) fenceLayout()
    }
    private var revision = 0uL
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
        var geometry: ViewportGeometry,
    ) {
        var resizing = false
        var earliestNs = 0L
        var prepared: FrameGeneration? = null
        var ackNs: Long? = null
        var last: FrameIdentity? = null
        var pending: FrameIdentity? = null
        var afterDraw: (() -> Unit)? = null
        var nextLayout: ViewportGeometry? = null
        var crop: PixelRect? = null
        var fence = 0L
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
        // Surface size may follow an IME animation. Only creation/destruction changes its identity.
        current?.let { if (decoder != null && !it.resizing) fenceLayout(it) }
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
        val request = current ?: return
        fenceLayout(request)
        val geometry = ViewportGeometry.fit(request.geometry.visible, w, h, ++revision) ?: return
        request.geometry = geometry
        onZoom(geometry.zoom)
        main.post {
            if (current === request && request.geometry === geometry) layoutVideo(request)
        }
    }

    /** Also fence overlays and inset changes which leave the bounds unchanged. */
    fun fenceLayout(overlayOnly: Boolean = false) {
        val request = current ?: return
        fenceLayout(request, keepImage = overlayOnly)
        postOnAnimation { if (current === request) layoutVideo(request) }
    }

    private fun fenceLayout(request: Request, pinch: Boolean = false, keepImage: Boolean = false) {
        mouse.clear()
        main.removeCallbacks(hold)
        request.fence++
        request.nextLayout = null
        // In-window chrome can leave the last verified image in place. Actual
        // bounds changes independently put the opaque cover up in onSizeChanged.
        if ((!pinch && !keepImage) || request.pending != null) cover.visibility = VISIBLE
        request.pending = null
        request.afterDraw = null
        request.resizing = true
        request.earliestNs = Long.MAX_VALUE
        control?.resize(pinch)
        invalidate()
    }

    fun resetZoom() {
        val request = current ?: return
        val next = request.geometry.reset(++revision) ?: return
        fenceLayout(request)
        request.geometry = next
        onZoom(next.zoom)
        layoutVideo(request)
    }

    fun pinch(delta: TouchMapper.Pinch) {
        val request = current ?: return
        val base = request.nextLayout ?: request.geometry
        val next = base.transform(delta.factor, delta.fromX, delta.fromY, delta.toX, delta.toY,
            ++revision, request.crop) ?: return
        // Coalesce high-frequency input. Let each layout present before applying
        // the next one so a long pinch cannot starve the foreground handshake.
        if (request.nextLayout != null || request.resizing || request.earliestNs > (request.last?.arrivalNs ?: 0L)) {
            request.nextLayout = next
        } else applyZoom(request, next)
    }

    private fun applyZoom(request: Request, geometry: ViewportGeometry) {
        fenceLayout(request, pinch = true)
        request.geometry = geometry
        onZoom(geometry.zoom)
        layoutVideo(request)
    }

    internal fun visibleForInput(): Boolean {
        val request = current ?: return false
        val key = request.prepared ?: return false
        return !covered && !request.resizing && visible(request, key)
    }

    override fun onWindowFocusChanged(hasWindowFocus: Boolean) {
        super.onWindowFocusChanged(hasWindowFocus)
        if (!hasWindowFocus && current != null) fail("surface_hidden")
    }

    // Retire the outgoing decoder, pending renders and its 1.5 s watchdog.
    // The Go transition timeout applies until the next ConfigAck.
    internal fun beginDisplaySwitch() {
        retire()
        onZoom(1f)
    }

    fun configure(config: VideoConfig, budget: DecodeBudget) {
        if (closed) return
        retire()
        val visible = PixelRect(config.visibleX, config.visibleY, config.visibleW, config.visibleH)
        val geometry = ViewportGeometry.fit(visible, width, height, ++revision)
        if (!ready || geometry == null) {
            onAck(ConfigAck(config.configId, config.epoch, false, "surface_unavailable"))
            return
        }
        val request = Request(config, budget, geometry)
        current = request
        layoutVideo(request)
        main.postDelayed({
            if (current === request && request.ackNs == null) fail("decoder_timeout")
        }, 1_800)
    }

    private fun layoutVideo(request: Request) {
        val d = request.geometry.surfaceRect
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
    }

    private fun laidOut(d: PixelRect) = video.left == d.x && video.top == d.y &&
        video.width == d.width && video.height == d.height

    private fun fits(d: PixelRect): Boolean {
        val buffer = video.holder.surfaceFrame
        return ready && video.holder.surface.isValid && laidOut(d) &&
            buffer.width() == d.width && buffer.height() == d.height
    }

    private fun prepareIfReady(request: Request) {
        if (current !== request || width == 0 || height == 0 || !fits(request.geometry.surfaceRect)) return
        if (request.resizing) {
            request.resizing = false
            // Reject outputs already in the codec or queued on the UI thread before layout settled.
            request.earliestNs = SystemClock.elapsedRealtimeNanos()
        }
        if (decoder != null) {
            request.prepared?.let { acknowledge(request, it) }
            return
        }
        codecGen = Math.incrementExact(codecGen)
        val generation = FrameGeneration(codecGen, surfaceGen, renderGen)
        val active = VideoDecoder(
            worker, main, video.holder.surface, if (control == null) readOnlyFrames else controlFrames,
            generation, request.config, request.budget,
            onPrepared = {
                request.prepared = generation
                acknowledge(request, generation)
            },
            onRendered = { frame -> rendered(request, generation, frame) },
            onFailure = { if (current === request) fail("hardware_decoder_failed") },
        )
        decoder = active
        active.prepare()
    }

    private fun acknowledge(request: Request, generation: FrameGeneration) {
        if (current !== request || request.resizing || request.ackNs != null) return
        if (!visible(request, generation)) return fail("surface_hidden")
        request.ackNs = SystemClock.elapsedRealtimeNanos()
        onAck(ConfigAck(request.config.configId, request.config.epoch, true))
        watchdog(request, generation)
    }

    fun offer(packet: AU2Packet, arrivalNs: Long): Int = decoder?.offer(packet, arrivalNs) ?: 2

    private fun visible(request: Request, key: FrameGeneration): Boolean {
        if (surfaceGen != key.surfaceGen || renderGen != key.renderGen || codecGen != key.codecGen ||
            !video.isShown || windowVisibility != VISIBLE || !hasWindowFocus() ||
            !fits(request.geometry.surfaceRect)
        ) return false
        var view: View? = video
        while (view != null) {
            if (view.alpha != 1f || !view.matrix.isIdentity) return false
            view = view.parent as? View
        }
        val local = Rect()
        val clip = request.geometry.localClip
        return video.getLocalVisibleRect(local) &&
            local == Rect(clip.x, clip.y, clip.right.toInt(), clip.bottom.toInt())
    }

    private fun rendered(request: Request, key: FrameGeneration, frame: FrameIdentity) {
        if (current !== request || request.ackNs == null || request.resizing || frame.arrivalNs < request.earliestNs) return
        val now = SystemClock.elapsedRealtimeNanos()
        if (!visible(request, key) || expired(request, now)) return fail("surface_hidden")
        if (!frame.canPresentAfter(request.pending ?: request.last, now)) return
        if (!covered && request.pending == null && request.last != null) return present(request, frame)

        // The video buffer may render while still completely hidden. Keep
        // only the latest eligible frame until the window removes the cover.
        request.pending = frame
        if (!covered) return
        val fence = request.fence
        if (Build.VERSION.SDK_INT >= 29 && isHardwareAccelerated) {
            viewTreeObserver.registerFrameCommitCallback {
                main.post { if (request.fence == fence) uncovered(request, key) }
            }
        } else {
            request.afterDraw = { if (request.fence == fence) uncovered(request, key) }
        }
        cover.visibility = INVISIBLE
        invalidate()
    }

    override fun dispatchDraw(canvas: Canvas) {
        super.dispatchDraw(canvas)
        if (!covered) control?.anchor?.let { point ->
            val dp = resources.displayMetrics.density
            val x = point.x.toFloat()
            val y = point.y.toFloat()
            paint.style = Paint.Style.STROKE
            paint.strokeWidth = 3 * dp
            paint.color = Color.rgb(0, 47, 167)
            canvas.drawCircle(x, y, 9 * dp, paint)
            paint.strokeWidth = dp
            paint.color = Color.WHITE
            canvas.drawCircle(x, y, 10 * dp, paint)
            paint.style = Paint.Style.FILL
            canvas.drawCircle(x, y, 2 * dp, paint)
        }
        if (!covered) mouse.draw(canvas)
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
        if (covered || !visible(request, key) || expired(request, now)) return fail("presentation_expired")
        if (!frame.canPresentAfter(request.last, now)) {
            // The pending frame aged out during the draw. Require a fresh
            // frame and another commit without extending the watchdog.
            cover.visibility = VISIBLE
            return
        }
        present(request, frame)
    }

    private fun present(request: Request, frame: FrameIdentity) {
        request.last = frame
        val owner = control
        val receipt = frame.receipt(request.config)
        stats.presented(frame, receipt.width, receipt.height, SystemClock.elapsedRealtimeNanos())
        if (owner == null) onPresent(receipt, frame.arrivalNs)
        else owner.rendered(receipt, frame.arrivalNs, request.geometry)
        if (current !== request) return
        owner?.shown?.let { request.crop = it.viewport.source }
        if (request.nextLayout != null) {
            val fence = request.fence
            postOnAnimation {
                if (current === request && request.fence == fence) request.nextLayout?.let { applyZoom(request, it) }
            }
        }
    }

    override fun onTouchEvent(event: MotionEvent): Boolean {
        val owner = control ?: return false
        if (event.actionMasked == MotionEvent.ACTION_CANCEL) {
            mouse.clear()
            main.removeCallbacks(hold)
            owner.cancel()
            return true
        }
        if (!owner.pinching && !visibleForInput()) return false
        if (mouse.route(event)) return true
        val indices = (0 until event.pointerCount).filterNot { mouse.owns(event.getPointerId(it)) }
        if (indices.isEmpty()) return true
        val action = when (event.actionMasked) {
            MotionEvent.ACTION_DOWN, MotionEvent.ACTION_POINTER_DOWN ->
                if (indices.size == 1) TouchMapper.Action.DOWN else TouchMapper.Action.POINTER_DOWN
            MotionEvent.ACTION_MOVE -> TouchMapper.Action.MOVE
            MotionEvent.ACTION_UP, MotionEvent.ACTION_POINTER_UP ->
                if (indices.size == 1) TouchMapper.Action.UP else TouchMapper.Action.POINTER_UP
            else -> TouchMapper.Action.CANCEL
        }
        if (action != TouchMapper.Action.MOVE) main.removeCallbacks(hold)
        if (action == TouchMapper.Action.DOWN) main.postAtTime(hold, event.eventTime + TouchMapper.HOLD_MS)
        if (action == TouchMapper.Action.MOVE || action == TouchMapper.Action.UP) {
            for (sample in 0 until event.historySize) {
                val fingers = indices.map { i -> TouchMapper.Finger(event.getPointerId(i),
                    event.getHistoricalX(i, sample).toDouble(), event.getHistoricalY(i, sample).toDouble()) }
                owner.touch(TouchMapper.Action.MOVE, fingers, event.getHistoricalEventTime(sample), event.deviceId)
            }
        }
        val fingers = indices.map { i ->
            TouchMapper.Finger(event.getPointerId(i), event.getX(i).toDouble(), event.getY(i).toDouble())
        }
        owner.touch(action, fingers, event.eventTime, event.deviceId)
        invalidate()
        return true
    }

    fun physicalKey(event: KeyEvent): Boolean {
        val owner = control ?: return false
        if (event.device?.isVirtual != false || !event.isFromSource(InputDevice.SOURCE_KEYBOARD) ||
            event.flags and KeyEvent.FLAG_SOFT_KEYBOARD != 0 || event.isSystem ||
            event.action !in setOf(KeyEvent.ACTION_DOWN, KeyEvent.ACTION_UP)) return false
        if (owner.ui.editor != null) return false
        if (event.isCanceled) {
            owner.cancel()
            return true
        }
        if (!visibleForInput() || event.isMetaPressed && event.action == KeyEvent.ACTION_DOWN) return false
        return owner.key(event.deviceId, event.source, event.keyCode, event.scanCode,
            event.action == KeyEvent.ACTION_DOWN, event.repeatCount)
    }

    private fun expired(request: Request, now: Long): Boolean {
        val last = request.last?.arrivalNs
        val since = last ?: request.ackNs ?: return false
        val limit = if (last == null) 3_000_000_000L else FrameTable.REVOKE_NS
        return now < since || now - since >= limit
    }

    private fun watchdog(request: Request, key: FrameGeneration) {
        if (current !== request) return
        control?.tick()
        if (current !== request) return
        if (!request.resizing && !visible(request, key)) return fail("surface_hidden")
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
        mouse.clear()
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
        control?.revoke()
        control = null
        ready = false
        mask()
        video.holder.removeCallback(this)
        video.visibility = INVISIBLE
        codecThread.quitSafely()
    }
}
