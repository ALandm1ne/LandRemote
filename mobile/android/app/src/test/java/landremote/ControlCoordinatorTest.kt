package landremote

import org.junit.Assert.*
import org.junit.Test

class ControlCoordinatorTest : ControlPort {
    private var now = 0L
    private var focused = true
    private val owner = ControlCoordinator(this, { now }, { focused })
    private val layout = checkNotNull(ViewportGeometry.fit(PixelRect(0, 0, 100, 100), 200, 200, 1uL))
    private val frames = mutableListOf<Present3>()
    private val pointers = mutableListOf<MappedPointer>()
    private val keys = mutableListOf<InputEvent2>()
    private val challenges = mutableListOf<ULong>()
    private var clears = 0
    private var pauses = 0
    private var editor = 0uL
    private var sends = 0

    override fun sendPresent3(value: Present3, arrivalNs: Long) { frames.add(value) }
    override fun sendMappedPointer(value: MappedPointer) { pointers.add(value) }
    override fun sendInputEvent2(value: InputEvent2) { keys.add(value) }
    override fun submitForeground(challenge: ULong, id: PresentationId, issuedNs: Long) { challenges.add(challenge) }
    override fun bindTextTarget(editor: ULong, present: ULong) { this.editor = editor }
    override fun cancelTextTarget(editor: ULong) { assertEquals(this.editor, editor) }
    override fun submitTextCommit(frozen: LocalEditor.Frozen, present: ULong) {
        assertEquals("你好", frozen.takeOnce()?.decodeToString())
        sends++
    }
    override fun pauseInput() { pauses++ }
    override fun sendClearInput() { clears++ }

    private fun frame(n: Int, view: ViewportGeometry = layout) {
        val seq = n.toULong()
        val tagged = n > 1
        val size = if (tagged) 100 else 0
        owner.event(FrameGeometryEvent(1uL, 7, seq, 1uL, !tagged,
            if (tagged) 2uL else 1uL, if (tagged) 3uL else 1uL,
            0, 0, size, size, 100, 100, PixelRect(0, 0, size, size)))
        owner.rendered(PresentReceipt(true, true, tagged, 100, 100, seq, -1, 9, 1uL, 7), now, view)
    }

    private fun bootstrap() {
        owner.configure(1uL, 7)
        frame(1)
        assertNull(owner.shown)
        assertFalse(frames.single().receipt.tagged)
        owner.event(SourceStateEvent(1uL, "running", 2uL, 3uL))
        frame(2)
        owner.event(ControlStateEvent(1uL, "waiting_foreground", true))
    }

    private fun active() {
        bootstrap()
        owner.event(ForegroundChallengeEvent(1uL, 9uL, 2uL, 2uL))
        assertEquals(listOf(9uL), challenges)
        owner.event(ForegroundVerifiedEvent(1uL, 9uL, 2uL, 2uL))
        assertFalse(owner.ui.inputReady)
        owner.event(ControlStateEvent(1uL, "active", true))
        assertTrue(owner.ui.inputReady)
    }

    @Test fun wrongExpiredOrUnfocusedChallengeNeverUnlocks() {
        bootstrap()
        val event = ForegroundChallengeEvent(1uL, 5uL, 2uL, 2uL)
        owner.event(event.copy(auSeq = 1uL))
        focused = false
        owner.event(event)
        focused = true
        now = 100_000_000
        owner.event(event, 0)
        assertTrue(challenges.isEmpty())
        owner.event(ForegroundVerifiedEvent(1uL, 5uL, 2uL, 2uL))
        owner.event(ControlStateEvent(1uL, "active", true))
        owner.shortcut("Ctrl+C")
        owner.openEditor()
        assertTrue(keys.isEmpty())
        assertEquals(0uL, editor)
        assertFalse(owner.ui.inputReady)
    }

    @Test fun freshnessPausesThenRevokesWithoutRedrawRenewal() {
        active()
        now = 499_999_999
        owner.tick()
        assertTrue(owner.ui.inputReady)
        now++
        owner.tick()
        assertFalse(owner.ui.inputReady)
        assertEquals(1, pauses)
        owner.shortcut("Ctrl+A")
        assertTrue(keys.isEmpty())
        now = 1_500_000_000
        owner.tick()
        owner.revoke()
        assertEquals(1, clears)
        assertNull(owner.shown)
    }

