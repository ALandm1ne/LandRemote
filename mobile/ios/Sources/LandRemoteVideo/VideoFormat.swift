import CoreGraphics
import LandRemoteCore
import QuartzCore

extension VideoConfig {
    var visiblePixels: PixelRect {
        PixelRect(x: Int(visibleX), y: Int(visibleY), width: Int(visibleW), height: Int(visibleH))
    }

    /// Go validates SPS, PPS, DPB, reference counts and frame rate. Check the
    /// intersected budget again before allocating a native decoder.
    func decoder(for layer: CAMetalLayer, budget b: DecodeBudget,
                 limits: DecodeLimits) -> LRVideoDecoderBridge? {
        guard limits.verified, limits.maxProfile == 100, limits.maxLevel == 52,
              codec == "h264", framing == "annexb", tier.isEmpty,
              ["baseline", "main", "high"].contains(profile),
              level >= 10, level <= Int(b.maxLevel), chroma == "4:2:0", bitDepth == 8,
              primaries == "bt709", transfer == "bt709", matrix == "bt709",
              range == "limited" || range == "full", maxAU <= b.maxAU,
              b.maxWidth <= limits.maxWidth, b.maxHeight <= limits.maxHeight,
              b.maxAU <= limits.maxAU, b.maxFPS <= limits.maxFPS,
              b.maxProfile <= limits.maxProfile, b.maxLevel <= limits.maxLevel,
              b.maxDPB <= limits.maxDPB, b.maxRefs <= limits.maxRefs,
              b.maxMemoryBytes <= limits.maxMemoryBytes,
              b.fitsVideo(width: visibleW, height: visibleH),
              max(codedW, codedH) <= 3840, min(codedW, codedH) <= 2160,
              codedW % 16 == 0, codedH % 16 == 0, codedW - visibleW < 16, codedH - visibleH < 16,
              (visibleX | visibleY | visibleW | visibleH) & 1 == 0,
              UInt64(codedW) * UInt64(codedH) * 3 + UInt64(maxAU) <= b.maxMemoryBytes else {
            return nil
        }
        return LRVideoDecoderBridge(layer: layer,
            codedSize: CGSize(width: CGFloat(codedW), height: CGFloat(codedH)),
            visibleRect: CGRect(x: CGFloat(visibleX), y: CGFloat(visibleY),
                                width: CGFloat(visibleW), height: CGFloat(visibleH)),
            fullRange: range == "full", maxAU: maxAU)
    }
}
