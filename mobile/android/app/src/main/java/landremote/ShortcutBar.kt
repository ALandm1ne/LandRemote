package landremote

/** Arming is local. A single named action emits the whole chord, including releases. */
class ShortcutBar {
    private val armed = linkedSetOf<Int>()
    val selected get() = modifiers.filterValues { it in armed }.keys

    fun cancel() = armed.clear()

    fun press(name: String): List<KeyboardMapper.Edge> {
        modifiers[name]?.let {
            if (!armed.add(it)) armed.remove(it)
            return emptyList()
        }
        val sequence = actions[name]
        if (sequence == null) {
            cancel()
            return emptyList()
        }
        val keys = (armed.toList() + sequence).distinct()
        cancel()
        return keys.map { KeyboardMapper.Edge(it, true) } +
            keys.asReversed().map { KeyboardMapper.Edge(it, false) }
    }

    companion object {
        private val modifiers = mapOf("Ctrl" to 0xe0, "Shift" to 0xe1, "Alt" to 0xe2)
        private val actions = mapOf(
            "Esc" to listOf(0x29), "Tab" to listOf(0x2b), "Enter" to listOf(0x28),
            "Backspace" to listOf(0x2a), "←" to listOf(0x50), "↑" to listOf(0x52),
            "↓" to listOf(0x51), "→" to listOf(0x4f), "Ctrl+C" to listOf(0xe0, 0x06),
            "Ctrl+V" to listOf(0xe0, 0x19), "Ctrl+A" to listOf(0xe0, 0x04), "Ctrl+Z" to listOf(0xe0, 0x1d),
        )
        val labels = modifiers.keys + actions.keys
    }
}
