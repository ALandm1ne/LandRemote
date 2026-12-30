package landremote

import landremote.TouchMapper.Action.*
import landremote.TouchMapper.Finger
import org.junit.Assert.*
import org.junit.Test

class ControlCoordinatorTest : ControlPort {
    private var now = 0L
    private var focused = true
    private val pinches = mutableListOf<TouchMapper.Pinch>()
    private val owner = ControlCoordinator(this, { now }, { focused }, zoom = { pinches.add(it) })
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

    private fun switchedFrame(config: Long = 8, source: ULong = 4uL, display: ULong = 5uL) {
        owner.event(FrameGeometryEvent(1uL, config, 3uL, 1uL, false,
            source, display, 0, 0, 100, 100, 100, 100, PixelRect(0, 0, 100, 100)))
        owner.rendered(PresentReceipt(true, true, true, 100, 100, 3uL, -1, 9, 1uL, config), now, layout)
    }

    @Test fun switchingRetiresOldGestureAndRequiresNewLeasePresentationProofAndActive() {
        active()
        finger(DOWN)
        owner.floatingButton(1, true)
        val before = pointers.size
        owner.displayPending(true)
        owner.setLocalInput(true, InputMode.POINTER)
        owner.shortcut("Enter")
        assertTrue(keys.isEmpty())
        owner.event(ControlStateEvent(1uL, "display_switching", false))
        assertNull(owner.shown)
        // Windows may take longer than the outgoing generation's expiry.
        now = 7_000_000_000
        owner.tick()
        frame(3)
        assertEquals(2, frames.size)
        owner.event(ControlStateEvent(1uL, "waiting_visible_frame", true))
        owner.configure(1uL, 8)
        owner.displayPending(false)
        assertFalse(owner.ui.inputReady)
        switchedFrame()
        assertEquals(8L, frames.last().receipt.configId)
        assertEquals(3uL, frames.last().id.presentId)
        owner.event(ForegroundVerifiedEvent(1uL, 9uL, 2uL, 2uL))
        owner.event(ForegroundChallengeEvent(1uL, 10uL, 3uL, 3uL))
        owner.event(ForegroundVerifiedEvent(1uL, 10uL, 3uL, 3uL))
        owner.event(SourceStateEvent(1uL, "running", 2uL, 3uL))
        assertFalse(owner.ui.inputReady)
        owner.event(SourceStateEvent(1uL, "running", 4uL, 5uL))
        assertFalse(owner.ui.inputReady)
        owner.event(ControlStateEvent(1uL, "active", true))
        assertTrue(owner.ui.inputReady)
        owner.floatingButton(1, false)
        assertEquals(before, pointers.size)
        owner.shortcut("Enter")
        assertEquals(listOf(true, false), keys.map { it.down })
        assertEquals(0, clears)
    }

    @Test fun earlyReplacementConfigCanBeAcknowledgedBeforeQueuedSwitchPhase() {
        active()
        owner.displayPending(true)
        owner.configure(1uL, 8)
        switchedFrame()
        assertFalse(owner.ui.inputReady)
        owner.event(ControlStateEvent(1uL, "display_switching", true))
        assertFalse(owner.waitingForConfig)
        owner.event(ControlStateEvent(1uL, "waiting_visible_frame", true))
        owner.event(SourceStateEvent(1uL, "running", 4uL, 5uL))
        owner.event(ForegroundChallengeEvent(1uL, 10uL, 3uL, 3uL))
        owner.event(ForegroundVerifiedEvent(1uL, 10uL, 3uL, 3uL))
        owner.event(ControlStateEvent(1uL, "active", true))
        assertFalse(owner.ui.inputReady)
        owner.displayPending(false)
        assertTrue(owner.ui.inputReady)
        assertEquals(0, clears)
    }

    @Test fun settledSnapshotCannotReopenAnOldGrantBeforeTheSwitchPhase() {
        active()
        owner.displayPending(true)
        frame(3)
        owner.displayPending(false)
        assertFalse(owner.ui.inputReady)
        owner.shortcut("Enter")
        assertTrue(keys.isEmpty())
        owner.configure(1uL, 8)
        owner.event(ControlStateEvent(1uL, "display_switching", false))
        assertFalse(owner.waitingForConfig)
        assertFalse(owner.ui.inputReady)
        assertEquals(0, clears)
    }

