package landremote

import java.io.File
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.Base64
import org.json.JSONObject
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test

class WireCodecTest {
    // internal/viewerwire/golden_test.go, TestMobileAU2Golden
    private val mobile = (
        "360000001f000000" +
            "0102030405060708090a0b0c03000000" +
            "1112131415161718191a1b1c00000000" +
            "2122232425262728feffffffffffffff" +
            "000000016580"
        ).chunked(2).map { it.toInt(16).toByte() }.toByteArray()

    private fun rejects(block: () -> Unit) {
        assertThrows(IllegalArgumentException::class.java) { block() }
    }

    @Test
    fun mobileLayoutAndIndependentPayload() {
        val au = WireCodec.decodeAU2(mobile, maxAU = 6)
        mobile.fill(0)
        assertEquals(0x0807060504030201uL, au.epoch)
        assertEquals(0x0c0b0a09L, au.configId)
        assertTrue(au.tagged && au.idr)
        assertEquals(0x1817161514131211uL, au.seq)
        assertEquals(0x1c1b1a19L, au.rawRtp90k)
        assertEquals(0x2827262524232221L, au.receivedNs)
        assertEquals(-2L, au.captureNs)
        assertArrayEquals(byteArrayOf(0, 0, 0, 1, 0x65, -128), au.data)
    }

    @Test
    fun rejectsCorruptMobilePackets() {
        for (length in mobile.indices) rejects { WireCodec.decodeAU2(mobile.copyOf(length)) }
        rejects { WireCodec.decodeAU2(mobile + 0.toByte()) }
        rejects { WireCodec.decodeAU2(mobile, maxAU = 5) }
        for (index in listOf(0, 3, 4, 5, 6, 7, 20, 23, 36, 39, 56, 59)) {
            rejects { WireCodec.decodeAU2(mobile.copyOf().apply { this[index] = 4 }) }
        }
        for ((start, end) in listOf(8 to 16, 16 to 20, 24 to 32)) {
            rejects { WireCodec.decodeAU2(mobile.copyOf().apply { fill(0, start, end) }) }
        }
    }

    @Test
    fun viewerV2GoldenAndInvalidCorpus() {
        val corpus = JSONObject(File(requireNotNull(System.getProperty("viewerGolden"))).readText())
        val cases = corpus.getJSONObject("cases")
        assertTrue(cases.length() >= 6)
        for (name in cases.keys()) {
            val case = cases.getJSONObject(name)
            val packet = Base64.getDecoder().decode(case.getString("wireBase64"))
            val header = ByteBuffer.wrap(packet).order(ByteOrder.LITTLE_ENDIAN)
            assertEquals(packet.size - 8, header.getInt(0))
            assertEquals(case.getInt("type"), header.getShort(4).toInt())
            assertEquals(0, header.getShort(6).toInt())
            // Only the envelope is common with the desktop kind 31 payload.
            if (case.getInt("type") == 31) {
                rejects { WireCodec.decodeAU2(packet) }
                continue
            }
            val raw = case.getString("json")
            assertEquals(raw, packet.decodeToString(8))
            when (case.getInt("type")) {
                30 -> assertEquals(raw, WireCodec.encodeVideoConfig(WireCodec.decodeVideoConfig(raw)))
                32 -> assertArrayEquals(packet, WireCodec.configAckFrame(WireCodec.decodeConfigAck(raw)))
                33 -> assertArrayEquals(packet, WireCodec.presentFrame(WireCodec.decodePresent(raw)))
                34 -> Unit // Only framing is shared for PathStats.
                else -> error("Unexpected golden type")
            }
        }
        val invalid = corpus.getJSONArray("invalidFrames")
        assertTrue(invalid.length() >= 11)
        for (index in 0 until invalid.length()) {
            val packet = Base64.getDecoder().decode(invalid.getJSONObject(index).getString("wireBase64"))
            rejects { WireCodec.decodeAU2(packet) }
            rejects { WireCodec.decodePresent(packet.decodeToString(8)) }
        }
    }

