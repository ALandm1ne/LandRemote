package landremote

import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executor
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

class ControllerClientTest : ControllerClient.Listener {
    private val limits = DecodeLimits(true, 1280, 720, 30, maxMemoryBytes = 64000000L)
    private val config = VideoConfig(
        7, 9uL, "h264", "high", 31, "", "annexb", 1280, 720, 0, 0,
        1280, 720, "4:2:0", 8, "bt709", "bt709", "bt709", "limited", 4194304
    )
    private val calls = CopyOnWriteArrayList<String>()
    private val acked = CountDownLatch(1)
    private val closed = CountDownLatch(1)
    private var offered: AU2Packet? = null
    private var result = 0
    private lateinit var events: NativeEvents
    private var closeThread: Thread? = null
    private val replies = LinkedBlockingQueue<ControllerResponse>()

    private inner class Bridge(private val handler: ((JSONObject) -> String)? = null) : NativeControllerBridge {
        override fun request(requestJSON: String): String {
            val request = JSONObject(requestJSON)
            val command = request.getString("command")
            calls.add(command)
            if (handler != null && command != "disconnect") return handler(request)
            when (command) {
                "status" -> return WireCodec.encodeStatus(ControllerStatus(true, "idle", true, true, "", true))
                "set_budget" -> return """{"ok":true,"budget":${WireCodec.encodeBudget(limits.budget())}}"""
                "connect" -> events.onVideoConfig(
                    WireCodec.encodeVideoConfig(config), WireCodec.encodeBudget(limits.budget())
                )
            }
            return """{"ok":true}"""
        }

        override fun sendViewerFrame(frame: ByteArray) {
            calls.add("frame-" + ByteBuffer.wrap(frame).order(ByteOrder.LITTLE_ENDIAN).getShort(4))
            acked.countDown()
        }

        override fun setForeground(active: Boolean) {
            calls.add("foreground-" + active)
        }

        override fun close() {
            calls.add("close")
            closeThread = Thread.currentThread()
            closed.countDown()
        }
    }

    override fun configure(source: ControllerClient, config: VideoConfig, budget: DecodeBudget) {
        source.acknowledge(ConfigAck(config.configId, config.epoch, true))
    }

    override fun status(source: ControllerClient, status: ControllerStatus) = Unit

    override fun managed(source: ControllerClient, response: ControllerResponse) {
        replies.add(response)
    }

    override fun offer(source: ControllerClient, packet: AU2Packet, arrivalNs: Long): Int {
        offered = packet
        if (result == 2) source.close()
        return result
    }

    override fun failed(source: ControllerClient, code: String) {
        calls.add("failed")
        replies.add(ControllerResponse(false, code))
    }

    private fun managementClient(factory: NativeFactory) = ControllerClient(
        this, Executor { it.run() }, { 1L }, factory, { error("Management must not probe the decoder") }
    )

    private fun runCommand(command: Management, factory: NativeFactory): ControllerResponse {
        val client = managementClient(factory)
        return try {
            client.manage("test", command)
            requireNotNull(replies.poll(3, TimeUnit.SECONDS))
        } finally {
            client.close()
        }
    }

