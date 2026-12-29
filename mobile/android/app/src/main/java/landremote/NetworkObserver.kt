package landremote

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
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

internal fun defaultBlockReason(
    vpn: Boolean, bypassable: Boolean?, cellular: Boolean, wifi: Boolean, blocked: Boolean?
): String = when {
    vpn && bypassable == false -> "vpn_locked"
    !vpn && cellular -> "cellular"
    !vpn && !wifi -> "unavailable"
    blocked != false -> "blocked"
    else -> ""
}

internal fun wifiBlockReason(
    vpn: Boolean, blocked: Boolean?, physical: Boolean, unmetered: Boolean,
    proxy: Boolean, name: String, privateLan: Boolean
): String = when {
    blocked != false -> "blocked"
    !physical -> if (vpn) "vpn" else "unavailable"
    vpn && !unmetered -> "metered"
    proxy -> "proxy"
    name.isBlank() || name.lowercase().let { it.contains("tun") || it.startsWith("ppp") ||
        it.startsWith("wg") || it.startsWith("rmnet") } -> "unavailable"
    !privateLan -> "no_lan_address"
    else -> ""
}

/** Passive callbacks share the main looper. Only physical Wi-Fi supplies LAN addresses. */
class NetworkObserver(context: Context, private val changed: (Path?) -> Unit) : AutoCloseable {
    private val manager = checkNotNull(context.applicationContext.getSystemService(ConnectivityManager::class.java))
    private class Observation(val network: Network) {
        var caps: NetworkCapabilities? = null
        var links: LinkProperties? = null
        var blocked: Boolean? = if (Build.VERSION.SDK_INT >= 29) null else false
    }

