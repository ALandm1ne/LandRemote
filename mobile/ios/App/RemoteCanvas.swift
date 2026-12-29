import SwiftUI
import UIKit
import UIKit.UIGestureRecognizerSubclass
import GameController
import QuartzCore
import Metal
import LandRemoteCore

struct RemoteSurface: UIViewRepresentable {
    let owner: SceneOwner
    func makeUIView(context: Context) -> RemoteCanvas { RemoteCanvas(owner: owner) }
    func updateUIView(_ uiView: RemoteCanvas, context: Context) {}
    static func dismantleUIView(_ uiView: RemoteCanvas, coordinator: ()) {
        uiView.owner?.detach(uiView)
    }
}

final class RemoteCanvas: UIView {
    weak var owner: SceneOwner?
    private var metal: CAMetalLayer?
    private var revision: UInt64 = 0
    private var visible: PixelRect?
    private var holes: [PixelRect] = []
    private var pointer = TouchMapper()
    private var viewport: ViewportGeometry?
    private var control: DesktopControl? { owner?.control }
    private var button: UInt16?
    private var lastMove: PixelPoint?
    private var scrolling = false
    private var scrollRemainder = CGPoint.zero
    private let contactGuard = ContactGuard(target: nil, action: nil)
    var tracking: Bool { !contacts.isEmpty || scrolling }
    // Window metrics exclude SwiftUI chrome and keyboard layout changes.
    var screenPixels: ScreenPixels? {
        guard let window else { return nil }
        let screen = window.screen
        let size = screen.nativeBounds.size
        let portrait = window.bounds.height > window.bounds.width
        let inset = window.safeAreaInsets
        func px(_ points: CGFloat) -> Int { max(0, Int((points * screen.nativeScale).rounded())) }
        let long = Int(max(size.width, size.height)), short = Int(min(size.width, size.height))
        return ScreenPixels(width: portrait ? short : long, height: portrait ? long : short,
                            insets: MobileSafeArea(left: px(inset.left), top: px(inset.top),
                                                   right: px(inset.right), bottom: px(inset.bottom)))
    }
    var fullWindow: Bool {
        guard let window else { return false }
        let size = window.bounds.size
        let screen = window.screen.bounds.size
        return size == screen || (size.width == screen.height && size.height == screen.width)
    }
    private let marker = UIView()
    private let cover = UIView()
    private var contacts = Set<ObjectIdentifier>()
    private var region: CGRect { bounds.inset(by: safeAreaInsets) }
    var hasSurface: Bool { metal != nil && !region.isEmpty }
    var uncovered: Bool { hasSurface && cover.isHidden && !revealing }
    private var revealing = false
    private var pendingReveal: (@MainActor () -> Void)?
    private var revealID = UUID()

    init(owner: SceneOwner) {
        self.owner = owner
        super.init(frame: .zero)
        accessibilityLabel = "远程桌面，只读查看"
        isMultipleTouchEnabled = true
        clipsToBounds = true
        keyboardLayoutGuide.followsUndockedKeyboard = true
        cover.backgroundColor = .black
        cover.frame = bounds
        cover.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        cover.isHidden = true
        addSubview(cover)
        marker.frame.size = CGSize(width: 18, height: 18)
        marker.layer.cornerRadius = 9
        marker.layer.borderColor = UIColor.white.cgColor
        marker.layer.borderWidth = 2
        marker.backgroundColor = UIColor(red: 52/255, green: 101/255, blue: 232/255, alpha: 0.85)
        marker.isUserInteractionEnabled = false
        marker.isHidden = true
        addSubview(marker)
        contactGuard.cancelsTouchesInView = false
        contactGuard.delaysTouchesEnded = false
        contactGuard.owner = owner
        let hover = UIHoverGestureRecognizer(target: self, action: #selector(hovered(_:)))
        hover.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.indirectPointer.rawValue)]
        addGestureRecognizer(hover)
        let scroll = UIPanGestureRecognizer(target: self, action: #selector(scrolled(_:)))
        scroll.allowedTouchTypes = [] // Scroll events only, never a finger or button drag.
        scroll.allowedScrollTypesMask = .all
        scroll.cancelsTouchesInView = false
        addGestureRecognizer(scroll)
        // Disconnect notifications only. UIKit remains the sole input producer.
        for name in [Notification.Name.GCKeyboardDidDisconnect, .GCMouseDidDisconnect] {
            NotificationCenter.default.addObserver(self, selector: #selector(deviceRemoved(_:)),
                                                   name: name, object: nil)
        }
    }

