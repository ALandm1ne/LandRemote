import Foundation
import LandRemoteCore
import QuartzCore

/// Go's callback thread copies the AU. The worker owns VT. Only the main
/// thread can confirm this scene is still eligible for a presentation.
final class VideoSink {
    weak var session: ControllerSession?
    let limits: DecodeLimits
    private let layer: CAMetalLayer
    private let worker = DispatchQueue(label: "landremote.video", qos: .userInteractive)
    private let lock = NSLock()

    // Protected by lock. Never call into Go, VT or UIKit while holding it.
    private var effective: DecodeBudget?
    private var stopped = false
    private var bridge: LRVideoDecoderBridge?
    private var format: VideoConfig?
    private var staged: FrameGeometry?
    private var generation: FrameTable.Generation
    private var table = FrameTable()
    private var needsIDR = true
    private var pending = 0
    private var compressedBytes = 0
    private var inFlight = 0
    private var meter = PresentationMeter(now: DispatchTime.now().uptimeNanoseconds)

    init(layer: CAMetalLayer, surface: UInt64, limits: DecodeLimits) {
        self.layer = layer
        generation = .init(codecGen: 0, surfaceGen: surface, renderGen: 1)
        self.limits = limits
    }

    func authorize(_ budget: DecodeBudget) throws {
        try lock.withLock {
            guard !stopped else { throw ControllerFailure.closed }
            effective = budget
        }
    }

    var active: Bool { lock.withLock { !stopped } }

    func isCurrent(_ receipt: PresentReceipt) -> Bool {
        lock.withLock { !stopped && format?.epoch == receipt.epoch && format?.configId == receipt.configId }
    }

    func sample() -> PresentationStats {
        lock.withLock {
            meter.sample(now: DispatchTime.now().uptimeNanoseconds,
                         width: format?.visibleW ?? 0, height: format?.visibleH ?? 0)
        }
    }

