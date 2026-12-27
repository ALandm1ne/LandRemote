package landremote

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.SystemClock

/** Observe a single default network. No background requests or cellular retries. */
class NetworkObserver(context: Context, private val changed: (Path?) -> Unit) : AutoCloseable {
    private val manager = checkNotNull(context.applicationContext.getSystemService(ConnectivityManager::class.java))
    private var active: Network? = null
    private var capabilities: NetworkCapabilities? = null
    private var links: LinkProperties? = null
    private var blocked: Boolean? = null
    private var closed = false
    private var published: Path? = null

    enum class Transport { WIFI, CELLULAR, OTHER }

    data class Path(
        val network: Network,
        val transport: Transport,
        val unmetered: Boolean,
        val allowed: Boolean,
        private val properties: LinkProperties
    ) {
        // This single-client process stays pinned through native drain. Losing this network
        // must break sockets. A new default route requires a fresh user action.
        fun pinned(manager: ConnectivityManager, factory: NativeFactory): NativeFactory {
            check(allowed && transport == Transport.WIFI)
            return NativeFactory { stateDir, events ->
                check(manager.activeNetwork == network && manager.getLinkProperties(network) == properties)
                val caps = checkNotNull(manager.getNetworkCapabilities(network))
                check(isWifi(caps) && caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED) == unmetered)
                check(manager.boundNetworkForProcess == null && manager.bindProcessToNetwork(network))
                try {
                    val delegate = factory.open(stateDir, events)
                    object : NativeControllerBridge by delegate {
                        override fun close() {
                            // M1 Close can return before its callback drain. The owner has
                            // requested disconnect. Keep the original network through BYE.
                            try {
                                val start = SystemClock.elapsedRealtime()
                                while (true) {
                                    val state = WireCodec.decodeStatus(delegate.request(WireCodec.status()))
                                    // Fail closed before M1's two-second worker join timeout.
                                    check(SystemClock.elapsedRealtime() - start in 0L until 1_800L)
                                    if (state.state == "idle" && !state.foreground) break
                                    SystemClock.sleep(20)
                                }
                            } finally {
                                delegate.close()
                            }
                            // On an ambiguous close leave the pin intact. ControllerClient
                            // fences subsequent attempts until the process is restarted.
                            check(manager.bindProcessToNetwork(null))
                        }
                    }
                } catch (error: Throwable) {
                    manager.bindProcessToNetwork(null)
                    throw error
                }
            }
        }

        override fun toString() = transport.name
    }

    private companion object {
        fun isWifi(caps: NetworkCapabilities) =
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) &&
                !caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) &&
                !caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) &&
                caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN) &&
                caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_RESTRICTED) &&
                (Build.VERSION.SDK_INT < 28 || caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_SUSPENDED))
    }

    private fun publish() {
        if (closed) return
        val network = active
        val caps = capabilities
        val props = links
        val next = if (network == null || caps == null || props == null || blocked == null) null else {
            val transport = when {
                caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> Transport.CELLULAR
                caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> Transport.WIFI
                else -> Transport.OTHER
            }
            val allowed = blocked == false && isWifi(caps) && props.httpProxy == null &&
                !props.interfaceName.isNullOrBlank() && props.linkAddresses.isNotEmpty()
            Path(network, transport, caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED), allowed, props)
        }
        if (published != next) {
            published = next
            changed(next)
        }
    }

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            active = network
            capabilities = null
            links = null
            // Android 10 introduced per-UID blocked status callbacks.
            blocked = if (Build.VERSION.SDK_INT >= 29) null else false
            publish()
        }

        override fun onCapabilitiesChanged(network: Network, networkCapabilities: NetworkCapabilities) {
            if (active != network) return
            capabilities = networkCapabilities
            publish()
        }

        override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
            if (active != network) return
            links = linkProperties
            publish()
        }

        override fun onBlockedStatusChanged(network: Network, blocked: Boolean) {
            if (active != network) return
            this@NetworkObserver.blocked = blocked
            publish()
        }

        override fun onLost(network: Network) {
            if (active == network) {
                active = null
                publish()
            }
        }
    }

    init {
        manager.registerDefaultNetworkCallback(callback, Handler(Looper.getMainLooper()))
    }

    override fun close() {
        closed = true
        manager.unregisterNetworkCallback(callback)
    }
}
