package landremote

import java.nio.charset.CharacterCodingException
import java.util.concurrent.atomic.AtomicLong

/** UI-thread state only. Neither IME updates nor preview changes have any transport. */
class LocalEditor {
    data class Preview(val editorGeneration: Long, val editRevision: Long)

    class Frozen internal constructor(
        val editorGeneration: Long, val editRevision: Long, val actionID: Long,
        private var bytes: ByteArray?,
    ) {
        /** Called only after the owner has independently checked its current grant. */
        @Synchronized fun takeOnce(): ByteArray? = bytes.also { bytes = null }

        @Synchronized internal fun revoke() {
            bytes?.fill(0)
            bytes = null
        }
    }

    var editorGeneration = nextID()
        private set
    var editRevision = 0L
        private set
    var batchDepth = 0
        private set
    var composing = false
        private set
    private var draft = ""
    private var stable = false
    private var frozen: Frozen? = null
    enum class Phase { Closed, BindingTarget, Editing, Frozen, Preparing, Sent, Retired }
    var phase = Phase.Closed
        private set
    val editing get() = phase == Phase.Editing

    fun bind(): ULong {
        check(phase == Phase.Closed || phase == Phase.Retired)
        if (phase == Phase.Retired) editorGeneration = nextID()
        phase = Phase.BindingTarget
        return editorGeneration.toULong()
    }

    fun bound(generation: ULong): Boolean {
        if (phase != Phase.BindingTarget || generation != editorGeneration.toULong()) return false
        phase = Phase.Editing
        return true
    }

    fun prepare(action: Frozen): Boolean {
        if (phase != Phase.Frozen || frozen !== action) return false
        phase = Phase.Preparing
        return true
    }

    fun matches(event: TextStateEvent): Boolean {
        if (phase == Phase.Retired || event.editorGeneration != editorGeneration.toULong()) return false
        if (event.actionID == null) return event.editRevision == null
        val action = frozen ?: return false
        return event.actionID == action.actionID.toULong() && event.editRevision == action.editRevision.toULong()
    }

    fun sent() {
        if (phase == Phase.Preparing) phase = Phase.Sent
    }

    internal var onRetired: (() -> Unit)? = null

    fun revoke() {
        phase = Phase.Retired
        editRevision = 0
        frozen?.revoke()
        frozen = null
        batchDepth = 0
        composing = false
        stable = false
        draft = ""
        val clear = onRetired
        onRetired = null
        clear?.invoke()
    }

    private fun invalid(): Boolean {
        revoke()
        return false
    }

    fun beginBatchEdit(): Boolean {
        if (!editing || batchDepth == 16) return invalid()
        batchDepth++
        return true
    }

    fun endBatchEdit(): Boolean {
        if (!editing || batchDepth == 0) return invalid()
        batchDepth--
        return true
    }

    /** Snapshot the complete native Editable, including the actual composing span. */
    fun update(text: String, hasComposition: Boolean): Boolean {
        if (!editing) return invalid()
        if (text.length > MAX_CONTEXT) {
            stable = false
            return false
        }
        if (!stable || draft != text || composing != hasComposition) {
            if (editRevision == Long.MAX_VALUE) return invalid()
            editRevision++
            draft = text
            composing = hasComposition
            stable = true
        }
        return true
    }

    fun preview(): Preview? {
        if (!editing || !stable || composing || batchDepth != 0 || !SafeText.accepts(draft)) return null
        return Preview(editorGeneration, editRevision)
    }

    /** The explicit Send action is the sole way to freeze. An old preview cannot confirm a new edit. */
    fun freeze(preview: Preview): Frozen? {
        if (preview != this.preview()) return null
        val bytes = draft.encodeToByteArray(throwOnInvalidSequence = true)
        draft = ""
        phase = Phase.Frozen
        return Frozen(editorGeneration, editRevision, nextID(), bytes).also { frozen = it }
    }

    companion object {
        const val MAX_CONTEXT = 256
        private val ids = AtomicLong()
        private fun nextID(): Long = ids.updateAndGet {
            check(it < Long.MAX_VALUE)
            it + 1
        }
    }
}

/**
 * Preflight for internal/inputwire/text.go. The platform can reject newer unassigned
 * characters. Go's frozen Unicode tables remain authoritative for any future send.
 */
internal object SafeText {
    fun accepts(raw: ByteArray): Boolean {
        if (raw.size !in 1..256) return false
        return try {
            accepts(raw.decodeToString(throwOnInvalidSequence = true))
        } catch (_: CharacterCodingException) {
            false
        }
    }

