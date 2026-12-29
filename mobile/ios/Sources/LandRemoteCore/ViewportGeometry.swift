public struct PixelPoint: Equatable, Sendable {
    public let x: Int
    public let y: Int

    public init(x: Int, y: Int) {
        self.x = x
        self.y = y
    }
}

public struct PixelRect: Equatable, Sendable {
    public let x: Int
    public let y: Int
    public let width: Int
    public let height: Int

    public init(x: Int, y: Int, width: Int, height: Int) {
        self.x = x
        self.y = y
        self.width = width
        self.height = height
    }

    // Match input.Rect's signed 32-bit fields and last legal pixel, even
    // when an untrusted caller passes Int.max as an origin or dimension.
    var valid: Bool {
        let limit = Int(Int32.max)
        return (0...limit).contains(x) && (0...limit).contains(y)
            && (1...limit).contains(width) && (1...limit).contains(height)
            && width - 1 <= limit - x && height - 1 <= limit - y
    }

    func contains(x px: Double, y py: Double) -> Bool {
        let u = px - Double(x)
        let v = py - Double(y)
        return u >= 0 && u < Double(width) && v >= 0 && v < Double(height)
    }
}

/// A committed scene layout. All coordinates are physical pixels in the
/// drawable's coordinate system. Invalidate the revision during transitions.
public struct ViewportGeometry: Equatable, Sendable {
    public let visible: PixelRect
    public let source: PixelRect
    public let dest: PixelRect
    public let revision: UInt64
    public let holes: [PixelRect]

    public init(visible: PixelRect, source: PixelRect, dest: PixelRect,
                revision: UInt64, holes: [PixelRect] = []) {
        self.visible = visible
        self.source = source
        self.dest = dest
        self.revision = revision
        self.holes = holes
    }

    /// Pass the current window's inset safe area, including any docked IME.
    /// Floating keyboards, islands, controls and other occlusions remain holes.
    public static func fit(visible: PixelRect, safeArea: PixelRect,
                           revision: UInt64, holes: [PixelRect] = []) -> Self? {
        guard revision != 0, visible.valid, safeArea.valid, holes.allSatisfy(\.valid) else {
            return nil
        }
        // Products fit in signed 64 bits. Round inward, assigning the odd
        // pixel to the right or bottom, just as in the Metal viewport.
        let width = min(safeArea.width, max(1, Int(
            Int64(safeArea.height) * Int64(visible.width) / Int64(visible.height)
        )))
        let height = min(safeArea.height, max(1, Int(
            Int64(safeArea.width) * Int64(visible.height) / Int64(visible.width)
        )))
        let dest = PixelRect(x: safeArea.x + (safeArea.width - width) / 2,
                             y: safeArea.y + (safeArea.height - height) / 2,
                             width: width, height: height)
        return Self(visible: visible, source: visible, dest: dest, revision: revision, holes: holes)
    }

    /// Reject outside points before rounding. A partially covered last pixel
    /// remains hittable, but touching the far edge must never click inside.
    public func map(x: Double, y: Double, revision: UInt64) -> PixelPoint? {
        guard self.revision == revision, revision != 0,
              visible.valid, source.valid, dest.valid,
              source.x >= visible.x, source.y >= visible.y,
              source.x - visible.x <= visible.width - source.width,
              source.y - visible.y <= visible.height - source.height,
              dest.contains(x: x, y: y),
              holes.allSatisfy({ $0.valid && !$0.contains(x: x, y: y) }) else {
            return nil
        }

        func axis(_ p: Double, _ d0: Int, _ d: Int, _ s0: Int, _ s: Int) -> Int {
            guard d > 1, s > 1 else { return s0 }
            let offset = min(p - Double(d0), Double(d - 1))
            return s0 + Int((offset * Double(s - 1) / Double(d - 1)).rounded())
        }

        let result = PixelPoint(x: axis(x, dest.x, dest.width, source.x, source.width),
                                y: axis(y, dest.y, dest.height, source.y, source.height))
        guard visible.contains(x: Double(result.x), y: Double(result.y)) else { return nil }
        return result
    }
    /// Metal fits the entire clean aperture. The host's video rectangle is
    /// expressed relative to that aperture, even with a nonzero codec crop.
    public func map(x: Double, y: Double, revision: UInt64, video: PixelRect?) -> PixelPoint? {
        guard let point = map(x: x, y: y, revision: revision) else { return nil }
        guard let video else { return point }
        let p = PixelPoint(x: point.x - visible.x, y: point.y - visible.y)
        guard video.valid, video.x + video.width <= visible.width, video.y + video.height <= visible.height,
              video.contains(x: Double(p.x), y: Double(p.y)) else { return nil }
        return p
    }
}