    required init?(coder: NSCoder) { return nil }

    @objc private nonisolated func deviceRemoved(_ note: Notification) {
        DispatchQueue.main.async { [weak self] in self?.control?.pause() }
    }

    override func didMoveToWindow() {
        super.didMoveToWindow()
        if window == nil { owner?.detach(self) } else { owner?.attach(self) }
    }

    /// Never reuse the backing store of a previous session.
    func start() -> CAMetalLayer? {
        guard let device = MTLCreateSystemDefaultDevice(), !region.isEmpty,
              window != nil, metal == nil else { return nil }
        let output = CAMetalLayer()
        output.device = device
        output.pixelFormat = .bgra8Unorm_srgb
        output.colorspace = CGColorSpace(name: CGColorSpace.sRGB)
        output.framebufferOnly = true
        output.isOpaque = true
        output.backgroundColor = UIColor.black.cgColor
        layer.insertSublayer(output, at: 0)
        isAccessibilityElement = true
        metal = output
        if owner?.mode == .desktop { window?.addGestureRecognizer(contactGuard) }
        applyLayout()
        return metal
    }

    func clearSurface() {
        contactGuard.view?.removeGestureRecognizer(contactGuard)
        accessibilityLabel = "远程桌面，只读观察"
        if isFirstResponder { resignFirstResponder() }
        neutralize()
        visible = nil
        viewport = nil
        cancelReveal()
        metal?.removeFromSuperlayer()
        metal = nil
        isAccessibilityElement = false
        cover.isHidden = true
    }

    private func cancelReveal() {
        revealID = UUID()
        revealing = false
        pendingReveal = nil
    }

    func coverSurface() {
        cancelReveal()
        cover.isHidden = false
    }

    override func layoutSubviews() {
        super.layoutSubviews()
        applyLayout()
    }

    private func applyLayout() {
        guard let metal, let window else { return }
        let scale = window.screen.scale
        let size = CGSize(width: floor(region.width * scale), height: floor(region.height * scale))
        // A floating iPad keyboard can move across the canvas while the safe
        // area stays fixed. Exclude every physical pixel it even partly covers.
        let overlap = keyboardLayoutGuide.layoutFrame.intersection(region)
        var excluded: [PixelRect] = []
        if !overlap.isNull && !overlap.isEmpty {
            let left = floor((overlap.minX - region.minX) * scale)
            let top = floor((overlap.minY - region.minY) * scale)
            let right = ceil((overlap.maxX - region.minX) * scale)
            let bottom = ceil((overlap.maxY - region.minY) * scale)
            excluded = [PixelRect(x: Int(left), y: Int(top),
                                  width: Int(right - left), height: Int(bottom - top))]
        }
        guard region != metal.frame || size != metal.drawableSize || scale != metal.contentsScale ||
              excluded != holes else { return }
        guard size.width > 0, size.height > 0, revision < .max else {
            owner?.disconnect("无法显示远程画面。")
            return
        }
        revision += 1
        holes = excluded
        visible = nil
        viewport = nil
        coverSurface()
        owner?.resized(self)
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        metal.frame = region
        metal.contentsScale = scale
        metal.drawableSize = size
        CATransaction.commit()
    }

    func commit(_ pixels: PixelRect, ready: @escaping @MainActor () -> Void) {
        guard let metal else { return }
        if visible != pixels {
            let area = PixelRect(x: 0, y: 0, width: Int(metal.drawableSize.width), height: Int(metal.drawableSize.height))
            guard let fit = ViewportGeometry.fit(visible: pixels, safeArea: area,
                                                 revision: revision, holes: holes) else { return }
            viewport = fit
            visible = pixels
        }
        // A drawable can be presented underneath the resize cover. Post only
        // the newest confirmed ticket once Core Animation has removed it.
        if uncovered { ready(); return }
        pendingReveal = ready
        guard !revealing else { return }
        revealing = true
        let ticket = revealID
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        CATransaction.setCompletionBlock { [weak self] in
            DispatchQueue.main.async {
                guard let self, self.revealID == ticket else { return }
                self.revealing = false
                let latest = self.pendingReveal
                self.pendingReveal = nil
                latest?()
            }
        }
        cover.isHidden = true
        CATransaction.commit()
    }