    private fun finger(action: TouchMapper.Action, count: Int = 1) {
        owner.touch(action, 100.0, 100.0, now / 1_000_000, 1, 1, count)
    }

    @Test fun anchorDragSecondFingerAndBlurFence() {
        active()
        finger(TouchMapper.Action.DOWN)
        finger(TouchMapper.Action.UP)
        assertEquals(0, pointers.single().button)
        owner.click(2)
        assertEquals(listOf(true, false), pointers.takeLast(2).map { it.down })
        owner.armDrag()
        finger(TouchMapper.Action.DOWN)
        assertTrue(pointers.last().down)
        finger(TouchMapper.Action.POINTER_DOWN, 2)
        assertFalse(owner.ui.dragArmed)
        assertNull(owner.anchor)
        assertEquals(1, clears)
        frame(3)
        assertNull(owner.shown)
    }

    @Test fun blurDuringDragIsTerminal() {
        active()
        finger(TouchMapper.Action.DOWN)
        finger(TouchMapper.Action.UP)
        owner.armDrag()
        finger(TouchMapper.Action.DOWN)
        focused = false
        owner.revoke()
        val count = pointers.size
        finger(TouchMapper.Action.UP)
        assertEquals(count, pointers.size)
        assertFalse(owner.ui.inputReady)
        assertEquals(1, clears)
    }

    @Test fun resizeNeedsFreshReceiptAndPreservesBoundDraft() {
        active()
        owner.openEditor()
        assertNull(owner.ui.editor)
        owner.event(TextStateEvent(1uL, "bound", editor + 1uL))
        assertNull(owner.ui.editor)
        owner.event(TextStateEvent(1uL, "bound", editor))
        val state = checkNotNull(owner.ui.editor)
        state.update("你好", false)
        owner.resize()
        assertNull(owner.shown)
        assertFalse(owner.ui.inputReady)
        assertEquals(0, clears)
        frame(3, checkNotNull(ViewportGeometry.fit(layout.visible, 200, 120, 2uL)))
        assertEquals(2uL, owner.shown?.viewport?.revision)
        assertTrue(owner.ui.inputReady)
        assertEquals(0, sends)
        val action = checkNotNull(state.freeze(checkNotNull(state.preview())))
        owner.send(action)
        owner.event(TextStateEvent(1uL, "sent", editor, action.editRevision.toULong(), action.actionID.toULong()))
        owner.event(TextStateEvent(1uL, "unknown", editor, action.editRevision.toULong(), action.actionID.toULong()))
        assertEquals(UNKNOWN_TEXT, owner.ui.status)
        assertNull(owner.ui.editor)
        assertEquals(1, sends)
    }

    @Test fun revokedSourceCannotReopenOrSend() {
        active()
        owner.event(SourceStateEvent(1uL, "revoked", 2uL, 3uL))
        frame(3)
        owner.shortcut("Enter")
        assertEquals(1, clears)
        assertEquals(2, frames.size)
        assertTrue(keys.isEmpty())
    }

    @Test fun physicalHoldersSuppressSharedReleasesAndShortcuts() {
        active()
        val source = KeyboardMapper.SOURCE_KEYBOARD
        owner.key(1, source, 113, 29, true, 0)
        owner.key(2, source, 113, 29, true, 0)
        owner.shortcut("Enter")
        owner.deviceRemoved(1)
        assertEquals(1, keys.size)
        owner.deviceRemoved(2)
        assertEquals(listOf(true, false), keys.map { it.down })
        owner.shortcut("Ctrl+A")
        assertEquals(listOf(224, 4, 4, 224), keys.takeLast(4).map { it.code })
        assertTrue(keys.all { it.id == owner.shown?.id })
    }

    @Test fun foregroundRenewalAndOutdatedVerifiedDoNotCrossLayoutFence() {
        bootstrap()
        owner.event(ForegroundChallengeEvent(1uL, 9uL, 2uL, 2uL))
        owner.resize()
        frame(3)
        owner.event(ForegroundVerifiedEvent(1uL, 9uL, 2uL, 2uL))
        owner.event(ControlStateEvent(1uL, "active", true))
        assertFalse(owner.ui.inputReady)
        owner.event(ForegroundChallengeEvent(1uL, 10uL, 3uL, 3uL))
        owner.event(ForegroundVerifiedEvent(1uL, 10uL, 3uL, 3uL))
        assertTrue(owner.ui.inputReady)
    }
}