    fun accepts(text: String): Boolean {
        if (text.length !in 1..64) return false
        // Inspect original UTF-16 before encoding can repair an unpaired surrogate.
        val runes = IntArray(text.length)
        var n = 0
        var bytes = 0
        var index = 0
        while (index < text.length) {
            val cp = Character.codePointAt(text, index)
            if (cp in 0xd800..0xdfff) return false
            runes[n++] = cp
            bytes += when {
                cp <= 0x7f -> 1
                cp <= 0x7ff -> 2
                cp <= 0xffff -> 3
                else -> 4
            }
            index += Character.charCount(cp)
        }
        if (bytes > 256) return false
        var visible = false
        var marks = 0
        var cluster = 0
        for (i in 0 until n) {
            val cp = runes[i]
            val category = Character.getType(cp)
            val mark = category in 6..8 // Mn, Me, Mc
            when {
                cp == 0x200c || cp == 0x200d -> if (!validJoin(runes, n, i)) return false
                // L, M, N, Zs, P and S are the graphic categories.
                category !in 1..12 && category !in 20..30 || ignorable(cp) -> return false
                mark -> {
                    marks++
                    if (i == 0 || marks > 8 || Character.isSpaceChar(runes[i - 1]) ||
                        variation(cp) && variation(runes[i - 1])
                    ) return false
                }
                !Character.isSpaceChar(cp) -> visible = true
            }
            if (!mark) marks = 0
            if (i == 0 || !continuesCluster(runes, i)) cluster = 0
            cluster += Character.charCount(cp)
            if (cluster > 16) return false
        }
        return visible
    }

    private fun ignorable(cp: Int) = cp == 0x034f || cp in 0x115f..0x1160 ||
        cp in 0x17b4..0x17b5 || cp == 0x3164 || cp == 0xffa0

    private fun variation(cp: Int) = cp in 0x180b..0x180d || cp == 0x180f ||
        cp in 0xfe00..0xfe0f || cp in 0xe0100..0xe01ef

    private fun validJoin(r: IntArray, n: Int, i: Int): Boolean {
        if (i == 0 || i + 1 == n) return false
        val left = r[i - 1]
        val right = r[i + 1]
        if (Character.isLetter(left) && Character.isLetter(right) &&
            Character.UnicodeScript.of(left) == Character.UnicodeScript.of(right)
        ) return true
        if (r[i] != 0x200d || !pictographic.has(right)) return false
        var j = i - 1
        while (j >= 0 && extend(r[j])) j--
        return j >= 0 && pictographic.has(r[j])
    }

    private fun extend(cp: Int): Boolean = when (cp) {
        0x09be, 0x09d7, 0x0b3e, 0x0b57, 0x0bbe, 0x0bd7, 0x0cc2, 0x0cd5, 0x0cd6,
        0x0d3e, 0x0d57, 0x0dcf, 0x0ddf, 0x1b35, 0x200c, 0x302e, 0x302f, 0xff9e, 0xff9f,
        0x1133e, 0x11357, 0x114b0, 0x114bd, 0x115af, 0x11930, 0x1d165, in 0x1d16e..0x1d172,
        in 0x1f3fb..0x1f3ff -> true
        else -> Character.getType(cp) in 6..7
    }

    private fun continuesCluster(r: IntArray, i: Int): Boolean {
        val a = r[i - 1]
        val b = r[i]
        if (extend(b) || b == 0x200d || b == 0xe33 || b == 0xeb3 ||
            Character.getType(b) == 8 && !spacingExclusions.has(b) || prepend.has(a) ||
            a == 0x200d && pictographic.has(b)
        ) return true
        if (indicConsonant.has(b)) {
            var j = i - 1
            var linked = false
            while (j >= 0 && r[j] != 0x200c && (r[j] == 0x200d || extend(r[j]))) {
                linked = linked || indicLinker.has(r[j])
                j--
            }
            if (linked && j >= 0 && indicConsonant.has(r[j])) return true
        }
        if (b in 0x1f1e6..0x1f1ff) {
            var j = i - 1
            while (j >= 0 && r[j] in 0x1f1e6..0x1f1ff) j--
            return (i - j - 1) % 2 == 1
        }
        return when (hangul(a)) {
            'L' -> hangul(b) in "LVAB"
            'A', 'V' -> hangul(b) in "VT"
            'B', 'T' -> hangul(b) == 'T'
            else -> false
        }
    }

    private fun hangul(cp: Int) = when (cp) {
        in 0x1100..0x115f, in 0xa960..0xa97c -> 'L'
        in 0x1160..0x11a7, in 0xd7b0..0xd7c6, 0x16d63, in 0x16d67..0x16d6a -> 'V'
        in 0x11a8..0x11ff, in 0xd7cb..0xd7fb -> 'T'
        in 0xac00..0xd7a3 -> if ((cp - 0xac00) % 28 == 0) 'A' else 'B'
        else -> '-'
    }

