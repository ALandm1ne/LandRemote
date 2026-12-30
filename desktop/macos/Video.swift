import CoreImage
import CoreMedia
import CoreVideo
import Foundation
import QuartzCore
import VideoToolbox

struct VideoConfig: Decodable, Sendable {
    let configId: UInt32
    let epoch, codec, chroma, framing: String
    let bitDepth, maxAU: Int
    var hevc: Bool { codec == "hevc" }
    var label: String { (hevc ? "HEVC" : "H.264") + " " + chroma }
    var supported: Bool {
        guard configId > 0, let value = UInt64(epoch), value > 0, String(value) == epoch, bitDepth == 8,
            framing == "annexb", (1...4_194_304).contains(maxAU)
        else { return false }
        return codec == "h264" && chroma == "4:2:0" || hevc && (chroma == "4:2:0" || chroma == "4:4:4")
    }
    // A session may fall back to a simpler format, never upgrade beyond its offer.
    func accepted(by offer: String) -> Bool {
        supported && (!hevc || offer == "hevc444" || (offer == "hevc" && chroma == "4:2:0"))
    }
    func matches(_ body: Data) -> Bool {
        guard body.count > 48, body.count - 48 <= maxAU, body[24] <= 3, body[25] == (hevc ? 2 : 1) else {
            return false
        }
        return body.withUnsafeBytes { b in
            b.loadUnaligned(fromByteOffset: 26, as: UInt16.self).littleEndian == 48
                && b.loadUnaligned(fromByteOffset: 28, as: UInt32.self).littleEndian == configId
                && b.loadUnaligned(fromByteOffset: 32, as: UInt64.self).littleEndian == UInt64(epoch)
                && b.loadUnaligned(fromByteOffset: 44, as: UInt32.self).littleEndian == body.count - 48
        }
    }
}

// Frames retain immutable decoder output. Only the renderer reads the pixel buffer.
struct VideoFrame: @unchecked Sendable {
    let arrived: CFTimeInterval
    let pixel: CVPixelBuffer
    let seq: UInt64
    let received: Int64
    let tagged: Bool
    let config: VideoConfig
    let stamp: UInt32
    let generation: Int
    var width: Int { CVPixelBufferGetWidth(pixel) }
    var height: Int { CVPixelBufferGetHeight(pixel) }
    func receipt(active: Bool) -> [String: Any] {
        [
            "seq": String(seq), "receivedNs": String(received), "captureNs": "0", "configId": config.configId,
            "epoch": config.epoch, "shown": true, "active": active,
            "width": width, "height": height, "tagged": tagged,
        ]
    }
}

struct DecodeRecovery {
    var waiting = true
    private(set) var failures = 0
    var failed: Bool { failures >= 3 }
    mutating func complete(submitted: Bool, hasImage: Bool) -> Bool {
        if submitted && hasImage {
            waiting = false
            failures = 0
            return true
        }
        waiting = true
        failures += 1
        return false
    }
}

// Each sample is one complete Annex-B access unit, with the proof retained by Go.
final class VideoDecoder {
    var config: VideoConfig?
    private var vps = Data()
    private var hevc: Bool { config?.hevc == true }
    private var recovery = DecodeRecovery()
    private var session: VTDecompressionSession?
    private var format: CMVideoFormatDescription?
    private var sps = Data(), pps = Data()
    private var lastSeq: UInt64 = 0
    var output: ((VideoFrame) -> Void)?
    var requestKey: (() -> Void)?
    var error: ((String) -> Void)?

    func reset() {
        if let session { VTDecompressionSessionInvalidate(session) }
        session = nil
        vps = Data()
        config = nil
        recovery = DecodeRecovery()
        format = nil
        sps = Data()
        pps = Data()
        lastSeq = 0
    }
    deinit { reset() }

