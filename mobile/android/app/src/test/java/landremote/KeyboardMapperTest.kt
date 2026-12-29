package landremote

import org.junit.Assert.*
import org.junit.Test

class KeyboardMapperTest {
    private val keyboard = KeyboardMapper()
    private val source = KeyboardMapper.SOURCE_KEYBOARD

    @Test fun physicalPositionsStayOnPageSeven() {
        assertEquals(7, KeyboardMapper.KEYBOARD_PAGE)
        assertEquals(0x04, KeyboardMapper.usage(29, 30)) // A
        assertEquals(0x14, KeyboardMapper.usage(29, 16)) // Q position on AZERTY
        assertEquals(0x64, KeyboardMapper.usage(73, 86))
        assertEquals(0x58, KeyboardMapper.usage(160, 96))
        assertEquals(0x89, KeyboardMapper.usage(216, 124))
        assertEquals(0x73, KeyboardMapper.usage(0, 194))
        assertNull(KeyboardMapper.usage(4)) // Android Back
        assertNull(KeyboardMapper.usage(0, 9999))
        for (code in 0..400) for (scan in listOf(0, 30, 86, 124, 193)) {
            val usage = KeyboardMapper.usage(code, scan) ?: continue
            assertTrue(usage in 0x04..0x65 || usage in 0x68..0x73 || usage in 0x7f..0x81 ||
                usage == 0x85 || usage in 0x87..0x8b || usage in 0xe0..0xe7)
        }
    }

    @Test fun sidedModifiersAndReverseRelease() {
        val codes = listOf(113, 59, 57, 117, 114, 60, 58, 118)
        codes.forEachIndexed { i, code ->
            val edge = checkNotNull(keyboard.key(1, source, code, 0, true))
            assertEquals(0xe0 + i, edge.usage)
            assertEquals(1 shl i, edge.modifierBit)
        }
        assertEquals((0xe7 downTo 0xe0).map { KeyboardMapper.Edge(it, false) }, keyboard.neutralize())
        assertTrue(keyboard.neutralize().isEmpty())
    }

    @Test fun heldAcrossDevicesRepeatAndDisconnect() {
        assertEquals(KeyboardMapper.Edge(4, true), keyboard.key(3, source, 29, 30, true))
        assertNull(keyboard.key(3, source, 29, 30, true, repeatCount = 1))
        assertNull(keyboard.key(3, source, 29, 30, true))
        assertNull(keyboard.key(7, source, 29, 30, true))
        assertTrue(keyboard.neutralize(3).isEmpty())
        assertEquals(KeyboardMapper.Edge(4, false), keyboard.key(7, source, 29, 30, false))
        assertNull(keyboard.key(3, source, 29, 30, false))
    }

    @Test fun noLocksSyntheticOrImeKeys() {
        assertNull(keyboard.key(-1, source, 29, 30, true))
        assertNull(keyboard.key(2, 0, 29, 30, true))
        assertNull(keyboard.key(2, source, 29, 30, true, fromIme = true))
        for (code in listOf(115, 116, 143)) {
            assertNull(keyboard.key(2, source, code, 0, true))
            assertNull(keyboard.key(2, source, code, 0, false))
        }
        assertTrue(keyboard.neutralize().isEmpty())
    }

    @Test fun desktopPolicyBlocksGuiLocksAndSasInEitherOrder() {
        assertFalse(keyboard.allowed(117, 125))
        assertFalse(keyboard.allowed(118, 126))
        assertFalse(keyboard.allowed(115, 58))
        for (codes in listOf(listOf(113, 57, 112), listOf(112, 58, 114),
            listOf(113, 59, 111), listOf(111, 60, 114))) {
            for (key in codes.take(2)) {
                assertTrue(keyboard.allowed(key, 0))
                keyboard.key(key, source, key, 0, true)
            }
            assertFalse(keyboard.allowed(codes.last(), 0))
            keyboard.neutralize()
        }
    }
}
