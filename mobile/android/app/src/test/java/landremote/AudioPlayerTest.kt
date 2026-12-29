package landremote

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

class AudioPlayerTest {
    private val config = """{"codec":"opus","sample_rate":48000,"channels":2,"frame_ms":20}"""

    @Test fun acceptsOnlyTheNegotiatedOpusFormat() {
        OpusFormat.checkConfig(config)
        for (bad in listOf(config.replace("opus", "aac"), config.replace("48000", "44100"),
            config.replace("48000", "\"48000\""), config.replace(":2,", ":1,"), config.replace("20}", "40}"))) {
            assertThrows(IllegalArgumentException::class.java) { OpusFormat.checkConfig(bad) }
        }
    }

    @Test fun bigEndianUnsignedHeaderAndOwnedPayload() {
        val bytes = byteArrayOf(-2, 1, -128, 2, 3, -1, 1, -1, 5)
        val packet = checkNotNull(OpusPacket.copyFrom(bytes))
        bytes.fill(0)
        assertEquals(0xfe01, packet.sequence)
        assertEquals(0x800203ffL, packet.timestamp)
        assertArrayEquals(byteArrayOf(1, -1, 5), packet.payload)
        for (size in 0..6) assertNull(OpusPacket.copyFrom(ByteArray(size)))
        assertNotNull(OpusPacket.copyFrom(ByteArray(7)))
        assertNotNull(OpusPacket.copyFrom(ByteArray(6 + 4096)))
        assertNull(OpusPacket.copyFrom(ByteArray(6 + 4097)))
    }

    @Test fun littleEndianOpusHeadAndNanosecondDelays() {
        val csd = OpusFormat.csd()
        assertEquals(3, csd.size)
        assertArrayEquals("OpusHead".toByteArray(Charsets.US_ASCII) +
            byteArrayOf(1, 2, 0, 0, -128, -69, 0, 0, 0, 0, 0), csd[0])
        assertEquals(8, csd[1].size)
        assertEquals(8, csd[2].size)
        assertEquals(0L, ByteBuffer.wrap(csd[1]).order(ByteOrder.LITTLE_ENDIAN).long)
        assertEquals(80_000_000L, ByteBuffer.wrap(csd[2]).order(ByteOrder.LITTLE_ENDIAN).long)
    }

    @Test fun stalledPlaybackKeepsOnlyLatestFourPacketsInOrder() {
        val queue = OpusQueue()
        assertNull(queue.poll())
        repeat(100) { queue.offer(OpusPacket(it, it * 960L, byteArrayOf(1))) }
        for (i in 96..99) assertEquals(i, queue.poll()?.sequence)
        assertNull(queue.poll())
    }

    @Test fun rtpTimeSurvivesClockAndSequenceWrapLossAndReordering() {
        val clock = OpusClock()
        fun at(seq: Int, timestamp: Long) = clock.timeUs(OpusPacket(seq, timestamp, byteArrayOf(1)))
        assertEquals(0L, at(65535, 0xffff_fc40L))
        assertEquals(20_000L, at(0, 0))
        assertNull(at(0, 0))
        assertEquals(60_000L, at(2, 1920))
        assertNull(at(1, 960))
        assertNull(at(3, 1920))
        assertNull(at(3, 1000))
        assertEquals(80_000L, at(3, 2880))
    }

    @Test fun invalidConfigurationFailsAudioOnlyAndCloseIsIdempotent() {
        val failed = CountDownLatch(1)
        val player = AudioPlayer { failed.countDown() }
        try {
            player.onAudioPacket(ByteArray(7))
            player.setMuted(true)
            player.onAudioConfig(config.replace("opus", "aac"))
            player.setMuted(false)
            assertTrue(failed.await(2, TimeUnit.SECONDS))
        } finally {
            player.close()
            player.close()
        }
        player.onAudioConfig(config)
        player.onAudioPacket(ByteArray(7))
    }
}