    private func configure() -> Bool {
        guard !sps.isEmpty, !pps.isEmpty else { return false }
        var desc: CMFormatDescription?
        if hevc && vps.isEmpty { return false }
        let rc = sps.withUnsafeBytes { (sp: UnsafeRawBufferPointer) in
            pps.withUnsafeBytes { (pp: UnsafeRawBufferPointer) in
                let pointers = [
                    sp.baseAddress!.assumingMemoryBound(to: UInt8.self),
                    pp.baseAddress!.assumingMemoryBound(to: UInt8.self),
                ]
                if hevc {
                    return vps.withUnsafeBytes { (vp: UnsafeRawBufferPointer) in
                        CMVideoFormatDescriptionCreateFromHEVCParameterSets(
                            allocator: nil, parameterSetCount: 3,
                            parameterSetPointers: [vp.baseAddress!.assumingMemoryBound(to: UInt8.self)]
                                + pointers,
                            parameterSetSizes: [vp.count, sp.count, pp.count], nalUnitHeaderLength: 4,
                            extensions: nil, formatDescriptionOut: &desc)
                    }
                }
                return CMVideoFormatDescriptionCreateFromH264ParameterSets(
                    allocator: kCFAllocatorDefault,
                    parameterSetCount: 2, parameterSetPointers: pointers,
                    parameterSetSizes: [sp.count, pp.count],
                    nalUnitHeaderLength: 4, formatDescriptionOut: &desc)
            }
        }
        guard rc == noErr, let desc else { return false }
        let d = CMVideoFormatDescriptionGetDimensions(desc)
        guard d.width > 0, d.height > 0, d.width <= 8192, d.height <= 8192,
            Int(d.width) * Int(d.height) <= 33_554_432
        else { return false }
        if let session { VTDecompressionSessionInvalidate(session) }
        session = nil
        let options =
            [
                kVTVideoDecoderSpecification_EnableHardwareAcceleratedVideoDecoder: true,
                kVTVideoDecoderSpecification_RequireHardwareAcceleratedVideoDecoder: hevc,
            ] as CFDictionary
        let attributes: [CFString: Any] = [
            kCVPixelBufferMetalCompatibilityKey: true,
            kCVPixelBufferIOSurfacePropertiesKey: [:] as [String: Any],
        ]
        let status = VTDecompressionSessionCreate(
            allocator: kCFAllocatorDefault, formatDescription: desc,
            decoderSpecification: options, imageBufferAttributes: attributes as CFDictionary,
            outputCallback: nil, decompressionSessionOut: &session)
        guard status == noErr, let session else { return false }
        VTSessionSetProperty(session, key: kVTDecompressionPropertyKey_RealTime, value: kCFBooleanTrue)
        format = desc
        return true
    }

    static func split(_ bytes: Data) -> [Data] {
        bytes.withUnsafeBytes { (p: UnsafeRawBufferPointer) -> [Data] in
            var units: [Data] = []
            var begin = 0
            var zeros = 0
            for i in 0..<p.count {
                if p[i] == 0 {
                    zeros += 1
                    continue
                }
                if zeros >= 2 && p[i] == 1 {
                    if begin > 0 && i - zeros > begin {
                        units.append(Data(p[begin..<(i - zeros)]))
                        if units.count > 2048 { return [] }
                    }
                    begin = i + 1
                }
                zeros = 0
            }
            if begin > 0 && begin < p.count { units.append(Data(p[begin..<p.count])) }
            return units
        }
    }

    func push(_ body: Data, generation: Int) {
        guard let config, config.matches(body), !recovery.failed else { return }
        let stamp = body.withUnsafeBytes { $0.loadUnaligned(fromByteOffset: 40, as: UInt32.self).littleEndian }
        let arrived = CACurrentMediaTime()
        let received = body.withUnsafeBytes {
            Int64(littleEndian: $0.loadUnaligned(fromByteOffset: 8, as: Int64.self))
        }
        let seq = body.withUnsafeBytes {
            UInt64(littleEndian: $0.loadUnaligned(fromByteOffset: 16, as: UInt64.self))
        }
        let tagged = body[24] & 1 != 0
        if lastSeq != 0 && seq != lastSeq &+ 1 { recovery.waiting = true }
        lastSeq = seq
        var avcc = Data()
        avcc.reserveCapacity(body.count)
        var idr = false
        var changed = false
        var picture = false
        for unit in Self.split(body.dropFirst(48)) {
            let kind = hevc ? (unit[0] >> 1) & 63 : unit[0] & 31
            if hevc && kind == 32 {
                if unit != vps {
                    vps = unit
                    changed = true
                }
                continue
            }
            if kind == (hevc ? 33 : 7) {
                if unit != sps {
                    sps = unit
                    changed = true
                }
                continue
            }
            if kind == (hevc ? 34 : 8) {
                if unit != pps {
                    pps = unit
                    changed = true
                }
                continue
            }
            if hevc ? (16...21).contains(kind) : kind == 5 { idr = true }
            if hevc ? kind <= 31 : (kind == 1 || kind == 5) { picture = true }
            var size = UInt32(unit.count).bigEndian
            withUnsafeBytes(of: &size) { avcc.append(contentsOf: $0) }
            avcc.append(unit)
        }
        if changed {
            recovery.waiting = true
            if let session { VTDecompressionSessionInvalidate(session) }
            session = nil
        }
        guard picture else { return }
        guard !recovery.waiting || idr else {
            requestKey?()
            return
        }
        if session == nil && !configure() {
            if sps.isEmpty || pps.isEmpty || (hevc && vps.isEmpty) {
                requestKey?()
                return
            }
            recover()
            return
        }
        guard let session, let format else { return }
        var block: CMBlockBuffer?
        guard
            CMBlockBufferCreateWithMemoryBlock(
                allocator: kCFAllocatorDefault, memoryBlock: nil, blockLength: avcc.count,
                blockAllocator: kCFAllocatorDefault, customBlockSource: nil, offsetToData: 0,
                dataLength: avcc.count,
                flags: 0, blockBufferOut: &block) == noErr, let block,
            avcc.withUnsafeBytes({
                CMBlockBufferReplaceDataBytes(
                    with: $0.baseAddress!, blockBuffer: block,
                    offsetIntoDestination: 0, dataLength: $0.count)
            }) == noErr
        else {
            recover()
            return
        }
        var sample: CMSampleBuffer?
        var size = avcc.count
        var timing = CMSampleTimingInfo(
            duration: .invalid, presentationTimeStamp: CMTime(value: Int64(clamping: seq), timescale: 60),
            decodeTimeStamp: .invalid)
        guard
            CMSampleBufferCreateReady(
                allocator: kCFAllocatorDefault, dataBuffer: block, formatDescription: format,
                sampleCount: 1, sampleTimingEntryCount: 1, sampleTimingArray: &timing, sampleSizeEntryCount: 1,
                sampleSizeArray: &size, sampleBufferOut: &sample) == noErr, let sample
        else {
            recover()
            return
        }
        // With asynchronous and temporal processing disabled, VideoToolbox
        // completes the output callback before returning. A successful enqueue
        // alone cannot validate a frame or clear an earlier recovery failure.
        var decoded: CVPixelBuffer?
        let status = VTDecompressionSessionDecodeFrame(
            session, sampleBuffer: sample, flags: [], infoFlagsOut: nil
        ) { rc, _, image, _, _ in
            if rc == noErr { decoded = image }
        }
        guard recovery.complete(submitted: status == noErr, hasImage: decoded != nil), let decoded else {
            recover(count: false)
            return
        }
        output?(
            VideoFrame(
                arrived: arrived, pixel: decoded, seq: seq, received: received, tagged: tagged, config: config,
                stamp: stamp, generation: generation))
    }