    @Test
    fun fullRangeUnsignedIdentityAndSignedClocks() {
        val buffer = ByteBuffer.wrap(mobile).order(ByteOrder.LITTLE_ENDIAN)
        buffer.putLong(8, -1L).putInt(16, -1).putLong(24, -1L).putInt(32, -1)
        buffer.putLong(40, Long.MAX_VALUE).putLong(48, Long.MIN_VALUE)
        val au = WireCodec.decodeAU2(mobile)
        assertEquals(ULong.MAX_VALUE, au.epoch)
        assertEquals(ULong.MAX_VALUE, au.seq)
        assertEquals(4294967295L, au.configId)
        assertEquals(4294967295L, au.rawRtp90k)
        val receipt = PresentReceipt(
            true, true, au.tagged, 1920, 1080, au.seq, au.captureNs, au.receivedNs, au.epoch, au.configId,
        )
        val raw = WireCodec.encodePresent(receipt)
        assertTrue(raw.contains("\"seq\":\"18446744073709551615\""))
        assertTrue(raw.contains("\"epoch\":\"18446744073709551615\""))
        assertTrue(raw.contains("\"receivedNs\":\"9223372036854775807\""))
        assertTrue(raw.contains("\"captureNs\":\"-9223372036854775808\""))
        assertEquals(receipt, WireCodec.decodePresent(raw))
        assertEquals("{\"command\":\"submit_present\",\"present\":$raw}", WireCodec.submitPresent(receipt))
        rejects { WireCodec.decodePresent(raw.replace(Long.MIN_VALUE.toString(), "-0")) }
        rejects { WireCodec.decodePresent(raw.replace("\"shown\":true", "\"shown\":false")) }
        rejects { WireCodec.decodePresent(raw.replace("1920", "0")) }
        rejects { WireCodec.decodePresent(raw.replace("receivedNs", "receivedNS")) }
    }

    @Test
    fun strictJsonAndCanonicalDecimal() {
        val ack = """{"configId":7,"epoch":"9","ok":true,"reason":""}"""
        val bad = listOf(
            ack + " {}", ack + "x", "[]", "null", ack + " ".repeat(WireCodec.MAX_JSON),
            ack.replace(",\"reason\":\"\"", ""), ack.replace("\"\"", "null"),
            ack.replace("true", "\"true\""), ack.replace("\"ok\"", "\"OK\""),
            ack.replace("true", """true,"o\u006b":false"""), ack.replace("true", """true,"other":1"""),
            ack.replace("\"\"", "\"\\ud800\""), ack.replace("\"\"", "\"\\udfff\""),
            ack.replace("\"\"", "\"" + "界".repeat(43) + "\""), ack.replace("\"ok\"", "'ok'"),
        )
        for (raw in bad) rejects { WireCodec.decodeConfigAck(raw) }
        for (id in listOf("0", "-1", "7.0", "7e0", "4294967296", "\"7\"", "07")) {
            rejects { WireCodec.decodeConfigAck(ack.replace("7", id)) }
        }
        for (epoch in listOf("9", "\"0\"", "\"09\"", "\"+9\"", "\"9.0\"", "\"9e0\"", "\"\\u0039\"", "\"18446744073709551616\"")) {
            rejects { WireCodec.decodeConfigAck(ack.replace("\"9\"", epoch)) }
        }
        val unicode = ConfigAck(7, 9uL, false, "📺 \t\n <&> \"测试\"")
        val frame = WireCodec.configAckFrame(unicode)
        assertEquals(frame.size - 8, ByteBuffer.wrap(frame).order(ByteOrder.LITTLE_ENDIAN).getInt(0))
        assertEquals(unicode, WireCodec.decodeConfigAck(frame.decodeToString(8)))
    }

