package landremote

/**
 * Input only from an identified physical SOURCE_KEYBOARD. The caller must exclude
 * virtual devices, software IME events, shortcuts consumed by Android and system keys.
 * Native key codes never leave this mapper.
 */
class KeyboardMapper {
    data class Edge(val usage: Int, val down: Boolean) {
        val page = KEYBOARD_PAGE
        val modifierBit get() = if (usage in 0xe0..0xe7) 1 shl (usage - 0xe0) else 0
    }

    private data class Holder(val device: Int, val source: Int, val physical: Int)
    private val held = linkedMapOf<Holder, Int>()

    val hasHolders get() = held.isNotEmpty()
    fun holds(device: Int) = held.keys.any { it.device == device }

    // Check the whole set so changing key order or devices cannot bypass a restriction.
    fun allowed(keyCode: Int, scanCode: Int): Boolean {
        val code = usage(keyCode, scanCode) ?: return false
        if (code == 0xe3 || code == 0xe7 || code in 0x7f..0x81) return false
        return safeChord(held.values + code)
    }

    fun key(
        deviceId: Int, source: Int, keyCode: Int, scanCode: Int, down: Boolean,
        repeatCount: Int = 0, fromIme: Boolean = false,
    ): Edge? {
        if (deviceId <= 0 || source and SOURCE_KEYBOARD != SOURCE_KEYBOARD ||
            fromIme || scanCode < 0 || (down && repeatCount != 0)
        ) return null
        val holder = Holder(deviceId, source, if (scanCode == 0) -keyCode else scanCode)
        if (!down) return release(holder)
        if (holder in held) return null
        val usage = usage(keyCode, scanCode) ?: return null
        // Caps, Scroll and Num lock are synchronized only via verified snapshots.
        if (usage == 0x39 || usage == 0x47 || usage == 0x53) return null
        val first = usage !in held.values
        held[holder] = usage
        return if (first) Edge(usage, true) else null
    }

    private fun release(holder: Holder): Edge? {
        val usage = held.remove(holder) ?: return null
        return if (usage in held.values) null else Edge(usage, false)
    }

    /** Call without arguments on blur/pause, or with an unplugged device ID. */
    fun neutralize(deviceId: Int? = null): List<Edge> =
        held.keys.filter { deviceId == null || it.device == deviceId }.asReversed().mapNotNull(::release)

