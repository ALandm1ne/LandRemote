package landremote

/** A PTS is a local token, never a wire timestamp or a presentation receipt. */
data class FrameGeneration(val codecGen: Long, val surfaceGen: Long, val renderGen: Long) {
    init {
        require(codecGen > 0 && surfaceGen > 0 && renderGen > 0)
    }
}

data class FrameIdentity(
    val epoch: ULong,
    val configId: Long,
    val seq: ULong,
    val rawRtp90k: Long,
    val tagged: Boolean,
    val receivedNs: Long,
    val captureNs: Long,
    val arrivalNs: Long,
) {
    // Written once before publication, using the same monotonic sample as release().
    var decodedNs: Long = 0
        internal set

    fun receipt(config: VideoConfig): PresentReceipt {
        require(epoch == config.epoch && configId == config.configId)
        return PresentReceipt(
            shown = true, active = true, tagged = tagged,
            width = config.visibleW, height = config.visibleH,
            seq = seq, captureNs = captureNs, receivedNs = receivedNs,
            epoch = epoch, configId = configId,
        )
    }
}

/**
 * Confined to the codec thread. Slots retain metadata only. The first clock
 * available to native code is the local monotonic AU callback arrival. Go
 * additionally checks its own earlier ingress time. Both wire times are echoes.
 */
class FrameTable(val strictCapacity: Boolean = false) {
    private data class Slot(
        val generation: FrameGeneration,
        val ptsUs: Long,
        val frame: FrameIdentity,
        var released: Boolean = false,
    )

    private val slots = arrayOfNulls<Slot>(64)
    private var generation: FrameGeneration? = null
    private var nextPtsUs = 0L
    private var submitted = 0uL
    private var lastRelease = 0L
    private var shown: FrameIdentity? = null

    fun reset(current: FrameGeneration) {
        invalidate()
        generation = current
    }

    fun invalidate() {
        generation = null
        slots.fill(null)
        submitted = 0uL
        lastRelease = 0
        shown = null
        // Do not recycle PTS across generations, even if a driver replays one.
    }

    fun submit(current: FrameGeneration, au: AU2Packet, arrivalNs: Long): Long? {
        if (generation != current || arrivalNs < 0 || au.seq <= submitted ||
            au.epoch == 0uL || au.configId <= 0 || nextPtsUs == Long.MAX_VALUE
        ) return null
        val token = ++nextPtsUs
        if (strictCapacity && slots[index(token)] != null) {
            invalidate()
            return null
        }
        val frame = FrameIdentity(
            au.epoch, au.configId, au.seq, au.rawRtp90k, au.tagged,
            au.receivedNs, au.captureNs, arrivalNs,
        )
        slots[index(token)] = Slot(current, token, frame)
        submitted = au.seq
        return token
    }

    private fun index(token: Long) = (token and 63L).toInt()

    private fun lookup(current: FrameGeneration, token: Long, nowNs: Long): Slot? {
        if (generation != current || expired(nowNs)) return null
        return slots[index(token)]?.takeIf {
            it.generation == current && it.ptsUs == token && fresh(it.frame.arrivalNs, nowNs)
        }
    }

    /** Register output only after checking its crop, before releaseOutputBuffer. */
    fun release(current: FrameGeneration, ptsUs: Long, nowNs: Long): Boolean {
        val slot = lookup(current, ptsUs, nowNs) ?: return false
        if (slot.released || ptsUs <= lastRelease) return false
        slot.released = true
        slot.frame.decodedNs = nowNs
        lastRelease = ptsUs
        return true
    }

    /** Join a real renderer callback to its release. UI visibility is checked separately. */
    fun consume(current: FrameGeneration, ptsUs: Long, nowNs: Long): FrameIdentity? {
        val slot = lookup(current, ptsUs, nowNs) ?: return null
        if (!slot.released) return null
        slots[index(ptsUs)] = null
        if (slot.frame.seq <= (shown?.seq ?: 0uL)) return null
        shown = slot.frame
        return slot.frame
    }

    fun current(nowNs: Long): FrameIdentity? {
        if (expired(nowNs)) return null
        return shown?.takeIf { fresh(it.arrivalNs, nowNs) }
    }

    fun expired(nowNs: Long): Boolean {
        if (generation == null) return true
        val arrival = shown?.arrivalNs ?: return false
        if (nowNs >= arrival && nowNs - arrival < REVOKE_NS) return false
        invalidate()
        return true
    }

    companion object {
        const val FRESH_NS = 500_000_000L
        const val REVOKE_NS = 1_500_000_000L
        fun fresh(arrivalNs: Long, nowNs: Long) =
            arrivalNs >= 0 && nowNs >= arrivalNs && nowNs - arrivalNs < FRESH_NS
    }
}
