package landremote

import android.os.SystemClock
import androidx.lifecycle.Lifecycle
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import java.io.ByteArrayOutputStream
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicReference
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class SurfaceProofTest {
    @Test fun detachedOrRecreatedSurfaceCannotResumeAView() {
        ActivityScenario.launch(MainActivity::class.java).use { scenario ->
            scenario.onActivity { activity ->
                val view = activity.viewer
                assertTrue(view.covered)
                assertNull(view.shown)
                view.mask()
                assertTrue(view.covered)
                assertEquals(2, view.offer(packet(1), SystemClock.elapsedRealtimeNanos()))
            }
            scenario.moveToState(Lifecycle.State.CREATED)
            scenario.moveToState(Lifecycle.State.RESUMED)
            scenario.onActivity { activity ->
                assertTrue(activity.viewer.covered)
                assertEquals(2, activity.viewer.offer(packet(2), SystemClock.elapsedRealtimeNanos()))
            }
        }
    }

    /** Local hardware smoke test. Exact scanout still needs an external marker. */
    @Test fun hardwareOutputIsMatchedOnceAndPauseFencesFurtherDelivery() {
        val hardware = VideoDecoder.probe(30)
        assumeTrue("No verified hardware AVC component for the 30 FPS probe", hardware != null)
        val budget = checkNotNull(hardware).budget()
        val config = VideoConfig(
            7L, 9uL, "h264", "high", 31, "", "annexb",
            128, 128, 0, 0, 128, 128, "4:2:0", 8,
            "bt709", "bt709", "bt709", "limited", budget.maxAU,
        )
        val ready = CountDownLatch(1)
        val prepared = CountDownLatch(1)
        val shown = CountDownLatch(1)
        val last = AtomicReference<PresentReceipt?>()
        val ack = AtomicReference<ConfigAck?>()
        val failure = AtomicReference<String?>()
        val receipts = AtomicInteger()
        lateinit var viewer: ViewerSurface
        ActivityScenario.launch(MainActivity::class.java).use { scenario ->
            scenario.onActivity { activity ->
                viewer = activity.viewer
                viewer.onReady = { if (it) ready.countDown() }
                if (viewer.ready) ready.countDown()
                viewer.onAck = {
                    ack.set(it)
                    prepared.countDown()
                }
                viewer.onPresent = { receipt, _ ->
                    val previous = last.getAndSet(receipt)
                    if (previous != null && receipt.seq <= previous.seq) failure.set("duplicate or reordered")
                    receipts.incrementAndGet()
                    shown.countDown()
                }
                viewer.onFailure = { failure.set(it) }
            }
            assertTrue(ready.await(3, TimeUnit.SECONDS))
            InstrumentationRegistry.getInstrumentation().waitForIdleSync()
            scenario.onActivity {
                assertTrue(it.hasWindowFocus())
                viewer.configure(config, budget)
            }
            assertTrue(prepared.await(2, TimeUnit.SECONDS))
            assertEquals(ConfigAck(7, 9uL, true), ack.get())
            scenario.onActivity { assertTrue(viewer.covered) }
            // Some components hold several outputs until their reorder queue fills.
            for (index in 1..30) {
                val result = viewer.offer(packet(index), SystemClock.elapsedRealtimeNanos())
                assertTrue(result == 0 || result == 1)
                if (shown.await(34, TimeUnit.MILLISECONDS)) break
            }
            assertTrue("no hardware output", shown.await(1, TimeUnit.SECONDS))
            val receipt = checkNotNull(last.get())
            assertTrue(receipt.shown && receipt.active)
            assertFalse(receipt.tagged)
            assertEquals(128, receipt.width)
            assertEquals(128, receipt.height)
            assertEquals(receipt.seq.toLong(), receipt.receivedNs)
            assertNull(failure.get())
            scenario.onActivity { assertFalse(viewer.covered) }
            scenario.moveToState(Lifecycle.State.STARTED)
            val count = receipts.get()
            scenario.onActivity {
                assertTrue(viewer.covered)
                assertEquals(2, viewer.offer(packet(31), SystemClock.elapsedRealtimeNanos()))
            }
            scenario.moveToState(Lifecycle.State.RESUMED)
            InstrumentationRegistry.getInstrumentation().waitForIdleSync()
            scenario.onActivity {
                assertTrue(viewer.covered)
                assertEquals(count, receipts.get())
            }
        }
    }

    private fun packet(index: Int) = AU2Packet(
        9uL, 7L, false, true, index.toULong(), 3_000L * index, index.toLong(), 0L, grayIdr,
    )

    // High profile, Level 3.1, 8x8 macroblocks, frame-only, POC type 2.
    // One I slice, 64 byte-aligned I_PCM macroblocks, no dependencies.
    private val grayIdr = ByteArrayOutputStream().apply {
        fun nal(vararg bytes: Int) {
            write(byteArrayOf(0, 0, 0, 1))
            for (byte in bytes) write(byte)
        }
        nal(0x67, 100, 0, 31, 0xac, 0xb4, 0x10, 0x23, 0x20)
        nal(0x68, 0xce, 0x38, 0x80)
        nal(0x65, 0xb8, 0x48, 0x68)
        val gray = ByteArray(16 * 16 * 3 / 2) { 0x80.toByte() }
        repeat(64) {
            if (it > 0) {
                write(0x0d) // ue(25) and PCM alignment
                write(0)
            }
            write(gray)
        }
        write(0x80)
    }.toByteArray()
}
