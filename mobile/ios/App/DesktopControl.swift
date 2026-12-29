import UIKit
import Combine
import LandRemoteCore

/// One owner for the visible canvas, its responder and one authenticated SID.
@MainActor final class DesktopControl: ObservableObject {
    private let session: ControllerSession
    private weak var canvas: RemoteCanvas?
    private var gate = InputGate()
    private var binding: InputGate.Binding?
    private var epoch: UInt64?
    private var lease: (source: UInt64, display: UInt64, received: UInt64)?
    private var source: FrameGeometry?
    private var shown: PresentationID?
    private var bootstrapped = false
    private var transition = DisplayTransition()
    private var sourceFloor: UInt64 = 0
    private var displayFloor: UInt64 = 0
    private let peer: String
    enum LocalPanel { case settings, shortcutEditor }
    private var localPanel: LocalPanel?
    var localPanelOpen: Bool { localPanel != nil }
    var waitingForDisplay: Bool { transition.awaitingConfig }
    private var textEnabled = false
    private var retired = false
    private var dragStart: UInt64?
    private var keyboard = KeyboardMapper()
    private var editor = LocalEditor()
    private var target: UInt64?
    private var pending: (revision: UInt64, action: UInt64)?
    private var sent = false
    private var now: UInt64 { DispatchTime.now().uptimeNanoseconds }
    static let unknown = "文字结果未确认，请检查远端"
    var unresolved: Bool { pending != nil || notice == Self.unknown }

    @Published private(set) var ready = false
    @Published private(set) var systemActionsReady = false
    @Published private(set) var directTouch: Bool
    @Published private(set) var positioned = false
    @Published private(set) var dragArmed = false
    @Published private var shortcuts = ShortcutBar()
    var selected: Set<String> { shortcuts.selected }
    var lockRequest: UUID? { shortcuts.lockRequest }
    @Published private(set) var canOpen = false
    @Published private(set) var editing: UInt64?
    @Published private(set) var textBusy = false
    @Published private(set) var canSend = false
    @Published private(set) var count = 0
    @Published private(set) var marked = false
    @Published private(set) var notice = ""
    weak var field: UITextView?

    init(session: ControllerSession, canvas: RemoteCanvas, peer: String) {
        self.session = session
        self.canvas = canvas
        self.peer = peer
        directTouch = TouchMode.load(peer: peer, pad: UIDevice.current.userInterfaceIdiom == .pad) == .direct
        gate.setForeground(true)
        describeMode()
    }

    private func describeMode() {
        canvas?.accessibilityLabel = directTouch ? "远程桌面，直接触控" : "远程桌面，鼠标指针"
    }

    func toggleMode() {
        guard !retired, !textBusy, !localPanelOpen else { return }
        pause()
        directTouch.toggle()
        (directTouch ? TouchMode.direct : .pointer).save(peer: peer)
        describeMode()
    }

    func setLocalPanel(_ panel: LocalPanel?) {
        guard !retired, panel != localPanel else { return }
        localPanel = panel
        pause()
        if localPanelOpen {
            closeEditor()
            canvas?.resignFirstResponder()
        }
        refresh()
    }

    private var visible: Bool {
        !retired && canvas?.uncovered == true && session.owner?.visible(session.video) == true &&
            canvas?.fullWindow == true
    }

    private func live(_ id: PresentationID, _ time: UInt64) -> Bool {
        guard let lease else { return false }
        return lease.source == id.sourceRevision && lease.display == id.displayRevision &&
            time >= lease.received && time - lease.received < 2_000_000_000
    }

    // The settings sheet can issue fixed actions only. Every other input
    // producer needs the canvas, and the shortcut editor allows neither.
    private func current(systemAction: Bool = false) -> PresentationID? {
        guard localPanel == (systemAction ? .settings : nil) else { return nil }
        let time = now
        if let start = dragStart, time < start || time - start >= 5_000_000_000 {
            pause()
            return nil
        }
        guard visible, transition.permitsInput, let shown,
              live(shown, time), gate.allowsInput(at: time) else { return nil }
        return shown
    }

    private func stop(_ message: String = SessionFailure.control.rawValue) {
        if !retired { session.owner?.disconnect(message) }
    }

    func displayPending(_ pending: Bool, rejected: Bool = false) {
        guard !retired else { return }
        if pending {
            transition.request()
            pause()
            closeEditor()
        } else {
            transition.result(rejected: rejected)
            refresh()
        }
    }

    /// The session epoch is stable across display changes. Scope the new gate
    /// to strictly newer source/display revisions and a fresh decoder generation.
    private func discardDisplay() {
        sourceFloor = max(sourceFloor, source?.sourceRevision ?? 0, lease?.source ?? 0)
        displayFloor = max(displayFloor, source?.displayRevision ?? 0, lease?.display ?? 0)
        binding = nil
        source = nil
        lease = nil
        gate.setForeground(false)
        gate = InputGate()
        gate.setForeground(true)
        session.discardDisplayInput()
        reset()
        if pending != nil { notice = Self.unknown }
        if target != nil { clearDraft() }
    }