    @Test
    fun checksConfigShapeAndBounds() {
        val config = VideoConfig(
            7, 9007199254740999uL, "h264", "high", 52, "", "annexb", 1920, 1088,
            0, 0, 1920, 1080, "4:2:0", 8, "bt709", "bt709", "bt709", "limited", 4194304,
        )
        val raw = WireCodec.encodeVideoConfig(config)
        assertEquals(20, JSONObject(raw).length())
        assertEquals(config, WireCodec.decodeVideoConfig(raw))
        for ((field, value) in listOf(
            "visibleX" to 1, "visibleY" to 9, "visibleW" to 0, "codedW" to -1,
            "maxAU" to 4194305, "level" to 63, "bitDepth" to 12,
        )) {
            rejects { WireCodec.decodeVideoConfig(JSONObject(raw).put(field, value).toString()) }
        }
        rejects { WireCodec.decodeVideoConfig(raw.replace("maxAU", "max_au")) }
        rejects { WireCodec.decodeVideoConfig(raw.replace(",\"tier\":\"\"", "")) }
    }

    @Test
    fun requestAndCallbackShapesFollowController() {
        val limits = DecodeLimits(true, 1920, 1080, 60, maxDpb = 8, maxRefs = 6, maxMemoryBytes = 64000000L)
        val report = WireCodec.encodeLimits(limits)
        val budget = WireCodec.encodeBudget(limits.budget())
        assertEquals(10, JSONObject(report).length())
        assertEquals(9, JSONObject(budget).length())
        assertEquals(limits, WireCodec.decodeLimits(report))
        assertEquals(limits.budget(), WireCodec.decodeBudget(budget))
        assertEquals("{\"command\":\"set_budget\",\"budget\":$report}", WireCodec.setBudget(limits))
        assertEquals(limits.budget(), WireCodec.decodeResponse("""{"ok":true,"budget":$budget}""").budget)
        rejects { WireCodec.decodeBudget(report) }
        rejects { WireCodec.decodeLimits(budget) }
        rejects { WireCodec.setBudget(limits.copy(verified = false)) }
        rejects { WireCodec.decodeResponse("""{"ok":true,"budget":{"max_width":1,"max_width":1}}""") }
        rejects { WireCodec.decodeResponse("""{"ok":false,"error":"closed","extra":false}""") }

        val status = ControllerStatus(true, "idle", true, true, "wifi", true)
        val raw = WireCodec.encodeStatus(status)
        assertEquals(status, WireCodec.decodeStatus(raw))
        assertEquals(status.copy(readOnly = false),
            WireCodec.decodeState(WireCodec.encodeStatus(status.copy(readOnly = false))))
        assertEquals("""{"command":"status"}""", WireCodec.status())
        assertEquals("""{"command":"disconnect"}""", WireCodec.disconnect())
        assertEquals("""{"command":"connect","peer":"paired-host"}""", WireCodec.connect("paired-host"))
        assertEquals("""{"command":"set_profile","profile":"wifi"}""", WireCodec.setProfile("wifi"))
        rejects { WireCodec.connect("") }
        rejects { WireCodec.setProfile("bad\nprofile") }
        rejects { WireCodec.setProfile("\ud800") }
        assertEquals("platform_unavailable", WireCodec.decodeResponse("""{"ok":false,"error":"platform_unavailable"}""").error)
        assertTrue(WireCodec.decodeResponse("""{"ok":true}""").ok)
    }

