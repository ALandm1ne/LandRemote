import Foundation

/// The single format negotiated by mobile/controller/ports.go.
public enum OpusFormat {
    public static let sampleRate = 48_000
    public static let channels = 2
    public static let frameMilliseconds = 20
    public static let framesPerPacket = sampleRate * frameMilliseconds / 1_000
    public static let maxPayload = 4_096

    private struct Configuration: Decodable {
        let codec: String
        let sampleRate, channels, frameMilliseconds: Int

        enum CodingKeys: String, CodingKey {
            case codec, channels
            case sampleRate = "sample_rate"
            case frameMilliseconds = "frame_ms"
        }
    }

    public static func accepts(_ json: String) -> Bool {
        guard json.utf8.count <= 512,
              let config = try? JSONDecoder().decode(Configuration.self, from: Data(json.utf8)) else {
            return false
        }
        return config.codec == "opus" && config.sampleRate == sampleRate &&
            config.channels == channels && config.frameMilliseconds == frameMilliseconds
    }
}

public struct OpusPacket: Equatable {
    public static let headerSize = 6
    public let sequence: UInt16
    public let rtpTimestamp: UInt32
    public let payload: Data

    /// The binding has already copied the borrowed callback into owned Data.
    public init?(_ data: Data) {
        guard data.count > Self.headerSize, data.count <= Self.headerSize + OpusFormat.maxPayload else {
            return nil
        }
        sequence = data.withUnsafeBytes { UInt16(bigEndian: $0.loadUnaligned(as: UInt16.self)) }
        rtpTimestamp = data.withUnsafeBytes {
            UInt32(bigEndian: $0.loadUnaligned(fromByteOffset: 2, as: UInt32.self))
        }
        payload = data.dropFirst(Self.headerSize)
    }

    fileprivate func follows(_ other: OpusPacket) -> Bool {
        Int16(bitPattern: sequence &- other.sequence) > 0 &&
            Int32(bitPattern: rtpTimestamp &- other.rtpTimestamp) > 0
    }
}

/// Keep the latest 80 ms of compressed audio. Reorder within the queue, but
/// never rewind the decoder, even across RTP sequence and timestamp rollover.
public struct OpusJitterQueue {
    public static let capacity = 4
    private var packets: [OpusPacket] = []
    private var played: OpusPacket?

    public init() {}
    public var count: Int { packets.count }

    public mutating func push(_ packet: OpusPacket) {
        if let played, !packet.follows(played) { return }
        let index = packets.firstIndex { $0.follows(packet) } ?? packets.count
        guard index == 0 || packet.follows(packets[index - 1]) else { return }
        packets.insert(packet, at: index)
        if packets.count > Self.capacity { packets.removeFirst() }
    }

    public mutating func pop() -> OpusPacket? {
        guard !packets.isEmpty else { return nil }
        played = packets.removeFirst()
        return played
    }
}
