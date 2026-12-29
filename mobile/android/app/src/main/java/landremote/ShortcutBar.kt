package landremote

import java.io.File
import java.io.Serializable
import java.nio.file.Files
import java.nio.file.StandardCopyOption
import org.json.JSONArray
import org.json.JSONObject

/** The card label is display-only. Commands are resolved against the local key table. */
data class ShortcutItem(
    val combo: String,
    val label: String,
    val command: String = combo,
) : Serializable

/** Fixed settings actions. Never read a system action or confirmation from the shortcut catalog. */
internal enum class SystemAction(val label: String, val combo: String) {
    DESKTOP("显示桌面", "Win+D"),
    TASK_VIEW("任务视图", "Win+Tab"),
    SWITCH_APP("切换应用", "Alt+Tab"),
    SCREENSHOT("区域截图", "Win+Shift+S"),
    LOCK("锁定电脑", "Win+L"),
}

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
        val keys = when {
            name == "Start" -> listOf(WIN)
            '+' in name -> resolve(name.split('+')) ?: return emptyList()
            else -> {
                val usage = pcKeys[name] ?: return emptyList()
                if (caps && usage in 0x04..0x1d && pending.all { it == SHIFT }) {
                    if (!pending.add(SHIFT)) pending.remove(SHIFT)
                }
                (pending + usage).toList()
            }
        }
        return edges(keys)
    }

    internal fun systemAction(action: SystemAction, lockConfirmed: Boolean = false): List<KeyboardMapper.Edge> {
        cancel()
        val keys = resolve(action.combo.split('+')) ?: return emptyList()
        return edges(keys, action == SystemAction.LOCK && lockConfirmed)
    }

    private fun edges(keys: List<Int>, confirmedLock: Boolean = false): List<KeyboardMapper.Edge> {
        if (!allowed(keys, confirmedLock)) return emptyList()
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

        private val desktopChords = setOf(
            setOf(WIN), setOf(WIN, 0x07), setOf(WIN, 0x2b), setOf(WIN, SHIFT, 0x16),
        )

        // Check HID usages, including aliases, before emitting any modifier.
        private fun allowed(keys: List<Int>, confirmedLock: Boolean = false) =
            keys.size in 1..4 && keys.distinct().size == keys.size && KeyboardMapper.safeChord(keys) &&
                (WIN !in keys || keys.toSet() in desktopChords ||
                    confirmedLock && keys == listOf(WIN, pcKeys.getValue("L")))

        internal fun ordered(names: List<String>) = names.sortedBy { it !in modifiers }

        private fun resolve(names: List<String>): List<Int>? {
            return ordered(names).map { modifiers[it] ?: pcKeys[it] ?: return null }
        }

        internal fun chordError(names: List<String>): String? {
            if (names.isEmpty()) return "请选择按键"
            if (names.size > 4) return "最多选择 4 个按键"
            if (CAPS in names || "Num Lock" in names || "Scroll Lock" in names) return "不能发送锁定键"
            val keys = resolve(names) ?: return "不支持此按键"
            if (keys.all { it in modifiers.values } && keys != listOf(WIN)) return "请再选择一个普通按键"
            if (!allowed(keys)) return "为保护远端电脑，不能使用此组合键"
            return null
        }
    }
}

/** Persist just the visible key names and labels. Never execute a command from disk. */
internal class ShortcutCatalog private constructor(val cards: List<ShortcutItem>) {
    fun put(index: Int?, keys: List<String>, label: String): ShortcutCatalog {
        val item = custom(keys, label)
        val next = cards.toMutableList()
        if (index == null) next.add(0, item) else next[index] = item
        return ShortcutCatalog(next)
    }

    fun remove(index: Int) = ShortcutCatalog(cards.toMutableList().apply { removeAt(index) })

    fun encode(): String {
        val array = JSONArray()
        for (item in cards) array.put(JSONObject().put("combo", item.combo).put("label", item.label))
        return array.toString()
    }

    fun save(file: File) {
        val temp = File.createTempFile("shortcuts", ".tmp", file.parentFile)
        try {
            temp.writeBytes(encode().encodeToByteArray(throwOnInvalidSequence = true))
            Files.move(temp.toPath(), file.toPath(), StandardCopyOption.ATOMIC_MOVE, StandardCopyOption.REPLACE_EXISTING)
        } finally {
            temp.delete()
        }
    }

    companion object {
        fun defaults() = ShortcutCatalog(ShortcutBar.items)

        fun validName(name: String) =
            name.isNotBlank() && name.codePointCount(0, name.length) <= 5 &&
                name.codePoints().noneMatch { it in 0xd800..0xdfff || Character.isISOControl(it) }

        private fun custom(keys: List<String>, label: String): ShortcutItem {
            require(ShortcutBar.chordError(keys) == null)
            require(validName(label))
            val combo = ShortcutBar.ordered(keys).joinToString("+")
            return ShortcutItem(combo, label.trim(), if (combo == "Win") "Start" else combo)
        }

        fun decode(text: String): ShortcutCatalog {
            val array = JSONArray(text)
            return ShortcutCatalog(List(array.length()) { index ->
                val entry = array.getJSONObject(index)
                require(entry.length() == 2)
                val combo = entry.get("combo")
                val label = entry.get("label")
                require(combo is String && label is String)
                // The default local latch never emits a raw lock key.
                if (combo == ShortcutBar.CAPS) {
                    ShortcutBar.items.single { it.combo == combo && it.label == label }
                } else custom(combo.split('+'), label)
            })
        }

        fun load(file: File): ShortcutCatalog =
            if (file.exists()) decode(file.readBytes().decodeToString(throwOnInvalidSequence = true)) else defaults()
    }
}
