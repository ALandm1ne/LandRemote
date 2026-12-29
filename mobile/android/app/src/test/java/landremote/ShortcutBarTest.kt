package landremote

import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.ObjectInputStream
import java.io.ObjectOutputStream
import java.nio.file.Files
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
        for (name in listOf("Win+R", "Win+L", "Ctrl+Alt+Del", "SAS", "Reboot", "Shutdown", "CapsLock", "Delete")) {
            bar.press("Ctrl")
            assertTrue(bar.press(name).isEmpty())
            assertTrue(bar.selected.isEmpty())
        }
    }

    @Test fun systemActionsUseOnlyFixedChordsWithOneExplicitLockException() {
        val chords = listOf(
            listOf(0xe3, 0x07), listOf(0xe3, 0x2b), listOf(0xe2, 0x2b),
            listOf(0xe3, 0xe1, 0x16), listOf(0xe3, 0x0f),
        )
        assertEquals(listOf("Win+D", "Win+Tab", "Alt+Tab", "Win+Shift+S", "Win+L"),
            SystemAction.entries.map { it.combo })
        for ((action, usages) in SystemAction.entries.zip(chords)) {
            bar.press("Ctrl")
            val edges = bar.systemAction(action, lockConfirmed = action == SystemAction.LOCK)
            assertEquals(usages.map { KeyboardMapper.Edge(it, true) } +
                usages.asReversed().map { KeyboardMapper.Edge(it, false) }, edges)
            assertTrue(bar.selected.isEmpty())
        }
        assertTrue(bar.systemAction(SystemAction.LOCK).isEmpty())
        assertTrue(bar.press("Win+L").isEmpty())
        assertTrue(bar.press("Ctrl+Alt+Del").isEmpty())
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

    @Test fun customCardsCanBeAddedUpdatedDeletedAndRestored() {
        val defaults = ShortcutCatalog.defaults()
        val added = defaults.put(null, listOf("S", "Ctrl", "Alt", "Shift"), "另存为")
        assertEquals(13, added.cards.size)
        assertEquals(ShortcutItem("Ctrl+Alt+Shift+S", "另存为"), added.cards.first())
        chord(added.cards.first().command, 0xe0, 0xe2, 0xe1, 0x16)
        assertEquals(ShortcutBar.items, added.cards.drop(1))
        val updated = added.put(0, listOf("Win", "Tab"), "切换窗口")
        assertEquals("切换窗口", updated.cards.first().label)
        chord(updated.cards.first().command, 0xe3, 0x2b)
        val removed = updated.remove(0)
        assertEquals(defaults.cards, removed.cards)
        val empty = removed.cards.fold(removed) { catalog, _ -> catalog.remove(0) }
        assertTrue(ShortcutCatalog.decode(empty.encode()).cards.isEmpty())
        assertEquals(12, ShortcutCatalog.defaults().cards.size)
    }

    @Test fun nameLimitCountsUnicodeCodePointsAndRejectsBlankOrMultilineLabels() {
        val catalog = ShortcutCatalog.defaults()
        val name = "切换到窗口"
        for (label in listOf(name, "🔍搜索文件")) {
            assertEquals(label, catalog.put(null, listOf("F3"), label).cards.first().label)
        }
        for (bad in listOf("   ", "", name + "一", "🔍搜索文件夹", "换\n行", "\ud800")) {
            assertThrows(IllegalArgumentException::class.java) { catalog.put(null, listOf("F3"), bad) }
        }
    }

    @Test fun invalidCardsCannotBypassChordSafetyOrFourKeyLimit() {
        val catalog = ShortcutCatalog.defaults()
        for (combo in listOf(
            "", "Ctrl+Alt+Del", "Del+Alt+Ctrl", "Ctrl+Shift+Alt+Del", "Esc+Ctrl+Shift",
            "Win+L", "R+Win", "Win+Ctrl+D", "Shift+Caps Lock", "Scroll Lock", "Num Lock",
            "Ctrl+Shift+Alt+A+B", "Ctrl+Ctrl+S", "←+◀", "Ctrl++A", "Unknown",
        )) {
            val names = combo.split('+')
            assertNotNull(ShortcutBar.chordError(names))
            assertThrows(IllegalArgumentException::class.java) { catalog.put(null, names, "测试") }
            assertThrows(IllegalArgumentException::class.java) {
                ShortcutCatalog.decode("""[{"combo":"$combo","label":"测试"}]""")
            }
            assertTrue(combo, bar.press(combo).isEmpty())
            assertTrue(bar.selected.isEmpty())
        }
        assertThrows(IllegalArgumentException::class.java) {
            ShortcutCatalog.decode("""[{"combo":"Ctrl+C","label":"复制","command":"Win+R"}]""")
        }
        assertThrows(IllegalArgumentException::class.java) { catalog.put(null, emptyList(), "空") }
        assertThrows(IllegalArgumentException::class.java) { catalog.put(null, listOf(ShortcutBar.CAPS), "锁定") }
    }

    @Test fun fileRoundTripPreservesUtf8AndRegeneratesCommands() {
        val dir = Files.createTempDirectory("shortcut-cards").toFile()
        val file = File(dir, "shortcuts.json")
        try {
            val original = ShortcutCatalog.load(file)
            assertEquals(ShortcutBar.items, original.cards)
            val custom = original.remove(1)
                .put(null, listOf("Win"), "开始菜单")
                .put(null, listOf("Ctrl", "\\"), "引\"号\\")
            custom.save(file)
            val bytes = file.readBytes()
            assertEquals('['.code, bytes.first().toInt())
            assertFalse(bytes.contains(13.toByte()))
            val restored = ShortcutCatalog.load(file)
            assertEquals(custom.cards, restored.cards)
            chord(restored.cards[0].command, 0xe0, 0x31)
            chord(restored.cards[1].command, 0xe3)
            chord(restored.cards[2].command)
            assertEquals(setOf(ShortcutBar.CAPS), bar.selected)
            ShortcutCatalog.defaults().save(file)
            assertEquals(ShortcutBar.items, ShortcutCatalog.load(file).cards)
            file.writeBytes(byteArrayOf(0xc3.toByte(), 0x28))
            assertThrows(java.nio.charset.CharacterCodingException::class.java) { ShortcutCatalog.load(file) }
        } finally {
            file.delete()
            dir.delete()
        }
    }
}