    private fun Array<IntRange>.has(cp: Int) = any { cp in it }

    // Unicode 17 supplemental ranges copied from the frozen Go validator.

    private val prepend = arrayOf(
        0xd4e..0xd4e, 0x111c2..0x111c3, 0x113d1..0x113d1, 0x1193f..0x1193f, 0x11941..0x11941,
        0x11a84..0x11a89, 0x11d46..0x11d46, 0x11f02..0x11f02,
    )

    private val indicLinker = arrayOf(
        0x94d..0x94d, 0x9cd..0x9cd, 0xacd..0xacd, 0xb4d..0xb4d, 0xc4d..0xc4d,
        0xd4d..0xd4d, 0x1039..0x1039, 0x17d2..0x17d2, 0x1a60..0x1a60, 0x1b44..0x1b44,
        0x1bab..0x1bab, 0xa9c0..0xa9c0, 0xaaf6..0xaaf6, 0x10a3f..0x10a3f, 0x11133..0x11133,
        0x113d0..0x113d0, 0x1193e..0x1193e, 0x11a47..0x11a47, 0x11a99..0x11a99, 0x11f42..0x11f42,
    )

    private val indicConsonant = arrayOf(
        0x915..0x939, 0x958..0x95f, 0x978..0x97f, 0x995..0x9a8, 0x9aa..0x9b0,
        0x9b2..0x9b2, 0x9b6..0x9b9, 0x9dc..0x9dd, 0x9df..0x9df, 0x9f0..0x9f1,
        0xa95..0xaa8, 0xaaa..0xab0, 0xab2..0xab3, 0xab5..0xab9, 0xaf9..0xaf9,
        0xb15..0xb28, 0xb2a..0xb30, 0xb32..0xb33, 0xb35..0xb39, 0xb5c..0xb5d,
        0xb5f..0xb5f, 0xb71..0xb71, 0xc15..0xc28, 0xc2a..0xc39, 0xc58..0xc5a,
        0xd15..0xd3a, 0x1000..0x102a, 0x103f..0x103f, 0x1050..0x1055, 0x105a..0x105d,
        0x1061..0x1061, 0x1065..0x1066, 0x106e..0x1070, 0x1075..0x1081, 0x108e..0x108e,
        0x1780..0x17b3, 0x1a20..0x1a54, 0x1b0b..0x1b0c, 0x1b13..0x1b33, 0x1b45..0x1b4c,
        0x1b83..0x1ba0, 0x1bae..0x1baf, 0x1bbb..0x1bbd, 0xa989..0xa98b, 0xa98f..0xa9b2,
        0xa9e0..0xa9e4, 0xa9e7..0xa9ef, 0xa9fa..0xa9fe, 0xaa60..0xaa6f, 0xaa71..0xaa73,
        0xaa7a..0xaa7a, 0xaa7e..0xaa7f, 0xaae0..0xaaea, 0xabc0..0xabda, 0x10a00..0x10a00,
        0x10a10..0x10a13, 0x10a15..0x10a17, 0x10a19..0x10a35, 0x11103..0x11126, 0x11144..0x11144,
        0x11147..0x11147, 0x11380..0x11389, 0x1138b..0x1138b, 0x1138e..0x1138e, 0x11390..0x113b5,
        0x11900..0x11906, 0x11909..0x11909, 0x1190c..0x11913, 0x11915..0x11916, 0x11918..0x1192f,
        0x11a00..0x11a00, 0x11a0b..0x11a32, 0x11a50..0x11a50, 0x11a5c..0x11a83, 0x11f04..0x11f10,
        0x11f12..0x11f33,
    )

    private val spacingExclusions = arrayOf(
        0x102b..0x102c, 0x1038..0x1038, 0x1062..0x1064, 0x1067..0x106d, 0x1083..0x1083,
        0x1087..0x108c, 0x108f..0x108f, 0x109a..0x109c, 0x1a61..0x1a61, 0x1a63..0x1a64,
        0xaa7b..0xaa7b, 0xaa7d..0xaa7d, 0x11720..0x11721,
    )