    @Test
    fun protectedManagementRequestsAndReplies() {
        val local = "a".repeat(64)
        val host = "b".repeat(64)
        val key = Base64.getEncoder().encodeToString(ByteArray(32))
        val pin = "f".repeat(64)
        val row = """{"device_id":"$host","pubkey":"$key","role":"host","label":"Desk \"2\"","paired_at":123,"revoked":true,"revoked_epoch":18446744073709551615,"last_lan_ip":"192.168.1.3"}"""
        val peer = PeerRecord(host, key, "host", 123, true, "Desk \"2\"", ULong.MAX_VALUE, "192.168.1.3")
        assertEquals(
            """{"command":"configure_signal","url":"wss://signal.example/ws","cert_pin":"$pin","token":"a\"b\\c"}""",
            WireCodec.configureSignal("wss://signal.example/ws", pin, """a"b\c"""),
        )
        assertEquals(
            """{"command":"configure_signal","url":"wss://signal.example","cert_pin":"","token":""}""",
            WireCodec.configureSignal("wss://signal.example"),
        )
        assertEquals("""{"command":"list_peers"}""", WireCodec.listPeers())
        assertEquals("""{"command":"upsert_peer","peer":$row}""", WireCodec.upsertPeer(peer))
        assertEquals("""{"command":"revoke_peer","peer_id":"$host"}""", WireCodec.revokePeer(host))
        assertEquals(
            """{"command":"pair","code":"ABCD-EFGH-JKLM-NPQR","host_hint":"$host"}""",
            WireCodec.pair("ABCD-EFGH-JKLM-NPQR", host)
        )
        val directory = WireCodec.decodeResponse("""{"ok":true,"device_id":"$local","peers":[$row]}""")
        assertEquals(PeerDirectory(local, listOf(peer)), directory.directory)
        assertEquals(PeerDirectory(local, emptyList()),
            WireCodec.decodeResponse("""{"ok":true,"device_id":"$local","peers":[]}""").directory)
        val pair = WireCodec.decodeResponse("""{"ok":true,"peer_id":"$host","sas":"001234"}""").pairing
        assertEquals("001234", pair?.sas)
        assertEquals(host, pair?.peerId)
        assertEquals(ControllerResponse(true), WireCodec.decodeResponse("""{"ok":true}"""))
        assertEquals("""{"command":"submit_touch_tap","x":1.5,"y":2.0}""", WireCodec.submitTouchTap(1.5, 2.0))
        assertEquals("""{"command":"submit_text_commit","text":"x"}""", WireCodec.submitTextCommit("x"))
        for (code in listOf("store_locked", "secret_store_unavailable", "peer_revoked", "peer_unknown",
            "signal_unavailable", "pair_failed", "busy", "closed", "read_only", "platform_unavailable",
            "sas_unconfirmed", "network_unavailable")) {
            assertEquals(ControllerResponse(false, code), WireCodec.decodeResponse("""{"ok":false,"error":"$code"}"""))
        }
    }

    @Test fun networkSnapshotAndRevocation() {
        val network = NetworkConfig(ULong.MAX_VALUE, "wlan0", listOf("10.0.0.2/24", "fd00::1/64"))
        assertEquals("""{"command":"set_network","network":null}""", WireCodec.setNetwork(null))
        assertEquals(
            """{"command":"set_network","network":{"generation":18446744073709551615,"interface":"wlan0","addresses":["10.0.0.2/24","fd00::1/64"]}}""",
            WireCodec.setNetwork(network),
        )
        rejects { network.copy(generation = 0uL) }
        for (name in listOf("", " wlan0", "wlan0 ", "a\nb", "界".repeat(65))) rejects { network.copy(interfaceName = name) }
        for (ips in listOf(emptyList(), listOf(" "), listOf("x\t"), List(17) { "x" })) rejects { network.copy(addresses = ips) }
    }

    @Test fun signalRequestsPreserveTokenPresenceAndCheckTransport() {
        assertEquals("""{"command":"get_signal_config"}""", WireCodec.getSignalConfig())
        assertEquals("""{"command":"import_signal_config","bundle":"{}"}""", WireCodec.importSignalConfig("{}", null))
        assertEquals("""{"command":"import_signal_config","bundle":"{}","token":""}""", WireCodec.importSignalConfig("{}", ""))
        assertEquals("""{"command":"import_signal_config","bundle":"{\"v\":1}","token":"abc"}""",
            WireCodec.importSignalConfig("""{"v":1}""", "abc"))
        rejects { WireCodec.importSignalConfig("") }
        rejects { WireCodec.importSignalConfig("界".repeat(22000)) }
        for (token in listOf(" x", "x ", "a\tb", "界".repeat(1366))) rejects { WireCodec.importSignalConfig("{}", token) }
        for (url in listOf("", "tcp://host:1", "tcp-tls://[fd00::1]:65535", "wss://host/ws")) {
            assertEquals("""{"command":"configure_signal","url":"$url","cert_pin":"","token":""}""",
                WireCodec.configureSignal(url))
        }
        val pin = "a".repeat(64)
        assertEquals(pin, JSONObject(WireCodec.configureSignal("tcp-tls://host:443", pin)).getString("cert_pin"))
        for (url in listOf("tcp://host", "tcp://:1", "tcp://a b:1", "tcp://a\nb:1", "tcp://a:80/",
            "tcp://a:0", "tcp://a:01", "tcp://a:65536", "tcp://a:+1", "tcp://a:1?x", "tcp-tls://a:1#x",
            "tcp://user@host:1", "tcp://::1:2", "tcp://[bad]:1", "tcp://999.1.2.3:1", "wss:///ws")) {
            rejects { WireCodec.configureSignal(url) }
        }
        for (url in listOf("", "tcp://host:1")) rejects { WireCodec.configureSignal(url, pin) }
        for (url in listOf("", "tcp://host:1", "tcp-tls://host:1")) rejects { WireCodec.configureSignal(url, token = "x") }
    }

