package landremote

/**
 * UI-thread gate. M1 never negotiates control or supplies a verified challenge.
 * Only a new view can recover from revocation. Wire timestamps are echoes.
 */
class InputGate(private val controlNegotiated: Boolean = false) {
    data class Binding(
        val inputEpoch: ULong,
        val sourceRevision: ULong,
        val displayRevision: ULong,
        val visibilityEpoch: ULong,
        val windowGeneration: ULong,
        val focusGeneration: ULong
    ) {
        fun valid() = inputEpoch != 0uL && sourceRevision != 0uL && displayRevision != 0uL &&
            visibilityEpoch != 0uL && windowGeneration != 0uL && focusGeneration != 0uL
    }

    // These values must come from Go's ordered Presented and consumed challenge.
    // Neither a tagged bit nor OnFrameRendered can manufacture this evidence.
    data class VerifiedChallenge(
        val binding: Binding,
        val requestSeq: ULong,
        val minimumSerial: ULong,
        val presentedSerial: ULong,
        val presentId: ULong,
        val auSeq: ULong,
        val issuedNs: Long,
        val checkedNs: Long
    )

    private var view = 0uL
    private var epoch = 0uL
    private var configId = 0L
    private var binding: Binding? = null
    private var accepted: VerifiedChallenge? = null
    private var seq = 0uL
    private var tagged = false
    private var arrival = 0L
    private var lastCheck = 0L

    fun beginView(epoch: ULong, configId: Long, binding: Binding? = null): ULong {
        revoke()
        require(epoch != 0uL && configId in 1L..0xffff_ffffL && (binding == null || binding.valid()))
        check(view != ULong.MAX_VALUE)
        view++
        this.epoch = epoch
        this.configId = configId
        this.binding = binding
        return view
    }

    fun revoke() {
        epoch = 0uL
        configId = 0L
        seq = 0uL
        accepted = null
        binding = null
        arrival = 0
        lastCheck = 0
        tagged = false
    }

    fun current(token: ULong, nowNs: Long): Boolean {
        if (token != view || epoch == 0uL) return false
        if (nowNs < lastCheck || (seq != 0uL && nowNs - arrival >= 1_500_000_000L)) {
            revoke()
            return false
        }
        lastCheck = nowNs
        return true
    }

    fun presented(token: ULong, receipt: PresentReceipt, arrivalNs: Long, nowNs: Long): Boolean {
        if (!current(token, nowNs) || receipt.epoch != epoch || receipt.configId != configId) return false
        if (!receipt.active || !receipt.shown || receipt.width <= 0 || receipt.height <= 0) {
            revoke()
            return false
        }
        if (receipt.seq <= seq || arrivalNs < arrival || arrivalNs > nowNs ||
            nowNs - arrivalNs >= 500_000_000L
        ) return false
        seq = receipt.seq
        tagged = receipt.tagged
        arrival = arrivalNs
        if (!tagged && accepted != null) {
            // Allow an initial untagged view. Loss of tags after a grant needs
            // a new binding, even if subsequent frames carry the old tag again.
            binding = null
            accepted = null
        }
        return true
    }

    fun fresh(token: ULong, nowNs: Long) =
        current(token, nowNs) && seq != 0uL && nowNs - arrival < 500_000_000L

    fun acceptChallenge(token: ULong, proof: VerifiedChallenge, nowNs: Long): Boolean {
        if (!fresh(token, nowNs) || !controlNegotiated || !tagged || binding != proof.binding ||
            seq != proof.auSeq || proof.minimumSerial == 0uL || proof.presentedSerial < proof.minimumSerial ||
            proof.requestSeq == 0uL || proof.presentId == 0uL || proof.issuedNs < 0 ||
            proof.checkedNs < maxOf(arrival, proof.issuedNs) || proof.checkedNs > nowNs ||
            nowNs - proof.checkedNs >= 100_000_000L || nowNs - proof.issuedNs >= 2_000_000_000L
        ) return false
        accepted?.let {
            if (proof.requestSeq <= it.requestSeq || proof.presentId <= it.presentId ||
                proof.presentedSerial <= it.presentedSerial || proof.auSeq <= it.auSeq
            ) return false
        }
        accepted = proof
        return true
    }

    fun mayAct(token: ULong, auSeq: ULong, nowNs: Long): Boolean {
        if (!fresh(token, nowNs) || !controlNegotiated || !tagged || seq != auSeq) return false
        val grant = accepted ?: return false
        return nowNs - grant.issuedNs < 2_000_000_000L
    }
}
