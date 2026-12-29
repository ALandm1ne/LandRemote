package landremote

import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioTrack
import android.media.MediaCodec
import android.media.MediaFormat
import org.json.JSONObject
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference
import java.util.concurrent.locks.LockSupport

internal object OpusFormat {
    const val RATE = 48_000
    const val CHANNELS = 2
    const val MAX_PAYLOAD = 4096
    private const val FRAME_MS = 20
    const val FRAME_BYTES = RATE * FRAME_MS / 1000 * CHANNELS * 2
    // The live Go configuration carries no Ogg pre-skip or container delay.
    private const val PRE_SKIP = 0

    fun checkConfig(raw: String) {
        require(raw.length <= 512)
        val config = JSONObject(raw)
        require(config.get("codec") == "opus" && config.get("sample_rate") == RATE &&
            config.get("channels") == CHANNELS && config.get("frame_ms") == FRAME_MS)
    }

    fun csd(): List<ByteArray> {
        fun nanos(value: Long) = ByteBuffer.allocate(8).order(ByteOrder.LITTLE_ENDIAN).putLong(value).array()
        val head = ByteBuffer.allocate(19).order(ByteOrder.LITTLE_ENDIAN)
            .put("OpusHead".toByteArray(Charsets.US_ASCII))
            .put(1).put(CHANNELS.toByte()).putShort(PRE_SKIP.toShort())
            .putInt(RATE).putShort(0).put(0).array() // Unity gain, channel mapping family 0.
        return listOf(head, nanos(PRE_SKIP * 1_000_000_000L / RATE), nanos(80_000_000L))
    }
}

internal class OpusPacket(val sequence: Int, val timestamp: Long, val payload: ByteArray) {
    companion object {
        fun copyFrom(packet: ByteArray): OpusPacket? {
            if (packet.size !in 7..(6 + OpusFormat.MAX_PAYLOAD)) return null
            val header = ByteBuffer.wrap(packet).order(ByteOrder.BIG_ENDIAN)
            return OpusPacket(header.short.toInt() and 0xffff, header.int.toLong() and 0xffff_ffffL,
                packet.copyOfRange(6, packet.size))
        }
    }
}

/** Up to four 20 ms packets. The Go producer never waits for the audio driver. */
internal class OpusQueue {
    private val packets = AtomicReference(emptyList<OpusPacket>())

    fun offer(packet: OpusPacket) {
        packets.updateAndGet { it.takeLast(3) + packet }
    }

    fun poll(): OpusPacket? = packets.getAndUpdate { it.drop(1) }.firstOrNull()
}

/** Extend the 48 kHz RTP clock across wrap and discard late or duplicate packets. */
internal class OpusClock {
    private var last: OpusPacket? = null
    private var samples = 0L

    fun timeUs(packet: OpusPacket): Long? {
        last?.let {
            if ((packet.sequence - it.sequence).toShort() <= 0) return null
            val delta = (packet.timestamp - it.timestamp) and 0xffff_ffffL
            if (delta == 0L || delta > Int.MAX_VALUE) return null
            samples += delta
        }
        last = packet
        return samples * 1_000_000L / OpusFormat.RATE
    }
}

/** One worker owns both Android audio objects. Mute replaces the queue even if
 * the user unmutes before the worker wakes. A new configuration does the same. */
internal class AudioPlayer(private val onFailure: () -> Unit) : AutoCloseable {
    private class Stream(val config: String) {
        val packets = OpusQueue()
    }

    private val stream = AtomicReference<Stream?>()
    private val started = AtomicBoolean()
    private val closed = AtomicBoolean()
    @Volatile private var muted = false
    private val worker = Thread(::runPlayer, "LandRemote-Opus")

    fun onAudioConfig(configJSON: String) {
        if (closed.get()) return
        stream.set(Stream(configJSON))
        if (started.compareAndSet(false, true)) worker.start()
        LockSupport.unpark(worker)
    }

    fun onAudioPacket(packet: ByteArray) {
        val current = stream.get() ?: return
        if (closed.get() || muted) return
        current.packets.offer(OpusPacket.copyFrom(packet) ?: return)
        LockSupport.unpark(worker)
    }

    fun setMuted(muted: Boolean) {
        this.muted = muted
        if (muted) stream.updateAndGet { it?.let { old -> Stream(old.config) } }
        LockSupport.unpark(worker)
    }

    override fun close() {
        closed.set(true)
        stream.set(null)
        LockSupport.unpark(worker)
    }

    private fun active(current: Stream) = !closed.get() && !muted && current === stream.get()

