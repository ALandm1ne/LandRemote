package landremote

import java.lang.ref.WeakReference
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

/** One instance per explicit connection or management operation. Never rebind a retired proxy. */
class ControllerClient(
    listener: Listener,
    private val ui: Executor,
    private val clock: () -> Long,
    private val factory: NativeFactory,
    private val probe: (Int) -> DecodeLimits?
) : NativeEvents, AutoCloseable {
    interface Listener {
        fun managed(source: ControllerClient, response: ControllerResponse)
        fun status(source: ControllerClient, status: ControllerStatus)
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
    private var bridge: NativeControllerBridge? = null // owner thread
    @Volatile private var current: VideoConfig? = null
    @Volatile private var approved: DecodeBudget? = null
    @Volatile private var connecting = false

    private fun dispatch(action: (Listener) -> Unit) {
        ui.execute {
            if (!closing.get()) target.get()?.let(action)
        }
    }

    private fun failure(code: String) = dispatch { it.failed(this, code) }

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
            val client = factory.open(stateDir, this)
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

    fun start(stateDir: String, peer: String, profile: String, maxFps: Int) {
        check(started.compareAndSet(false, true))
        runOnOwner {
            if (retirementFailed) return@runOnOwner failure("retirement_failed")
            val limits = probe(maxFps)
            if (limits == null || !limits.verified || limits.maxFps !in 1..maxFps) {
                return@runOnOwner failure("hardware_unavailable")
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
            connecting = true
            request(WireCodec.connect(peer))
        }
    }

    override fun onState(stateJSON: String) {
        if (closing.get()) return
        val state = try {
            WireCodec.decodeStatus(stateJSON)
        } catch (_: IllegalArgumentException) {
            return failure("invalid_state")
        }
        // Local management has no foreground grant. Idle can also precede Connect.
        if (!connecting || state.state == "managing") return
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

    override fun onError(code: String, message: String) = failure("session_failed")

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

    override fun close() {
        if (!closing.compareAndSet(false, true)) return
        target.clear()
        owner.execute {
            val client = bridge ?: return@execute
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
