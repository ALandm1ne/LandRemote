package landremote

import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.ObjectInputStream
import java.io.ObjectOutputStream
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

    private fun chord(name: String, vararg usages: Int) {
        val edges = bar.press(name)
        assertEquals(name, usages.map { KeyboardMapper.Edge(it, true) } +
            usages.reversed().map { KeyboardMapper.Edge(it, false) }, edges)
    }

    @Test fun twelveSerializableCardsAndCompleteOfficeChords() {
        val expected = mapOf(
            "Caps Lock" to intArrayOf(),
            "Ctrl+C" to intArrayOf(224, 6), "Ctrl+V" to intArrayOf(224, 25),
            "Ctrl+X" to intArrayOf(224, 27), "Ctrl+A" to intArrayOf(224, 4),
            "Ctrl+Z" to intArrayOf(224, 29), "Ctrl+S" to intArrayOf(224, 22),
            "Win" to intArrayOf(227), "Win+D" to intArrayOf(227, 7),
            "Win+Tab" to intArrayOf(227, 43), "Win+Shift+S" to intArrayOf(227, 225, 22),
            "Alt+Tab" to intArrayOf(226, 43),
        )
        assertEquals(expected.keys.toList(), ShortcutBar.items.map { it.combo })
        for (item in ShortcutBar.items) {
            assertTrue(item.label.isNotBlank())
            val bytes = ByteArrayOutputStream()
            ObjectOutputStream(bytes).use { it.writeObject(item) }
            val roundTrip = ObjectInputStream(ByteArrayInputStream(bytes.toByteArray())).use { it.readObject() }
            assertEquals(item, roundTrip)
            chord(item.command, *expected.getValue(item.combo))
        }
    }

    @Test fun pcPagesCoverAllRequestedUsages() {
        assertEquals(2, ShortcutBar.pages.size)
        val expected = (0x04..0x31) + (0x33..0x38) + (0x3a..0x46) + (0x49..0x52)
        val codes = ShortcutBar.pages.flatten().flatten().map { name ->
            val edges = bar.press(name)
            assertEquals(name, 2, edges.size)
            assertTrue(edges.first().down)
            assertEquals(edges.first().copy(down = false), edges.last())
            edges.first().usage
        }
        assertEquals(expected, codes.sorted())
        chord("0", 0x27)
        chord("Q", 0x14)
        chord("F12", 0x45)
        chord("PrtScr", 0x46)
        chord("\\", 0x31)
        chord(";", 0x33)
        chord("◀", 0x50)
        chord("▶", 0x4f)
        chord("▲", 0x52)
        chord("▼", 0x51)
    }

    @Test fun capsIsLocalAndDoesNotModifyShortcutsOrNumbers() {
        chord("Caps Lock")
        assertEquals(setOf("Caps Lock"), bar.selected)
        chord("A", 0xe1, 4)
        chord("Shift")
        chord("Z", 0x1d)
        chord("1", 0x1e)
        chord("Ctrl+C", 0xe0, 6)
        chord("Ctrl")
        chord("S", 0xe0, 0x16)
        chord("Caps Lock")
        chord("A", 4)
        chord("Caps Lock")
        bar.cancel()
        chord("A", 4)
    }

    @Test fun modifiersToggleAreOneShotAndCannotBypassFilters() {
        chord("Ctrl")
        chord("Ctrl")
        chord("A", 4)
        chord("Win")
        chord("Shift")
        assertEquals(setOf("Win", "Shift"), bar.selected)
        chord("S", 0xe3, 0xe1, 0x16)
        assertTrue(bar.selected.isEmpty())
        chord("S", 0x16)
        chord("Win")
        chord("Tab", 0xe3, 0x2b)
        chord("Alt")
        bar.clearModifiers()
        chord("Tab", 0x2b)
        for (keys in listOf(
            listOf("Ctrl", "Alt", "Del"), listOf("Alt", "Ctrl", "Del"),
            listOf("Shift", "Ctrl", "Esc"), listOf("Win", "R"),
            listOf("Win", "L"), listOf("Ctrl", "Win", "D"),
        )) {
            keys.forEach { chord(it) }
            assertTrue(bar.selected.isEmpty())
        }
    }
}
