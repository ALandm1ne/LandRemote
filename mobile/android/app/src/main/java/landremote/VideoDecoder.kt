package landremote

import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaCodecInfo.CodecCapabilities
import android.media.MediaCodecInfo.CodecProfileLevel
import android.media.MediaCodecList
import android.media.MediaFormat
import android.os.Build
import android.os.Handler
import android.os.SystemClock
import android.view.Surface
import java.nio.ByteBuffer
import java.util.ArrayDeque
import java.util.concurrent.atomic.AtomicReference

/** Go validates the SPS, PPS, DPB and slice types against the intersected budget.
 * Remove both parameter sets from the submitted IDR. MediaCodec sends the CSD.
 */
internal class AvcIdr(val sps: ByteArray, val pps: ByteArray, val picture: ByteArray) {
    companion object {
        fun split(bytes: ByteArray): AvcIdr {
            var sps: ByteArray? = null
            var pps: ByteArray? = null
            var slice = false
            var start = -1
            var zeros = 0
            var written = 0
            val picture = ByteArray(bytes.size)
            fun nal(end: Int) {
                val length = end - start
                require(length >= 2 && bytes[start].toInt() >= 0)
                val kind = bytes[start].toInt() and 31
                if (kind == 7 || kind == 8) {
                    require(length <= 65536 && !slice)
                    val csd = ByteArray(length + 4)
                    csd[3] = 1
                    bytes.copyInto(csd, 4, start, end)
                    if (kind == 7) {
                        require(sps == null)
                        sps = csd
                    } else {
                        require(sps != null && pps == null)
                        pps = csd
                    }
                    return
                }
                when (kind) {
                    5 -> {
                        require(pps != null && (bytes[start].toInt() and 0x60) != 0)
                        slice = true
                    }
                    6, 9, 10, 11, 12 -> Unit
                    else -> error("invalid IDR")
                }
                picture[written++] = 0
                picture[written++] = 0
                picture[written++] = 1
                bytes.copyInto(picture, written, start, end)
                written += length
            }
            for (i in bytes.indices) {
                val byte = bytes[i].toInt()
                if (byte == 0) {
                    zeros++
                    continue
                }
                if (byte == 1 && zeros >= 2) {
                    if (start >= 0) nal(i - zeros) else require(i == zeros)
                    start = i + 1
                } else {
                    require(start >= 0)
                }
                zeros = 0
            }
            require(start >= 0)
            nal(bytes.size - zeros)
            require(slice)
            return AvcIdr(requireNotNull(sps), requireNotNull(pps), picture.copyOf(written))
        }
    }
}

/**
 * One config and one Surface per instance. All MediaCodec operations and the
 * frame table share a serial thread across instances. No Go or UI lock is
 * held while waiting for a driver. A retired instance cannot re-open.
 */
