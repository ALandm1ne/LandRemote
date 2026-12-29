package landremote

import org.junit.Assert.*
import org.junit.Test

class ShortcutBarTest {
    private val bar = ShortcutBar()

    @Test fun oneShotUsesReverseReleaseAndNoPersistentLock() {
        assertTrue(bar.press("Ctrl").isEmpty())
        assertTrue(bar.press("Shift").isEmpty())
        val edges = bar.press("←")
        assertEquals(listOf(224, 225, 80, 80, 225, 224), edges.map { it.usage })
        assertEquals(listOf(true, true, true, false, false, false), edges.map { it.down })
        assertTrue(bar.selected.isEmpty())
        assertEquals(2, bar.press("Tab").size)
        assertEquals(listOf(224, 25, 25, 224), bar.press("Ctrl+V").map { it.usage })
    }

    @Test fun cancelAndUnsupportedNamesNeverSend() {
        bar.press("Alt")
        bar.cancel()
        assertTrue(bar.selected.isEmpty())
        for (name in listOf("Win+R", "Ctrl+Alt+Del", "SAS", "CapsLock", "Delete")) {
            bar.press("Ctrl")
            assertTrue(bar.press(name).isEmpty())
            assertTrue(bar.selected.isEmpty())
        }
    }
}