    @Test fun exactSignalSummaryAndPendingCodes() {
        val local = "a".repeat(64)
        val host = "b".repeat(64)
        val key = Base64.getEncoder().encodeToString(ByteArray(32))
        val row = """{"device_id":"$host","pubkey":"$key","role":"host","paired_at":1,"revoked":false}"""
        val base = """{"ok":true,"device_id":"$local","peers":[$row]"""
        fun decode(map: String) = WireCodec.decodeResponse("""$base,"pending_sas":$map}""").directory
        assertEquals(WireCodec.decodeResponse("$base}").directory, decode("{}"))
        assertEquals(mapOf(host to "001234"), decode("""{"$host":"001234"}""")?.pendingSas)
        assertEquals("""{"command":"confirm_pair","peer_id":"$host"}""", WireCodec.confirmPair(host))
        rejects { WireCodec.confirmPair(host.uppercase()) }
        for (map in listOf("null", "[]", "true", """{"$local":"001234"}""", """{"$host":123456}""",
            """{"$host":"12345"}""", """{"$host":"１２３４５６"}""", """{"$host":"123456","$host":"123456"}""",
            """{"${"c".repeat(64)}":"123456"}""", """{"bad":"123456"}""")) rejects { decode(map) }
        val ids = (1..512).map { it.toString(16).padStart(64, '0') }
        val rows = ids.joinToString(",") { row.replace(host, it) }
        val pending = ids.joinToString(",") { "\"$it\":\"001234\"" }
        val large = """{"ok":true,"device_id":"$local","peers":[$rows],"pending_sas":{$pending}}"""
        assertEquals(512, WireCodec.decodeResponse(large).directory?.pendingSas?.size)
        val signal = """{"ok":true,"signal":{"source":"custom","url":"wss://host","cert_pin":"","has_token":true}}"""
        assertEquals(SignalSummary("custom", "wss://host", "", true), WireCodec.decodeResponse(signal).signal)
        for (bad in listOf(signal.replace("custom", "other"), signal.replace("has_token", "token"),
            signal.replace(":true}", ":\"true\"}"), signal.replace(":true}", ":true,\"extra\":1}"),
            signal.replace(":true}", ":true,\"has_token\":true}"), signal.dropLast(1) + ",\"extra\":1}")) {
            rejects { WireCodec.decodeResponse(bad) }
        }
    }

    @Test
    fun malformedManagementDataFailsClosed() {
        val local = "a".repeat(64)
        val host = "b".repeat(64)
        val key = Base64.getEncoder().encodeToString(ByteArray(32))
        val minimal = """{"device_id":"$host","pubkey":"$key","role":"host","paired_at":1,"revoked":false}"""
        fun peers(rows: String) = WireCodec.decodeResponse("""{"ok":true,"device_id":"$local","peers":[$rows]}""")
        val peer = requireNotNull(peers(minimal).directory).peers.single()
        assertEquals("""{"command":"upsert_peer","peer":$minimal}""", WireCodec.upsertPeer(peer))
        for (row in listOf(
            "$minimal,$minimal", "$minimal,", "null", minimal.replace(host, local), minimal.replace(host, "xyz"),
            minimal.replace("false", "null"), minimal.replace("false", "\"false\""), minimal.replace(key, "AA=="),
            minimal.replace("false", """false,"revoked_epoch":18446744073709551616"""),
            minimal.replace("false", "false,\"revoked_epoch\":\"1\""), minimal.replace("revoked", "unknown"),
            minimal.replace("false", """false,"extra":true"""), minimal.replace("false", """false,"revoked":true"""),
        )) rejects { peers(row) }
        for (sas in listOf("123456", "\"123\"", "\"00a123\"", "\"1234567\"", "null")) {
            rejects { WireCodec.decodeResponse("""{"ok":true,"peer_id":"$host","sas":$sas}""") }
        }
        rejects { WireCodec.decodeResponse("""{"ok":true,"peer_id":"$host"}""") }
        rejects { WireCodec.decodeResponse("""{"ok":true,"device_id":"$local","peers":null}""") }
        rejects { WireCodec.revokePeer(host.uppercase()) }
        rejects { WireCodec.pair("a\nb") }
        rejects { WireCodec.configureSignal("wss://signal.example", token = "t".repeat(4097)) }
        for (url in listOf("ws://host", "wss://user:pass@host", "wss://host?token=a", "wss://host#x")) {
            rejects { WireCodec.configureSignal(url) }
        }
    }

