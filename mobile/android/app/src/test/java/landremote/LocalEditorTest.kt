package landremote

import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test
import java.io.File

class LocalEditorTest {
    private fun LocalEditor.restart() {
        revoke()
        assertTrue(bound(bind()))
    }

    private fun editing() = LocalEditor().apply { assertTrue(bound(bind())) }

    @Test fun sharedUnicodePolicyIncludesInvalidUtf8() {
        val viewport = File(checkNotNull(System.getProperty("viewportGolden")))
        val fixture = File(viewport.parentFile, "unicode-policy-golden.json")
        val policy = JSONObject(fixture.readText(Charsets.UTF_8))
        assertEquals("17.0.0", policy.getString("unicodeVersion"))
        for (kind in listOf("valid", "invalid")) {
            val rows = policy.getJSONArray(kind)
            assertTrue(rows.length() > 0)
            for (i in 0 until rows.length()) {
                val row = rows.getJSONObject(i)
                val bytes = row.getString("hex").chunked(2).map { it.toInt(16).toByte() }.toByteArray()
                assertEquals(row.getString("name"), kind == "valid", SafeText.accepts(bytes))
            }
        }
    }

    @Test fun originalUnitsNeverRepairedOrNormalized() {
        for (bad in listOf(
            "", "\uD800", "x\uDFFF", "\uD800x", "x\u200d", "x\ufe0f\ufe0e",
            "a\u200cب", "क्".repeat(8) + "क", "x" + "𝅥".repeat(8), "你".repeat(65), "a\r\nb",
        )) assertFalse(SafeText.accepts(bad))
        for (ok in listOf("\uFFFD", "✈️", "你".repeat(64), "ک\u200cک", "क्".repeat(7) + "क")) {
            assertTrue(SafeText.accepts(ok))
        }
        val editor = editing()
        val original = "e\u0301"
        editor.update(original, false)
        val action = checkNotNull(editor.freeze(checkNotNull(editor.preview())))
        assertArrayEquals(original.encodeToByteArray(), action.takeOnce())
        assertNull(action.takeOnce())
    }

    @Test fun commitUnmarkAndBatchesAreLocalOnly() {
        val editor = editing()
        repeat(16) { assertTrue(editor.beginBatchEdit()) }
        assertTrue(editor.update("pin", true))
        assertTrue(editor.update("拼", false))
        repeat(15) {
            assertTrue(editor.endBatchEdit())
            assertNull(editor.preview())
        }
        assertTrue(editor.endBatchEdit())
        val old = checkNotNull(editor.preview())
        editor.update("拼音", true)
        assertNull(editor.preview())
        assertNull(editor.freeze(old))
        editor.update("拼音", false)
        val current = checkNotNull(editor.preview())
        editor.update("拼音", false)
        assertEquals(current, editor.preview())
        assertNull(editor.freeze(old))
        val first = checkNotNull(editor.freeze(current))
        assertNull(editor.freeze(current))
        assertEquals(current.editorGeneration, first.editorGeneration)
        assertEquals(current.editRevision, first.editRevision)
        editor.restart()
        assertNull(first.takeOnce())
        editor.update("拼音", false)
        assertNull(editor.freeze(current))
        val second = checkNotNull(editor.freeze(checkNotNull(editor.preview())))
        assertNotEquals(first.actionID, second.actionID)
        assertNotEquals(first.editorGeneration, second.editorGeneration)
    }

    @Test fun batchErrorsStalePreviewsAndContextLimitsFailClosed() {
        val editor = editing()
        editor.update("ok", false)
        val preview = checkNotNull(editor.preview())
        assertFalse(editor.update("a".repeat(257), false))
        assertNull(editor.freeze(preview))
        assertTrue(editor.update("ok", false))
        assertNull(editor.freeze(preview))
        assertTrue(editor.update("a".repeat(256), false))
        assertNull(editor.preview())
        assertFalse(editor.endBatchEdit())
        assertFalse(editor.editing)
        editor.restart()
        repeat(16) { editor.beginBatchEdit() }
        assertFalse(editor.beginBatchEdit())
        assertFalse(editor.editing)
        editor.restart()
        assertNull(editor.preview())
        editor.update("ok", false)
        val frozen = checkNotNull(editor.freeze(checkNotNull(editor.preview())))
        assertFalse(editor.update("late", false))
        assertNull(frozen.takeOnce())
    }

    @Test fun onlyMatchingBoundUnlocksAndFrozenActionCannotRepeat() {
        val state = LocalEditor()
        assertFalse(state.editing)
        val generation = state.bind()
        assertFalse(state.bound(generation + 1uL))
        assertFalse(state.editing)
        assertTrue(state.bound(generation))
        assertTrue(state.update("你好", false))
        val action = checkNotNull(state.freeze(checkNotNull(state.preview())))
        assertEquals(LocalEditor.Phase.Frozen, state.phase)
        assertTrue(state.prepare(action))
        assertFalse(state.prepare(action))
        state.sent()
        assertEquals(LocalEditor.Phase.Sent, state.phase)
        state.revoke()
        assertNull(action.takeOnce())
        assertFalse(state.bound(generation))
    }
}