    func bind(video: PixelRect) {
        guard let viewport, let metal else { return }
        pointer.bind(viewport, scale: Double(metal.contentsScale), video: video)
    }

    func neutralize() {
        pointer.cancel()
        contacts.removeAll()
        pointer.allTouchesEnded()
        marker.isHidden = true
        button = nil
        lastMove = nil
        scrolling = false
        scrollRemainder = .zero
    }

    override var canBecomeFirstResponder: Bool { hasSurface && control != nil }
    override func resignFirstResponder() -> Bool {
        let wasResponder = isFirstResponder
        let resigned = super.resignFirstResponder()
        if wasResponder && resigned, let control {
            if control.editing != nil || control.localPanelOpen { control.pause() }
            else { owner?.disconnect("输入焦点已变化，已停止控制。") }
        }
        return resigned
    }

    // Forward unhandled presses to UIKit. No global UIKeyCommand registrations.
    private func route(_ presses: Set<UIPress>, down: Bool) -> Set<UIPress> {
        guard isFirstResponder, let control, !control.textBusy else { return presses }
        var unhandled = presses
        for press in presses {
            guard let key = press.key else { continue }
            let raw = Int(key.keyCode.rawValue)
            if down && key.modifierFlags.contains(.control) &&
                ((raw == 0x4c && key.modifierFlags.contains(.alternate)) ||
                 (raw == 0x29 && key.modifierFlags.contains(.shift))) {
                control.pause()
                continue
            }
            if raw == 0xe3 || raw == 0xe7 || (down && key.modifierFlags.contains(.command)) {
                // Leave system Command shortcuts entirely local. Win is an explicit bar modifier.
                if down { control.pause() }
                continue
            }
            if control.key(raw, down: down) { unhandled.remove(press) }
        }
        return unhandled
    }

    override func pressesBegan(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
        let local = route(presses, down: true)
        if !local.isEmpty { super.pressesBegan(local, with: event) }
    }

    override func pressesEnded(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
        let local = route(presses, down: false)
        if !local.isEmpty { super.pressesEnded(local, with: event) }
    }

    override func pressesCancelled(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
        control?.pause()
        super.pressesCancelled(presses, with: event)
    }

    private func local(_ p: CGPoint) -> CGPoint {
        CGPoint(x: p.x - region.minX, y: p.y - region.minY)
    }

    @discardableResult
    private func displayMove() -> Bool {
        guard let p = pointer.position, let overlay = pointer.overlay else {
            marker.isHidden = true
            control?.position(nil)
            lastMove = nil
            if button != nil || !contacts.isEmpty { control?.pause() }
            return false
        }
        marker.center = CGPoint(x: overlay.x + region.minX, y: overlay.y + region.minY)
        marker.isHidden = false
        control?.position(p)
        if lastMove != p {
            lastMove = p
            control?.pointer(.pointer(p, button: 0, down: false))
        }
        return true
    }

    private func absolute(_ location: CGPoint) -> Bool {
        let point = local(location)
        pointer.hover(x: point.x, y: point.y)
        return displayMove()
    }

    @objc private func hovered(_ hover: UIHoverGestureRecognizer) {
        guard control?.acceptsPointer == true, !tracking, control?.dragArmed != true,
              hover.state == .began || hover.state == .changed else { return }
        _ = absolute(hover.location(in: self))
    }

