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
import java.net.InetAddress
import java.util.concurrent.atomic.AtomicLong

internal data class LanAddresses(val addresses: List<String>, val hasPrivateLan: Boolean)

internal fun eligibleAddresses(links: List<Pair<String, Int>>): LanAddresses {
    val candidates = links.mapNotNull { (host, prefix) ->
        val literal = host.substringBefore('%')
        val v6 = ':' in literal
        if (prefix !in 0..(if (v6) 128 else 32)) return@mapNotNull null
        // Accept only numeric literals, never a name that could trigger DNS.
        if (v6) {
            if (literal.any { it !in "0123456789abcdefABCDEF:." }) return@mapNotNull null
        } else {
            val octets = literal.split('.')
            if (octets.size != 4 || octets.any {
                    val value = it.toIntOrNull() ?: -1
                    value !in 0..255 || value.toString() != it
                }) return@mapNotNull null
        }
        val ip = runCatching { InetAddress.getByName(literal) }.getOrNull() ?: return@mapNotNull null
        val bytes = ip.address
        // Mapped IPv6 literals can be returned as Inet4Address by the JVM.
        if (v6 && bytes.size != 16 || ip.isLinkLocalAddress || ip.isLoopbackAddress ||
            ip.isAnyLocalAddress || ip.isMulticastAddress) return@mapNotNull null
        // Like Go's ValidExternalAddress, exclude broadcast and the proxy TUN range.
        if (!v6 && (bytes.all { it == (-1).toByte() } ||
                (bytes[0].toInt() and 255) == 198 && (bytes[1].toInt() and 255) in 18..19)) return@mapNotNull null
        ip to "$literal/$prefix"
    }.distinctBy { it.first }.sortedBy { it.first.address.size }.take(16)
    val privateLan = candidates.any { (ip, _) ->
        val bytes = ip.address
        if (bytes.size == 4) ip.isSiteLocalAddress else (bytes[0].toInt() and 0xfe) == 0xfc
    }
    return LanAddresses(candidates.map { it.second }, privateLan)
}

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
        val interfaceName: String,
        val addresses: List<String>,
        val generation: ULong,
        val blockReason: String,
        private val properties: LinkProperties
    ) {
        fun toNetworkConfig() = NetworkConfig(generation, interfaceName, addresses)

        // This single-client process stays pinned through native drain. Losing this network
        // must break sockets. A new default route requires a fresh user action.
        fun pinned(manager: ConnectivityManager, factory: NativeFactory): NativeFactory {
            check(allowed && transport == Transport.WIFI)
            return NativeFactory { stateDir, events ->
                val caps = manager.getNetworkCapabilities(network)
                check(manager.activeNetwork == network && manager.getLinkProperties(network) == properties &&
                    caps != null && isWifi(caps) &&
                    caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED) == unmetered &&
                    manager.boundNetworkForProcess == null && manager.bindProcessToNetwork(network)
                ) { "network_unavailable" }
                val delegate = try {
                    factory.open(stateDir, events)
                } catch (error: Throwable) {
                    manager.bindProcessToNetwork(null)
                    throw error
                }
                try {
                    val reply = WireCodec.decodeResponse(delegate.request(WireCodec.setNetwork(toNetworkConfig())))
                    check(reply.ok && reply == ControllerResponse(true))
                } catch (error: Throwable) {
                    runCatching { delegate.close() }
                    manager.bindProcessToNetwork(null)
                    throw IllegalStateException("network_unavailable", error)
                }
                object : NativeControllerBridge by delegate {
                    override fun close() {
                        // Close cancels Pair. Only a fully drained client can release the process pin.
                        delegate.close()
                        val start = SystemClock.elapsedRealtime()
                        while (true) {
                            val state = WireCodec.decodeStatus(delegate.request(WireCodec.status()))
                            check(SystemClock.elapsedRealtime() - start in 0L until 2_500L)
                            if (state.state == "closed") break
                            SystemClock.sleep(20)
                        }
                        check(manager.bindProcessToNetwork(null))
                    }
                }
            }
        }

        override fun toString() = transport.name
    }

    private companion object {
        private val generations = AtomicLong(0)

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
            val interfaceName = props.interfaceName.orEmpty()
            val lan = eligibleAddresses(props.linkAddresses.mapNotNull { link ->
                link.address.hostAddress?.let { it to link.prefixLength }
            })
            val reason = when {
                blocked != false -> "blocked"
                caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) ||
                    !caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN) -> "vpn"
                transport == Transport.CELLULAR -> "cellular"
                !isWifi(caps) -> "unavailable"
                props.httpProxy != null -> "proxy"
                interfaceName.isBlank() || lan.addresses.isEmpty() || !lan.hasPrivateLan -> "no_lan_address"
                else -> ""
            }
            Path(network, transport, caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED),
                reason.isEmpty(), interfaceName, lan.addresses, published?.generation ?: 0uL, reason, props)
        }
        if (published != next) {
            published = next?.copy(generation = generations.incrementAndGet().toULong())
            changed(published)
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