    private val pictographic = arrayOf(
        0xa9..0xa9, 0xae..0xae, 0x203c..0x203c, 0x2049..0x2049, 0x2122..0x2122,
        0x2139..0x2139, 0x2194..0x2199, 0x21a9..0x21aa, 0x231a..0x231b, 0x2328..0x2328,
        0x23cf..0x23cf, 0x23e9..0x23f3, 0x23f8..0x23fa, 0x24c2..0x24c2, 0x25aa..0x25ab,
        0x25b6..0x25b6, 0x25c0..0x25c0, 0x25fb..0x25fe, 0x2600..0x2604, 0x260e..0x260e,
        0x2611..0x2611, 0x2614..0x2615, 0x2618..0x2618, 0x261d..0x261d, 0x2620..0x2620,
        0x2622..0x2623, 0x2626..0x2626, 0x262a..0x262a, 0x262e..0x262f, 0x2638..0x263a,
        0x2640..0x2640, 0x2642..0x2642, 0x2648..0x2653, 0x265f..0x2660, 0x2663..0x2663,
        0x2665..0x2666, 0x2668..0x2668, 0x267b..0x267b, 0x267e..0x267f, 0x2692..0x2697,
        0x2699..0x2699, 0x269b..0x269c, 0x26a0..0x26a1, 0x26a7..0x26a7, 0x26aa..0x26ab,
        0x26b0..0x26b1, 0x26bd..0x26be, 0x26c4..0x26c5, 0x26c8..0x26c8, 0x26ce..0x26cf,
        0x26d1..0x26d1, 0x26d3..0x26d4, 0x26e9..0x26ea, 0x26f0..0x26f5, 0x26f7..0x26fa,
        0x26fd..0x26fd, 0x2702..0x2702, 0x2705..0x2705, 0x2708..0x270d, 0x270f..0x270f,
        0x2712..0x2712, 0x2714..0x2714, 0x2716..0x2716, 0x271d..0x271d, 0x2721..0x2721,
        0x2728..0x2728, 0x2733..0x2734, 0x2744..0x2744, 0x2747..0x2747, 0x274c..0x274c,
        0x274e..0x274e, 0x2753..0x2755, 0x2757..0x2757, 0x2763..0x2764, 0x2795..0x2797,
        0x27a1..0x27a1, 0x27b0..0x27b0, 0x27bf..0x27bf, 0x2934..0x2935, 0x2b05..0x2b07,
        0x2b1b..0x2b1c, 0x2b50..0x2b50, 0x2b55..0x2b55, 0x3030..0x3030, 0x303d..0x303d,
        0x3297..0x3297, 0x3299..0x3299, 0x1f004..0x1f004, 0x1f0cf..0x1f0cf, 0x1f170..0x1f171,
        0x1f17e..0x1f17f, 0x1f18e..0x1f18e, 0x1f191..0x1f19a, 0x1f201..0x1f202, 0x1f21a..0x1f21a,
        0x1f22f..0x1f22f, 0x1f232..0x1f23a, 0x1f250..0x1f251, 0x1f300..0x1f321, 0x1f324..0x1f393,
        0x1f396..0x1f397, 0x1f399..0x1f39b, 0x1f39e..0x1f3f0, 0x1f3f3..0x1f3f5, 0x1f3f7..0x1f3fa,
        0x1f400..0x1f4fd, 0x1f4ff..0x1f53d, 0x1f549..0x1f54e, 0x1f550..0x1f567, 0x1f56f..0x1f570,
        0x1f573..0x1f57a, 0x1f587..0x1f587, 0x1f58a..0x1f58d, 0x1f590..0x1f590, 0x1f595..0x1f596,
        0x1f5a4..0x1f5a5, 0x1f5a8..0x1f5a8, 0x1f5b1..0x1f5b2, 0x1f5bc..0x1f5bc, 0x1f5c2..0x1f5c4,
        0x1f5d1..0x1f5d3, 0x1f5dc..0x1f5de, 0x1f5e1..0x1f5e1, 0x1f5e3..0x1f5e3, 0x1f5e8..0x1f5e8,
        0x1f5ef..0x1f5ef, 0x1f5f3..0x1f5f3, 0x1f5fa..0x1f64f, 0x1f680..0x1f6c5, 0x1f6cb..0x1f6d2,
        0x1f6d5..0x1f6d8, 0x1f6dc..0x1f6e5, 0x1f6e9..0x1f6e9, 0x1f6eb..0x1f6ec, 0x1f6f0..0x1f6f0,
        0x1f6f3..0x1f6fc, 0x1f7e0..0x1f7eb, 0x1f7f0..0x1f7f0, 0x1f90c..0x1f93a, 0x1f93c..0x1f945,
        0x1f947..0x1f9ff, 0x1fa70..0x1fa7c, 0x1fa80..0x1fa8a, 0x1fa8e..0x1fac6, 0x1fac8..0x1fac8,
        0x1facd..0x1fadc, 0x1fadf..0x1faea, 0x1faef..0x1faf8,
    )
}