    private fun runPlayer() {
        try {
            while (!closed.get()) {
                val current = stream.get()
                if (current == null || muted) {
                    LockSupport.park()
                    continue
                }
                OpusFormat.checkConfig(current.config)
                play(current)
            }
        } catch (_: Exception) {
            fail()
        } catch (_: LinkageError) {
            fail()
        } finally {
            stream.set(null)
        }
    }

    private fun fail() {
        if (closed.compareAndSet(false, true)) onFailure()
    }

    private fun createTrack(): AudioTrack {
        val pcm = AudioFormat.ENCODING_PCM_16BIT
        val stereo = AudioFormat.CHANNEL_OUT_STEREO
        val minimum = AudioTrack.getMinBufferSize(OpusFormat.RATE, stereo, pcm)
        check(minimum > 0)
        return AudioTrack.Builder()
            .setAudioAttributes(AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_MEDIA)
                .setContentType(AudioAttributes.CONTENT_TYPE_UNKNOWN).build())
            .setAudioFormat(AudioFormat.Builder().setSampleRate(OpusFormat.RATE)
                .setChannelMask(stereo).setEncoding(pcm).build())
            .setTransferMode(AudioTrack.MODE_STREAM)
            .setPerformanceMode(AudioTrack.PERFORMANCE_MODE_LOW_LATENCY)
            .setBufferSizeInBytes(maxOf(minimum, OpusFormat.FRAME_BYTES * 2))
            .build()
    }

    private fun play(current: Stream) {
        val mime = MediaFormat.MIMETYPE_AUDIO_OPUS
        val format = MediaFormat.createAudioFormat(mime, OpusFormat.RATE, OpusFormat.CHANNELS).apply {
            OpusFormat.csd().forEachIndexed { index, bytes -> setByteBuffer("csd-$index", ByteBuffer.wrap(bytes)) }
            setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, OpusFormat.MAX_PAYLOAD)
            setInteger(MediaFormat.KEY_PCM_ENCODING, AudioFormat.ENCODING_PCM_16BIT)
        }
        val codec = MediaCodec.createDecoderByType(mime)
        var track: AudioTrack? = null
        try {
            codec.configure(format, null, null, 0)
            codec.start()
            if (!active(current)) return
            val output = createTrack()
            track = output
            check(output.state == AudioTrack.STATE_INITIALIZED)
            output.play()
            val clock = OpusClock()
            val info = MediaCodec.BufferInfo()
            var pending = 0
            while (active(current)) {
                val packet = current.packets.poll()
                if (packet != null) {
                    val pts = clock.timeUs(packet)
                    if (pts != null && submit(codec, packet.payload, pts)) pending++
                }
                pending = maxOf(0, pending - drain(current, codec, info, output))
                if (packet == null) {
                    if (pending > 0) LockSupport.parkNanos(5_000_000L) else LockSupport.park()
                }
            }
        } finally {
            track?.let {
                runCatching { it.pause() }
                runCatching { it.flush() }
                runCatching { it.stop() }
                runCatching { it.release() }
            }
            runCatching { codec.stop() }
            runCatching { codec.release() }
        }
    }

    private fun submit(codec: MediaCodec, payload: ByteArray, ptsUs: Long): Boolean {
        val index = codec.dequeueInputBuffer(5_000L)
        if (index < 0) return false
        val input = checkNotNull(codec.getInputBuffer(index))
        input.clear()
        input.put(payload)
        codec.queueInputBuffer(index, 0, payload.size, ptsUs, 0)
        return true
    }

    private fun drain(current: Stream, codec: MediaCodec, info: MediaCodec.BufferInfo, output: AudioTrack): Int {
        var frames = 0
        while (active(current)) {
            val index = codec.dequeueOutputBuffer(info, 0)
            if (index == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED) {
                val format = codec.outputFormat
                check(format.getInteger(MediaFormat.KEY_SAMPLE_RATE) == OpusFormat.RATE &&
                    format.getInteger(MediaFormat.KEY_CHANNEL_COUNT) == OpusFormat.CHANNELS &&
                    (!format.containsKey(MediaFormat.KEY_PCM_ENCODING) ||
                        format.getInteger(MediaFormat.KEY_PCM_ENCODING) == AudioFormat.ENCODING_PCM_16BIT))
                continue
            }
            if (index < 0) break
            try {
                if (info.size > 0 && (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG) == 0 && active(current)) {
                    val pcm = checkNotNull(codec.getOutputBuffer(index))
                    pcm.limit(info.offset + info.size)
                    pcm.position(info.offset)
                    // Drop an unwritable tail under pressure instead of delaying later packets.
                    check(output.write(pcm, info.size, AudioTrack.WRITE_NON_BLOCKING) >= 0)
                    frames++
                }
            } finally {
                codec.releaseOutputBuffer(index, false)
            }
        }
        return frames
    }
}
