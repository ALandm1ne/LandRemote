package landremote

import java.util.Locale

internal data class SessionStats(
    val seconds: Long,
    val fps: Int,
    val width: Int,
    val height: Int,
    val ageMs: Long?,
    val decodeMs: Long?,
    val network: SessionNetworkStats? = null,
) {
    val duration get() = String.format(Locale.ROOT, "%02d:%02d:%02d", seconds / 3600, seconds / 60 % 60, seconds % 60)
    val rxMbps get() = network?.rxBitrateBps?.div(1_000_000.0)
    val rttMs get() = network?.rttMs?.takeIf { it >= 0 }
    val resolution get() = if (width == 0) "—" else "${width}×$height"
    val codec get() = when (val value = network?.codec) {
        "h264" -> "H.264"
        null, "" -> "—"
        else -> value
    }
}

internal fun trafficPerMinute(targetMbps: Int, measuredMbps: Double?): Double? =
    (targetMbps.takeIf { it > 0 }?.toDouble() ?: measuredMbps)?.times(60.0 / 8.0)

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

    fun snapshot(nowNs: Long, network: SessionNetworkStats? = null) = SessionStats(
        network?.takeIf { it.active }?.durationMs?.div(1000)
            ?: ((nowNs - startNs).coerceAtLeast(0) / 1_000_000_000L),
        times.count { it > nowNs - 1_000_000_000L && it <= nowNs },
        width, height,
        last?.let { (nowNs - it.arrivalNs) / 1_000_000L },
        last?.let { (it.decodedNs - it.arrivalNs) / 1_000_000L },
        network?.takeIf { it.active },
    )
}