    @objc private func scrolled(_ pan: UIPanGestureRecognizer) {
        if pan.state == .began {
            guard control?.acceptsPointer == true, !tracking, control?.dragArmed != true else { return }
            scrolling = true
            scrollRemainder = .zero
        }
        guard scrolling else { return }
        guard pan.state == .began || pan.state == .changed, control?.acceptsPointer == true,
              absolute(pan.location(in: self)) else { scrolling = false; return }
        let delta = pan.translation(in: self)
        pan.setTranslation(.zero, in: self)
        guard delta.x.isFinite, delta.y.isFinite else { control?.pause(); return }
        // UIKit reports content displacement in points. Windows uses 120 units per detent.
        scrollRemainder.x -= delta.x * 3
        scrollRemainder.y += delta.y * 3
        let x = Int32(max(-480, min(480, scrollRemainder.x)))
        let y = Int32(max(-480, min(480, scrollRemainder.y)))
        scrollRemainder.x.formTruncatingRemainder(dividingBy: 1)
        scrollRemainder.y.formTruncatingRemainder(dividingBy: 1)
        if x != 0 || y != 0 { control?.pointer(.wheel(x: x, y: y)) }
    }

    func click(_ code: UInt16) {
        guard let control, control.acceptsPointer, !tracking, !control.dragArmed,
              let point = pointer.position, code == 1 || code == 2 else { return }
        control.pointer(.pointer(point, button: code, down: true))
        control.pointer(.pointer(point, button: code, down: false))
    }

    override func touchesBegan(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard let control, control.acceptsPointer else { return }
        guard contacts.isEmpty, touches.count == 1, let sample = touches.first else {
            owner?.multipleContacts()
            return
        }
        guard !scrolling else { control.pause(); return }
        contacts.insert(ObjectIdentifier(sample))
        let location = sample.location(in: self)
        if sample.type == .indirectPointer {
            guard !control.dragArmed, let mask = event?.buttonMask,
                  mask == .primary || mask == .secondary else { control.pause(); return }
            guard absolute(location) else { return }
            button = mask == .secondary ? 2 : 1
            control.startDragTimeout()
        } else if sample.type == .direct && control.directTouch {
            guard absolute(location) else { return }
            button = 1
            control.startDragTimeout()
        } else if sample.type == .direct {
            let p = local(location)
            pointer.down(x: p.x, y: p.y, at: sample.timestamp)
            guard displayMove() else { return }
            if control.dragArmed { button = 1 }
        } else { control.pause(); return }
        if let button, let point = pointer.position {
            control.pointer(.pointer(point, button: button, down: true))
        }
    }

    override func touchesMoved(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard let sample = touches.first, contacts.contains(ObjectIdentifier(sample)) else { return }
        if sample.type == .indirectPointer || control?.directTouch == true {
            _ = absolute(sample.location(in: self))
            return
        }
        for touch in event?.coalescedTouches(for: sample) ?? [sample] {
            let p = local(touch.location(in: self))
            pointer.move(x: p.x, y: p.y, at: touch.timestamp)
        }
        displayMove()
    }

    override func touchesEnded(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard let sample = touches.first, contacts.contains(ObjectIdentifier(sample)) else { return }
        let location = sample.location(in: self)
        var action: TouchMapper.Action?
        if sample.type == .indirectPointer || control?.directTouch == true {
            guard absolute(location) else { return }
        } else {
            let p = local(location)
            action = pointer.up(x: p.x, y: p.y, at: sample.timestamp)
            guard displayMove() else { return }
        }
        contacts.removeAll()
        pointer.allTouchesEnded()
        if let code = button, let point = pointer.position {
            button = nil
            control?.pointer(.pointer(point, button: code, down: false))
            control?.dragEnded()
        } else if action == .tap { click(1) }
    }

    override func touchesCancelled(_ touches: Set<UITouch>, with event: UIEvent?) {
        control?.pause()
    }
}

/// Observe across sibling controls without winning recognition or cancelling UIKit.
private final class ContactGuard: UIGestureRecognizer {
    weak var owner: SceneOwner?
    override func touchesBegan(_ touches: Set<UITouch>, with event: UIEvent) {
        let active = event.allTouches?.filter { $0.phase != .ended && $0.phase != .cancelled }
        if (active?.count ?? 0) > 1 { owner?.multipleContacts() }
    }
    override func touchesEnded(_ touches: Set<UITouch>, with event: UIEvent) { state = .failed }
    override func touchesCancelled(_ touches: Set<UITouch>, with event: UIEvent) { state = .failed }
    override func canPrevent(_ preventedGestureRecognizer: UIGestureRecognizer) -> Bool { false }
    override func canBePrevented(by preventingGestureRecognizer: UIGestureRecognizer) -> Bool { false }
}