    private func recover(count: Bool = true) {
        if count { _ = recovery.complete(submitted: false, hasImage: false) }
        if let session { VTDecompressionSessionInvalidate(session) }
        session = nil
        format = nil
        if recovery.failed { error?("视频解码连续失败，请切换到兼容模式后重试。") } else { requestKey?() }
    }
}

// Probe an actual HEVC intra sample. The chip-wide HEVC flag alone does
// not imply 4:4:4. Check both chroma plane geometry and GPU colour conversion.
extension VideoDecoder {
    static func offer(preference: String, best: String) -> String {
        guard best == "hevc444" || best == "hevc", preference != "h264" else { return "h264" }
        return preference == "hevc" ? "hevc" : best
    }

    static func probe(_ data: Data, full: Bool) -> Bool {
        let decoder = VideoDecoder()
        decoder.config = VideoConfig(
            configId: 1, epoch: "1", codec: "hevc", chroma: full ? "4:4:4" : "4:2:0", framing: "annexb",
            bitDepth: 8, maxAU: 4_194_304)
        var packet = Data(repeating: 0, count: 48)
        packet[16] = 1
        packet[24] = 2
        packet[25] = 2
        packet[26] = 48
        packet[28] = 1
        packet[32] = 1
        var n = UInt32(data.count).littleEndian
        withUnsafeBytes(of: &n) { packet.replaceSubrange(44..<48, with: $0) }
        packet.append(data)
        var success = false
        decoder.output = { frame in
            let pix = frame.pixel
            guard CVPixelBufferGetPlaneCount(pix) == 2,
                CVPixelBufferGetWidthOfPlane(pix, 1) == frame.width / (full ? 1 : 2),
                CVPixelBufferGetHeightOfPlane(pix, 1) == frame.height / (full ? 1 : 2)
            else { return }
            var rgba = [UInt8](repeating: 0, count: 4)
            let image = CIImage(cvPixelBuffer: pix)
            CIContext().render(
                image, toBitmap: &rgba, rowBytes: 4, bounds: CGRect(x: 10, y: 10, width: 1, height: 1),
                format: .RGBA8, colorSpace: CGColorSpaceCreateDeviceRGB())
            success = rgba[0] > 170 && rgba[1] < 80 && rgba[2] < 80
        }
        decoder.push(packet, generation: 0)
        return success
    }
    static let best: String = {
        func check(_ name: String, _ full: Bool) -> Bool {
            guard let url = Bundle.main.url(forResource: name, withExtension: "hevc"),
                let data = try? Data(contentsOf: url)
            else { return false }
            return probe(data, full: full)
        }
        guard check("probe420", false) else { return "h264" }
        return check("probe444", true) ? "hevc444" : "hevc"
    }()
}
