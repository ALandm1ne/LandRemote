package landremote

import java.lang.ref.WeakReference
import java.util.ArrayDeque
import java.util.concurrent.Executor
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.locks.ReentrantReadWriteLock
import kotlin.concurrent.read
import kotlin.concurrent.write

interface NativeControllerBridge : AutoCloseable {
    fun request(requestJSON: String): String
    fun sendViewerFrame(frame: ByteArray)
    fun setForeground(active: Boolean)
    override fun close()
}

interface NativeEvents {
    fun onState(stateJSON: String)
    fun onVideoConfig(configJSON: String, budgetJSON: String)
    fun onVideoAU(packet: ByteArray): Int
    fun onError(code: String, message: String)
}

fun interface NativeFactory {
    fun open(stateDir: String, events: NativeEvents): NativeControllerBridge
}

/** Short-lived requests. Keep credentials out of generated data class diagnostics. */
sealed class Management {
    object ListPeers : Management()
    object GetSignalConfig : Management()
    class ConfigureSignal(val url: String, val certPin: String, val token: String) : Management()
    class ImportSignalConfig(val bundle: String, val token: String? = null) : Management()
    class UpsertPeer(val peer: PeerRecord) : Management()
    class RevokePeer(val peerId: String) : Management()
    class ConfirmPair(val peerId: String) : Management()
    class Pair(val code: String, val hostHint: String) : Management()

    internal fun encode() = when (this) {
        ListPeers -> WireCodec.listPeers()
        GetSignalConfig -> WireCodec.getSignalConfig()
        is ConfigureSignal -> WireCodec.configureSignal(url, certPin, token)
        is ImportSignalConfig -> WireCodec.importSignalConfig(bundle, token)
        is UpsertPeer -> WireCodec.upsertPeer(peer)
        is RevokePeer -> WireCodec.revokePeer(peerId)
        is ConfirmPair -> WireCodec.confirmPair(peerId)
        is Pair -> WireCodec.pair(code, hostHint)
    }
}

interface ControlPort {
    fun sendPresent3(value: Present3, arrivalNs: Long)
    fun sendMappedPointer(value: MappedPointer)
    fun sendInputEvent2(value: InputEvent2)
    fun sendWheel(id: PresentationId, dx: Int, dy: Int) {
        if (dx != 0 || dy != 0) sendInputEvent2(InputEvent2(id, kind = "wheel", wheelX = dx, wheelY = dy))
    }
    fun submitForeground(challenge: ULong, id: PresentationId, issuedNs: Long)
    fun bindTextTarget(editor: ULong, present: ULong)
    fun submitTextCommit(frozen: LocalEditor.Frozen, present: ULong)
    fun cancelTextTarget(editor: ULong)
    fun pauseInput()
    fun sendClearInput()
}

