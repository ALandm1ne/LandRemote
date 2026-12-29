package landremote

import java.io.Serializable

/** The card label is display-only. Commands are resolved against the local key table. */
data class ShortcutItem(
    val combo: String,
    val label: String,
    val command: String = combo,
) : Serializable

/** Sticky modifiers never send a down until the entire action has passed validation. */
class ShortcutBar {
    private val armed = linkedSetOf<String>()
    private var caps = false
    val selected: Set<String> get() = if (caps) armed + CAPS else armed.toSet()

    fun clearModifiers() = armed.clear()

    fun cancel() {
        clearModifiers()
        caps = false
    }

    fun press(name: String): List<KeyboardMapper.Edge> {
        if (name in modifiers) {
            if (!armed.add(name)) armed.remove(name)
            return emptyList()
        }
        val pending = armed.map { modifiers.getValue(it) }.toMutableSet()
        clearModifiers()
        // Lock snapshots cannot be conveyed by raw HID edges. Latch Shift locally for
        // letters only, leaving shortcuts, numbers and the host's lock state untouched.
        if (name == CAPS) {
            caps = !caps
            return emptyList()
        }
        val preset = actions[name]
        val keys = if (preset != null) {
            preset
        } else {
            val usage = pcKeys[name] ?: return emptyList()
            if (caps && usage in 0x04..0x1d && pending.all { it == SHIFT }) {
                if (!pending.add(SHIFT)) pending.remove(SHIFT)
            }
            (pending + usage).toList()
        }
        if (!KeyboardMapper.safeChord(keys)) return emptyList()
        // Only the four explicit desktop actions may use the GUI key, even when
        // assembled via the PC keyboard. No free-form Win+R, Win+L, etc.
        if (WIN in keys && keys.toSet() !in desktopChords) return emptyList()
        return keys.map { KeyboardMapper.Edge(it, true) } +
            keys.asReversed().map { KeyboardMapper.Edge(it, false) }
    }

    companion object {
        const val CAPS = "Caps Lock"
        private const val SHIFT = 0xe1
        private const val WIN = 0xe3
        private val modifiers = mapOf("Ctrl" to 0xe0, "Shift" to SHIFT, "Alt" to 0xe2, "Win" to WIN)
        val modifierNames = modifiers.keys

        val items = listOf(
            ShortcutItem(CAPS, "大小写锁定"),
            ShortcutItem("Ctrl+C", "复制"),
            ShortcutItem("Ctrl+V", "粘贴"),
            ShortcutItem("Ctrl+X", "剪切"),
            ShortcutItem("Ctrl+A", "全选"),
            ShortcutItem("Ctrl+Z", "撤销"),
            ShortcutItem("Ctrl+S", "保存"),
            ShortcutItem("Win", "开始", "Start"),
            ShortcutItem("Win+D", "显示桌面"),
            ShortcutItem("Win+Tab", "切换窗口"),
            ShortcutItem("Win+Shift+S", "截图"),
            ShortcutItem("Alt+Tab", "切换应用"),
        )

        val pages = listOf(
            listOf(
                "1234567890".map(Char::toString),
                "QWERTYUIOP".map(Char::toString),
                "ASDFGHJKL".map(Char::toString),
                "ZXCVBNM".map(Char::toString),
                listOf("Backspace", "Space", "Enter"),
            ),
            listOf(
                (1..6).map { "F$it" },
                (7..12).map { "F$it" },
                "-=[]\\;',./".map(Char::toString),
                listOf("Esc", "Tab", "`", "PrtScr", "Ins", "Home", "PgUp"),
                listOf("◀", "▲", "▼", "▶", "Del", "End", "PgDn"),
            ),
        )
        private val pcKeys = buildMap<String, Int> {
            fun row(keys: String, start: Int) {
                keys.forEachIndexed { i, c -> put(c.toString(), start + i) }
            }
            row("ABCDEFGHIJKLMNOPQRSTUVWXYZ", 0x04)
            row("1234567890", 0x1e)
            row("-=[]\\", 0x2d)
            row(";'`,./", 0x33)
            row("▶◀▼▲", 0x4f)
            row("→←↓↑", 0x4f)
            for (n in 1..12) put("F$n", 0x39 + n)
            put("Enter", 0x28)
            put("Esc", 0x29)
            put("Backspace", 0x2a)
            put("Tab", 0x2b)
            put("Space", 0x2c)
            put("PrtScr", 0x46)
            put("Ins", 0x49)
            put("Home", 0x4a)
            put("PgUp", 0x4b)
            put("Del", 0x4c)
            put("End", 0x4d)
            put("PgDn", 0x4e)
        }

        private val actions = items.filterNot { it.command == CAPS }.associate { item ->
            item.command to item.combo.split('+').map { modifiers[it] ?: pcKeys.getValue(it) }
        }
        private val desktopChords = setOf(
            setOf(WIN), setOf(WIN, 0x07), setOf(WIN, 0x2b), setOf(WIN, SHIFT, 0x16),
        )
    }
}
