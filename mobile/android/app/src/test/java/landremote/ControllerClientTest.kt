package landremote

import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executor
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

    private inner class Bridge : NativeControllerBridge {
        override fun request(requestJSON: String): String {
            val command = JSONObject(requestJSON).getString("command")
            calls.add(command)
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

    override fun offer(source: ControllerClient, packet: AU2Packet, arrivalNs: Long): Int {
        offered = packet
        if (result == 2) source.close()
        return result
    }

    override fun failed(source: ControllerClient, code: String) {
        calls.add("failed")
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