/** One instance per explicit connection or management operation. Never rebind a retired proxy. */
class ControllerClient(
    listener: Listener,
    private val ui: Executor,
    private val clock: () -> Long,
    private val factory: NativeFactory,
    private val probe: (Int) -> DecodeLimits?
) : NativeEvents, AutoCloseable, ControlPort {
    interface Listener {
        fun managed(source: ControllerClient, response: ControllerResponse)
        fun status(source: ControllerClient, status: ControllerStatus)
        fun onControlEvent(source: ControllerClient, event: ControlEvent, receivedNs: Long) = Unit
        fun configure(source: ControllerClient, config: VideoConfig, budget: DecodeBudget)
        // Called on Go's delivery thread. Only enqueue owned data here.
        fun offer(source: ControllerClient, packet: AU2Packet, arrivalNs: Long): Int
        fun failed(source: ControllerClient, code: String)
    }

    private companion object {
        // Opens, video I/O and retirement stay serial across activity replacement.
        val owner = Executors.newSingleThreadExecutor { task -> Thread(task, "controller-owner") }
        // Go can block in Pair for 15 seconds. Keep the owner free to cancel it via Close.
        val pairing = Executors.newSingleThreadExecutor { task -> Thread(task, "controller-pair") }
        var retirementFailed = false // owner thread
    }

    private val target = WeakReference(listener)
    private val closing = AtomicBoolean()
    private val started = AtomicBoolean()
    private val delivery = ReentrantReadWriteLock()
    private val pendingFrames = AtomicInteger()
    private val pendingEvents = AtomicInteger()
    private val fenced = AtomicBoolean()
    private val cleared = AtomicBoolean()
    private val pending = ArrayDeque<Work>()
    private class Work(val input: Boolean, val run: (NativeControllerBridge) -> Unit)
    private var draining = false
    // The owner tracks only successful native writes, including an in-flight press during a resize.
    private val heldKeys = linkedSetOf<Int>()
    private var heldButton: MappedPointer? = null
    private var sent: PresentationId? = null
    private var sentArrival = 0L
    @Volatile private var controlState: ControlStateEvent? = null
    @Volatile var mode = SessionMode.READ_ONLY
        private set
    private var bridge: NativeControllerBridge? = null // owner thread
    @Volatile private var current: VideoConfig? = null
    @Volatile private var approved: DecodeBudget? = null
    @Volatile private var connecting = false

    private fun dispatch(action: (Listener) -> Unit) {
        ui.execute {
            if (!closing.get()) target.get()?.let(action)
        }
    }

    private fun failure(code: String) {
        sendClearInput()
        dispatch { it.failed(this, code) }
    }

    private fun runOnOwner(action: () -> Unit) = schedule(owner, action)

    private fun schedule(executor: Executor, action: () -> Unit) {
        executor.execute {
            if (closing.get()) return@execute
            try {
                action()
            } catch (error: Exception) {
                // gomobile constructors throw before a JSON response is possible.
                failure(when (error.message) {
                    "store_locked" -> "store_locked"
                    "secret_store_unavailable" -> "secret_store_unavailable"
                    "network_unavailable" -> "network_unavailable"
                    else -> "controller_error"
                })
            } catch (_: LinkageError) {
                failure("native_unavailable")
            }
        }
    }

    fun manage(stateDir: String, command: Management) {
        check(started.compareAndSet(false, true))
        runOnOwner {
            if (retirementFailed) return@runOnOwner failure("retirement_failed")
            val request = try {
                command.encode()
            } catch (_: IllegalArgumentException) {
                return@runOnOwner failure("invalid_request")
            }
            val client = try {
                factory.open(stateDir, this)
            } catch (error: IllegalStateException) {
                if (command is Management.Pair && error.message == "network_unavailable") {
                    return@runOnOwner failure("pair_network_denied")
                }
                throw error
            }
            bridge = client
            schedule(if (command is Management.Pair) pairing else owner) {
                val result = WireCodec.decodeResponse(client.request(request))
                when {
                    !result.ok -> failure(result.error ?: "controller_error")
                    result.budget != null ||
                        (command === Management.GetSignalConfig) != (result.signal != null) ||
                        (command is Management.Pair) != (result.pairing != null) ||
                        (command === Management.ListPeers) != (result.directory != null) -> failure("invalid_response")
                    else -> dispatch { it.managed(this, result) }
                }
            }
        }
    }

    fun start(stateDir: String, peer: String, profile: String, maxFps: Int, mode: SessionMode = SessionMode.READ_ONLY) {
        check(started.compareAndSet(false, true))
        this.mode = mode
        runOnOwner {
            if (retirementFailed) return@runOnOwner failure("retirement_failed")
            val limits = probe(maxFps)
            if (limits == null || !limits.verified || limits.maxFps !in 1..maxFps) {
                return@runOnOwner failure(if (mode == SessionMode.CONTROL_DESKTOP) "uncertified_render" else "hardware_unavailable")
            }
            if (mode == SessionMode.CONTROL_DESKTOP && (limits.maxProfile < 100 || limits.maxLevel < 52)) {
                return@runOnOwner failure("uncertified_render")
            }
            if (closing.get()) return@runOnOwner
            val client = factory.open(stateDir, this)
            bridge = client
            if (closing.get()) return@runOnOwner
            client.setForeground(true)
            fun request(json: String): Boolean {
                if (closing.get()) return false
                val result = WireCodec.decodeResponse(client.request(json))
                if (!result.ok) failure(result.error ?: "controller_error")
                else if (result != ControllerResponse(true)) {
                    failure("invalid_response")
                    return false
                }
                return result.ok
            }
            if (closing.get()) return@runOnOwner
            val report = WireCodec.decodeResponse(client.request(WireCodec.setBudget(limits)))
            val budget = report.budget
            if (!report.ok || budget == null || !budget.within(limits.budget())) {
                return@runOnOwner failure("hardware_unavailable")
            }
            approved = budget
            if (!request(WireCodec.setProfile(profile))) return@runOnOwner
            val state = WireCodec.decodeStatus(client.request(WireCodec.status()))
            if (!state.ok || !state.foreground || !state.verified || !state.readOnly || state.profile != profile) {
                return@runOnOwner failure("not_ready")
            }
            if (mode == SessionMode.CONTROL_DESKTOP) {
                if (!request(WireCodec.setRenderCaps(RenderAttestationCaps(true, true)))) return@runOnOwner
            }
            connecting = true
            request(WireCodec.connect(peer, mode))
        }
    }

    override fun onState(stateJSON: String) {
        if (closing.get()) return
        val received = clock()
        val state = try {
            WireCodec.decodeState(stateJSON)
        } catch (_: IllegalArgumentException) {
            return failure("invalid_state")
        }
        if (state is ControlEvent) {
            if (!connecting || mode != SessionMode.CONTROL_DESKTOP) return
            if (state is ControlStateEvent) controlState = state
            if (state is ControlStateEvent && state.phase == "revoked" ||
                state is SourceStateEvent && state.phase != "running") sendClearInput()
            if (pendingEvents.incrementAndGet() > 64) {
                pendingEvents.decrementAndGet()
                if (!fenced.get()) failure("input_overflow")
                return
            }
            dispatch {
                pendingEvents.decrementAndGet()
                it.onControlEvent(this, state, received)
            }
            return
        }
        require(state is ControllerStatus)
        // Local management has no foreground grant. Idle can also precede Connect.
        if (!connecting || state.state == "managing") return
        if (state.state !in setOf("idle", "closing", "closed") &&
            state.readOnly != (mode == SessionMode.READ_ONLY)) return failure("mode_mismatch")
        if (!state.foreground && state.state !in setOf("idle", "closing", "closed")) return failure("not_ready")
        dispatch { it.status(this, state) }
    }

    override fun onVideoConfig(configJSON: String, budgetJSON: String) {
        if (!connecting || closing.get()) return
        try {
            val config = WireCodec.decodeVideoConfig(configJSON)
            val budget = WireCodec.decodeBudget(budgetJSON)
            require(budget.within(requireNotNull(approved)))
            current = config
            dispatch { if (current === config) it.configure(this, config, budget) }
        } catch (_: IllegalArgumentException) {
            failure("invalid_config")
        }
    }

    override fun onVideoAU(packet: ByteArray): Int {
        val arrivalNs = clock()
        val owned = packet.copyOf()
        return delivery.read {
            if (closing.get() || !connecting) return@read 2
            val config = current ?: return@read 2
            val listener = target.get() ?: return@read 2
            try {
                val au = WireCodec.decodeAU2(owned, config.maxAU)
                if (au.epoch != config.epoch || au.configId != config.configId || closing.get()) {
                    return@read 2
                }
                when (listener.offer(this, au, arrivalNs)) {
                    0 -> 0
                    1 -> 1 // M1 drops the reference chain and coalesces PLI.
                    else -> 2
                }
            } catch (_: Exception) {
                failure("invalid_video")
                2
            }
        }
    }

    override fun onError(code: String, message: String) =
        failure(if (code in setOf("control_denied", "unsupported_control")) code else "session_failed")

    fun acknowledge(ack: ConfigAck) {
        val config = current ?: return
        if (ack.epoch != config.epoch || ack.configId != config.configId) return
        runOnOwner {
            if (current === config) {
                checkNotNull(bridge).sendViewerFrame(WireCodec.configAckFrame(ack))
                if (!ack.ok) failure("invalid_config")
            }
        }
    }

    fun present(receipt: PresentReceipt, arrivalNs: Long) {
        if (mode != SessionMode.READ_ONLY) return
        val config = current ?: return
        if (receipt.epoch != config.epoch || receipt.configId != config.configId || closing.get()) return
        if (pendingFrames.incrementAndGet() > 2) {
            pendingFrames.decrementAndGet()
            return
        }
        runOnOwner {
            try {
                if (current === config && clock() - arrivalNs in 0L until 500_000_000L) {
                    checkNotNull(bridge).sendViewerFrame(WireCodec.presentFrame(receipt))
                }
            } finally {
                pendingFrames.decrementAndGet()
            }
        }
    }

    // Preserve presentation/edge order. Releases on a local fence preempt queued work.
    // A terminal fence invalidates the entire queue before returning to the caller.
    private fun enqueue(input: Boolean = false, priority: Boolean = false, run: (NativeControllerBridge) -> Unit) {
        if (mode != SessionMode.CONTROL_DESKTOP || !connecting || current == null) return
        synchronized(pending) {
            if (closing.get() || fenced.get()) return
            if (pending.size >= 48) return failure("input_overflow")
            val work = Work(input, run)
            if (priority) pending.addFirst(work) else pending.addLast(work)
            if (!draining) {
                draining = true
                runOnOwner(::drain)
            }
        }
    }

    private fun drain() {
        while (!closing.get() && !fenced.get()) {
            val work = synchronized(pending) {
                pending.pollFirst() ?: run {
                    draining = false
                    return
                }
            }
            if (!closing.get() && !fenced.get()) work.run(checkNotNull(bridge))
        }
    }

    private fun NativeControllerBridge.command(json: String) {
        val result = WireCodec.decodeResponse(request(json))
        if (result != ControllerResponse(true)) failure(result.error ?: "invalid_response")
    }

    override fun sendPresent3(value: Present3, arrivalNs: Long) {
        val config = current ?: return
        if (value.receipt.epoch != config.epoch || value.receipt.configId != config.configId) return
        enqueue { native ->
            if (current !== config || !FrameTable.fresh(arrivalNs, clock())) return@enqueue failure("presentation_expired")
            native.sendViewerFrame(WireCodec.present3Frame(value))
            sent = value.id
            sentArrival = arrivalNs
        }
    }

    private fun granted(present: ULong, text: Boolean = false): Boolean {
        val state = controlState ?: return false
        val id = sent ?: return false
        return state.phase == "active" && (!text || state.textEnabled) && state.epoch == id.geometryRevision &&
            present == id.presentId && FrameTable.fresh(sentArrival, clock()) && !fenced.get()
    }

    private fun edge(id: PresentationId, action: (NativeControllerBridge) -> Unit) {
        val at = clock()
        enqueue(input = true) {
            if (id != sent || !granted(id.presentId) || clock() - at !in 0L until 250_000_000L) {
                return@enqueue failure("control_denied")
            }
            action(it)
        }
    }

    override fun sendMappedPointer(value: MappedPointer) = edge(value.id) {
        it.sendViewerFrame(WireCodec.mappedPointerFrame(value))
        if (value.button != 0) heldButton = value.takeIf { it.down }
        else heldButton = heldButton?.copy(x = value.x, y = value.y)
    }

    override fun sendInputEvent2(value: InputEvent2) = edge(value.id) {
        it.sendViewerFrame(WireCodec.inputEvent2Frame(value))
        if (value.kind == "key") {
            if (value.down) heldKeys.add(value.code) else heldKeys.remove(value.code)
        }
    }

    override fun submitForeground(challenge: ULong, id: PresentationId, issuedNs: Long) =
        enqueue(input = true, priority = true) {
            if (sent == id && clock() - issuedNs in 0L until 100_000_000L) {
                it.command(WireCodec.submitForeground(challenge, id))
            }
        }

    override fun bindTextTarget(editor: ULong, present: ULong) = enqueue {
        if (!granted(present, text = true)) return@enqueue failure("control_denied")
        it.command(WireCodec.bindTextTarget(editor, present))
    }

    override fun submitTextCommit(frozen: LocalEditor.Frozen, present: ULong) = enqueue {
        if (!granted(present, text = true)) return@enqueue failure("control_denied")
        val bytes = frozen.takeOnce() ?: return@enqueue
        try {
            val json = WireCodec.submitBoundTextCommit(frozen.editorGeneration.toULong(), frozen.editRevision.toULong(),
                frozen.actionID.toULong(), present, bytes.decodeToString(throwOnInvalidSequence = true))
            if (!closing.get() && !fenced.get()) it.command(json)
        } finally {
            bytes.fill(0)
        }
    }

    override fun cancelTextTarget(editor: ULong) = enqueue { it.command(WireCodec.cancelTextTarget(editor)) }

    override fun pauseInput() {
        synchronized(pending) { pending.removeAll { it.input } }
        enqueue(priority = true) { native ->
            val id = sent ?: return@enqueue
            heldButton?.let { native.sendViewerFrame(WireCodec.mappedPointerFrame(it.copy(id = id, down = false))) }
            heldButton = null
            for (key in heldKeys.toList().asReversed()) {
                native.sendViewerFrame(WireCodec.inputEvent2Frame(InputEvent2(id, key, false)))
            }
            heldKeys.clear()
        }
    }

    // Go's Session.ClearInput begins terminal shutdown, including release of its held edges.
    override fun sendClearInput() {
        if (mode != SessionMode.CONTROL_DESKTOP || !fenced.compareAndSet(false, true)) return
        synchronized(pending) { pending.clear() }
        owner.execute { bridge?.let(::clearNative) }
    }

    private fun clearNative(client: NativeControllerBridge) {
        if (mode == SessionMode.CONTROL_DESKTOP && connecting && cleared.compareAndSet(false, true)) {
            runCatching { client.sendViewerFrame(WireCodec.clearInputFrame()) }
        }
    }

    override fun close() {
        if (!closing.compareAndSet(false, true)) return
        sendClearInput()
        target.clear()
        owner.execute {
            val client = bridge ?: return@execute
            clearNative(client)
            runCatching { client.setForeground(false) }
            runCatching { client.request(WireCodec.disconnect()) }
            // Drain in-flight offers off the caller's stack. Never enter Go holding a UI lock.
            delivery.write { current = null }
            runCatching { client.close() }.onFailure { retirementFailed = true }
            bridge = null
        }
    }
}

private fun DecodeBudget.within(limit: DecodeBudget) =
    maxWidth <= limit.maxWidth && maxHeight <= limit.maxHeight && maxFps <= limit.maxFps &&
        maxAU <= limit.maxAU && maxProfile <= limit.maxProfile && maxLevel <= limit.maxLevel &&
        maxDpb <= limit.maxDpb && maxRefs <= minOf(maxDpb, limit.maxRefs) &&
        maxMemoryBytes <= limit.maxMemoryBytes