    @Test fun rememberedEntryCanConfigureBootstrapBeforeTheSwitchPhase() {
        owner.displayPending(true)
        owner.configure(1uL, 7)
        frame(1)
        owner.displayPending(false)
        owner.event(ControlStateEvent(1uL, "display_switching", false))
        assertFalse(owner.waitingForConfig)
        owner.event(ControlStateEvent(1uL, "waiting_visible_frame", true))
        owner.event(SourceStateEvent(1uL, "running", 2uL, 3uL))
        frame(2)
        assertEquals(2, frames.size)
        assertFalse(owner.ui.inputReady)
        owner.event(ForegroundChallengeEvent(1uL, 9uL, 2uL, 2uL))
        owner.event(ForegroundVerifiedEvent(1uL, 9uL, 2uL, 2uL))
        owner.event(ControlStateEvent(1uL, "active", true))
        assertTrue(owner.ui.inputReady)
        assertEquals(0, clears)
    }

    @Test fun rejectedRequestWithNoSwitchCanResumeOnTheOriginalLease() {
        active()
        owner.displayPending(true)
        owner.displayPending(false, rejected = true)
        assertFalse(owner.ui.inputReady)
        frame(3)
        assertTrue(owner.ui.inputReady)
        assertEquals(0, clears)
    }

    @Test fun failedRememberedEntryDoesNotBlockTheFirstOrdinaryDesktopGrant() {
        owner.displayPending(true)
        bootstrap()
        owner.displayPending(false, rejected = true)
        assertFalse(owner.ui.inputReady)
        owner.event(ForegroundChallengeEvent(1uL, 9uL, 2uL, 2uL))
        owner.event(ForegroundVerifiedEvent(1uL, 9uL, 2uL, 2uL))
        owner.event(ControlStateEvent(1uL, "active", true))
        assertTrue(owner.ui.inputReady)
        assertEquals(0, clears)
    }

    @Test fun unannouncedConfigurationOrReusedSourceIsTerminal() {
        active()
        owner.configure(1uL, 8)
        assertEquals(1, clears)
        assertFalse(owner.ui.inputReady)
    }

