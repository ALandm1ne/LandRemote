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
    @Test fun boundAarExportsAudioEventsWithGomobileJavaNames() {
        org.junit.Assume.assumeTrue("Requires controller.aar", java.lang.Boolean.getBoolean("controllerBound"))
        // Loading without initialization keeps libgojni off the build machine.
        val loader = javaClass.classLoader
        val client = Class.forName("controller.Client", false, loader)
        val audio = Class.forName("controller.AudioEvents", false, loader)
        assertTrue(audio.isInterface)
        assertEquals(Void.TYPE, client.getMethod("setAudioEvents", audio).returnType)
        assertEquals(Void.TYPE, audio.getMethod("onAudioConfig", String::class.java).returnType)
        assertEquals(Void.TYPE, audio.getMethod("onAudioPacket", ByteArray::class.java).returnType)
    }

    private val limits = DecodeLimits(true, 1280, 720, 30, maxMemoryBytes = 64000000L)
    private val config = VideoConfig(
        7, 9uL, "h264", "high", 31, "", "annexb", 1280, 720, 0, 0,
        1280, 720, "4:2:0", 8, "bt709", "bt709", "bt709", "limited", 4194304
    )
    private val calls = CopyOnWriteArrayList<String>()
    private val requests = CopyOnWriteArrayList<String>()
    private val samples = LinkedBlockingQueue<SessionNetworkStats>()
    private val displays = LinkedBlockingQueue<DisplayStateSnapshot>()
    private val settingErrors = LinkedBlockingQueue<String>()
    private val statsReply = """{"ok":true,"active":true,"duration_ms":4200,"rtt_ms":12,"rx_bitrate_bps":8250000,
        "loss_pct":0.25,"rx_fps":29.5,"effective_fps_cap":30,"max_fps_for_res":60,"h264_level":52,
        "capture_path":"dxgi-vp","codec":"h264","transport_path":"LAN","target_bitrate_mbps":14,
        "requested_fps_cap":30,"audio_enabled":true,"audio_active":true,"audio_muted":false}"""
    private val displayReply = """{"ok":true,"available":true,"super_screen_active":false,"sudovda_installed":true,
        "current_width":1920,"current_height":1080,"current_hz":60,"current_dpi":125,"recommended_dpi":125,
        "modes":[],"dpi_options":[100,125],"orientation":"landscape","switching":false,
        "encoded_width":1280,"encoded_height":720,"user_pinned_dpi":0,"cutout_avoidance":false,
        "mobile_safe_area":{"left":0,"top":0,"right":0,"bottom":0},"remembered":false}"""
    private val acked = CountDownLatch(1)
    private val closed = CountDownLatch(1)
    private val presented = CountDownLatch(1)
    private val written = CountDownLatch(2)
    private val inputFrames = CopyOnWriteArrayList<String>()
    private val bindRequested = CountDownLatch(1)
    private var blockPresent: CountDownLatch? = null
    private var offered: AU2Packet? = null
    private var result = 0
    private lateinit var events: NativeEvents
    private var closeThread: Thread? = null
    private val controls = LinkedBlockingQueue<ControlEvent>()
    override fun onControlEvent(source: ControllerClient, event: ControlEvent, receivedNs: Long) {
        controls.add(event)
    }
    private val replies = LinkedBlockingQueue<ControllerResponse>()
    override fun onStats(source: ControllerClient, stats: SessionNetworkStats?) {
        if (stats != null) samples.add(stats)
    }
    override fun onDisplay(source: ControllerClient, display: DisplayStateSnapshot) {
        displays.add(display)
    }
    override fun onSettingError(source: ControllerClient, setting: String, error: String) {
        settingErrors.add("$setting/$error")
    }

    private inner class Bridge(private val handler: ((JSONObject) -> String)? = null) : NativeControllerBridge {
        override fun request(requestJSON: String): String {
            requests.add(requestJSON)
            val request = JSONObject(requestJSON)
            val command = request.getString("command")
            calls.add(command)
            if (command == "bind_text_target") bindRequested.countDown()
            if (handler != null && command != "disconnect") return handler(request)
            when (command) {
                "set_audio" -> return """{"ok":true,"enabled":true,"muted":${request.getBoolean("muted")}}"""
                "set_media_prefs" -> return """{"ok":true,"target_bitrate_mbps":14,"requested_fps_cap":30}"""
                "stats" -> return statsReply
                "get_display_state" -> return displayReply
                "set_super_screen" -> return """{"ok":false,"error":"display_unavailable"}"""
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
            when (frame[4].toInt()) {
                37 -> {
                    presented.countDown()
                    blockPresent?.await(3, TimeUnit.SECONDS)
                }
                56 -> written.countDown()
                60 -> {
                    inputFrames.add(frame.decodeToString(8))
                    written.countDown()
                }
            }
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

    @Test fun statusProbeNeverConnectsAndOnlyAcceptsAStatusReply() {
        val host = "b".repeat(64)
        val statuses = NativeFactory { _, _ -> Bridge {
            """{"ok":true,"statuses":[{"peer_id":"$host","state":"online","desktop_state":"",
                "control_mode":"","app_version":"","updated_at":0}],"retryable":true}"""
        } }
        val response = runCommand(Management.ProbePeerStatuses, statuses)
        assertEquals(listOf(PeerStatus(host, "online")), response.statuses)
        assertTrue(response.retryable)
        assertTrue(closed.await(3, TimeUnit.SECONDS))
        assertEquals(listOf("probe_peer_statuses", "foreground-false", "disconnect", "close"), calls.toList())
        assertEquals("invalid_response", runCommand(Management.ListPeers, statuses).error)
        assertEquals("invalid_response", runCommand(Management.RevokePeer(host), statuses).error)
        val empty = NativeFactory { _, _ -> Bridge { """{"ok":true}""" } }
        assertEquals("invalid_response", runCommand(Management.ProbePeerStatuses, empty).error)
        val legacy = NativeFactory { _, _ -> Bridge { """{"ok":true,"statuses":[]}""" } }
        assertEquals("invalid_response", runCommand(Management.ProbePeerStatuses, legacy).error)
        val complete = NativeFactory { _, _ -> Bridge { """{"ok":true,"statuses":[],"retryable":false}""" } }
        assertEquals(ControllerResponse(true, statuses = emptyList()), runCommand(Management.ProbePeerStatuses, complete))
    }

    @Test fun clearDisplayMemoryIsPeerScopedAndNeverStartsVideo() {
        val host = "b".repeat(64)
        val success = NativeFactory { _, _ -> Bridge { """{"ok":true}""" } }
        assertTrue(runCommand(Management.ClearDisplayMemory(host), success).ok)
        assertTrue(closed.await(3, TimeUnit.SECONDS))
        assertEquals(WireCodec.setDisplayEnabled(false, host), requests.first())
        assertFalse("connect" in calls || "set_super_screen" in calls)
        assertEquals("invalid_request", runCommand(Management.ClearDisplayMemory(""), success).error)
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

    @Test fun pairingDiagnosticsSurviveTheBridge() {
        val pair = Management.Pair("ABCD-EFGH-JKLM-NPQR", "")
        for (code in listOf("pair_auth_failed", "pair_tls_failed", "pair_timeout",
            "pair_code_invalid", "pair_network_denied", "pair_failed")) {
            val factory = NativeFactory { _, _ -> Bridge { """{"ok":false,"error":"$code"}""" } }
            assertEquals(code, runCommand(pair, factory).error)
        }
        val denied = NativeFactory { _, _ -> error("network_unavailable") }
        assertEquals("pair_network_denied", runCommand(pair, denied).error)
    }

    @Test fun closingCancelsBlockedPairAndDropsItsLateResult() {
        assertCloseCancels(Management.Pair("ABCD-EFGH-JKLM-NPQR", ""),
            """{"ok":true,"peer_id":"${"b".repeat(64)}","sas":"123456"}""")
    }

    @Test fun closingCancelsBlockedProbeAndDropsItsLateResult() {
        assertCloseCancels(Management.ProbePeerStatuses, """{"ok":true,"statuses":[],"retryable":false}""")
    }

    private fun assertCloseCancels(command: Management, lateReply: String) {
        val entered = CountDownLatch(1)
        val returned = CountDownLatch(1)
        val client = managementClient(NativeFactory { _, _ ->
            Bridge {
                entered.countDown()
                check(closed.await(3, TimeUnit.SECONDS))
                returned.countDown()
                lateReply
            }
        })
        client.manage("test", command)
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
                listOf("foreground-true", "set_budget", "set_profile", "status", "set_audio", "connect",
                    "frame-32", "foreground-false", "disconnect", "close"),
                calls.toList()
            )
        } finally {
            client.close()
        }
    }

    private fun viewer() = ControllerClient(this, Executor { it.run() }, { 1L },
        NativeFactory { _, proxy -> events = proxy; Bridge() }, { limits })

    private val id = PresentationId(1uL, 2uL, 3uL, 9uL, 5uL, 6uL, 7uL, 8uL)
    private val activeEvent = """{"event":"control_state","epoch":"9","phase":"active","textEnabled":true}"""

    @Test fun readOnlyNeverEnqueuesControl() {
        val client = viewer()
        client.start("test", "a".repeat(64), "", 30)
        assertTrue(acked.await(3, TimeUnit.SECONDS))
        events.onState(activeEvent)
        events.onState(displayReply.dropLast(1) + ""","event":"display_state"}""")
        client.getDisplayState()
        client.restoreDisplay()
        client.setSuperScreen(SuperScreenRequest(width = 1920, height = 1080))
        client.sendInputEvent2(InputEvent2(id, 5, true))
        client.sendWheel(id, 120, -120)
        client.sendMappedPointer(MappedPointer(id, 0, 0, 1, true))
        client.bindTextTarget(1uL, 1uL)
        client.sendClearInput()
        client.close()
        assertTrue(closed.await(3, TimeUnit.SECONDS))
        assertTrue(controls.isEmpty())
        assertTrue(displays.isEmpty())
        assertTrue(calls.none { "display" in it || it == "set_super_screen" })
        assertEquals(listOf("frame-32"), calls.filter { it.startsWith("frame-") })
        assertFalse("set_render_caps" in calls || "bind_text_target" in calls)
    }

    @Test fun controlNegotiatesBeforeConnectAndFencesBeforeClose() {
        val client = viewer()
        client.start("test", "a".repeat(64), "", 30, SessionMode.CONTROL_DESKTOP)
        assertTrue(acked.await(3, TimeUnit.SECONDS))
        assertTrue(calls.indexOf("set_render_caps") in 0 until calls.indexOf("connect"))
        assertTrue(WireCodec.setDisplayEnabled(true) in requests)
        assertFalse("set_super_screen" in calls)
        events.onState(activeEvent)
        assertEquals(ControlStateEvent(9uL, "active", true), controls.poll(1, TimeUnit.SECONDS))
        client.present(PresentReceipt(true, true, true, 1280, 720, 8uL, 0, 0, 9uL, 7), 1)
        client.sendClearInput()
        client.sendInputEvent2(InputEvent2(id, 4, true))
        client.sendWheel(id, 0, 120)
        client.close()
        assertTrue(closed.await(3, TimeUnit.SECONDS))
        assertEquals(listOf("frame-32", "frame-5"), calls.filter { it.startsWith("frame-") })
        assertTrue(calls.indexOf("frame-5") < calls.indexOf("foreground-false"))
    }

    @Test fun thermalDownshiftAndMuteAreLivePartialUpdatesWithoutDisconnect() {
        val client = ControllerClient(this, Executor { it.run() }, { 1L },
            NativeFactory { _, proxy -> events = proxy; Bridge() }, { limits.copy(maxFps = 60) })
        try {
            client.start("test", "a".repeat(64), "", 60, audioEnabled = false)
            assertTrue(acked.await(3, TimeUnit.SECONDS))
            assertTrue(requests.indexOf(WireCodec.setAudio(true, true)) in 0 until calls.indexOf("connect"))
            client.setMediaPrefs(targetBitrateMbps = 14)
            client.setMediaPrefs(maxFps = ThermalBudget.mediaCap(60, 30))
            client.setAudio(muted = false)
            client.pollStats()
            val stats = checkNotNull(samples.poll(3, TimeUnit.SECONDS))
            assertTrue(stats.audioActive)
            assertEquals(30, stats.effectiveFpsCap)
            assertEquals(0.25, stats.lossPct, 0.0)
            assertEquals(listOf(WireCodec.setMediaPrefs(14), WireCodec.setMediaPrefs(maxFps = 30)),
                requests.filter { it.contains("set_media_prefs") })
            assertTrue(WireCodec.setAudio(muted = false) in requests)
            assertEquals(1, calls.count { it == "connect" })
            assertTrue(calls.none { it == "failed" || it == "disconnect" || it == "frame-5" })
            assertTrue(settingErrors.isEmpty())
            assertEquals(30, ThermalBudget.mediaCap(0, 30))
            assertEquals(0, ThermalBudget.mediaCap(0, 60))
            assertEquals(30, ThermalBudget.mediaCap(30, 60))
            assertEquals(60, ThermalBudget.mediaCap(60, 60))
            assertThrows(IllegalArgumentException::class.java) { ThermalBudget.mediaCap(0, 0) }
        } finally {
            client.close()
        }
        assertTrue(closed.await(3, TimeUnit.SECONDS))
        client.pollStats()
        events.onAudioPacket(ByteArray(7))
        assertEquals(1, calls.count { it == "stats" })
    }

    @Test fun audioRegistrationFailureLeavesVideoAndStatsAvailable() {
        val client = ControllerClient(this, Executor { it.run() }, { 1L },
            NativeFactory { _, proxy ->
                events = proxy
                proxy.onAudioUnavailable()
                Bridge()
            }, { limits })
        try {
            client.start("test", "a".repeat(64), "", 30)
            assertTrue(acked.await(3, TimeUnit.SECONDS))
            assertEquals("audio/playback_failed", settingErrors.poll(1, TimeUnit.SECONDS))
            client.setAudio(muted = false)
            client.pollStats()
            assertNotNull(samples.poll(3, TimeUnit.SECONDS))
            assertFalse("set_audio" in calls || "failed" in calls || "disconnect" in calls)
        } finally {
            client.close()
        }
    }

    @Test fun optedInDesktopNegotiatesBeforeConnectAndDisplayFailuresStayLocal() {
        val client = viewer()
        val peer = "a".repeat(64)
        try {
            client.start("test", peer, "", 30, SessionMode.CONTROL_DESKTOP, displayEnabled = true)
            assertTrue(acked.await(3, TimeUnit.SECONDS))
            assertTrue(requests.indexOf(WireCodec.setDisplayEnabled(true, peer)) in 0 until calls.indexOf("connect"))
            assertFalse("set_super_screen" in calls)
            events.onState(displayReply.dropLast(1) + ""","event":"display_state"}""")
            assertEquals(1920, displays.poll(1, TimeUnit.SECONDS)?.currentWidth)
            assertTrue(controls.isEmpty())
            client.setSuperScreen(SuperScreenRequest(width = 1260, height = 2800, remember = true))
            assertEquals("display/display_unavailable", settingErrors.poll(3, TimeUnit.SECONDS))
            assertTrue(checkNotNull(displays.poll(3, TimeUnit.SECONDS)).available)
            client.restoreDisplay()
            assertNotNull(displays.poll(3, TimeUnit.SECONDS))
            assertTrue("restore_display" in calls)
            assertFalse("failed" in calls || "frame-5" in calls || "disconnect" in calls)
        } finally {
            client.close()
        }
    }

    @Test fun switchDropsQueuedEdgesAndAcceptsTheNextConfigEvenWhenSizeIsUnchanged() {
        val blocked = CountDownLatch(1)
        blockPresent = blocked
        val client = desktop()
        try {
            client.sendWheel(id, 0, 120)
            client.bindTextTarget(1uL, id.presentId)
            client.cancelTextTarget(1uL)
            events.onState(activeEvent.replace("active", "display_switching"))
            client.pauseInput()
            client.sendInputEvent2(InputEvent2(id, 4, true))
            events.onState(activeEvent.replace("active", "waiting_visible_frame"))
            events.onVideoConfig(WireCodec.encodeVideoConfig(config.copy(configId = 8)),
                WireCodec.encodeBudget(limits.budget()))
            client.pollStats()
            blocked.countDown()
            assertNotNull(samples.poll(3, TimeUnit.SECONDS))
            assertTrue(inputFrames.isEmpty())
            assertFalse("bind_text_target" in calls || "cancel_text_target" in calls)
            assertEquals(2, calls.count { it == "frame-32" })
            assertFalse("frame-5" in calls || "failed" in calls)
        } finally {
            blocked.countDown()
            client.close()
        }
    }

    @Test fun imeResizePreservesPendingTextWorkOnTheSameDisplay() {
        val blocked = CountDownLatch(1)
        blockPresent = blocked
        val client = desktop()
        try {
            client.bindTextTarget(1uL, id.presentId)
            client.pauseInput()
            blocked.countDown()
            assertTrue(bindRequested.await(3, TimeUnit.SECONDS))
            assertFalse("frame-5" in calls || "failed" in calls)
        } finally {
            blocked.countDown()
            client.close()
        }
    }

    @Test fun uncertifiedHardwareCannotRequestControl() {
        val client = ControllerClient(this, Executor { it.run() }, { 1L },
            NativeFactory { _, proxy -> events = proxy; Bridge() }, { limits.copy(maxLevel = 51) })
        client.start("test", "a".repeat(64), "", 30, SessionMode.CONTROL_DESKTOP)
        try {
            assertEquals("uncertified_render", replies.poll(3, TimeUnit.SECONDS)?.error)
            assertFalse("connect" in calls || "set_render_caps" in calls)
        } finally {
            client.close()
        }
    }

    private fun desktop(): ControllerClient {
        val client = viewer()
        client.start("test", "a".repeat(64), "", 30, SessionMode.CONTROL_DESKTOP)
        assertTrue(acked.await(3, TimeUnit.SECONDS))
        events.onState(activeEvent)
        client.sendPresent3(Present3(PresentReceipt(true, true, true, 1280, 720, 8uL, 0, 0, 9uL, 7), id), 1L)
        assertTrue(presented.await(3, TimeUnit.SECONDS))
        return client
    }

    @Test fun localPauseReleasesNativeHoldersWithoutClosingSession() {
        val client = desktop()
        try {
            client.sendInputEvent2(InputEvent2(id, 0xe0, true))
            client.sendMappedPointer(MappedPointer(id, 20, 40, 1, true))
            assertTrue(written.await(3, TimeUnit.SECONDS))
            client.pauseInput()
            client.bindTextTarget(1uL, 1uL)
            assertTrue(bindRequested.await(3, TimeUnit.SECONDS))
            assertEquals(listOf("frame-32", "frame-37", "frame-60", "frame-56", "frame-56", "frame-60"),
                calls.filter { it.startsWith("frame-") })
        } finally {
            client.close()
        }
    }

    @Test fun wheelIsOrderedWithKeysAndNeedsNoReleaseOnPause() {
        val client = desktop()
        try {
            val ctrl = InputEvent2(id, 0xe0, true)
            client.sendInputEvent2(ctrl)
            client.sendWheel(id, 0, 0)
            client.sendWheel(id, -25, 90)
            assertTrue(written.await(3, TimeUnit.SECONDS))
            client.pauseInput()
            client.bindTextTarget(1uL, 1uL)
            assertTrue(bindRequested.await(3, TimeUnit.SECONDS))
            val expected = listOf(ctrl, InputEvent2(id, kind = "wheel", wheelX = -25, wheelY = 90),
                ctrl.copy(down = false))
            assertEquals(expected.map(WireCodec::encodeInputEvent2), inputFrames.toList())
            assertFalse("frame-5" in calls)
        } finally {
            client.close()
        }
    }

    @Test fun localPauseDiscardsQueuedScrollBeforeResumingOnFreshPresentation() {
        val blocked = CountDownLatch(1)
        blockPresent = blocked
        val client = desktop()
        try {
            client.sendWheel(id, 0, -120)
            client.pauseInput()
            val next = id.copy(presentId = 2uL, auSeq = 9uL)
            val receipt = PresentReceipt(true, true, true, 1280, 720, 9uL, 0, 0, 9uL, 7)
            client.sendPresent3(Present3(receipt, next), 1L)
            client.sendWheel(next, 120, 0)
            client.bindTextTarget(1uL, next.presentId)
            blocked.countDown()
            assertTrue(bindRequested.await(3, TimeUnit.SECONDS))
            val expected = InputEvent2(next, kind = "wheel", wheelX = 120)
            assertEquals(listOf(WireCodec.encodeInputEvent2(expected)), inputFrames.toList())
            assertFalse("frame-5" in calls)
        } finally {
            blocked.countDown()
            client.close()
        }
    }

    @Test fun staleWheelPresentationIsNeverForwarded() {
        val client = desktop()
        try {
            client.sendWheel(id.copy(presentId = 2uL), -1, 0)
            assertEquals("control_denied", replies.poll(3, TimeUnit.SECONDS)?.error)
            assertTrue(inputFrames.isEmpty())
        } finally {
            client.close()
        }
    }

    @Test fun queueOverflowDropsAllPendingEdgesAndClearsOnce() {
        val blocked = CountDownLatch(1)
        blockPresent = blocked
        val client = desktop()
        try {
            repeat(60) { client.sendMappedPointer(MappedPointer(id, it, 0, 0, false)) }
            assertEquals("input_overflow", replies.poll(1, TimeUnit.SECONDS)?.error)
        } finally {
            blocked.countDown()
            client.close()
        }
        assertTrue(closed.await(3, TimeUnit.SECONDS))
        assertEquals(listOf("frame-32", "frame-37", "frame-5"), calls.filter { it.startsWith("frame-") })
    }
}
