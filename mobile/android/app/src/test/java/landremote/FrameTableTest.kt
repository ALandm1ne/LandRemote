package landremote

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test

class FrameTableTest {
    @Test fun networkMetricsDoNotReplacePresentedFramesOrInventRtt() {
        val local = PresentationStats(0)
        val network = SessionNetworkStats(active = true, durationMs = 3_723_100, rxBitrateBps = 8_250_000,
            rxFps = 59.9, capturePath = "wgc-vp", transportPath = "IPv6", codec = "h264")
        val stats = local.snapshot(123, network)
        assertEquals("01:02:03", stats.duration)
        assertEquals(0, stats.fps)
        assertEquals("H.264", stats.codec)
        assertEquals(network, stats.network)
        assertEquals(8.25, requireNotNull(stats.rxMbps), 0.0)
        assertNull(stats.rttMs)
        assertNull(local.snapshot(124, network.copy(active = false)).network)
        assertEquals(61.875, requireNotNull(trafficPerMinute(0, stats.rxMbps)), 0.0)
        assertEquals(105.0, requireNotNull(trafficPerMinute(14, stats.rxMbps)), 0.0)
        assertNull(trafficPerMinute(0, null))
    }

    private val key = FrameGeneration(1, 2, 3)
    private val table = FrameTable().apply { reset(key) }

    private fun packet(seq: ULong) = AU2Packet(
        epoch = ULong.MAX_VALUE, configId = 0xffff_ffffL, tagged = true,
        idr = true, seq = seq, rawRtp90k = 0xffff_ffffL,
        receivedNs = Long.MIN_VALUE, captureNs = Long.MAX_VALUE,
        data = byteArrayOf(0, 0, 1, 0x65, 1),
    )

    @Test fun releaseAndRendererAreBothRequiredAndOneShot() {
        val packet = packet(ULong.MAX_VALUE)
        val pts = table.submit(key, packet, 2)!!
        assertNull(table.consume(key, pts, 2))
        assertTrue(table.release(key, pts, 3))
        assertFalse(table.release(key, pts, 4))
        assertNull(table.current(5))
        val frame = table.consume(key, pts, 6)!!
        assertEquals(packet.epoch, frame.epoch)
        assertEquals(packet.configId, frame.configId)
        assertEquals(packet.seq, frame.seq)
        assertEquals(packet.rawRtp90k, frame.rawRtp90k)
        assertEquals(packet.receivedNs, frame.receivedNs)
        assertEquals(packet.captureNs, frame.captureNs)
        assertEquals(2L, frame.arrivalNs)
        assertEquals(3L, frame.decodedNs)
        assertNull(table.consume(key, pts, 7))
        assertNull(table.submit(key, packet, 7))
    }

    @Test fun hudCountsPresentationsInSlidingSecondAndUsesLocalTimesOnly() {
        val stats = PresentationStats(0)
        assertNull(stats.snapshot(1).ageMs)
        for (n in 1..2) {
            val start = n * 500_000_000L
            val pts = table.submit(key, packet(n.toULong()), start)!!
            assertTrue(table.release(key, pts, start + 5_000_000))
            val frame = table.consume(key, pts, start + 8_000_000)!!
            stats.presented(frame, 1920, 1080, start + 10_000_000)
        }
        assertEquals(SessionStats(1, 2, 1920, 1080, 200, 5), stats.snapshot(1_200_000_000))
        assertEquals(1, stats.snapshot(1_510_000_000).fps)
        assertEquals(0, stats.snapshot(2_100_000_000).fps)
    }

    @Test fun ringWrapCannotAttributeOldTokenToNewAu() {
        val first = table.submit(key, packet(1uL), 0)!!
        assertTrue(table.release(key, first, 1))
        for (seq in 2..64) table.submit(key, packet(seq.toULong()), 1)!!
        val next = table.submit(key, packet(65uL), 1)!!
        assertEquals(64L, next - first)
        assertNull(table.consume(key, first, 2))
        assertTrue(table.release(key, next, 2))
        assertEquals(65uL, table.consume(key, next, 3)?.seq)
    }

