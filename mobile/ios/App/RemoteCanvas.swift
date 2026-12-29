import SwiftUI
import UIKit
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
    private var keyboard = KeyboardMapper()
    private let marker = UIView()
    private let cover = UIView()
    private var contacts = Set<ObjectIdentifier>()
    private var anchor: CGPoint?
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
    }

    required init?(coder: NSCoder) { return nil }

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
        applyLayout()
        return metal
    }

    func clearSurface() {
        neutralize()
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
            pointer.bind(fit, scale: Double(metal.contentsScale))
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

    func neutralize() {
        visible = nil
        keyboard.neutralize()
        pointer.cancel()
        contacts.removeAll()
        pointer.allTouchesEnded()
        anchor = nil
        marker.isHidden = true
    }

    override var canBecomeFirstResponder: Bool { hasSurface }
    override func resignFirstResponder() -> Bool {
        keyboard.neutralize()
        pointer.cancel()
        marker.isHidden = true
        anchor = nil
        return super.resignFirstResponder()
    }

    // UIKey.keyCode is UIKeyboardHIDUsage, including sided physical modifiers.
    // M1 tracks local state only. UIKit retains system shortcuts.
    override func pressesBegan(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
        for press in presses {
            if let key = press.key { keyboard.keyDown(Int(key.keyCode.rawValue)) }
        }
        super.pressesBegan(presses, with: event)
    }

    override func pressesEnded(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
        for press in presses {
            if let key = press.key { keyboard.keyUp(Int(key.keyCode.rawValue)) }
        }
        super.pressesEnded(presses, with: event)
    }

    override func pressesCancelled(_ presses: Set<UIPress>, with event: UIPressesEvent?) {
        keyboard.neutralize()
        super.pressesCancelled(presses, with: event)
    }

    override func touchesBegan(_ touches: Set<UITouch>, with event: UIEvent?) {
        for sample in touches { contacts.insert(ObjectIdentifier(sample)) }
        guard visible != nil, contacts.count == 1, let sample = touches.first,
              sample.type == .direct || sample.type == .indirectPointer else { cancelGesture(); return }
        becomeFirstResponder()
        let point = sample.location(in: self)
        pointer.down(x: point.x - region.minX, y: point.y - region.minY, at: sample.timestamp)
        if pointer.position != nil && anchor == nil { anchor = point }
        showPointer()
    }

    override func touchesMoved(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard contacts.count == 1, let sample = touches.first else { cancelGesture(); return }
        for touch in event?.coalescedTouches(for: sample) ?? [sample] {
            let p = touch.location(in: self)
            pointer.move(x: p.x - region.minX, y: p.y - region.minY, at: touch.timestamp)
        }
        showPointer()
    }

    private func showPointer() {
        guard let anchor, pointer.position != nil else { cancelGesture(); return }
        let delta = pointer.takeMotion()
        marker.center = CGPoint(x: anchor.x + delta.dx, y: anchor.y + delta.dy)
        self.anchor = marker.center
        marker.isHidden = false
    }

    override func touchesEnded(_ touches: Set<UITouch>, with event: UIEvent?) {
        if contacts.count == 1, let touch = touches.first {
            let p = touch.location(in: self)
            pointer.up(x: p.x - region.minX, y: p.y - region.minY, at: touch.timestamp)
            showPointer()
        }
        release(touches)
    }

    private func cancelGesture() {
        pointer.cancelUntilAllUp()
        marker.isHidden = true
        anchor = nil
    }

    private func release(_ touches: Set<UITouch>) {
        for touch in touches { contacts.remove(ObjectIdentifier(touch)) }
        if contacts.isEmpty { pointer.allTouchesEnded() }
    }

    override func touchesCancelled(_ touches: Set<UITouch>, with event: UIEvent?) {
        cancelGesture()
        release(touches)
    }
}