    private var default: Observation? = null
    @Volatile private var pendingDefault: Observation? = null
    private val wifi = linkedMapOf<Network, Observation>()
    private var closed = false
    @Volatile private var published: Path? = null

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
        private val properties: LinkProperties?,
        val vpnBypassed: Boolean = false
    ) {
        fun toNetworkConfig() = NetworkConfig(generation, interfaceName, addresses)

        // The pin remains until native drain. Only an approved VPN may be the
        // default while the sockets use a different, physical network.
        fun pinned(observer: NetworkObserver, factory: NativeFactory): NativeFactory {
            check(allowed && transport == Transport.WIFI)
            val manager = observer.manager
            return NativeFactory { stateDir, events ->
                val bound = try {
                    val active = manager.activeNetwork
                    val current = observer.published
                    val caps = manager.getNetworkCapabilities(network)
                    val routeOK = active == network || (current?.vpnBypassed == true && active != null &&
                        manager.getNetworkCapabilities(active)?.let { isVpn(it) && bypassable(it) != false } == true)
                    observer.pendingDefault == null && current?.generation == generation && routeOK &&
                        manager.getLinkProperties(network) == properties && caps != null && isWifi(caps) &&
                        caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED) == unmetered &&
                        manager.boundNetworkForProcess == null && manager.bindProcessToNetwork(network)
                } catch (_: SecurityException) {
                    false
                }
                check(bound) { "network_unavailable" }
                val delegate = try {
                    check(observer.published?.generation == generation && manager.boundNetworkForProcess == network) {
                        "network_unavailable"
                    }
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

        fun isVpn(caps: NetworkCapabilities) =
            caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) ||
                !caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)

        // Some SDKs hide VpnTransportInfo. Unknown still requires an explicit
        // per-UID Wi-Fi approval and a successful process bind.
        fun bypassable(caps: NetworkCapabilities): Boolean? {
            if (Build.VERSION.SDK_INT < 33) return null
            val info = caps.transportInfo ?: return null
            if (info.javaClass.simpleName != "VpnTransportInfo") return null
            return runCatching { info.javaClass.getMethod("isBypassable").invoke(info) as? Boolean }.getOrNull()
        }

        fun isWifi(caps: NetworkCapabilities) =
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) && !isVpn(caps) &&
                !caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) &&
                caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) &&
                caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_RESTRICTED) &&
                (Build.VERSION.SDK_INT < 28 || caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_SUSPENDED))
    }

    private fun resolve(): Path? {
        val route = default ?: return null
        val caps = route.caps ?: return null
        val vpn = isVpn(caps)
        val bypass = if (vpn) bypassable(caps) else null
        val cellular = caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)
        fun denied(reason: String) = Path(route.network, if (cellular) Transport.CELLULAR else Transport.OTHER,
            false, false, "", emptyList(), 0uL, reason, null)
        val restriction = defaultBlockReason(vpn, bypass, cellular, isWifi(caps), route.blocked)
        if (restriction.isNotEmpty()) return denied(restriction)

        // Stay on the current physical link if multiple Wi-Fi networks match.
        val candidates = if (vpn) wifi.values.sortedByDescending { it.network == published?.network }
            else listOfNotNull(wifi[route.network])
        var failure: String? = null
        for (candidate in candidates) {
            val physical = candidate.caps ?: continue
            val props = candidate.links ?: continue
            val name = props.interfaceName.orEmpty()
            val lan = eligibleAddresses(props.linkAddresses.mapNotNull { link ->
                link.address.hostAddress?.let { it to link.prefixLength }
            })
            val unmetered = physical.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED)
            val reason = wifiBlockReason(vpn, candidate.blocked, isWifi(physical), unmetered,
                props.httpProxy != null, name, lan.hasPrivateLan)
            if (reason.isEmpty()) {
                return Path(candidate.network, Transport.WIFI, unmetered, true, name, lan.addresses,
                    0uL, "", props, vpnBypassed = vpn)
            }
            if (failure == null) failure = reason
        }
        return denied(failure ?: if (vpn) "vpn" else "unavailable")
    }

    private fun publish() {
        if (closed) return
        val next = resolve()
        val previous = published
        // A change to the VPN hint alone must not retire a pinned session.
        val value = when {
            next == null -> null
            previous != null && previous.copy(generation = 0uL, vpnBypassed = next.vpnBypassed) == next ->
                previous.copy(vpnBypassed = next.vpnBypassed)
            else -> next.copy(generation = generations.incrementAndGet().toULong())
        }
        if (value == previous) return
        published = value
        changed(value)
    }

    private inner class Callback(val primary: Boolean) : ConnectivityManager.NetworkCallback() {
        private fun observation(network: Network) =
            if (primary) (pendingDefault ?: default)?.takeIf { it.network == network } else wifi[network]

        override fun onAvailable(network: Network) {
            val seen = Observation(network)
            if (primary) pendingDefault = seen else wifi[network] = seen
        }

        private fun update(seen: Observation) {
            if (primary) {
                // Stage a default handoff so interleaved Wi-Fi notifications
                // still check the live physical pin while UID status arrives.
                val caps = seen.caps ?: return
                if (seen.blocked == null && (isWifi(caps) || isVpn(caps) && bypassable(caps) != false)) return
                default = seen
                pendingDefault = null
            }
            publish()
        }

        override fun onCapabilitiesChanged(network: Network, networkCapabilities: NetworkCapabilities) {
            val seen = observation(network) ?: return
            seen.caps = networkCapabilities
            update(seen)
        }

        override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
            if (primary) return
            val seen = observation(network) ?: return
            seen.links = linkProperties
            publish()
        }

        override fun onBlockedStatusChanged(network: Network, blocked: Boolean) {
            val seen = observation(network) ?: return
            seen.blocked = blocked
            update(seen)
        }

        override fun onLost(network: Network) {
            if (observation(network) == null) return
            if (primary) {
                default = null
                pendingDefault = null
            } else wifi.remove(network)
            publish()
        }
    }

    private val defaultCallback = Callback(primary = true)
    private val wifiCallback = Callback(primary = false)

    init {
        val handler = Handler(Looper.getMainLooper())
        val request = NetworkRequest.Builder()
            .addTransportType(NetworkCapabilities.TRANSPORT_WIFI)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .build()
        manager.registerDefaultNetworkCallback(defaultCallback, handler)
        manager.registerNetworkCallback(request, wifiCallback, handler)
    }

    override fun close() {
        closed = true
        published = null
        manager.unregisterNetworkCallback(defaultCallback)
        manager.unregisterNetworkCallback(wifiCallback)
    }
}