    func configure(_ config: VideoConfig) {
        guard !retired, epoch == nil || epoch == config.epoch,
              transition.configure(config.configId, bootstrapped: bootstrapped) else { stop(); return }
        epoch = config.epoch
        if config.configId > 1 { discardDisplay() }
    }

    func receive(_ event: ControlEvent, at received: UInt64) {
        guard !retired else { return }
        if let epoch, event.epoch != epoch { stop(); return }
        epoch = event.epoch
        switch event.body {
        case .state(let phase, let enabled, let reason):
            if phase == "revoked" {
                switch reason {
                case "unsupported_control", "capability_downgrade": stop(SessionFailure.upgrade.rawValue)
                case "source_revoked", "secure_desktop": stop("远端桌面已锁定或不可用，控制已停止。")
                case "text_unknown": stop(Self.unknown)
                default: stop("控制已撤销，请重新连接。")
                }
                return
            }
            if transition.phase(phase) {
                discardDisplay()
            } else if (ready || systemActionsReady) && phase != "active" {
                pause()
                closeEditor()
            }
            textEnabled = enabled
            if !enabled { closeEditor() }
        case .source(let phase, let s, let d):
            if phase == "running" && (transition.awaitingConfig || s <= sourceFloor || d <= displayFloor) { return }
            guard phase == "running", lease.map({ $0.source == s && $0.display == d }) ?? true,
                  source.map({ $0.sourceRevision == s && $0.displayRevision == d }) ?? true else {
                stop("远端画面已失效，控制已停止。")
                return
            }
            lease = (s, d, received)
        case .foreground(let verified, let challenge, let present, let seq):
            let time = now
            guard visible, let id = shown, let binding, live(id, time) else { return }
            if verified {
                _ = gate.verified(challenge: challenge, present: present, seq: seq, now: time)
            } else {
                guard id.presentId == present, id.auSeq == seq else { return }
                let request = InputGate.Challenge(binding: binding, requestSeq: challenge,
                                                  minimumSerial: present, issuedAt: received)
                guard gate.answer(request, observedID: present, checkedAt: time, now: time) else { return }
                session.command(.submitForeground(challenge, id), id: id, challengeReceived: received)
            }
        case .text(let phase, let generation, let revision, let action):
            textState(phase, generation: generation, revision: revision, action: action)
        case .geometry: stop(); return // Handled synchronously by VideoSink.
        }
        refresh()
    }

    func rendered(_ receipt: PresentReceipt, token: FrameTable.Token, geometry: FrameGeometry) {
        guard !transition.awaitingConfig, token.configId == transition.config else { return }
        guard !retired, visible, epoch == nil || epoch == token.epoch,
              let id = try? geometry.identity(for: token), receipt.tagged != geometry.provisional,
              FrameTable.fresh(token.arrival, at: now) else { stop(); return }
        epoch = token.epoch
        if geometry.provisional {
            guard source == nil else { stop(); return }
            bootstrapped = true
        } else {
            guard bootstrapped, id.sourceRevision > sourceFloor, id.displayRevision > displayFloor else { stop(); return }
            if let source, !source.sameMapping(as: geometry) { stop(); return }
            if let lease, lease.source != id.sourceRevision || lease.display != id.displayRevision {
                stop()
                return
            }
            let next = InputGate.Binding(inputEpoch: token.epoch, sourceRevision: id.sourceRevision,
                                        displayRevision: id.displayRevision, visibilityEpoch: id.visibilityEpoch,
                                        windowGeneration: id.windowGeneration, focusGeneration: id.focusGeneration)
            if binding == nil {
                let authorized = session.mode == .desktop && session.video.limits.verified && receipt.tagged
                guard gate.begin(next, authorized: authorized, now: token.arrival) else { stop(); return }
                binding = next
            }
            guard gate.observe(token, binding: next, presentID: id.presentId,
                               verifiedSerial: token.serial, now: now) else { stop(); return }
            source = geometry
            shown = id
            transition.taggedPresentation(config: token.configId)
            canvas?.bind(video: geometry.videoRect)
        }
        session.present(receipt, id: id, arrival: token.arrival)
        refresh()
    }

    func refresh() {
        guard !retired else { return }
        if canvas?.fullWindow != true { stop("分屏或窗口变化，已停止控制。"); return }
        let allowed = current() != nil
        let actions = current(systemAction: true) != nil
        if (ready && !allowed) || (systemActionsReady && !actions) { pause(); closeEditor() }
        if ready != allowed { ready = allowed }
        if systemActionsReady != actions { systemActionsReady = actions }
        let open = allowed && textEnabled && target == nil && !keyboard.holding && !dragArmed
        if canOpen != open { canOpen = open }
        if allowed && target == nil && canvas?.isFirstResponder == false { canvas?.becomeFirstResponder() }
    }

    private func reset() {
        shown = nil
        keyboard.neutralize()
        shortcuts.cancel()
        dragStart = nil
        dragArmed = false
        ready = false
        systemActionsReady = false
        positioned = false
        canOpen = false
        canvas?.neutralize()
    }

    func pause() {
        guard !retired else { return }
        gate.pause()
        session.pauseInput()
        reset()
    }

