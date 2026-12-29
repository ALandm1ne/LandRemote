package landremote

/** Optional transport samples from the native controller. Never infer these from video timing. */
internal data class TransportStats(
    val rttMs: Int? = null,
    val mbps: Double? = null,
    val lossPercent: Double? = null,
)

internal data class SessionStats(
    val seconds: Long,
    val fps: Int,
    val width: Int,
    val height: Int,
    val ageMs: Long?,
    val decodeMs: Long?,
    val transport: TransportStats? = null,
)

/** UI thread only. Count frames after the cover and visibility checks, never redrawn buffers. */
internal class PresentationStats(private val startNs: Long) {
    private val times = LongArray(128) { Long.MIN_VALUE }
    private var index = 0
    private var last: FrameIdentity? = null
    private var width = 0
    private var height = 0

    fun presented(frame: FrameIdentity, w: Int, h: Int, nowNs: Long) {
        times[index] = nowNs
        index = (index + 1) % times.size
        last = frame
        width = w
        height = h
    }

    fun snapshot(nowNs: Long, transport: TransportStats? = null) = SessionStats(
        (nowNs - startNs).coerceAtLeast(0) / 1_000_000_000L,
        times.count { it > nowNs - 1_000_000_000L && it <= nowNs },
        width, height,
        last?.let { (nowNs - it.arrivalNs) / 1_000_000L },
        last?.let { (it.decodedNs - it.arrivalNs) / 1_000_000L },
        transport,
    )
}