    private val id = PresentationId(ULong.MAX_VALUE, 2uL, 3uL, 4uL, 5uL, 6uL, 7uL, 8uL)

    private fun body(frame: ByteArray, kind: Int, size: Int): JSONObject {
        val header = ByteBuffer.wrap(frame).order(ByteOrder.LITTLE_ENDIAN)
        assertEquals(frame.size - 8, header.getInt(0))
        assertEquals(kind, header.getInt(4))
        val raw = frame.decodeToString(8)
        assertTrue('\\' !in raw)
        val value = JSONObject(raw)
        assertEquals(size, value.length())
        for (field in listOf("presentId", "sourceRevision", "displayRevision", "geometryRevision",
            "windowGeneration", "visibilityEpoch", "focusGeneration", "auSeq")) {
            assertTrue(value.get(field) is String)
        }
        assertEquals(ULong.MAX_VALUE.toString(), value.getString("presentId"))
        return value
    }

    @Test fun controlFramesAreClosedAndUseStringIds() {
        val r = PresentReceipt(true, true, true, 100, 50, 8uL, -7, 12, 4uL, 2)
        val p = body(WireCodec.present3Frame(Present3(r, id)), 37, 18)
        assertEquals(p.getString("seq"), p.getString("auSeq"))
        assertEquals("-7", p.getString("captureNs"))
        val m = body(WireCodec.mappedPointerFrame(MappedPointer(id, 16383, 0, 2, true)), 56, 12)
        assertEquals(16383, m.getInt("x"))
        val k = body(WireCodec.inputEvent2Frame(InputEvent2(id, 0xe1, false)), 60, 13)
        assertEquals("key", k.getString("kind"))
        assertEquals(0, k.getInt("x") or k.getInt("y"))
        assertArrayEquals(byteArrayOf(2, 0, 0, 0, 5, 0, 0, 0, 123, 125), WireCodec.clearInputFrame())
        rejects { Present3(r.copy(seq = 9uL), id) }
        rejects { id.copy(focusGeneration = 0uL) }
        rejects { MappedPointer(id, -1, 0, 0, false) }
        rejects { MappedPointer(id, 1, 16384, 1, true) }
        rejects { MappedPointer(id, 1, 0, 0, true) }
        rejects { InputEvent2(id, 256, true) }
    }

    @Test fun wheelUsesSignedAxesAndTheSamePresentationHeaderAsKeys() {
        for ((dx, dy) in listOf(-120 to 0, 0 to 1, 12 to -480, Int.MIN_VALUE to Int.MAX_VALUE)) {
            val wheel = InputEvent2(id, kind = "wheel", wheelX = dx, wheelY = dy)
            val frame = WireCodec.inputEvent2Frame(wheel)
            assertEquals(WireCodec.encodeInputEvent2(wheel), frame.decodeToString(8))
            assertTrue(frame.size <= 8 + 1024)
            val record = body(frame, 60, 13)
            assertEquals("wheel", record.getString("kind"))
            assertEquals(0, record.get("code"))
            assertEquals(false, record.get("down"))
            assertEquals(dx, record.get("x"))
            assertEquals(dy, record.get("y"))
            assertEquals(id.auSeq.toString(), record.getString("auSeq"))
        }
    }