    @Test fun configurePairRenameRevokeAndList() {
        val local = "a".repeat(64)
        val host = "b".repeat(64)
        val key = java.util.Base64.getEncoder().encodeToString(ByteArray(32))
        var paired = false
        var confirmed = false
        var revoked = false
        var label = "Desktop"
        val success = """{"ok":true}"""
        val factory = NativeFactory { _, _ ->
            Bridge { request ->
                when (request.getString("command")) {
                    "configure_signal" -> {
                        check(request.getString("url") == "wss://signal.example")
                        success
                    }
                    "pair" -> {
                        check(request.getString("host_hint") == host)
                        paired = true
                        """{"ok":true,"peer_id":"$host","sas":"012345"}"""
                    }
                    "list_peers" -> {
                        val row = if (!paired) "" else
                            """{"device_id":"$host","pubkey":"$key","role":"host","paired_at":33,"label":"$label","revoked":$revoked,"revoked_epoch":2}"""
                        val pending = if (paired && !confirmed) ""","pending_sas":{"$host":"012345"}""" else ""
                        """{"ok":true,"device_id":"$local","peers":[$row]$pending}"""
                    }
                    "confirm_pair" -> {
                        check(request.getString("peer_id") == host)
                        confirmed = true
                        success
                    }
                    "upsert_peer" -> {
                        val row = request.getJSONObject("peer")
                        check(row.getString("device_id") == host && row.getString("pubkey") == key)
                        check(row.getLong("paired_at") == 33L && row.getLong("revoked_epoch") == 2L)
                        if (revoked) """{"ok":false,"error":"peer_revoked"}""" else {
                            label = row.getString("label")
                            success
                        }
                    }
                    "revoke_peer" -> {
                        check(request.getString("peer_id") == host)
                        revoked = true
                        success
                    }
                    else -> error("Unexpected request")
                }
            }
        }
        fun list() = requireNotNull(runCommand(Management.ListPeers, factory).directory).peers
        assertTrue(list().isEmpty())
        assertTrue(runCommand(Management.ConfigureSignal("wss://signal.example", "", ""), factory).ok)
        val verification = runCommand(Management.Pair("ABCD-EFGH-JKLM-NPQR", host), factory).pairing
        assertEquals("012345", verification?.sas)
        assertEquals("012345", runCommand(Management.ListPeers, factory).directory?.pendingSas?.get(host))
        assertTrue(runCommand(Management.ConfirmPair(host), factory).ok)
        assertTrue(requireNotNull(runCommand(Management.ListPeers, factory).directory).pendingSas.isEmpty())
        val peer = list().single()
        assertEquals(verification?.peerId, peer.deviceId)
        assertFalse(peer.revoked)
        val rename = Management.UpsertPeer(peer.copy(label = "Study"))
        assertTrue(runCommand(rename, factory).ok)
        assertEquals(peer.copy(label = "Study"), list().single())
        assertTrue(runCommand(Management.RevokePeer(host), factory).ok)
        assertTrue(list().single().revoked)
        assertEquals("peer_revoked", runCommand(rename, factory).error)
    }

    @Test fun importAndResetEffectiveSignal() {
        val factory = NativeFactory { _, proxy ->
            for (state in listOf("idle", "managing", "closing", "closed")) {
                proxy.onState(WireCodec.encodeStatus(ControllerStatus(true, state, true, false, "", false)))
            }
            Bridge { request ->
                when (request.getString("command")) {
                    "get_signal_config" ->
                        """{"ok":true,"signal":{"source":"builtin","url":"wss://host","cert_pin":"","has_token":true}}"""
                    "import_signal_config" -> {
                        check(request.getString("bundle") == "{}" && !request.has("token"))
                        """{"ok":true}"""
                    }
                    "configure_signal" -> {
                        check(listOf("url", "cert_pin", "token").all { request.getString(it).isEmpty() })
                        """{"ok":true}"""
                    }
                    else -> error("Unexpected request")
                }
            }
        }
        assertTrue(runCommand(Management.ImportSignalConfig("{}"), factory).ok)
        assertTrue(runCommand(Management.ConfigureSignal("", "", ""), factory).ok)
        assertEquals(SignalSummary("builtin", "wss://host", "", true),
            runCommand(Management.GetSignalConfig, factory).signal)
    }

    @Test fun unconfirmedPeerCannotStartStreaming() {
        val factory = NativeFactory { _, _ ->
            Bridge { request ->
                when (request.getString("command")) {
                    "set_budget" -> """{"ok":true,"budget":${WireCodec.encodeBudget(limits.budget())}}"""
                    "status" -> WireCodec.encodeStatus(ControllerStatus(true, "idle", true, true, "", true))
                    "connect" -> """{"ok":false,"error":"sas_unconfirmed"}"""
                    else -> """{"ok":true}"""
                }
            }
        }
        val client = ControllerClient(this, Executor { it.run() }, { 1L }, factory, { limits })
        try {
            client.start("test", "b".repeat(64), "", 30)
            assertEquals("sas_unconfirmed", replies.poll(3, TimeUnit.SECONDS)?.error)
        } finally {
            client.close()
        }
    }

