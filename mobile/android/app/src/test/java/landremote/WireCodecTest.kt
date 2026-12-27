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
        rejects { WireCodec.decodeStatus(raw.replace("\"read_only\":true", "\"read_only\":false")) }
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
}
