package landremote

import android.os.PowerManager
import android.view.WindowManager
import android.view.inputmethod.EditorInfo
import android.widget.Button
import android.widget.LinearLayout
import android.widget.EditText
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onNodeWithText
import androidx.test.ext.junit.runners.AndroidJUnit4
import org.junit.Assert.*
import org.junit.Assume.assumeTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith

@RunWith(AndroidJUnit4::class)
class ReadOnlyTest {
    @get:Rule val compose = createAndroidComposeRule<MainActivity>()

    @Test fun launchesCoveredWithoutRestoringIntentOrInput() {
        val home = if (ControllerBinding.factory == null) "只读观察" else "我的设备"
        compose.onNodeWithText(home).assertIsDisplayed()
        if (ControllerBinding.factory == null) compose.onNodeWithText("只读连接").assertIsNotEnabled()
        compose.onNodeWithText("断开").assertDoesNotExist()
        compose.onNodeWithText("发送文字").assertDoesNotExist()
        compose.runOnIdle {
            val activity = compose.activity
            assertTrue(activity.viewer.covered)
            assertTrue((activity.window.attributes.flags and WindowManager.LayoutParams.FLAG_SECURE) != 0)
        }
        compose.activityRule.scenario.recreate()
        compose.onNodeWithText(home).assertIsDisplayed()
        compose.onNodeWithText("断开").assertDoesNotExist()
        compose.runOnIdle { assertTrue(compose.activity.viewer.covered) }
    }

    @Test fun boundClientOnlyReportsReadOnlyStatus() {
        val factory = ControllerBinding.factory
        assumeTrue("Requires the arm64 gomobile AAR", factory != null)
        val states = mutableListOf<ControllerStatus>()
        val events = object : NativeEvents {
            override fun onState(stateJSON: String) {
                states.add(WireCodec.decodeStatus(stateJSON))
            }
            override fun onVideoConfig(configJSON: String, budgetJSON: String) = fail("No connection")
            override fun onVideoAU(packet: ByteArray) = 2
            override fun onError(code: String, message: String) = fail("Unexpected controller error")
        }
        val client = checkNotNull(factory).open(compose.activity.noBackupFilesDir.absolutePath, events)
        try {
            fun request(json: String) = WireCodec.decodeResponse(client.request(json))
            assertEquals(AudioPrefs(true, true), request(WireCodec.setAudio(true, true)).audio)
            assertEquals(MediaPrefs(14, 60), request(WireCodec.setMediaPrefs(14, 60)).mediaPrefs)
            assertEquals(MediaPrefs(14, 30), request(WireCodec.setMediaPrefs(maxFps = 30)).mediaPrefs)
            val stats = checkNotNull(request(WireCodec.stats()).stats)
            assertFalse(stats.active)
            assertTrue(stats.audioEnabled && stats.audioMuted)
            assertEquals(14, stats.targetBitrateMbps)
            assertEquals(30, stats.requestedFpsCap)
            assertEquals(ControllerResponse(true), request(WireCodec.setDisplayEnabled(true)))
            assertEquals(DisplayStateSnapshot(), request(WireCodec.getDisplayState()).display)
            val screen = SuperScreenRequest(width = 1260, height = 2800)
            assertEquals("display_unavailable", request(WireCodec.setSuperScreen(screen)).error)
            assertEquals("display_unavailable", request(WireCodec.restoreDisplay()).error)
            for (active in listOf(true, false)) {
                client.setForeground(active)
                val state = WireCodec.decodeStatus(client.request(WireCodec.status()))
                assertEquals(state, states.last())
                assertTrue(state.readOnly)
                assertEquals(active, state.foreground)
                assertEquals("idle", state.state)
                for (probe in listOf(WireCodec.submitTouchTap(1.0, 1.0), WireCodec.submitTextCommit("测试"))) {
                    assertEquals("read_only", WireCodec.decodeResponse(client.request(probe)).error)
                }
            }
        } finally {
            client.close()
        }
    }

    @Test fun composingAndImeDoneNeverFreezeADraft() {
        compose.runOnIdle {
            // Exercise the local adapter in isolation. It has no reference to the bridge.
            val frozen = mutableListOf<LocalEditor.Frozen>()
            val state = LocalEditor().apply { check(bound(bind())) }
            val editor = EditorBar(compose.activity, state, {}) { frozen.add(it) }
            val row = editor.getChildAt(1) as LinearLayout
            val field = row.getChildAt(0) as EditText
            field.setSelection(0)
            val send = row.getChildAt(1) as Button
            val input = checkNotNull(field.onCreateInputConnection(EditorInfo()))
            assertTrue(input.setComposingText("pin", 1))
            assertFalse(send.isEnabled)
            assertTrue(input.beginBatchEdit())
            assertTrue(input.commitText("拼", 1))
            assertFalse(send.isEnabled)
            input.endBatchEdit()
            input.finishComposingText()
            input.performEditorAction(EditorInfo.IME_ACTION_DONE)
            assertTrue(frozen.isEmpty())
            assertTrue(send.isEnabled)
            send.performClick()
            send.performClick()
            assertEquals(1, frozen.size)
            assertArrayEquals("拼".encodeToByteArray(), frozen.single().takeOnce())
            editor.revoke()
            assertFalse(input.commitText("late", 1))
        }
    }

    @Test fun performanceNeverOverridesCostOrThermalSafety() {
        assertEquals(30, ThermalBudget.ceiling(null, false, true))
        assertEquals(30, ThermalBudget.ceiling(PowerManager.THERMAL_STATUS_NONE, false, false))
        assertEquals(30, ThermalBudget.ceiling(PowerManager.THERMAL_STATUS_LIGHT, true, true))
        assertEquals(60, ThermalBudget.ceiling(PowerManager.THERMAL_STATUS_LIGHT, false, true))
        assertEquals(30, ThermalBudget.ceiling(PowerManager.THERMAL_STATUS_MODERATE, false, true))
        assertEquals(0, ThermalBudget.ceiling(PowerManager.THERMAL_STATUS_SEVERE, false, true))
        assertEquals(0, ThermalBudget.ceiling(PowerManager.THERMAL_STATUS_CRITICAL, true, false))
    }
}