    @Test fun oldSourceCannotCrossDisplaySwitchEvenWithNewConfig() {
        active()
        owner.event(ControlStateEvent(1uL, "display_switching", true))
        owner.configure(1uL, 8)
        switchedFrame(source = 2uL, display = 3uL)
        assertEquals(1, clears)
        assertNull(owner.shown)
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

    @Test fun initialTapClicksAndIncompleteSecondContactPausesWithoutClearing() {
        active()
        finger(TouchMapper.Action.DOWN)
        finger(TouchMapper.Action.UP)
        assertEquals(listOf(1, 1), pointers.map { it.button })
        assertEquals(listOf(true, false), pointers.map { it.down })
        owner.click(2)
        assertEquals(listOf(true, false), pointers.takeLast(2).map { it.down })
        owner.armDrag()
        finger(TouchMapper.Action.DOWN)
        assertTrue(pointers.last().down)
        finger(TouchMapper.Action.POINTER_DOWN, 2)
        assertFalse(owner.ui.dragArmed)
        assertNull(owner.anchor)
        assertEquals(1, pauses)
        assertEquals(0, clears)
        frame(3)
        assertTrue(owner.ui.inputReady)
    }

    private val a = Finger(7, 50.0, 100.0)
    private val b = Finger(3, 150.0, 100.0)
    private fun sample(action: TouchMapper.Action, ms: Long, vararg fingers: Finger) =
        owner.touch(action, fingers.toList(), ms, 1)

    @Test fun wheelCarriesFractionsClampsAxesAndRequiresCurrentGrant() {
        owner.sendWheel(1, 1)
        active()
        owner.scroll(Double.NaN, 15.0)
        owner.scroll(.75, -.25)
        assertTrue(keys.isEmpty())
        owner.scroll(.5, -.75)
        owner.sendWheel(Int.MIN_VALUE, Int.MAX_VALUE)
        assertEquals(listOf(1 to -1, -480 to 480), keys.map { it.wheelX to it.wheelY })
        assertTrue(keys.all { it.kind == "wheel" && it.id == owner.shown?.id })
        owner.resize()
        owner.sendWheel(1, 1)
        frame(3)
        owner.scroll(.75, 0.0)
        focused = false
        owner.sendWheel(1, 1)
        focused = true
        owner.openEditor()
        owner.sendWheel(1, 1)
        owner.closeEditor()
        now = FrameTable.FRESH_NS
        owner.sendWheel(1, 1)
        assertEquals(2, keys.size)
    }

    @Test fun realTwoFingerPanAndTapDoNotRevokeOrSynthesizeLeftClicks() {
        active()
        sample(DOWN, 10, a)
        sample(POINTER_DOWN, 15, a, b)
        val x = a.copy(x = 60.0, y = 80.0)
        val y = b.copy(x = 160.0, y = 80.0)
        sample(MOVE, 30, y, x)
        sample(POINTER_UP, 35, x, y)
        sample(UP, 42, y)
        assertEquals(-30 to -60, keys.single().let { it.wheelX to it.wheelY })
        assertTrue(pointers.isEmpty())
        sample(DOWN, 55, a)
        sample(POINTER_DOWN, 60, a, b)
        sample(POINTER_UP, 90, b, a)
        sample(UP, 100, b)
        assertEquals(listOf(2, 2), pointers.map { it.button })
        assertTrue(owner.ui.inputReady)
        assertEquals(0, clears)
    }

    @Test fun pinchMayContinueLocallyThroughResizeButCannotForwardInput() {
        active()
        sample(DOWN, 0, a)
        sample(POINTER_DOWN, 1, a, b)
        val x = a.copy(x = 30.0)
        val y = b.copy(x = 170.0)
        sample(MOVE, 15, x, y)
        assertTrue(owner.pinching)
        owner.resize(keepPinch = true)
        sample(MOVE, 35, x.copy(y = 110.0), y.copy(y = 110.0))
        assertEquals(2, pinches.size)
        frame(3)
        owner.sendWheel(120, 0)
        owner.shortcut("Enter")
        sample(POINTER_UP, 40, x, y)
        sample(UP, 42, y)
        assertFalse(owner.ui.inputReady)
        frame(4, checkNotNull(layout.transform(1.4, 100.0, 100.0, 100.0, 100.0, 2uL)))
        assertTrue(owner.ui.inputReady)
        assertTrue(keys.isEmpty() && pointers.isEmpty())
        assertEquals(0, clears)
    }

    @Test fun floatingLeftTracksTheOtherFingerAndCancelsWithoutReplay() {
        active()
        owner.floatingButton(1, true)
        owner.floatingButton(2, true)
        sample(DOWN, 0, a)
        val x = a.copy(x = 70.0)
        sample(MOVE, 16, x)
        sample(UP, 25, x)
        owner.floatingButton(1, false)
        assertEquals(listOf(1, 0, 1), pointers.map { it.button })
        assertTrue(pointers.first().down)
        assertFalse(pointers.last().down)
        assertEquals(pointers[1].x, pointers.last().x)
        assertTrue(pointers.last().x > pointers.first().x)
        sample(DOWN, 40, a)
        owner.floatingButton(1, true)
        owner.floatingButton(1, false)
        sample(UP, 60, a)
        assertEquals(5, pointers.size)
        owner.floatingButton(1, true)
        sample(CANCEL, 75)
        assertEquals(1, pauses)
        frame(3)
        owner.floatingButton(1, false)
        assertEquals(6, pointers.size)
        assertEquals(0, clears)
    }

    @Test fun localWatchAndModeChangeNeedFreshPresentationAndKeepAuthorization() {
        active()
        owner.shortcut("Ctrl")
        owner.floatingButton(1, true)
        owner.setLocalInput(false, InputMode.POINTER)
        assertEquals(1, pauses)
        assertTrue(owner.ui.armedKeys.isEmpty())
        frame(3)
        owner.shortcut("Win+D")
        owner.sendWheel(0, 120)
        owner.floatingButton(1, false)
        assertFalse(owner.ui.inputReady)
        owner.setLocalInput(true, InputMode.DIRECT)
        sample(DOWN, 0, a)
        assertEquals(1, pointers.size)
        assertTrue(keys.isEmpty())
        frame(4)
        sample(DOWN, 5, a)
        sample(UP, 25, a)
        assertEquals(listOf(0, 1, 1), pointers.takeLast(3).map { it.button })
        assertEquals(25, pointers.last().x)
        assertEquals(0, clears)
    }

    @Test fun drawerAllowsOnlySystemActionsAfterFreshFrameAndNeverInWatchMode() {
        active()
        owner.systemAction(SystemAction.DESKTOP)
        owner.setLocalInput(true, InputMode.POINTER, settingsDrawer = true)
        owner.systemAction(SystemAction.DESKTOP)
        assertFalse(owner.ui.systemActionsReady)
        frame(3)
        assertTrue(owner.ui.systemActionsReady)
        assertFalse(owner.ui.inputReady)
        owner.shortcut("Win+D")
        owner.key(1, KeyboardMapper.SOURCE_KEYBOARD, 29, 30, true, 0)
        finger(DOWN)
        finger(UP)
        owner.sendWheel(0, 120)
        assertTrue(pointers.isEmpty())
        assertTrue(keys.isEmpty())
        owner.systemAction(SystemAction.DESKTOP)
        assertEquals(listOf(0xe3, 7, 7, 0xe3), keys.map { it.code })
        assertTrue(keys.all { it.id == frames.last().id })
        keys.clear()
        owner.setLocalInput(false, InputMode.POINTER, settingsDrawer = true)
        frame(4)
        SystemAction.entries.forEach(owner::systemAction)
        assertFalse(owner.ui.systemActionsReady)
        assertFalse(owner.ui.confirmingLock)
        assertTrue(keys.isEmpty())
    }

    @Test fun lockNeedsOneLiveConfirmationAndUsesCurrentPresentation() {
        active()
        owner.setLocalInput(true, InputMode.POINTER, settingsDrawer = true)
        frame(3)
        owner.confirmLock()
        owner.systemAction(SystemAction.LOCK)
        owner.systemAction(SystemAction.LOCK)
        owner.systemAction(SystemAction.SCREENSHOT)
        assertTrue(owner.ui.confirmingLock)
        owner.cancelLock()
        owner.confirmLock()
        assertFalse(owner.ui.confirmingLock)
        assertTrue(keys.isEmpty())
        owner.systemAction(SystemAction.LOCK)
        frame(4)
        owner.confirmLock()
        owner.confirmLock()
        assertFalse(owner.ui.confirmingLock)
        assertEquals(listOf(0xe3, 0x0f, 0x0f, 0xe3), keys.map { it.code })
        assertEquals(listOf(true, true, false, false), keys.map { it.down })
        assertTrue(keys.all { it.id == frames.last().id })
    }

    @Test fun lockCannotCrossFocusLossDrawerCloseDisplaySwitchOrExpiredGrant() {
        active()
        owner.setLocalInput(true, InputMode.POINTER, settingsDrawer = true)
        frame(3)
        owner.systemAction(SystemAction.LOCK)
        focused = false
        owner.confirmLock()
        focused = true
        owner.confirmLock()
        owner.systemAction(SystemAction.LOCK)
        owner.setLocalInput(true, InputMode.POINTER)
        owner.setLocalInput(true, InputMode.POINTER, settingsDrawer = true)
        frame(4)
        owner.confirmLock()
        owner.systemAction(SystemAction.LOCK)
        owner.displayPending(true)
        owner.displayPending(false, rejected = true)
        frame(5)
        owner.confirmLock()
        owner.systemAction(SystemAction.LOCK)
        assertTrue(owner.ui.confirmingLock)
        now = FrameTable.FRESH_NS
        owner.confirmLock()
        assertFalse(owner.ui.confirmingLock)
        assertTrue(keys.isEmpty())
    }

    @Test fun resizeRestoresOnlyThePointerPixelNeverAButtonOrOldContact() {
        active()
        sample(DOWN, 0, a)
        sample(MOVE, 15, a.copy(x = 70.0))
        val last = pointers.last()
        owner.floatingButton(1, true)
        owner.resize()
        frame(3, checkNotNull(ViewportGeometry.fit(layout.visible, 240, 140, 2uL)))
        sample(UP, 45, a)
        owner.floatingButton(1, false)
        assertEquals(2, pointers.size)
        owner.click(2)
        val click = pointers.last()
        assertEquals(last.x, click.x)
        assertEquals(last.y, click.y)
        assertEquals(3uL, click.id.auSeq)
        assertEquals(1, pauses)
        assertEquals(0, clears)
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

    @Test fun mainLooperOneFrameBehindStillPresentsEachRenderAfterItsGeometry() {
        bootstrap()
        val key = FrameGeneration(1, 2, 3)
        val table = FrameTable(strictCapacity = true).apply { reset(key) }
        val main = ArrayDeque<Runnable>()
        var retired = false
        var last: FrameIdentity? = null
        val callbacks = RenderCallbacks({ main.addLast(it) }, { retired }) { frame ->
            if (frame.canPresentAfter(last, now)) {
                last = frame
                owner.rendered(PresentReceipt(true, true, frame.tagged, 100, 100, frame.seq,
                    frame.captureNs, frame.receivedNs, frame.epoch, frame.configId), frame.arrivalNs, layout)
            }
        }
        fun decode(seq: ULong) {
            now += 16_000_000L
            val geometry = FrameGeometryEvent(1uL, 7, seq, 1uL, false, 2uL, 3uL,
                0, 0, 100, 100, 100, 100, PixelRect(0, 0, 100, 100))
            main.addLast(Runnable { owner.event(geometry) })
            val au = AU2Packet(1uL, 7, true, false, seq, 0, 9, -1, byteArrayOf(1))
            val pts = checkNotNull(table.submit(key, au, now))
            assertTrue(table.release(key, pts, now))
            callbacks.enqueue(checkNotNull(table.consume(key, pts, now)))
        }
        fun drainFrame(seq: ULong) {
            main.removeFirst().run() // geometry
            assertEquals(seq - 1uL, frames.last().id.auSeq)
            main.removeFirst().run() // render
            assertEquals(seq, frames.last().id.auSeq)
            assertEquals(0, clears)
        }
        decode(3uL)
        // Keep N+1 queued before running N for longer than the 1.5 s watchdog.
        for (seq in 4uL..124uL) {
            decode(seq)
            drainFrame(seq - 1uL)
            owner.tick()
        }
        drainFrame(124uL)
        assertTrue(main.isEmpty())

        // One frame expires on the main queue while its successor is still fresh.
        decode(125uL)
        decode(126uL)
        now += FrameTable.FRESH_NS - 16_000_000L
        while (main.isNotEmpty()) main.removeFirst().run()
        assertEquals(listOf(124uL, 126uL), frames.takeLast(2).map { it.id.auSeq })
        assertEquals(0, clears)

        decode(127uL)
        retired = true
        while (main.isNotEmpty()) main.removeFirst().run()
        assertEquals(126uL, frames.last().id.auSeq)
    }

    @Test fun slidingGeometryWindowSurvivesResizeBurstAndStillRejectsRollback() {
        bootstrap()
        owner.resize()
        for (seq in 3uL..80uL) {
            owner.event(FrameGeometryEvent(1uL, 7, seq, 1uL, false, 2uL, 3uL,
                0, 0, 100, 100, 100, 100, PixelRect(0, 0, 100, 100)))
        }
        assertEquals(0, clears)
        owner.rendered(PresentReceipt(true, true, true, 100, 100, 80uL, -1, 9, 1uL, 7), now, layout)
        assertEquals(0, clears)
        assertEquals(80uL, owner.shown?.id?.auSeq)
        owner.event(FrameGeometryEvent(1uL, 7, 80uL, 1uL, false, 2uL, 3uL,
            0, 0, 100, 100, 100, 100, PixelRect(0, 0, 100, 100)))
        assertEquals(1, clears)
        assertEquals("已停止控制", owner.ui.status)
    }
}
