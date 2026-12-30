package landremote

import java.util.concurrent.atomic.AtomicLong

data class ShownFrame(val id: PresentationId, val viewport: ViewportGeometry, val arrivalNs: Long)

data class ControlUi(
    val status: String = "正在请求桌面控制…",
    val inputReady: Boolean = false,
    val textEnabled: Boolean = false,
    val textBusy: Boolean = false,
    val positioned: Boolean = false,
    val dragArmed: Boolean = false,
    val armedKeys: Set<String> = emptySet(),
    val editor: LocalEditor? = null,
    val systemActionsReady: Boolean = false,
    val confirmingLock: Boolean = false,
)

internal const val UNSUPPORTED_CONTROL = "被控端版本不支持安全控制，请升级 Windows 被控端"
internal const val UNKNOWN_TEXT = "结果未确认，请检查远端"

/** One UI-thread owner for one explicit desktop connection. Only Go can grant control. */
class ControlCoordinator(
    private val port: ControlPort,
    private val clock: () -> Long,
    private val foreground: () -> Boolean,
    density: Double = 1.0,
    private val publish: (ControlUi) -> Unit = {},
    private val stopped: (String) -> Unit = {},
    initialMode: InputMode = InputMode.POINTER,
    private val zoom: (TouchMapper.Pinch) -> Unit = {},
) {
    private companion object {
        val generations = AtomicLong()
        const val DRAG_NS = 5_000_000_000L
    }

    private data class Check(val event: ForegroundChallengeEvent, val id: PresentationId,
                             val issued: Long, val checked: Long)

    private val generation = generations.incrementAndGet().toULong()
    private val gate = InputGate(true)
    private val touch = TouchMapper(density).apply { mode = initialMode }
    private var pinchView: ViewportGeometry? = null
    private var previousAnchor: PixelPoint? = null
    private var heldButton = 0
    private var wheelX = 0.0
    private var wheelY = 0.0
    private var blocked = false
    private var settingsDrawer = false
    private var confirmingLock = false
    val pinching get() = pinchView != null
    private val keyboard = KeyboardMapper()
    private val shortcuts = ShortcutBar()
    private val geometry = linkedMapOf<ULong, FrameGeometryEvent>()
    private var highestGeometrySeq = 0uL
    private var epoch = 0uL
    private var config = 0L
    internal var waitingForConfig = false
        private set
    private var displayPending = false
    // Null until a display request or notification. Zero means that the
    // remembered request preceded even the first decoder configuration.
    private var configAtRequest: Long? = null
    private var switchedBootstrap = false
    private var sourceFloor = 0uL
    private var displayFloor = 0uL
    private var token = 0uL
    private var serial = 0uL
    private var lastSeq = 0uL
    private var source: FrameGeometryEvent? = null
    private var lease: SourceStateEvent? = null
    private var pending: Check? = null
    private var highestChallenge = 0uL
    private var phase = "disabled"
    private var textEnabled = false
    private var dragStart: Long? = null
    private var dragging = false
    private var retired = false
    private var paused = false
    private var lastArrival: Long? = null
    private var editor: LocalEditor? = null
    private var notice = ""
    var shown: ShownFrame? = null
        private set
    var ui = ControlUi()
        private set
    val anchor get() = if (ui.inputReady) touch.anchor?.let { shown?.viewport?.overlay(it) } else null

    // A request or a switching snapshot can only suspend input. Even when
    // the drawer closes, the new frame still needs Go's foreground grant.
    internal fun displayPending(value: Boolean, rejected: Boolean = false) {
        if (retired) return
        if (rejected && !value && (configAtRequest == config || configAtRequest == 0L)) {
            if (configAtRequest == 0L) switchedBootstrap = false
            configAtRequest = null
        }
        if (value && !displayPending && !waitingForConfig && phase != "display_switching" && configAtRequest == null) {
            // Display results are reported on a different channel from
            // control_state. A successful result can arrive before the phase.
            configAtRequest = config
        }
        if (value == displayPending) return
        displayPending = value
        if (value) pause(false) else update()
    }

    fun configure(epoch: ULong, configId: Long) {
        if (retired) return
        if (configAtRequest == config && !waitingForConfig && configId > config) {
            // The Go video worker can select a new IDR before its queued
            // phase notification. It waits for our ACK before draining it.
            switchDisplay()
        }
        if (this.epoch != 0uL && this.epoch != epoch || configId <= config ||
            config != 0L && !waitingForConfig && !switchedBootstrap) {
            return stop("视频配置已变化，请重新连接。")
        }
        // A remembered switch may precede focus. An untagged bootstrap can
        // still need one more decoder configuration before the tagged IDR.
        switchedBootstrap = waitingForConfig && lastSeq == 0uL
        waitingForConfig = false
        geometry.clear()
        highestGeometrySeq = 0uL
        lastArrival = null
        gate.revoke()
        token = 0uL
        this.epoch = epoch
        config = configId
    }

    private fun switchDisplay() {
        pause(false)
        sourceFloor = maxOf(sourceFloor, source?.sourceRevision ?: 0uL, lease?.sourceRevision ?: 0uL)
        displayFloor = maxOf(displayFloor, source?.displayRevision ?: 0uL, lease?.displayRevision ?: 0uL)
        gate.revoke()
        token = 0uL
        source = null
        lease = null
        lastArrival = null
        geometry.clear()
        highestGeometrySeq = 0uL
        waitingForConfig = true
        // Keep the session's presentation serial and generation monotonic.
    }

    fun event(event: ControlEvent, receivedNs: Long = clock()) {
        if (retired) return
        if (epoch == 0uL) epoch = event.epoch
        if (event.epoch != epoch) return
        when (event) {
            is ControlStateEvent -> {
                if (event.phase == "revoked") return stop(when (event.reason) {
                    "unsupported_control", "capability_downgrade" -> UNSUPPORTED_CONTROL
                    "text_unknown" -> UNKNOWN_TEXT
                    "source_revoked", "secure_desktop" -> "远端进入安全桌面，已停止控制"
                    "expired" -> "画面已过期，已停止控制"
                    else -> "控制权限已撤销，请重新连接。"
                })
                if (event.phase == "display_switching") {
                    if (configAtRequest == null || configAtRequest == config) switchDisplay()
                    configAtRequest = null
                } else if (phase == "active" && event.phase != "active") pause(false)
                phase = event.phase
                textEnabled = event.textEnabled
                if (!textEnabled) closeEditor()
            }
            is SourceStateEvent -> {
                if (event.phase != "running") return stop(if (event.phase == "revoked")
                    "远端进入安全桌面，已停止控制" else "远端画面已过期，已停止控制")
                if (waitingForConfig || event.sourceRevision <= sourceFloor || event.displayRevision <= displayFloor) return
                lease = event
                if (source?.let { !matches(it, event) } == true) return stop("远端显示已变化，已停止控制")
            }
            is FrameGeometryEvent -> {
                if (waitingForConfig || event.configId < config) return
                if (!event.provisional && (event.sourceRevision <= sourceFloor || event.displayRevision <= displayFloor)) {
                    return stop("显示来源已过期，已停止控制")
                }
                if (source?.let { it.copy(auSeq = event.auSeq) != event } == true) {
                    return stop("远端显示已变化，已停止控制")
                }
                if (event.configId != config || event.auSeq <= lastSeq ||
                    event.auSeq <= highestGeometrySeq || geometry.containsKey(event.auSeq)) {
                    return stop("画面标识异常，已停止控制")
                }
                while (geometry.size >= 64) {
                    val oldest = geometry.keys.firstOrNull() ?: break
                    geometry.remove(oldest)
                }
                geometry[event.auSeq] = event
                highestGeometrySeq = event.auSeq
                return
            }
            is ForegroundChallengeEvent -> {
                val frame = shown ?: return
                val id = frame.id
                if (source == null || event.presentId != id.presentId || event.auSeq != id.auSeq ||
                    event.challengeId <= highestChallenge || !foreground() || retired) return
                val checked = clock()
                if (checked - receivedNs !in 0L until 100_000_000L || !gate.fresh(token, checked)) return
                highestChallenge = event.challengeId
                pending = Check(event, id, receivedNs, checked)
                port.submitForeground(event.challengeId, id, receivedNs)
            }
            is ForegroundVerifiedEvent -> {
                val check = pending ?: return
                if (event.challengeId != check.event.challengeId) return
                pending = null
                gate.verified(token, event, check.id, check.issued, check.checked, clock())
            }
            is TextStateEvent -> textState(event)
        }
        update()
    }

    private fun matches(frame: FrameGeometryEvent, state: SourceStateEvent) =
        frame.sourceRevision == state.sourceRevision && frame.displayRevision == state.displayRevision

    fun rendered(receipt: PresentReceipt, arrivalNs: Long, layout: ViewportGeometry) {
        if (retired || !foreground()) return
        if (waitingForConfig || receipt.epoch == epoch && receipt.configId < config) return
        val now = clock()
        if (lastSeq == 0uL && receipt.tagged) return stop("缺少初始画面，已停止控制")
        val g = geometry[receipt.seq] ?: return stop("缺少画面位置信息，已停止控制")
        geometry.keys.removeAll { it <= receipt.seq }
        if (receipt.epoch != epoch || receipt.configId != config || receipt.seq <= lastSeq ||
            receipt.width != g.encodedW || receipt.height != g.encodedH || receipt.tagged == g.provisional ||
            layout.visible.width != g.encodedW || layout.visible.height != g.encodedH ||
            !receipt.active || !receipt.shown || !FrameTable.fresh(arrivalNs, now) ||
            lastArrival?.let { now - it !in 0L until FrameTable.REVOKE_NS } == true) {
            return stop("画面验证失败，已停止控制")
        }
        if (source != null && source?.copy(auSeq = g.auSeq) != g ||
            !g.provisional && lease?.let { !matches(g, it) } == true) {
            return stop("远端显示已变化，已停止控制")
        }
        val id = PresentationId(++serial, g.sourceRevision, g.displayRevision, g.geometryRevision,
            generation, generation, generation, receipt.seq)
        if (token == 0uL || source == null && !g.provisional) {
            token = gate.beginView(epoch, config, InputGate.Binding(epoch, g.sourceRevision,
                g.displayRevision, generation, generation, generation))
        }
        if (!gate.presented(token, receipt, arrivalNs, now)) return stop("画面已过期，已停止控制")
        lastSeq = receipt.seq
        lastArrival = arrivalNs
        port.sendPresent3(Present3(receipt, id), arrivalNs)
        // The untagged bootstrap opens Go's focus handshake. It has no usable video rect.
        if (!g.provisional) {
            switchedBootstrap = false
            source = g
            val view = shown?.viewport?.takeIf { it.revision == layout.revision }
                ?: layout.video(g.videoRect) ?: return stop("画面区域不可用，已停止控制")
            shown = ShownFrame(id, view, arrivalNs)
            if (!pinching && touch.mode == InputMode.POINTER) {
                touch.ensureAnchor(view, previousAnchor)
                previousAnchor = null
            }
            paused = false
        }
        update()
    }

    private fun ready(now: Long, systemAction: Boolean = false): Boolean {
        val frame = shown ?: return false
        return !retired && !paused && !displayPending && configAtRequest == null && !blocked && !pinching && phase == "active" &&
            settingsDrawer == systemAction && lease != null && gate.mayAct(token, frame.id.auSeq, now)
    }

    private fun current(systemAction: Boolean = false): PresentationId? {
        if (retired || !foreground() || !ready(clock(), systemAction)) return null
        return shown?.id
    }

    fun tick() {
        if (retired) return
        val now = clock()
        val age = lastArrival?.let { now - it } ?: return
        if (age !in 0L until FrameTable.REVOKE_NS) return stop("画面已过期，已停止控制")
        if (age >= FrameTable.FRESH_NS) {
            if (!paused) pause(false) else closeEditor()
        }
        if (dragStart?.let { now - it !in 0L until DRAG_NS } == true) cancel()
        val hasInput = ui.inputReady || heldButton != 0 || dragging || keyboard.hasHolders
        if (hasInput && !paused && !ready(now)) pause(false)
        update()
    }

    fun resize(keepPinch: Boolean = false) {
        if (!retired) pause(true, keepPinch && pinching)
    }

    fun setLocalInput(enabled: Boolean, mode: InputMode, settingsDrawer: Boolean = false) {
        if (retired) return
        blocked = !enabled
        this.settingsDrawer = settingsDrawer
        if (touch.mode != mode) previousAnchor = null
        touch.mode = mode
        pause(true)
        if (blocked || settingsDrawer) closeEditor()
    }

    private fun resetPointers(keepPinch: Boolean = false) {
        heldButton = 0
        wheelX = 0.0
        wheelY = 0.0
        dragStart = null
        dragging = false
        shortcuts.cancel()
        keyboard.neutralize()
        if (!keepPinch) {
            pinchView = null
            touch.cancel()
        }
    }

    private fun pause(layoutOnly: Boolean, keepPinch: Boolean = false) {
        if (retired) return
        val alreadyPaused = paused
        if (!layoutOnly) previousAnchor = null
        else if (touch.mode == InputMode.POINTER) previousAnchor = touch.anchor ?: previousAnchor
        paused = true
        shown = null
        pending = null
        resetPointers(keepPinch)
        if (!alreadyPaused) port.pauseInput()
        if (!layoutOnly) closeEditor()
        update()
    }

    fun cancel() {
        if (retired) return
        notice = ""
        pause(false)
    }

    fun revoke() {
        if (retired) return
        retired = true
        shown = null
        pending = null
        geometry.clear()
        gate.revoke()
        resetPointers()
        editor?.revoke()
        editor = null
        port.sendClearInput()
        update()
    }

    private fun stop(message: String) {
        if (retired) return
        val uncertain = unresolvedText
        revoke()
        stopped(if (uncertain) UNKNOWN_TEXT else message)
    }

    val unresolvedText get() = notice == UNKNOWN_TEXT || editor?.phase == LocalEditor.Phase.Sent ||
        editor?.phase == LocalEditor.Phase.Preparing

    private fun pointer(id: PresentationId, point: PixelPoint, button: Int = 0, down: Boolean = false) {
        port.sendMappedPointer(MappedPointer(id, point.x, point.y, button, down))
    }

    fun sendWheel(dx: Int, dy: Int) = scroll(dx.toDouble(), dy.toDouble())

    internal fun scroll(dx: Double, dy: Double) {
        if (editor != null || !dx.isFinite() || !dy.isFinite() || heldButton != 0) return
        val id = current() ?: return
        val x = wheelX + dx
        val y = wheelY + dy
        wheelX = x % 1.0
        wheelY = y % 1.0
        val ticksX = x.toInt().coerceIn(-480, 480)
        val ticksY = y.toInt().coerceIn(-480, 480)
        if (ticksX != 0 || ticksY != 0) port.sendWheel(id, ticksX, ticksY)
    }

    fun touch(action: TouchMapper.Action, x: Double, y: Double, atMs: Long, pointerId: Int, device: Int, count: Int) {
        if (count != 1) return cancel() // No second location in a legacy single-point sample.
        touch(action, listOf(TouchMapper.Finger(pointerId, x, y)), atMs, device)
    }

    fun touch(action: TouchMapper.Action, fingers: List<TouchMapper.Finger>, atMs: Long, device: Int) {
        if (action == TouchMapper.Action.CANCEL) return cancel()
        if (retired || blocked || settingsDrawer || editor != null) return
        // Pinch is local. While the surface is being relaid out, only the original
        // gesture can continue, and it cannot issue any remote edges.
        val local = pinchView
        val view = local ?: shown?.viewport ?: return
        val id = if (local == null) current() ?: return cancel() else null
        val events = touch.onSample(action, view, fingers, atMs, device, heldButton != 0 || dragStart != null)
        if (id != null && action == TouchMapper.Action.DOWN && dragStart != null && touch.inContact) {
            startDrag(id, touch.anchor ?: return cancel())
        }
        for (event in events) {
            val point = event.point
            if (event.kind == TouchMapper.Kind.CANCEL) return cancel()
            if (event.kind == TouchMapper.Kind.PINCH) {
                pinchView = view
                zoom(checkNotNull(event.pinch))
                continue
            }
            if (id == null || pinching) continue
            when (event.kind) {
                TouchMapper.Kind.MOVE, TouchMapper.Kind.ANCHOR -> pointer(id, point)
                TouchMapper.Kind.TAP -> clickAt(id, point, 1)
                TouchMapper.Kind.RIGHT_CLICK -> clickAt(id, point, 2)
                TouchMapper.Kind.LEFT_DOWN -> startDrag(id, point)
                TouchMapper.Kind.LEFT_UP -> endDrag(id, point)
                TouchMapper.Kind.WHEEL -> scroll(event.dx, event.dy)
                else -> Unit
            }
        }
        if (pinching && !touch.pinching) {
            pinchView = null
            touch.cancel()
            return resize()
        }
        if (id != null && dragging && (action == TouchMapper.Action.POINTER_DOWN || action == TouchMapper.Action.UP)) {
            endDrag(id, touch.anchor ?: return cancel())
        }
        update()
    }

    fun longPress(atMs: Long) {
        if (heldButton != 0 || dragStart != null || editor != null) return
        val id = current() ?: return
        val intent = touch.longPress(atMs) ?: return
        if (intent.kind == TouchMapper.Kind.RIGHT_CLICK) clickAt(id, intent.point, 2)
        if (intent.kind == TouchMapper.Kind.LEFT_DOWN) startDrag(id, intent.point)
    }

    private fun startDrag(id: PresentationId, point: PixelPoint) {
        if (heldButton != 0 || dragging) return
        dragging = true
        pointer(id, point, 1, true)
    }

    private fun endDrag(id: PresentationId, point: PixelPoint) {
        if (dragging) pointer(id, point, 1, false)
        dragging = false
        dragStart = null
    }

    private fun clickAt(id: PresentationId, point: PixelPoint, button: Int) {
        if (heldButton != 0 || dragging) return
        pointer(id, point, button, true)
        pointer(id, point, button, false)
    }

    fun click(button: Int) {
        if (button !in 1..2 || editor != null || dragStart != null || touch.inContact) return
        clickAt(current() ?: return, touch.anchor ?: return, button)
    }

    fun floatingButton(button: Int, down: Boolean) {
        if (button !in 1..2 || touch.mode != InputMode.POINTER || editor != null || dragging) return
        if (down && heldButton != 0 || !down && heldButton != button) return
        val id = current() ?: return cancel()
        val point = touch.anchor ?: return cancel()
        if (down) touch.buttonPressed()
        heldButton = if (down) button else 0
        pointer(id, point, button, down)
    }

    fun armDrag() {
        if (current() == null || touch.anchor == null || editor != null || touch.inContact || heldButton != 0) return
        dragStart = if (dragStart == null) clock() else null
        update()
    }

    fun clearModifiers() {
        shortcuts.clearModifiers()
        update()
    }

    fun key(device: Int, source: Int, code: Int, scan: Int, down: Boolean, repeat: Int): Boolean {
        if (editor != null) return false
        val id = current() ?: run {
            if (!down && keyboard.holds(device)) cancel()
            return false
        }
        if (down && !keyboard.allowed(code, scan)) return false
        val edge = keyboard.key(device, source, code, scan, down, repeat) ?: return false
        shortcuts.cancel()
        port.sendInputEvent2(InputEvent2(id, edge.usage, edge.down))
        update()
        return true
    }

    fun deviceRemoved(device: Int) {
        if (!keyboard.holds(device)) return
        val id = current() ?: return cancel()
        for (edge in keyboard.neutralize(device)) {
            port.sendInputEvent2(InputEvent2(id, edge.usage, false))
        }
    }

    fun shortcut(name: String) {
        if (editor != null || keyboard.hasHolders || dragStart != null || dragging || heldButton != 0) return
        val id = current() ?: return
        sendChord(id, shortcuts.press(name))
    }

    private fun sendChord(id: PresentationId, edges: List<KeyboardMapper.Edge>) {
        edges.forEach { port.sendInputEvent2(InputEvent2(id, it.usage, it.down)) }
        update()
    }

    internal fun systemAction(action: SystemAction) {
        if (confirmingLock) return
        val id = current(systemAction = true) ?: return
        if (action == SystemAction.LOCK) {
            confirmingLock = true
            update()
        } else sendChord(id, shortcuts.systemAction(action))
    }

    internal fun cancelLock() {
        confirmingLock = false
        update()
    }

    internal fun confirmLock() {
        if (!confirmingLock) return
        confirmingLock = false
        // Consume the prompt once and recheck the current frame and foreground grant at confirmation.
        val id = current(systemAction = true) ?: return update()
        sendChord(id, shortcuts.systemAction(SystemAction.LOCK, lockConfirmed = true))
    }

    fun openEditor() {
        if (editor != null || !textEnabled || keyboard.hasHolders || dragStart != null ||
            touch.inContact || heldButton != 0) return
        val id = current() ?: return
        shortcuts.cancel()
        notice = ""
        val state = LocalEditor()
        editor = state
        port.bindTextTarget(state.bind(), id.presentId)
        update()
    }

    fun closeEditor() {
        val state = editor ?: return
        if (unresolvedText) notice = UNKNOWN_TEXT
        editor = null
        state.revoke()
        port.cancelTextTarget(state.editorGeneration.toULong())
        update()
    }

    fun send(action: LocalEditor.Frozen) {
        val state = editor ?: return
        val id = current()
        if (!textEnabled || id == null || !state.prepare(action)) return closeEditor()
        port.submitTextCommit(action, id.presentId)
        update()
    }

    private fun textState(event: TextStateEvent) {
        val state = editor ?: return
        if (!state.matches(event)) return
        when (event.phase) {
            "binding", "preparing", "ready" -> return
            "bound" -> if (textEnabled && ready(clock())) state.bound(event.editorGeneration) else closeEditor()
            "sent" -> state.sent()
            else -> {
                editor = null
                state.revoke()
                notice = when (event.phase) {
                    "ok", "committed" -> "文字已发送"
                    "unknown" -> UNKNOWN_TEXT
                    "target_changed" -> "远端焦点已变化，请重新选择文字输入"
                    "expired" -> "文字输入已过期"
                    "restricted" -> "远端禁止在此处输入文字"
                    "cancelled" -> ""
                    else -> "远端拒绝了文字输入"
                }
                if (event.phase in setOf("ok", "committed") || event.phase == "denied" && event.actionID != null) {
                    port.cancelTextTarget(event.editorGeneration)
                }
            }
        }
    }

    private fun update() {
        val now = clock()
        val active = ready(now)
        val systemActionsReady = ready(now, systemAction = true)
        if (!systemActionsReady) confirmingLock = false
        val status = when {
            retired -> "已停止控制"
            notice == UNKNOWN_TEXT -> notice
            waitingForConfig -> "正在切换显示模式…"
            paused && lastArrival?.let { clock() - it >= FrameTable.FRESH_NS } == true -> "画面已过期，已暂停控制"
            editor?.phase == LocalEditor.Phase.BindingTarget -> "正在确认远端输入位置…"
            unresolvedText -> "正在发送文字…"
            dragStart != null -> "拖动已就绪 · 单指移动，抬手松开"
            active && notice.isNotEmpty() -> notice
            active -> "已授权控制 · 仅限普通桌面"
            phase == "disabled" -> "正在请求桌面控制…"
            phase == "waiting_foreground" || phase == "active" && !paused -> "正在验证前台状态…"
            else -> "已获普通桌面权限，正在验证画面…"
        }
        val next = ControlUi(
            status = status, inputReady = active, textEnabled = active && textEnabled && editor == null,
            textBusy = editor != null, positioned = touch.anchor != null, dragArmed = dragStart != null,
            armedKeys = shortcuts.selected, editor = editor?.takeIf { it.editing },
            systemActionsReady = systemActionsReady, confirmingLock = confirmingLock,
        )
        if (next != ui) {
            ui = next
            publish(next)
        }
    }
}