    @Test fun inputUnionRejectsMixedUnknownAndEmptyEvents() {
        rejects { InputEvent2(id, kind = "wheel") }
        rejects { InputEvent2(id, kind = "wheel", code = 4, wheelX = 1) }
        rejects { InputEvent2(id, kind = "wheel", down = true, wheelY = -1) }
        rejects { InputEvent2(id, kind = "relative", wheelX = 3) }
        rejects { InputEvent2(id, 0, false) }
        rejects { InputEvent2(id, 4, true, wheelX = 1) }
        rejects { InputEvent2(id, 4, false, wheelY = -1) }
    }

    @Test fun explicitDesktopAndBoundTextOnly() {
        val peer = "a".repeat(64)
        assertEquals(WireCodec.connect(peer), WireCodec.connect(peer, SessionMode.READ_ONLY))
        val request = JSONObject(WireCodec.connect(peer, SessionMode.CONTROL_DESKTOP))
        assertTrue(!request.getBoolean("read_only"))
        assertEquals("desktop", request.getString("control_mode"))
        assertEquals(7, JSONObject(WireCodec.submitForeground(1uL, id)).length())
        assertEquals("你好", JSONObject(WireCodec.submitBoundTextCommit(1uL, 2uL, 3uL, 4uL, "你好")).getString("text"))
        rejects { WireCodec.bindTextTarget(0uL, 1uL) }
        rejects { WireCodec.submitBoundTextCommit(1uL, 2uL, 0uL, 4uL, "你好") }
        rejects { WireCodec.submitBoundTextCommit(1uL, 2uL, 3uL, 4uL, "你".repeat(65)) }
        rejects { WireCodec.connect("invalid", SessionMode.CONTROL_DESKTOP) }
    }

    @Test fun typedEventsRejectCoercionAndUnknownFields() {
        val challenge = """{"event":"foreground_challenge","epoch":"4","challengeId":"9","presentId":"7","auSeq":"6"}"""
        assertEquals(ForegroundChallengeEvent(4uL, 9uL, 7uL, 6uL), WireCodec.decodeState(challenge))
        assertEquals(ForegroundVerifiedEvent(4uL, 9uL, 7uL, 6uL),
            WireCodec.decodeState(challenge.replace("challenge\"", "verified\"")))
        rejects { WireCodec.decodeState(challenge.replace("\"9\"", "\"09\"")) }
        rejects { WireCodec.decodeState(challenge.replace("\"9\"", "9")) }
        rejects { WireCodec.decodeState(challenge.replace("\"9\"", "\"0\"")) }
        rejects { WireCodec.decodeState(challenge.replace("}", ""","extra":false}""")) }
        rejects { WireCodec.decodeStatus(challenge) }
        assertEquals(ControlStateEvent(4uL, "active", true),
            WireCodec.decodeState("""{"event":"control_state","epoch":"4","phase":"active","textEnabled":true}"""))
        assertEquals(SourceStateEvent(4uL, "running", 3uL, 2uL),
            WireCodec.decodeState("""{"event":"source_state","epoch":"4","phase":"running","sourceRevision":"3","displayRevision":"2"}"""))
        val geometry = """{"event":"frame_geometry","epoch":"4","configId":1,"auSeq":"7","geometryRevision":"4","provisional":false,
            "sourceRevision":"3","displayRevision":"2","captureX":-200,"captureY":0,"captureW":200,"captureH":100,
            "encodedW":200,"encodedH":100,"videoX":0,"videoY":0,"videoW":200,"videoH":100}"""
        assertEquals(-200, (WireCodec.decodeState(geometry) as FrameGeometryEvent).captureX)
        rejects { WireCodec.decodeState(geometry.replace("\"videoX\":0", "\"videoX\":1")) }
        assertEquals(TextStateEvent(4uL, "ok", 1uL, 2uL, 3uL),
            WireCodec.decodeState("""{"event":"text_state","epoch":"4","phase":"ok","editorGeneration":"1","editRevision":"2","actionID":"3"}"""))
    }
}