    companion object {
        const val KEYBOARD_PAGE = 0x07
        const val SOURCE_KEYBOARD = 0x101

        /** Check an entire HID chord before sending even its first modifier. */
        internal fun safeChord(keys: Collection<Int>): Boolean {
            if (keys.any { it == 0x39 || it == 0x47 || it == 0x53 }) return false
            val ctrl = 0xe0 in keys || 0xe4 in keys
            val alt = 0xe2 in keys || 0xe6 in keys
            val shift = 0xe1 in keys || 0xe5 in keys
            val win = 0xe3 in keys || 0xe7 in keys
            return !(ctrl && alt && 0x4c in keys || ctrl && shift && 0x29 in keys ||
                win && 0x15 in keys)
        }

        // Android KeyEvent constants are stable numeric IDs. Avoid an android.jar
        // dependency in the portable state machine. No private consumer aliases.
        fun usage(keyCode: Int, scanCode: Int = 0): Int? {
            val logical = when (keyCode) {
                0 -> return physical(scanCode) // KEYCODE_UNKNOWN with a known evdev key
                in 29..54 -> keyCode - 29 + 0x04 // A to Z
                in 8..16 -> keyCode - 8 + 0x1e
                7 -> 0x27
                66 -> 0x28
                111 -> 0x29
                67 -> 0x2a
                61 -> 0x2b
                62 -> 0x2c
                in 69..73 -> keyCode - 69 + 0x2d // minus to backslash
                74 -> 0x33
                75 -> 0x34
                68 -> 0x35
                55 -> 0x36
                56 -> 0x37
                76 -> 0x38
                115 -> 0x39
                in 131..142 -> keyCode - 131 + 0x3a // F1 to F12
                120 -> 0x46
                116 -> 0x47
                121 -> 0x48
                124 -> 0x49
                122 -> 0x4a
                92 -> 0x4b
                112 -> 0x4c
                123 -> 0x4d
                93 -> 0x4e
                22 -> 0x4f
                21 -> 0x50
                20 -> 0x51
                19 -> 0x52
                143 -> 0x53
                in 154..157 -> keyCode - 154 + 0x54
                160 -> 0x58
                in 145..153 -> keyCode - 145 + 0x59
                144 -> 0x62
                158 -> 0x63
                82 -> 0x65
                164 -> 0x7f
                24 -> 0x80
                25 -> 0x81
                159 -> 0x85
                217 -> 0x87
                215 -> 0x88
                216 -> 0x89
                214 -> 0x8a
                213 -> 0x8b
                113 -> 0xe0 // left Ctrl, Shift, Alt, GUI
                59 -> 0xe1
                57 -> 0xe2
                117 -> 0xe3
                114 -> 0xe4 // right Ctrl, Shift, Alt, GUI
                60 -> 0xe5
                58 -> 0xe6
                118 -> 0xe7
                else -> return null
            }
            // Printable positions can be relabelled by a layout. Preserve their
            // physical position and distinguish ISO backslash from ANSI backslash.
            val position = physical(scanCode) ?: return logical
            if (logical in 0x04..0x38 && (position in 0x04..0x38 || position == 0x64)) return position
            return logical.takeIf { it == position }
        }

        private val topRow = intArrayOf(20, 26, 8, 21, 23, 28, 24, 12, 18, 19, 47, 48)
        private val homeRow = intArrayOf(4, 22, 7, 9, 10, 11, 13, 14, 15, 51, 52, 53)
        private val bottomRow = intArrayOf(29, 27, 6, 25, 5, 17, 16, 54, 55, 56)

        private fun physical(scanCode: Int): Int? = when (scanCode) {
            1 -> 0x29
            in 2..13 -> scanCode - 2 + 0x1e
            14 -> 0x2a
            15 -> 0x2b
            in 16..27 -> topRow[scanCode - 16]
            28 -> 0x28
            29 -> 0xe0
            in 30..41 -> homeRow[scanCode - 30]
            42 -> 0xe1
            43 -> 0x31
            in 44..53 -> bottomRow[scanCode - 44]
            54 -> 0xe5
            55 -> 0x55
            56 -> 0xe2
            57 -> 0x2c
            58 -> 0x39
            in 59..68 -> scanCode - 59 + 0x3a
            69 -> 0x53
            70 -> 0x47
            in 71..73 -> scanCode - 71 + 0x5f
            74 -> 0x56
            in 75..77 -> scanCode - 75 + 0x5c
            78 -> 0x57
            in 79..81 -> scanCode - 79 + 0x59
            82 -> 0x62
            83 -> 0x63
            86 -> 0x64
            87 -> 0x44
            88 -> 0x45
            89 -> 0x87
            92 -> 0x8a
            93 -> 0x88
            94 -> 0x8b
            95, 121 -> 0x85
            96 -> 0x58
            97 -> 0xe4
            98 -> 0x54
            99 -> 0x46
            100 -> 0xe6
            102 -> 0x4a
            103 -> 0x52
            104 -> 0x4b
            105 -> 0x50
            106 -> 0x4f
            107 -> 0x4d
            108 -> 0x51
            109 -> 0x4e
            110 -> 0x49
            111 -> 0x4c
            113 -> 0x7f
            114 -> 0x81
            115 -> 0x80
            119 -> 0x48
            124 -> 0x89
            125 -> 0xe3
            126 -> 0xe7
            127, 139 -> 0x65
            in 183..194 -> scanCode - 183 + 0x68
            else -> null
        }
    }
}