class VideoDecoder internal constructor(
    private val worker: Handler,
    private val main: Handler,
    private val surface: Surface,
    private val table: FrameTable,
    private val generation: FrameGeneration,
    val config: VideoConfig,
    private val budget: DecodeBudget,
    private val onPrepared: () -> Unit,
    private val onRendered: (FrameIdentity) -> Unit,
    private val onFailure: () -> Unit,
) {
    private class Pending(val packet: AU2Packet, val arrivalNs: Long, val recovery: Boolean)

    private val lock = Any()
    private val queue = ArrayDeque<Pending>(2)
    private var queuedBytes = 0
    private var needIdr = true
    private var scheduled = false
    @Volatile private var retired = false
    @Volatile private var prepared = false
    private val latest = AtomicReference<FrameIdentity?>()

    // Codec-thread state only.
    private var codec: MediaCodec? = null
    private var started = false
    private var lowLatency = false
    private var sps: ByteArray? = null
    private var pps: ByteArray? = null
    private val info = MediaCodec.BufferInfo()
    private var outstanding = 0

    /** Go will send the first IDR only after ConfigAck. Reserve the actual
     * hardware component now, then configure from that IDR's exact CSD. */
    fun prepare() {
        worker.post {
            if (retired) return@post
            try {
                require(surface.isValid && validConfig())
                val candidate = candidates().first {
                    (!table.strictCapacity || it.certifiedSurface) &&
                        it.supports(config.codedW, config.codedH, budget.maxFps) &&
                        it.level(config.profile) >= config.level
                }
                val decoder = MediaCodec.createByCodecName(candidate.info.name)
                codec = decoder
                require(hardware(decoder.codecInfo))
                lowLatency = Build.VERSION.SDK_INT >= 30 &&
                    candidate.caps.isFeatureSupported(CodecCapabilities.FEATURE_LowLatency)
                table.reset(generation)
                prepared = true
                main.post { if (!retired) onPrepared() }
            } catch (_: Exception) {
                fail()
            }
        }
    }

    private fun validConfig(): Boolean = with(config) {
        this.codec == "h264" && framing == "annexb" && tier.isEmpty() &&
            profile in setOf("baseline", "main", "high") && level in 10..budget.maxLevel &&
            bitDepth == 8 && chroma == "4:2:0" &&
            primaries == "bt709" && transfer == "bt709" && matrix == "bt709" &&
            range in setOf("full", "limited") && maxAU in 1..budget.maxAU &&
            fitsVideoDimensions(codedW, codedH, 3840, 2160) && codedW % 16 == 0 && codedH % 16 == 0 &&
            fitsVideoDimensions(visibleW, visibleH, budget.maxWidth, budget.maxHeight) &&
            codedW - visibleW in visibleX..14 && codedH - visibleH in visibleY..14 &&
            budget.maxProfile >= 100 && budget.maxFps in 1..60 &&
            budget.maxRefs in 1..budget.maxDpb && budget.maxDpb <= 16 &&
            maxAU <= WireCodec.MAX_AU && codedW * codedH * 3L + maxAU <= budget.maxMemoryBytes
    }

    /** Never block a callback on the driver. A lost delta invalidates all
     * queued dependencies. Return 1 so Go drops the chain and coalesces PLI. */
    fun offer(packet: AU2Packet, arrivalNs: Long): Int = synchronized(lock) {
        if (retired || !prepared || packet.epoch != config.epoch || packet.configId != config.configId ||
            packet.data.size !in 1..config.maxAU
        ) return@synchronized 2
        if (needIdr && !packet.idr) return@synchronized 1
        if (queue.size >= 2 || queuedBytes + packet.data.size > WireCodec.MAX_AU) {
            dropLocked()
            return@synchronized 1
        }
        queue.addLast(Pending(packet, arrivalNs, needIdr))
        queuedBytes += packet.data.size
        needIdr = false
        if (!scheduled) {
            scheduled = true
            worker.post(::pump)
        }
        0
    }

    private fun dropLocked() {
        queue.clear()
        queuedBytes = 0
        needIdr = true
    }

    private fun pump() {
        if (retired) return
        try {
            val decoder = checkNotNull(codec)
            if (started) drain(decoder)
            val item = synchronized(lock) {
                queue.pollFirst()?.also { queuedBytes -= it.packet.data.size }
            }
            if (item != null && !retired) {
                val dwell = SystemClock.elapsedRealtimeNanos() - item.arrivalNs
                if (dwell < 0 || dwell >= FrameTable.FRESH_NS || !item.recovery && dwell > 50_000_000L) {
                    synchronized(lock) { dropLocked() }
                } else {
                    submit(decoder, item)
                    if (!retired) drain(decoder)
                }
            }
            synchronized(lock) {
                when {
                    retired -> Unit
                    queue.isNotEmpty() -> worker.post(::pump)
                    outstanding > 0 -> worker.postDelayed(::pump, 4)
                    else -> scheduled = false
                }
            }
        } catch (_: Exception) {
            fail()
        }
    }

    private fun start(decoder: MediaCodec, idr: AvcIdr) {
        sps = idr.sps
        pps = idr.pps
        val profile = when (config.profile) {
            "baseline" -> 66
            "main" -> 77
            else -> 100
        }
        require(idr.sps.size >= 8 && idr.sps[5].toInt() == profile && idr.sps[7].toInt() == config.level)
        val format = MediaFormat.createVideoFormat(AVC, config.codedW, config.codedH).apply {
            setByteBuffer("csd-0", ByteBuffer.wrap(idr.sps))
            setByteBuffer("csd-1", ByteBuffer.wrap(idr.pps))
            setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, config.maxAU)
            setInteger(MediaFormat.KEY_COLOR_STANDARD, MediaFormat.COLOR_STANDARD_BT709)
            setInteger(MediaFormat.KEY_COLOR_TRANSFER, MediaFormat.COLOR_TRANSFER_SDR_VIDEO)
            setInteger(MediaFormat.KEY_COLOR_RANGE, colorRange())
            if (Build.VERSION.SDK_INT >= 30 && lowLatency) {
                setInteger(MediaFormat.KEY_LOW_LATENCY, 1)
            }
        }
        decoder.configure(format, surface, null, 0)
        decoder.setVideoScalingMode(MediaCodec.VIDEO_SCALING_MODE_SCALE_TO_FIT)
        val listener = MediaCodec.OnFrameRenderedListener { source, ptsUs, _ ->
            if (!retired && source === codec) {
                val rendered = table.consume(generation, ptsUs, SystemClock.elapsedRealtimeNanos())
                if (rendered != null) {
                    latest.set(rendered)
                    main.post {
                        // Preserve FIFO order after Go's preceding FrameGeometryEvent on the main
                        // looper while still skipping any frame superseded by a newer decode.
                        if (!retired && latest.compareAndSet(rendered, null)) onRendered(rendered)
                    }
                }
            }
        }
        decoder.setOnFrameRenderedListener(listener, worker)
        decoder.start()
        started = true
    }

    private fun submit(decoder: MediaCodec, item: Pending) {
        val au = item.packet
        val data = if (au.idr) {
            val idr = AvcIdr.split(au.data)
            if (!started) start(decoder, idr)
            require(idr.sps.contentEquals(sps) && idr.pps.contentEquals(pps))
            idr.picture
        } else {
            check(started)
            au.data
        }
        if (retired) return
        val index = decoder.dequeueInputBuffer(10_000)
        if (index < 0) {
            synchronized(lock) { dropLocked() }
            return
        }
        val buffer = checkNotNull(decoder.getInputBuffer(index))
        buffer.clear()
        require(buffer.remaining() >= data.size)
        buffer.put(data)
        val ptsUs = checkNotNull(table.submit(generation, au, item.arrivalNs))
        decoder.queueInputBuffer(index, 0, data.size, ptsUs, 0)
        outstanding++
    }

    private fun drain(decoder: MediaCodec) {
        repeat(8) {
            if (retired) return
            val index = decoder.dequeueOutputBuffer(info, 0)
            when {
                index == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> checkOutput(decoder.outputFormat)
                index < 0 -> return
                else -> {
                    check((info.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM) == 0)
                    val picture = info.size > 0 && (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG) == 0
                    if (picture) {
                        checkOutput(decoder.getOutputFormat(index))
                        outstanding = maxOf(0, outstanding - 1)
                    }
                    // One timestamp for both output validation and the local decode-age metric.
                    val release = if (picture && !retired && surface.isValid) {
                        table.release(generation, info.presentationTimeUs, SystemClock.elapsedRealtimeNanos())
                    } else false
                    decoder.releaseOutputBuffer(index, release)
                }
            }
        }
    }

    private fun colorRange() = if (config.range == "full") MediaFormat.COLOR_RANGE_FULL
        else MediaFormat.COLOR_RANGE_LIMITED

    private fun checkOutput(format: MediaFormat) {
        fun int(name: String, fallback: Int) =
            if (format.containsKey(name)) format.getInteger(name) else fallback
        val w = format.getInteger(MediaFormat.KEY_WIDTH)
        val h = format.getInteger(MediaFormat.KEY_HEIGHT)
        require(w in config.visibleW..config.codedW && h in config.visibleH..config.codedH)
        require(w >= config.visibleX + config.visibleW && h >= config.visibleY + config.visibleH)
        require(int("crop-left", 0) == config.visibleX && int("crop-top", 0) == config.visibleY &&
            int("crop-right", w - 1) == config.visibleX + config.visibleW - 1 &&
            int("crop-bottom", h - 1) == config.visibleY + config.visibleH - 1)
        require(int(MediaFormat.KEY_ROTATION, 0) == 0 && int("sar-width", 1) == int("sar-height", 1))
        require(int(MediaFormat.KEY_COLOR_STANDARD, MediaFormat.COLOR_STANDARD_BT709) ==
            MediaFormat.COLOR_STANDARD_BT709 && int(MediaFormat.KEY_COLOR_RANGE, colorRange()) == colorRange() &&
            int(MediaFormat.KEY_COLOR_TRANSFER, MediaFormat.COLOR_TRANSFER_SDR_VIDEO) ==
            MediaFormat.COLOR_TRANSFER_SDR_VIDEO)
    }

    private fun fail() {
        retire()
        main.post { onFailure() }
    }

    /** Fence synchronously. Drain and free on the codec thread, ahead of
     * preparation of another generation on the same worker. */
    fun retire() {
        synchronized(lock) {
            if (retired) return
            retired = true
            dropLocked()
            // Enqueue before publishing retirement to a replacement decoder.
            worker.post(::dispose)
        }
        latest.set(null)
    }

    private fun dispose() {
        table.invalidate()
        codec?.let { decoder ->
            runCatching { decoder.setOnFrameRenderedListener(null, null) }
            if (started) {
                runCatching { decoder.flush() }
                runCatching { decoder.stop() }
            }
            runCatching { decoder.release() }
        }
        codec = null
        sps = null
        pps = null
    }

    companion object {
        private const val AVC = MediaFormat.MIMETYPE_VIDEO_AVC
        private const val MAX_MEMORY = 184320L * 384 + 3840L * 2160 * 3 / 2 + 4194304

        // Before API 29, accept only individually identified hardware components.
        private val legacyAvc = setOf(
            "omx.qcom.video.decoder.avc", "omx.mtk.video.decoder.avc",
            "omx.exynos.avc.decoder", "omx.hisi.video.decoder.avc",
        )

        private fun hardware(info: MediaCodecInfo): Boolean {
            val name = info.name.lowercase()
            if (info.isEncoder || name.startsWith("omx.google.") || name.startsWith("c2.android.") ||
                name.endsWith(".secure") || name.contains(".sw.")
            ) return false
            return if (Build.VERSION.SDK_INT >= 29) {
                info.isHardwareAccelerated && !info.isSoftwareOnly
            } else name in legacyAvc
        }

        internal interface DecodeCandidate {
            val highLevel: Int
            fun supports(w: Int, h: Int, fps: Int): Boolean
        }

        private class Candidate(val info: MediaCodecInfo, val caps: CodecCapabilities) : DecodeCandidate {
            override val highLevel = level("high")
            val certifiedSurface get() = highLevel >= 52 &&
                CodecCapabilities.COLOR_FormatSurface in caps.colorFormats

            override fun supports(w: Int, h: Int, fps: Int) = runCatching {
                caps.videoCapabilities?.areSizeAndRateSupported(w, h, fps.toDouble()) == true
            }.getOrDefault(false)

            fun level(profile: String): Int {
                val expected = when (profile) {
                    "baseline" -> CodecProfileLevel.AVCProfileBaseline
                    "main" -> CodecProfileLevel.AVCProfileMain
                    "high" -> CodecProfileLevel.AVCProfileHigh
                    else -> return 0
                }
                return caps.profileLevels.filter { it.profile == expected }.maxOfOrNull {
                    // Android AVC levels are single-bit masks from 1 to 6.2.
                    val levels = intArrayOf(10, 10, 11, 12, 13, 20, 21, 22, 30, 31, 32, 40, 41, 42, 50, 51, 52, 60, 61, 62)
                    if (Integer.bitCount(it.level) == 1)
                        levels.getOrNull(Integer.numberOfTrailingZeros(it.level)) ?: 0 else 0
                } ?: 0
            }
        }

        private fun candidates() = MediaCodecList(MediaCodecList.REGULAR_CODECS).codecInfos.mapNotNull { info ->
            runCatching {
                if (!hardware(info) || AVC !in info.supportedTypes) return@runCatching null
                val caps = info.getCapabilitiesForType(AVC)
                if (caps.isFeatureRequired(CodecCapabilities.FEATURE_SecurePlayback) ||
                    caps.isFeatureRequired(CodecCapabilities.FEATURE_TunneledPlayback) ||
                    caps.colorFormats.none {
                        it == CodecCapabilities.COLOR_FormatYUV420SemiPlanar ||
                            it == CodecCapabilities.COLOR_FormatYUV420Flexible ||
                            it == CodecCapabilities.COLOR_FormatSurface
                    }
                ) return@runCatching null
                Candidate(info, caps)
            }.getOrNull()
        }

        /** Run off the main thread. No positive hardware report, no connection. */
        fun probe(maxFps: Int): DecodeLimits? {
            if (maxFps < 30) return null
            val available = runCatching { candidates() }.getOrNull() ?: return null
            return selectDecodeLimits(available, maxFps)
        }

        fun probeControl(maxFps: Int): DecodeLimits? {
            val available = runCatching { candidates().filter { it.certifiedSurface } }.getOrNull() ?: return null
            return selectDecodeLimits(available, maxFps)
        }

        internal fun selectDecodeLimits(candidates: List<DecodeCandidate>, maxFps: Int): DecodeLimits? {
            val sizes = listOf(3840 to 2160, 2560 to 1600, 2560 to 1440, 1920 to 1088, 1280 to 720)
            for (minimum in listOf(52, 10)) {
                for ((w, h) in sizes) {
                    for (fps in listOf(60, 30)) {
                        if (fps > maxFps) continue
                        val candidate = candidates.firstOrNull {
                            it.highLevel >= minimum && it.supports(w, h, fps)
                        } ?: continue
                        return DecodeLimits(
                            verified = true, maxWidth = w, maxHeight = h, maxFps = fps,
                            maxLevel = minOf(52, candidate.highLevel), maxMemoryBytes = MAX_MEMORY,
                        )
                    }
                }
            }
            return null
        }
    }
}
