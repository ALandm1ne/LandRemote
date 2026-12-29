package landremote

import androidx.compose.ui.test.assertIsDisplayed
import android.content.Context
import androidx.activity.compose.setContent
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.test.ext.junit.runners.AndroidJUnit4
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executor
import java.util.concurrent.TimeUnit
import org.junit.Assert.*
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class ControlSessionTest {
    @get:Rule val compose = createAndroidComposeRule<MainActivity>()

    @Test fun selectionIsExplicitAndNeverRestored() {
        val choices = mutableListOf<SessionMode>()
        compose.runOnUiThread {
            compose.activity.setContent { PeerActions(true) { choices.add(it) } }
        }
        compose.onNodeWithText("仅观看").assertIsDisplayed().performClick()
        compose.onNodeWithText("进入桌面").assertIsDisplayed().performClick()
        compose.runOnIdle { assertEquals(listOf(SessionMode.READ_ONLY, SessionMode.CONTROL_DESKTOP), choices) }
        compose.onNodeWithText("发送文字").assertDoesNotExist()
        compose.activityRule.scenario.recreate()
        compose.runOnIdle {
            assertNull(compose.activity.viewer.control)
            assertTrue(compose.activity.viewer.covered)
        }
    }

    @Test fun onlyErgonomicChoicesPersistPerDevice() {
        val store = compose.activity.getSharedPreferences("test-desktop-prefs", Context.MODE_PRIVATE)
        store.edit().clear().apply()
        try {
            val phone = DesktopPreferences(store, "one", 599)
            assertEquals(InputMode.POINTER, phone.mode)
            assertTrue(phone.floating)
            assertTrue(phone.audioEnabled)
            assertFalse(phone.displayEnabled)
            assertNull(phone.rememberedChoice())
            phone.saveAudio(false)
            phone.saveHud(true)
            phone.rememberDisplay(ScreenChoice(Resolution.QHD, "portrait"))
            assertEquals(InputMode.DIRECT, DesktopPreferences(store, "two", 600).mode)
            phone.save(InputMode.DIRECT, false, true)
            val restored = DesktopPreferences(store, "one", 390)
            assertEquals(InputMode.DIRECT, restored.mode)
            assertFalse(restored.floating)
            assertTrue(restored.onLeft)
            assertFalse(restored.audioEnabled)
            assertTrue(restored.hud)
            assertEquals(ScreenChoice(Resolution.QHD, "portrait"), restored.rememberedChoice())
            restored.rememberDisplay(null)
            assertFalse(restored.displayEnabled)
            val other = DesktopPreferences(store, "two", 390)
            assertEquals(InputMode.POINTER, other.mode)
            assertTrue(other.floating)
            assertFalse(other.onLeft)
            assertTrue(other.audioEnabled)
            assertFalse(other.hud)
            assertFalse(other.displayEnabled)
        } finally {
            store.edit().clear().apply()
        }
    }

    @Test fun fakeBridgeCannotEnableInputFromActivePhaseAlone() {
        val limits = DecodeLimits(true, 1280, 720, 30, maxMemoryBytes = 64000000L)
        val requests = CopyOnWriteArrayList<String>()
        val frames = CopyOnWriteArrayList<Int>()
        val received = CountDownLatch(1)
        val closed = CountDownLatch(1)
        val factory = NativeFactory { _, events ->
            object : NativeControllerBridge {
                override fun setForeground(active: Boolean) = Unit
                override fun close() = closed.countDown()
                override fun sendViewerFrame(frame: ByteArray) { frames.add(frame[4].toInt()) }
                override fun request(requestJSON: String): String {
                    requests.add(requestJSON)
                    if (requestJSON == WireCodec.status()) {
                        return WireCodec.encodeStatus(ControllerStatus(true, "idle", true, true, "", true))
                    }
                    if (requestJSON == WireCodec.setBudget(limits)) {
                        return """{"ok":true,"budget":${WireCodec.encodeBudget(limits.budget())}}"""
                    }
                    if (requestJSON == WireCodec.connect("a".repeat(64), SessionMode.CONTROL_DESKTOP)) {
                        events.onState("""{"event":"control_state","epoch":"1","phase":"active","textEnabled":true}""")
                    }
                    return """{"ok":true}"""
                }
            }
        }
        val listener = object : ControllerClient.Listener {
            override fun managed(source: ControllerClient, response: ControllerResponse) = Unit
            override fun status(source: ControllerClient, status: ControllerStatus) = Unit
            override fun configure(source: ControllerClient, config: VideoConfig, budget: DecodeBudget) = Unit
            override fun offer(source: ControllerClient, packet: AU2Packet, arrivalNs: Long) = 2
            override fun failed(source: ControllerClient, code: String) = fail(code)
            override fun onControlEvent(source: ControllerClient, event: ControlEvent, receivedNs: Long) {
                val owner = ControlCoordinator(source, { 1L }, { true })
                owner.event(event)
                owner.shortcut("Enter")
                owner.openEditor()
                assertFalse(owner.ui.inputReady)
                received.countDown()
            }
        }
        val client = ControllerClient(listener, Executor { it.run() }, { 1L }, factory, { limits })
        client.start("test", "a".repeat(64), "", 30, SessionMode.CONTROL_DESKTOP)
        try {
            assertTrue(received.await(3, TimeUnit.SECONDS))
            assertEquals(WireCodec.setRenderCaps(RenderAttestationCaps(true, true)), requests[requests.lastIndex - 1])
            assertTrue(frames.isEmpty())
        } finally {
            client.close()
        }
        assertTrue(closed.await(3, TimeUnit.SECONDS))
        assertEquals(listOf(5), frames.toList())
    }
}
