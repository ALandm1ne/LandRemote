import AVFoundation
import AudioToolbox
import Foundation
import LandRemoteCore

/// One serial worker owns all audio hardware, including activation/deactivation
/// of the process-wide AVAudioSession during rapid disconnect and reconnect.
final class AudioPlayer {
    private static let worker = DispatchQueue(label: "landremote.opus", qos: .userInitiated)

    private final class Stream {
        let configuration: String
        var packets = OpusJitterQueue()
        var wakePending = false
        var scheduled = 0  // worker only
        var decodeFailures = 0

        init(_ configuration: String) { self.configuration = configuration }
    }

    private let lock = NSLock()
    private var enabled = false
    private var configuration: String?
    private var stream: Stream?
    private var failed = false
    var playbackFailed: Bool { lock.withLock { failed } }
    private var output: AudioOutput?  // worker only

    func configure(_ json: String) {
        lock.withLock {
            configuration = json.utf8.count <= 512 ? json : nil
            replaceStream()
        }
    }

    func setPlayback(_ enabled: Bool) {
        lock.withLock {
            guard self.enabled != enabled else { return }
            self.enabled = enabled
            replaceStream()
        }
    }

    func stop() {
        lock.withLock {
            enabled = false
            configuration = nil
            replaceStream()
        }
    }

    /// Called under the lock. Invalidate the queue synchronously, then tear
    /// down the old output before any work from the replacement can run.
    private func replaceStream() {
        failed = false
        stream = enabled ? configuration.map(Stream.init) : nil
        Self.worker.async { [self] in output = nil }
    }

    private func fail(_ current: Stream) {
        lock.withLock {
            guard stream === current else { return }
            stream = nil
            failed = true
        }
        output = nil
    }

    func receive(_ data: Data) {
        guard let packet = OpusPacket(data), lock.try() else { return }
        defer { lock.unlock() }
        guard let stream else { return }
        stream.packets.push(packet)
        // Coalesce wakes so a slow session start cannot queue unbounded Data.
        guard !stream.wakePending else { return }
        stream.wakePending = true
        Self.worker.async { [self] in
            lock.withLock { stream.wakePending = false }
            pump(stream)
        }
    }

    private func pump(_ current: Stream) {
        guard lock.withLock({ stream === current && current.packets.count > 0 }) else { return }
        if let output, !output.engine.isRunning {
            // A route change may stop the engine and invalidate queued PCM.
            lock.withLock { if stream === current { replaceStream() } }
            return
        }
        if output == nil {
            // Prime with two 20 ms packets. Keep at most that much PCM ahead.
            guard lock.withLock({ current.packets.count >= 2 }) else { return }
            guard OpusFormat.accepts(current.configuration), let next = AudioOutput() else {
                // Retry only on a new config or unmute. Video continues independently.
                fail(current)
                return
            }
            output = next
        }
        guard let output else { return }
        while current.scheduled < 2 {
            let packet = lock.withLock { stream === current ? current.packets.pop() : nil }
            guard let packet else { return }
            guard let pcm = output.decode(packet) else {
                current.decodeFailures += 1
                if current.decodeFailures >= 3 { fail(current); return }
                continue
            }
            current.decodeFailures = 0
            guard lock.withLock({ stream === current }) else { return }
            guard output.engine.isRunning else { fail(current); return }
            current.scheduled += 1
            output.node.scheduleBuffer(pcm, at: nil, options: [], completionCallbackType: .dataRendered) { [weak self] _ in
                Self.worker.async { [weak self] in
                    current.scheduled -= 1
                    self?.pump(current)
                }
            }
            if !output.node.isPlaying { output.node.play() }
        }
    }
}

private final class AudioOutput {
    let engine = AVAudioEngine()
    let node = AVAudioPlayerNode()
    private let converter: AVAudioConverter
    private let input: AVAudioCompressedBuffer
    private var active = false

    init?() {
        var description = AudioStreamBasicDescription()
        description.mFormatID = kAudioFormatOpus
        description.mSampleRate = Double(OpusFormat.sampleRate)
        description.mChannelsPerFrame = UInt32(OpusFormat.channels)
        description.mFramesPerPacket = UInt32(OpusFormat.framesPerPacket)
        guard let opus = AVAudioFormat(streamDescription: &description),
              let pcm = AVAudioFormat(commonFormat: .pcmFormatFloat32,
                                      sampleRate: description.mSampleRate,
                                      channels: description.mChannelsPerFrame, interleaved: false),
              let decoder = AVAudioConverter(from: opus, to: pcm) else { return nil }
        converter = decoder
        input = AVAudioCompressedBuffer(format: opus, packetCapacity: 1,
                                        maximumPacketSize: OpusFormat.maxPayload)
        do {
            let session = AVAudioSession.sharedInstance()
            try session.setCategory(.playback, mode: .default)
            try session.setActive(true)
            active = true
            let device = engine.outputNode.outputFormat(forBus: 0)
            guard device.sampleRate > 0, device.channelCount > 0 else { return nil }
            engine.attach(node)
            engine.connect(node, to: engine.mainMixerNode, format: pcm)
            try engine.start()
        } catch {
            return nil
        }
    }

    deinit {
        guard active else { return }
        if node.engine != nil { node.stop() }
        engine.stop()
        try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
    }

    func decode(_ packet: OpusPacket) -> AVAudioPCMBuffer? {
        guard let info = input.packetDescriptions,
              let pcm = AVAudioPCMBuffer(pcmFormat: converter.outputFormat,
                                         frameCapacity: UInt32(OpusFormat.framesPerPacket)) else { return nil }
        let size = packet.payload.count
        packet.payload.copyBytes(to: input.data.assumingMemoryBound(to: UInt8.self), count: size)
        input.byteLength = UInt32(size)
        input.packetCount = 1
        info.pointee = AudioStreamPacketDescription(mStartOffset: 0, mVariableFramesInPacket: 0,
                                                    mDataByteSize: UInt32(size))
        var supplied = false
        var error: NSError?
        let status = converter.convert(to: pcm, error: &error) { [input] _, state in
            guard !supplied else {
                state.pointee = .noDataNow
                return nil
            }
            supplied = true
            state.pointee = .haveData
            return input
        }
        if status == .error { converter.reset() }
        guard error == nil, status == .haveData || status == .inputRanDry,
              pcm.frameLength > 0 else { return nil }
        return pcm
    }
}