    func revoke() {
        retired = true
        gate.setForeground(false)
        reset()
        clearDraft()
    }

    func position(_ point: PixelPoint?) {
        if positioned != (point != nil) { positioned = point != nil }
    }

    var acceptsPointer: Bool { target == nil && current() != nil }

    func pointer(_ event: DesktopInput) {
        guard target == nil, let id = current() else { pause(); return }
        session.input(event, id: id)
    }

    func startDragTimeout() {
        let start = now
        dragStart = start
        DispatchQueue.main.asyncAfter(deadline: .now() + 5) { [weak self] in
            guard let self, self.dragStart == start else { return }
            self.pause()
        }
    }

    func click(_ code: UInt16) { canvas?.click(code) }

    func armDrag() {
        guard acceptsPointer, positioned, canvas?.tracking == false else { return }
        if dragArmed { dragEnded(); return }
        startDragTimeout()
        dragArmed = true
        refresh()
    }

    func dragEnded() {
        dragStart = nil
        dragArmed = false
        refresh()
    }

    func key(_ code: Int, down: Bool) -> Bool {
        guard target == nil, KeyboardMapper.usage(code) != nil else { return false }
        guard let id = current() else {
            if keyboard.holding { pause() }
            return false
        }
        let edge = down ? keyboard.keyDown(code) : keyboard.keyUp(code)
        if let edge {
            if !selected.isEmpty { shortcuts.cancel() }
            session.input(.key(edge.usage, down: edge.down), id: id)
            refresh()
        }
        return true
    }

    func shortcut(_ name: String) {
        guard target == nil, !keyboard.holding, !dragArmed, canvas?.tracking == false,
              let id = current() else { return }
        let edges = shortcuts.press(name)
        for edge in edges { session.input(edge, id: id) }
    }

    func systemAction(_ action: SystemAction) {
        guard systemActionsReady, let id = current(systemAction: true) else { refresh(); return }
        for edge in shortcuts.systemAction(action) { session.input(edge, id: id) }
    }

    func cancelLock() {
        if lockRequest != nil { shortcuts.cancel() }
    }

    func confirmLock(_ request: UUID) {
        // Never reuse the presentation or the input grant from the first tap.
        guard systemActionsReady, let id = current(systemAction: true) else { cancelLock(); refresh(); return }
        for edge in shortcuts.confirmLock(request) { session.input(edge, id: id) }
    }

    func openEditor() {
        guard canOpen, target == nil, canvas?.tracking == false, let id = current(),
              editor.editorGeneration < .max else { return }
        shortcuts.cancel()
        notice = "正在确认远端输入位置…"
        target = editor.editorGeneration
        textBusy = true
        session.command(.bindTextTarget(editor.editorGeneration, id.presentId), id: id)
        refresh()
    }

    func draft(_ units: [UInt16], marked: Bool, generation: UInt64) {
        guard editing == generation, target == generation, pending == nil else { return }
        guard editor.update(utf16: units, marked: marked) else { closeEditor(); return }
        self.marked = marked
        count = units.count
        canSend = editor.canSend
    }

    func sendText() {
        guard let generation = editing, generation == target, textEnabled, pending == nil,
              let id = current(), let field, field.isFirstResponder, field.markedTextRange == nil,
              field.text.utf16.elementsEqual(editor.text.utf16),
              let action = editor.freezeForSend(), editor.claim(action) != nil else { return }
        pending = (action.editRevision, action.actionID)
        notice = "正在发送文字…"
        editing = nil
        canSend = false
        field.text = ""
        editor.cancel()
        session.command(.submitTextCommit(action, id.presentId), id: id)
    }

    private func clearDraft() {
        editing = nil
        target = nil
        pending = nil
        sent = false
        textBusy = false
        canSend = false
        count = 0
        marked = false
        editor.cancel()
        field?.text = ""
        field = nil
    }

    func closeEditor() {
        guard let generation = target else { return }
        notice = pending == nil ? "" : Self.unknown
        clearDraft()
        session.command(.cancelTextTarget(generation))
    }

    private func textState(_ phase: String, generation: UInt64, revision: UInt64?, action: UInt64?) {
        guard target == generation, pending?.revision == revision, pending?.action == action else { return }
        switch phase {
        case "binding", "preparing", "ready": return
        case "bound":
            guard pending == nil, textEnabled, current() != nil else { closeEditor(); return }
            notice = ""
            editing = generation
            return
        case "sent": sent = true; return
        case "ok", "committed":
            guard sent, pending != nil else { stop(); return }
            notice = "文字已发送"
        case "unknown": notice = Self.unknown
        case "expired": notice = "文字输入已过期"
        case "target_changed": notice = "远端焦点已变化，请重新选择文字输入"
        case "restricted": notice = "远端禁止在此处输入文字"
        case "cancelled": notice = sent ? Self.unknown : ""
        default: notice = "远端拒绝了文字输入"
        }
        let cancel = phase == "ok" || phase == "committed" || (phase == "denied" && pending != nil && !sent)
        clearDraft()
        if cancel { session.command(.cancelTextTarget(generation)) }
    }
}