    @Test fun staleDriverCallbacksDoNotCrossAnyGenerationBoundary() {
        val pts = table.submit(key, packet(1uL), 1)!!
        assertTrue(table.release(key, pts, 1))
        for (stale in listOf(key.copy(codecGen = 2), key.copy(surfaceGen = 3), key.copy(renderGen = 4))) {
            assertNull(table.consume(stale, pts, 2))
        }
        val replacement = FrameGeneration(2, 3, 4)
        table.reset(replacement)
        assertNull(table.consume(key, pts, 2))
        assertNull(table.consume(replacement, pts, 2))
        val fresh = table.submit(replacement, packet(1uL), 3)!!
        assertTrue(fresh > pts)
        table.invalidate()
        assertFalse(table.release(replacement, fresh, 4))
        assertNull(table.submit(replacement, packet(2uL), 4))
    }

    @Test fun outOfOrderOutputOrRenderCannotRollShownBack() {
        val a = table.submit(key, packet(1uL), 10)!!
        val b = table.submit(key, packet(2uL), 11)!!
        assertTrue(table.release(key, a, 12))
        assertTrue(table.release(key, b, 12))
        assertEquals(2uL, table.consume(key, b, 13)?.seq)
        assertNull(table.consume(key, a, 14))
        assertEquals(2uL, table.current(14)?.seq)
    }

    @Test fun expiryUsesLocalArrivalEvenAfterRepeatedRedraws() {
        val pts = table.submit(key, packet(1uL), 0)!!
        assertTrue(table.release(key, pts, 10))
        val shown = table.consume(key, pts, 499_999_999)!!
        repeat(513) { assertEquals(shown, table.current(499_999_999)) }
        assertNull(table.current(500_000_000))
        assertFalse(table.expired(1_499_999_999))
        val next = table.submit(key, packet(2uL), 1_499_999_999)!!
        assertTrue(table.expired(1_500_000_000))
        assertFalse(table.release(key, next, 1_500_000_000))
        assertNull(table.submit(key, packet(3uL), 1_500_000_001))
    }

    @Test fun delayedAndFutureFramesDoNotCount() {
        val pts = table.submit(key, packet(1uL), 7)!!
        assertFalse(table.release(key, pts, 6))
        assertTrue(table.release(key, pts, 7))
        assertNull(table.consume(key, pts, 500_000_007))
        assertNull(table.current(500_000_007))
    }

    @Test fun annexBSeparatesCsdExactlyOnceAndPreservesAudAndSlices() {
        val mixed = byteArrayOf(
            0, 0, 1, 9, 0x10,
            0, 0, 0, 1, 0x67, 100, 0, 31,
            0, 0, 1, 0x68, 1, 0, 0, 3, 1,
            0, 0, 0, 1, 0x65, 2,
        )
        val idr = AvcIdr.split(mixed)
        assertArrayEquals(byteArrayOf(0, 0, 0, 1, 0x67, 100, 0, 31), idr.sps)
        assertArrayEquals(byteArrayOf(0, 0, 0, 1, 0x68, 1, 0, 0, 3, 1), idr.pps)
        assertArrayEquals(byteArrayOf(0, 0, 1, 9, 0x10, 0, 0, 1, 0x65, 2), idr.picture)
        assertThrows(IllegalArgumentException::class.java) { AvcIdr.split(idr.picture) }
        assertThrows(IllegalArgumentException::class.java) { AvcIdr.split(idr.sps + idr.pps) }
        assertThrows(IllegalArgumentException::class.java) { AvcIdr.split(idr.sps + mixed) }
    }

    @Test fun strictCapacityRetiresOnOccupiedSlotIncludingReleasedOutput() {
        val strict = FrameTable(strictCapacity = true).apply { reset(key) }
        val first = checkNotNull(strict.submit(key, packet(1uL), 0))
        assertTrue(strict.release(key, first, 1))
        for (seq in 2..64) checkNotNull(strict.submit(key, packet(seq.toULong()), 1))
        assertNull(strict.submit(key, packet(65uL), 1))
        assertTrue(strict.expired(2))
        assertNull(strict.consume(key, first, 2))
        assertNull(strict.submit(key, packet(66uL), 2))
        val next = key.copy(codecGen = 2)
        strict.reset(next)
        assertTrue(checkNotNull(strict.submit(next, packet(1uL), 3)) > first)
    }
}