    func configure(_ config: VideoConfig, budget: DecodeBudget) {
        let queued = lock.withLock { () -> Bool in
            guard !stopped, effective?.permits(budget) == true, generation.codecGen < .max,
                  generation.codecGen == 0 || (format?.epoch == config.epoch &&
                    config.configId > (format?.configId ?? 0)) else { return false }
            let codec = generation.codecGen + 1
            generation = .init(codecGen: codec, surfaceGen: generation.surfaceGen, renderGen: generation.renderGen)
            let old = bridge
            bridge = nil
            format = nil
            staged = nil
            table.invalidate()
            needsIDR = true
            // fence is an atomic flag only. Queue the drain before stop can
            // enqueue its completion and release the scene's exclusive lease.
            old?.fence()
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                self.session?.owner?.reconfiguring(self, config: config)
            }
            worker.async { [self] in
                old?.drain()
                install(config, budget: budget, codec: codec)
            }
            return true
        }
        if !queued && active { session?.fail(.video) }
    }

    private func install(_ config: VideoConfig, budget: DecodeBudget, codec: UInt64) {
        guard lock.withLock({ !stopped && generation.codecGen == codec }) else { return }
        let next = config.decoder(for: layer, budget: budget, limits: limits)
        let installed = lock.withLock { () -> Bool in
            guard !stopped, generation.codecGen == codec else { return false }
            bridge = next
            format = config
            table.begin(epoch: config.epoch, configId: config.configId, generation: generation)
            return true
        }
        guard installed else {
            next?.fence()
            next?.drain()
            return
        }
        let ack = ConfigAck(configId: config.configId, epoch: config.epoch,
                            ok: next != nil, reason: next == nil ? "unsupported_video" : "")
        guard let data = try? WireCodec.frame(ack) else { session?.fail(.video); return }
        session?.send(data) { [weak self] in
            guard let self else { return false }
            return self.lock.withLock { self.generation.codecGen == codec && self.format == config }
        }
    }

    /// Resize without losing decoder references. All tickets for the old
    /// drawable size become unusable before CAMetalLayer.drawableSize changes.
    func resize(switching: Bool) {
        let valid = lock.withLock { () -> Bool in
            guard !stopped, generation.renderGen < .max else { return false }
            if !switching && format != nil && table.age(at: DispatchTime.now().uptimeNanoseconds) == .revoked {
                return false
            }
            generation = .init(codecGen: generation.codecGen, surfaceGen: generation.surfaceGen,
                               renderGen: generation.renderGen + 1)
            if let format {
                table.begin(epoch: format.epoch, configId: format.configId, generation: generation)
            }
            return true
        }
        if !valid { session?.fail(.video) }
    }

    /// Go emits geometry synchronously immediately before its corresponding AU.
    /// Consume the slot even on overload. Never associate a later AU by timing.
    func stage(_ geometry: FrameGeometry) {
        let accepted = lock.withLock { () -> Bool in
            guard !stopped, staged == nil, let format, geometry.geometryRevision == format.epoch,
                  geometry.configId == format.configId, geometry.encodedW == format.visibleW,
                  geometry.encodedH == format.visibleH else { return false }
            staged = geometry
            return true
        }
        if !accepted { session?.fail(.video) }
    }

    /// 1 resets the M1 receive queue and coalesces PLI. A rejected callback
    /// never retains borrowed bytes. Accepted work owns its sole Annex-B copy.
    func accept(_ bytes: Data) -> Int32 {
        let arrival = DispatchTime.now().uptimeNanoseconds
        guard active, let au = try? AU2Packet(bytes) else { return 2 }
        let size = au.annexB.count
        return lock.withLock {
            guard !stopped, let bridge, let format, format.epoch == au.epoch,
                  format.configId == au.configId, size <= Int(format.maxAU) else { return 2 }
            let geometry = staged
            staged = nil
            if session?.mode == .desktop {
                guard let geometry, geometry.auSeq == au.seq, geometry.provisional != au.tagged else { return 2 }
            }
            guard (!needsIDR || au.isIDR), inFlight < 4, pending < 2,
                  compressedBytes + size <= WireCodec.maxAU else {
                needsIDR = true
                meter.drop()
                return 1
            }
            guard let token = table.reserve(epoch: au.epoch, configId: au.configId, seq: au.seq,
                                             generation: generation, arrival: arrival) else { return 2 }
            needsIDR = false
            pending += 1
            compressedBytes += size
            inFlight += 1
            let receipt = PresentReceipt(shown: true, active: true, tagged: au.tagged,
                width: format.visibleW, height: format.visibleH, seq: au.seq,
                captureNs: au.captureNs, receivedNs: au.receivedNs, epoch: au.epoch, configId: au.configId)
            worker.async { [self] in
                let valid = lock.withLock { () -> Bool in
                    pending -= 1
                    compressedBytes -= size
                    return !stopped && self.bridge === bridge
                }
                guard valid else { lock.withLock { inFlight -= 1 }; return }
                let accepted = bridge.submit(au.annexB, idr: au.isIDR, auSeq: au.seq) { [weak self] result, seq, w, h in
                    let mismatch = result == .shown && (seq != token.seq || w != receipt.width || h != receipt.height)
                    self?.finish(token, receipt, geometry: geometry, result: mismatch ? .failed : result)
                }
                if !accepted { finish(token, receipt, geometry: geometry, result: .failed) }
            }
            return 0
        }
    }

    private func finish(_ token: FrameTable.Token, _ receipt: PresentReceipt, geometry: FrameGeometry?, result: LRFrameResult) {
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            let visible = self.session?.owner?.visible(self) == true
            let now = DispatchTime.now().uptimeNanoseconds
            let config: VideoConfig? = self.lock.withLock {
                self.inFlight -= 1
                guard !self.stopped, token.generation == self.generation else { return nil }
                guard self.table.consume(token, presented: result == .shown && visible, now: now) else {
                    self.meter.drop()
                    return nil
                }
                return self.format
            }
            guard let config else {
                if result == .failed && self.current(token) { self.session?.fail(.video) }
                return
            }
            self.session?.owner?.presented(self, config: config) { [weak self] in
                guard let self, let session = self.session, self.current(token) else { return }
                self.lock.withLock {
                    self.meter.present(arrival: token.arrival, now: DispatchTime.now().uptimeNanoseconds)
                }
                if session.mode == .desktop {
                    guard let geometry, self.lock.withLock({ self.table.shown == token }) else {
                        session.fail(.video)
                        return
                    }
                    session.owner?.rendered(session, receipt: receipt, token: token, geometry: geometry)
                    return
                }
                guard let frame = try? WireCodec.frame(receipt) else { session.fail(.video); return }
                session.send(frame) { [weak self] in
                    guard let self else { return false }
                    let stamp = DispatchTime.now().uptimeNanoseconds
                    return stamp >= token.arrival && stamp - token.arrival < FrameTable.freshness &&
                        self.lock.withLock { !self.stopped && self.table.shown == token }
                }
            }
        }
    }

    private func current(_ token: FrameTable.Token) -> Bool {
        lock.withLock { !stopped && format != nil && token.generation == generation }
    }

    func expired() -> Bool {
        lock.withLock {
            guard !stopped, bridge != nil else { return false }
            return table.age(at: DispatchTime.now().uptimeNanoseconds) == .revoked
        }
    }

    func stop(completion: @escaping () -> Void) {
        let old = lock.withLock { () -> LRVideoDecoderBridge? in
            stopped = true
            table.invalidate()
            format = nil
            defer { bridge = nil }
            return bridge
        }
        old?.fence()
        worker.async {
            old?.drain()
            completion()
        }
    }
}
