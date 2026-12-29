package landremote

import landremote.VideoDecoder.Companion.DecodeCandidate
import org.junit.Assert.*
import org.junit.Test

class NetworkAndProbeTest {
    @Test fun filterAndOrderNumericAddresses() {
        val dropped = listOf(
            "fe80::1", "febf::1%wlan0", "::", "::1", "ff02::1", "169.254.1.1", "127.0.0.1",
            "0.0.0.0", "224.0.0.1", "::ffff:10.0.0.1", "::ffff:a00:1", "example.test", "10.1", "10.0.0.999",
        ).map { it to 24 } + listOf("10.0.0.1" to 33, "fd00::1" to 129, "10.0.0.1" to -1)
        assertEquals(LanAddresses(emptyList(), false), eligibleAddresses(dropped))
        val result = eligibleAddresses(dropped + listOf(
            "fd00::2%wlan0" to 64, "10.0.0.2" to 24, "fd00:0:0:0:0:0:0:2" to 64, "10.0.0.2" to 24,
        ))
        assertEquals(LanAddresses(listOf("10.0.0.2/24", "fd00::2/64"), true), result)
        for (host in listOf("10.0.0.2", "172.16.0.2", "172.31.0.2", "192.168.1.2", "fc00::1", "fd00::1")) {
            assertTrue(eligibleAddresses(listOf(host to 0)).hasPrivateLan)
        }
        val public = eligibleAddresses(listOf("172.32.0.1" to 32, "2001:db8::1" to 128))
        assertFalse(public.hasPrivateLan)
        assertEquals(2, public.addresses.size)
        val capped = eligibleAddresses((1..17).map { "192.0.2.$it" to 24 } + ("fd00::1" to 64))
        assertEquals(16, capped.addresses.size)
        assertFalse(capped.hasPrivateLan)
    }

    private fun candidate(level: Int, supportsSize: (Int, Int, Int) -> Boolean) = object : DecodeCandidate {
        override val highLevel = level
        override fun supports(w: Int, h: Int, fps: Int) = supportsSize(w, h, fps)
    }

    @Test fun resolutionBeforeFrameRateAndRespectThermalCeiling() {
        val mixed = candidate(52) { w, h, fps -> w == 3840 && h == 2160 && fps == 30 || w == 1920 && fps == 60 }
        val limits = requireNotNull(VideoDecoder.selectDecodeLimits(listOf(mixed), 60))
        assertTrue(limits.verified)
        assertEquals(3840, limits.maxWidth)
        assertEquals(2160, limits.maxHeight)
        assertEquals(30, limits.maxFps)
        val fast = candidate(62) { _, _, _ -> true }
        assertEquals(limits.copy(maxFps = 60), VideoDecoder.selectDecodeLimits(listOf(fast), 60))
        assertEquals(limits, VideoDecoder.selectDecodeLimits(listOf(fast), 30))
        assertNull(VideoDecoder.selectDecodeLimits(listOf(fast), 29))
    }

    @Test fun high52TakesPriorityOverLargerLowerLevelCandidate() {
        val legacy = candidate(42) { _, _, _ -> true }
        val preferred = candidate(52) { w, h, _ -> w == 2560 && h <= 1600 }
        val limits = requireNotNull(VideoDecoder.selectDecodeLimits(listOf(legacy, preferred), 60))
        assertEquals(52, limits.maxLevel)
        assertEquals(2560, limits.maxWidth)
        assertEquals(1600, limits.maxHeight)
        assertEquals(42, VideoDecoder.selectDecodeLimits(listOf(legacy), 60)?.maxLevel)
        assertNull(VideoDecoder.selectDecodeLimits(emptyList(), 60))
    }
}
