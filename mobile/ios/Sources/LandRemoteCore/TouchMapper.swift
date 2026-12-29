import Foundation

/// One finger or indirect pointer stream. UIKit timestamps and coordinates
/// are in seconds and points. Bind the current layout before using position.
public struct TouchMapper {
    public enum Action: Equatable { case anchor, tap }

    private struct Sample {
        let x: Double
        let y: Double
        let time: TimeInterval
    }

    private var viewport: ViewportGeometry?
    private var video: PixelRect?
    public var inContact: Bool { start != nil }
    public var overlay: (x: Double, y: Double)? {
        guard let cursor, position != nil else { return nil }
        return (cursor.x / scale, cursor.y / scale)
    }

    private var scale = 1.0
    private var start: Sample?
    private var last: Sample?
    private var speed = 0.0
    private var moving = false
    private var blocked = false
    private var establishingAnchor = false
    private var cursor: (x: Double, y: Double)?
    private var motion = (dx: 0.0, dy: 0.0)

    public init() {}

    public mutating func bind(_ viewport: ViewportGeometry, scale: Double, video: PixelRect? = nil) {
        guard viewport != self.viewport || self.scale != scale || self.video != video else { return }
        cancel()
        self.video = video
        self.viewport = viewport
        self.scale = scale
    }

    /// The cursor is integrated in destination pixels. Mapping once here
    /// applies each axis's (s-1)/(d-1) ratio before the final rounding.
    public var position: PixelPoint? {
        guard let viewport, let cursor else { return nil }
        return viewport.map(x: cursor.x, y: cursor.y, revision: viewport.revision, video: video)
    }

    /// Absolute iPad pointer position shares the same anchor as the relative finger path.
    @discardableResult
    public mutating func hover(x: Double, y: Double) -> PixelPoint? {
        guard !inContact, !blocked else { return nil }
        guard admitted(x: x * scale, y: y * scale) else { cancel(); return nil }
        cursor = (x * scale, y * scale)
        return position
    }

    public static func gain(_ speed: Double) -> Double {
        let t = min(1, max(0, (speed - 70) / 1030))
        return 0.4 + 2.8 * t * t * (3 - 2 * t)
    }

    private func admitted(x: Double, y: Double) -> Bool {
        guard x.isFinite, y.isFinite, scale.isFinite, scale > 0 else { return false }
        guard let viewport else { return true }
        return viewport.map(x: x, y: y, revision: viewport.revision, video: video) != nil
    }

    public mutating func down(x: Double, y: Double, at time: TimeInterval) {
        guard !blocked, start == nil, time.isFinite,
              admitted(x: x * scale, y: y * scale) else {
            cancelUntilAllUp()
            return
        }
        start = Sample(x: x, y: y, time: time)
        last = start
        moving = false
        speed = 0
        motion = (0, 0)
        establishingAnchor = cursor == nil
        if establishingAnchor { cursor = (x * scale, y * scale) }
    }

    public mutating func move(x: Double, y: Double, at time: TimeInterval) {
        guard let start, let last, let cursor else { return }
        guard time.isFinite, time >= last.time, admitted(x: x * scale, y: y * scale) else {
            cancelUntilAllUp()
            return
        }
        if hypot(x - start.x, y - start.y) > 7 { moving = true }
        guard time > last.time else { return }
        self.last = Sample(x: x, y: y, time: time)
        guard time <= last.time + 0.040 else {
            speed = 0
            return
        }
        let dt = time - last.time
        let dx = x - last.x
        let dy = y - last.y
        let velocity = hypot(dx, dy) / dt
        guard velocity.isFinite else {
            cancelUntilAllUp()
            return
        }
        speed += (velocity - speed) * (-expm1(-dt / 0.018))
        guard moving else { return }

        let gain = Self.gain(speed)
        let next = (x: cursor.x + dx * gain * scale, y: cursor.y + dy * gain * scale)
        // Stop relative motion at occlusions. An actual out-of-canvas
        // sample, checked above, invalidates the whole gesture instead.
        guard admitted(x: next.x, y: next.y) else { return }
        self.cursor = next
        motion.dx += dx * gain
        motion.dy += dy * gain
    }

    /// Unrounded local deltas since the last drain, for trackpad feedback.
    public mutating func takeMotion() -> (dx: Double, dy: Double) {
        defer { motion = (0, 0) }
        return motion
    }

    @discardableResult
    public mutating func up(x: Double, y: Double, at time: TimeInterval) -> Action? {
        move(x: x, y: y, at: time)
        guard let start else { return nil }
        self.start = nil
        last = nil
        if establishingAnchor { return .anchor }
        return !moving && time <= start.time + 0.220 ? .tap : nil
    }

    /// Invalidate the local cursor on blur, scene change or loss of authority.
    public mutating func cancel() {
        start = nil
        last = nil
        cursor = nil
        motion = (0, 0)
        speed = 0
        moving = false
        establishingAnchor = false
    }

    /// A second contact or system takeover consumes the entire contact set.
    public mutating func cancelUntilAllUp() {
        cancel()
        blocked = true
    }

    public mutating func allTouchesEnded() {
        if start != nil { cancel() }
        blocked = false
    }
}
