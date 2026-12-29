package landremote

import org.junit.Assert.*
import org.junit.Test

class SuperScreenPanelTest {
    private val portrait = ScreenPixels(1260, 2800, MobileSafeArea(1, 64, 2, 8))
    private val landscape = ScreenPixels(2800, 1260, MobileSafeArea(64, 2, 8, 1))
    private val original = DisplayStateSnapshot(available = true, sudovdaInstalled = true,
        currentWidth = 1920, currentHeight = 1080, encodedWidth = 1280, encodedHeight = 720)
    private val active = original.copy(superScreenActive = true, currentWidth = 1260, currentHeight = 2800)
    private val sent = mutableListOf<SuperScreenRequest>()
    private val saved = mutableListOf<ScreenChoice?>()
    private var paused = false
    private var restores = 0

    private fun panel(initial: ScreenChoice? = null) = SuperScreenState(
        initial, { saved.add(it) }, { sent.add(it) }, { restores++ }, { pending, _ -> paused = pending },
    ).also { it.layout(portrait) }

    @Test fun newPeerNeverAutoEntersAndCannotApplyWithoutConfirmation() {
        val state = panel()
        state.update(original)
        state.apply(ScreenChoice(), true)
        state.enter()
        assertTrue(state.confirming)
        state.confirming = false
        state.update(original.copy(sudovdaInstalled = false))
        state.apply(ScreenChoice(), true)
        state.update(original.copy(available = false))
        state.apply(ScreenChoice(), true)
        assertTrue(sent.isEmpty())
        assertTrue(saved.isEmpty())
        assertFalse(paused)
        state.update(original)
        state.enter()
        state.apply(ScreenChoice(), false)
        assertTrue(paused)
        assertEquals(false, sent.single().remember)
        state.update(active)
        assertFalse(paused)
        assertTrue(saved.isEmpty())
        assertEquals(ScreenPixels(1920, 1080), state.host)
        state.restore()
        assertEquals(1, restores)
        assertTrue(paused)
        state.update(original)
        state.enter()
        assertTrue(state.confirming)
    }

    @Test fun rememberedChoiceWaitsForHostAndRotationsCoalesceUntilSettled() {
        val state = panel()
        state.update(original)
        state.enter()
        state.apply(ScreenChoice(), true)
        state.update(active.copy(switching = true))
        state.layout(landscape)
        state.layout(landscape)
        assertEquals(1, sent.size)
        assertTrue(saved.isEmpty())
        assertTrue(paused)
        state.update(active.copy(remembered = true))
        assertEquals(ScreenChoice(), saved.single())
        assertEquals(2, sent.size)
        assertEquals(2800, sent.last().width)
        assertEquals(true, sent.last().remember)
        val rotated = active.copy(currentWidth = 2800, currentHeight = 1260, remembered = true)
        state.update(rotated)
        state.layout(landscape)
        assertEquals(2, sent.size)
        assertFalse(paused)
        state.apply(state.choice.copy(avoid = true, dpi = 150))
        assertEquals(landscape.insets, sent.last().mobileSafeArea)
        assertEquals(150, sent.last().dpi)
        state.failed("display_failed")
        assertFalse(paused)
        assertFalse(state.choice.avoid)
        state.restore()
        state.update(original)
        assertNull(saved.last())
    }

    @Test fun temporaryActiveSnapshotCannotOverwriteRememberedFixedMode() {
        val fixed = ScreenChoice(Resolution.QHD, "landscape")
        val state = panel(fixed)
        state.update(original.copy(remembered = true, switching = true))
        state.update(active.copy(remembered = true, switching = true))
        state.update(active.copy(remembered = true, currentWidth = 2560, currentHeight = 1440, userPinnedDpi = 125))
        assertEquals(fixed.copy(dpi = 125), state.choice)
        state.layout(landscape)
        state.layout(portrait)
        assertTrue(sent.isEmpty())
        assertFalse(paused)
    }

    @Test fun fullScreenByDefaultAndOnlyGoTrimsCutouts() {
        val full = ScreenChoice().request(portrait, null, false)
        assertEquals(SuperScreenRequest(width = 1260, height = 2800, remember = false), full)
        assertFalse(WireCodec.setSuperScreen(full).contains("mobile_safe_area"))
        val follow = ScreenChoice(avoid = true)
        val enter = follow.request(portrait, null, true)
        assertEquals(full.copy(remember = true, cutoutAvoidance = true, mobileSafeArea = portrait.insets), enter)
        val rotated = follow.request(landscape, null, null)
        assertEquals(2800, rotated.width)
        assertEquals(1260, rotated.height)
        assertEquals(landscape.insets, rotated.mobileSafeArea)
        assertNull(rotated.remember)
        assertEquals("follow", rotated.orientation)
        WireCodec.setSuperScreen(rotated)
    }

    @Test fun fixedModesAndHostFollowUseOriginalUnencodedDimensions() {
        val host = ScreenPixels(2592, 1260)
        val choice = ScreenChoice(Resolution.HOST, "landscape", 150)
        val request = choice.request(portrait, host, null)
        assertEquals(SuperScreenRequest(width = 2592, height = 1260, orientation = "landscape", dpi = 150), request)
        assertEquals(request, choice.request(landscape, host, null))
        assertEquals(landscape.insets, choice.copy(avoid = true).request(portrait, host, null).mobileSafeArea)
        assertThrows(IllegalArgumentException::class.java) { choice.request(landscape, null, null) }
        for (resolution in Resolution.entries.drop(2)) {
            val pixels = checkNotNull(resolution.pixels)
            val mode = ScreenChoice(resolution, "portrait", 0, true).request(landscape, host, true)
            assertEquals(pixels.height, mode.width)
            assertEquals(pixels.width, mode.height)
            assertEquals(portrait.insets, mode.mobileSafeArea)
            WireCodec.setSuperScreen(mode)
        }
    }

    @Test fun fullProductBudgetRotatesButNarrowerHardwareLimitsRemainPerAxis() {
        assertTrue(fitsVideoDimensions(2160, 3840, 3840, 2160))
        assertTrue(fitsVideoDimensions(1260, 2800, 3840, 2160))
        assertTrue(fitsVideoDimensions(1080, 1920, 1080, 1920))
        assertFalse(fitsVideoDimensions(1260, 2800, 2560, 1600))
        assertFalse(fitsVideoDimensions(1080, 1920, 1920, 1080))
        assertFalse(fitsVideoDimensions(2161, 2161, 3840, 2160))
        assertFalse(fitsVideoDimensions(0, 1080, 3840, 2160))
    }
}