    @Test fun constructorErrorsAndWrongSuccessShapesFailClosed() {
        for (message in listOf("store_locked", "secret_store_unavailable", "network_unavailable", "private diagnostic")) {
            val result = runCommand(Management.ListPeers, NativeFactory { _, _ -> throw Exception(message) })
            assertEquals(if (message == "private diagnostic") "controller_error" else message, result.error)
        }
        val empty = NativeFactory { _, _ -> Bridge { """{"ok":true}""" } }
        assertEquals("invalid_response", runCommand(Management.GetSignalConfig, empty).error)
        assertEquals("invalid_response", runCommand(Management.ListPeers, empty).error)
        assertEquals("invalid_response", runCommand(Management.Pair("ABCD-EFGH-JKLM-NPQR", ""), empty).error)
        val host = "b".repeat(64)
        val wrong = NativeFactory { _, _ -> Bridge { """{"ok":true,"peer_id":"$host","sas":"123456"}""" } }
        assertEquals("invalid_response", runCommand(Management.RevokePeer(host), wrong).error)
        assertEquals("invalid_response", runCommand(Management.GetSignalConfig, wrong).error)
        val signal = NativeFactory { _, _ -> Bridge {
            """{"ok":true,"signal":{"source":"none","url":"","cert_pin":"","has_token":false}}"""
        } }
        for (command in listOf(Management.ListPeers, Management.ConfirmPair(host), Management.ImportSignalConfig("{}"))) {
            assertEquals("invalid_response", runCommand(command, signal).error)
        }
    }

    @Test fun closingCancelsBlockedPairAndDropsItsLateResult() {
        val entered = CountDownLatch(1)
        val returned = CountDownLatch(1)
        val host = "b".repeat(64)
        val client = managementClient(NativeFactory { _, _ ->
            Bridge {
                entered.countDown()
                check(closed.await(3, TimeUnit.SECONDS))
                returned.countDown()
                """{"ok":true,"peer_id":"$host","sas":"123456"}"""
            }
        })
        client.manage("test", Management.Pair("ABCD-EFGH-JKLM-NPQR", ""))
        try {
            assertTrue(entered.await(3, TimeUnit.SECONDS))
        } finally {
            client.close()
        }
        assertTrue(returned.await(3, TimeUnit.SECONDS))
        assertNull(replies.poll(100, TimeUnit.MILLISECONDS))
    }

    @Test fun copyBeforeReturnAndNoReentrantNativeClose() {
        val client = ControllerClient(
            this, Executor { it.run() }, { 1L },
            NativeFactory { _, proxy -> events = proxy; Bridge() }, { limits }
        )
        val frame = ByteBuffer.allocate(60).order(ByteOrder.LITTLE_ENDIAN)
            .putInt(52).putShort(31).putShort(0)
            .putLong(9).putInt(7).putInt(3).putLong(1).putInt(0).putInt(0)
            .putLong(77).putLong(66).put(byteArrayOf(0, 0, 1, 0x65)).array()
        client.start("test", "paired", "", 30)
        try {
            assertTrue(acked.await(3, TimeUnit.SECONDS))
            val borrowed = frame.copyOf()
            assertEquals(0, events.onVideoAU(borrowed))
            borrowed.fill(0)
            assertArrayEquals(byteArrayOf(0, 0, 1, 0x65), offered?.data)
            result = 1
            assertEquals(1, events.onVideoAU(frame))
            result = 2
            assertEquals(2, events.onVideoAU(frame))
            assertEquals(2, events.onVideoAU(frame))
            client.close()
            assertTrue(closed.await(3, TimeUnit.SECONDS))
            assertNotSame(Thread.currentThread(), closeThread)
            assertEquals(
                listOf("foreground-true", "set_budget", "set_profile", "status", "connect",
                    "frame-32", "foreground-false", "disconnect", "close"),
                calls.toList()
            )
        } finally {
            client.close()
        }
    }
}
