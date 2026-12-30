package landremote

import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.util.Base64

data class AU2Packet(
    val epoch: ULong, val configId: Long, val tagged: Boolean, val idr: Boolean,
    val seq: ULong, val rawRtp90k: Long, val receivedNs: Long, val captureNs: Long,
    val data: ByteArray,
)

data class VideoConfig(
    val configId: Long, val epoch: ULong, val codec: String, val profile: String,
    val level: Int, val tier: String, val framing: String, val codedW: Int, val codedH: Int,
    val visibleX: Int, val visibleY: Int, val visibleW: Int, val visibleH: Int,
    val chroma: String, val bitDepth: Int, val primaries: String, val transfer: String,
    val matrix: String, val range: String, val maxAU: Int,
) {
    init {
        require(configId in 1L..0xffff_ffffL && epoch != 0uL && maxAU in 1..WireCodec.MAX_AU)
        require(codec.isNotEmpty() && profile.isNotEmpty() && framing.isNotEmpty())
        require(level in 0..62 && (bitDepth == 8 || bitDepth == 10))
        // All zero means discover both rectangles from the first keyframe.
        if ((codedW or codedH or visibleX or visibleY or visibleW or visibleH) != 0) {
            require(visibleW in 1..codedW && visibleH in 1..codedH)
            require(visibleX in 0..(codedW - visibleW) && visibleY in 0..(codedH - visibleH))
        }
    }
}

data class ConfigAck(val configId: Long, val epoch: ULong, val ok: Boolean, val reason: String = "") {
    init {
        require(configId in 1L..0xffff_ffffL && epoch != 0uL)
        require(utf8Size(reason) <= 128)
    }
}

data class PresentReceipt(
    val shown: Boolean, val active: Boolean, val tagged: Boolean, val width: Int, val height: Int,
    val seq: ULong, val captureNs: Long, val receivedNs: Long, val epoch: ULong, val configId: Long,
) {
    init {
        require(configId in 1L..0xffff_ffffL && epoch != 0uL && seq != 0uL)
        require(width >= 0 && height >= 0)
        require(if (shown) width > 0 && height > 0 else !active)
    }
}

/** Hardware report sent by set_budget. Only the report contains a verification bit. */
data class DecodeLimits(
    val verified: Boolean, val maxWidth: Int, val maxHeight: Int, val maxFps: Int,
    val maxAU: Int = WireCodec.MAX_AU, val maxProfile: Int = 100, val maxLevel: Int = 52,
    val maxDpb: Int = 16, val maxRefs: Int = 16, val maxMemoryBytes: Long,
) {
    fun budget() = DecodeBudget(
        maxWidth, maxHeight, maxFps, maxAU, maxProfile, maxLevel, maxDpb, maxRefs, maxMemoryBytes,
    )
}

/** Go's intersected budget in the set_budget reply and onVideoConfig callback. */
data class DecodeBudget(
    val maxWidth: Int, val maxHeight: Int, val maxFps: Int, val maxAU: Int,
    val maxProfile: Int, val maxLevel: Int, val maxDpb: Int, val maxRefs: Int,
    val maxMemoryBytes: Long,
) {
    init {
        require(maxWidth >= 2 && maxHeight >= 2 && maxFps > 0 && maxAU > 0)
        require(maxProfile >= 100 && maxLevel >= 10 && maxDpb > 0 && maxRefs > 0 && maxMemoryBytes > 0)
    }
}

enum class SessionMode { READ_ONLY, CONTROL_DESKTOP }
data class RenderAttestationCaps(val reliableRenderReceipt: Boolean, val supportsReorderID: Boolean)

data class PresentationId(
    val presentId: ULong, val sourceRevision: ULong, val displayRevision: ULong,
    val geometryRevision: ULong, val windowGeneration: ULong, val visibilityEpoch: ULong,
    val focusGeneration: ULong, val auSeq: ULong,
) {
    init {
        require(presentId != 0uL && sourceRevision != 0uL && displayRevision != 0uL &&
            geometryRevision != 0uL && windowGeneration != 0uL && visibilityEpoch != 0uL &&
            focusGeneration != 0uL && auSeq != 0uL)
    }
}

data class Present3(val receipt: PresentReceipt, val id: PresentationId) {
    init {
        require(receipt.seq == id.auSeq && receipt.epoch == id.geometryRevision)
        require(receipt.width in 1..16384 && receipt.height in 1..16384)
    }
}

data class MappedPointer(val id: PresentationId, val x: Int, val y: Int, val button: Int, val down: Boolean) {
    init {
        require(x in 0..16383 && y in 0..16383 && button in 0..5 && (button != 0 || !down))
    }
}

/** Closed key/wheel union shared with viewerwire. Wheel deltas are signed Windows units. */
data class InputEvent2(
    val id: PresentationId, val code: Int = 0, val down: Boolean = false,
    val kind: String = "key", val wheelX: Int = 0, val wheelY: Int = 0,
) {
    init {
        require(
            kind == "key" && code in 1..255 && wheelX == 0 && wheelY == 0 ||
                kind == "wheel" && code == 0 && !down && (wheelX != 0 || wheelY != 0)
        )
    }
}

sealed interface ControllerMessage

data class SessionNetworkStats(
    val active: Boolean = false, val durationMs: Long = 0, val rttMs: Long = -1,
    val rxBitrateBps: Long = 0, val lossPct: Double = 0.0, val rxFps: Double = 0.0,
    val effectiveFpsCap: Int = 0, val maxFpsForRes: Int = 0, val h264Level: Int = 0,
    val capturePath: String = "", val codec: String = "", val transportPath: String = "",
    val targetBitrateMbps: Int = 0, val requestedFpsCap: Int = 0,
    val audioEnabled: Boolean = false, val audioActive: Boolean = false, val audioMuted: Boolean = false,
)

data class MediaPrefs(val targetBitrateMbps: Int, val requestedFpsCap: Int)
data class AudioPrefs(val enabled: Boolean, val muted: Boolean)

data class MobileSafeArea(val left: Int = 0, val top: Int = 0, val right: Int = 0, val bottom: Int = 0) {
    init {
        require(left >= 0 && top >= 0 && right >= 0 && bottom >= 0)
    }
}

data class SuperScreenRequest(
    val enabled: Boolean = true, val width: Int = 0, val height: Int = 0, val dpi: Int = 0,
    val orientation: String = "follow", val cutoutAvoidance: Boolean = false,
    val mobileSafeArea: MobileSafeArea? = null, val remember: Boolean? = null,
)

data class DisplayMode(val width: Int, val height: Int, val refreshRatesHz: List<Int>)

// Display snapshots have no input epoch and never grant control.
data class DisplayStateSnapshot(
    val available: Boolean = false, val superScreenActive: Boolean = false, val sudovdaInstalled: Boolean = false,
    val currentWidth: Int = 0, val currentHeight: Int = 0, val currentHz: Int = 0, val currentDpi: Int = 0,
    val recommendedDpi: Int = 0, val modes: List<DisplayMode> = emptyList(), val dpiOptions: List<Int> = emptyList(),
    val orientation: String = "follow", val switching: Boolean = false,
    val encodedWidth: Int = 0, val encodedHeight: Int = 0, val userPinnedDpi: Int = 0,
    val cutoutAvoidance: Boolean = false, val mobileSafeArea: MobileSafeArea = MobileSafeArea(),
    val remembered: Boolean = false, val lastError: String? = null,
) : ControllerMessage

sealed interface ControlEvent : ControllerMessage { val epoch: ULong }
data class ControlStateEvent(
    override val epoch: ULong, val phase: String, val textEnabled: Boolean, val reason: String = "",
) : ControlEvent
data class FrameGeometryEvent(
    override val epoch: ULong, val configId: Long, val auSeq: ULong, val geometryRevision: ULong,
    val provisional: Boolean, val sourceRevision: ULong, val displayRevision: ULong,
    val captureX: Int, val captureY: Int, val captureW: Int, val captureH: Int,
    val encodedW: Int, val encodedH: Int, val videoRect: PixelRect,
) : ControlEvent {
    init {
        require(configId in 1L..0xffff_ffffL && geometryRevision == epoch && epoch != 0uL)
        require(auSeq != 0uL && sourceRevision != 0uL && displayRevision != 0uL)
        require(encodedW in 1..16384 && encodedH in 1..16384)
        if (provisional) {
            require(captureW == 0 && captureH == 0 && videoRect == PixelRect(0, 0, 0, 0))
        } else {
            require(captureW > 0 && captureH > 0 && videoRect.valid &&
                videoRect.right <= encodedW && videoRect.bottom <= encodedH)
        }
    }
}
data class SourceStateEvent(
    override val epoch: ULong, val phase: String, val sourceRevision: ULong,
    val displayRevision: ULong, val reason: String = "",
) : ControlEvent
data class ForegroundChallengeEvent(
    override val epoch: ULong, val challengeId: ULong, val presentId: ULong, val auSeq: ULong,
) : ControlEvent
data class ForegroundVerifiedEvent(
    override val epoch: ULong, val challengeId: ULong, val presentId: ULong, val auSeq: ULong,
) : ControlEvent
data class TextStateEvent(
    override val epoch: ULong, val phase: String, val editorGeneration: ULong,
    val editRevision: ULong? = null, val actionID: ULong? = null, val reason: String = "",
) : ControlEvent

data class ControllerStatus(
    val ok: Boolean, val state: String, val readOnly: Boolean, val foreground: Boolean,
    val profile: String, val verified: Boolean,
) : ControllerMessage {
    init {
        require(ok)
    }
}

private fun isDeviceId(value: String) = value.length == 64 && value.all { it in "0123456789abcdef" }

// The store validates the public key binding and network hint. Keep the complete
// record when editing a label, including its exact unsigned revocation epoch.
data class PeerRecord(
    val deviceId: String, val pubkey: String, val role: String, val pairedAt: Long, val revoked: Boolean,
    val label: String = "", val revokedEpoch: ULong = 0uL, val lastLanIp: String = "",
) {
    init {
        require(isDeviceId(deviceId) && role == "host" && pairedAt > 0)
        val publicKey = Base64.getDecoder().decode(pubkey)
        require(publicKey.size == 32 && Base64.getEncoder().encodeToString(publicKey) == pubkey)
        require(label.codePointCount(0, label.length) <= 64 && label.none { it.isISOControl() })
    }
}

data class NetworkConfig(val generation: ULong, val interfaceName: String, val addresses: List<String>) {
    init {
        require(generation != 0uL && interfaceName.isNotEmpty() && interfaceName.trim() == interfaceName)
        require(interfaceName.codePointCount(0, interfaceName.length) <= 64 && interfaceName.none { it.isISOControl() })
        require(addresses.size in 1..16 && addresses.all { it.isNotBlank() && it.none { c -> c.isISOControl() } })
    }
}

data class SignalSummary(val source: String, val url: String, val certPin: String, val hasToken: Boolean) {
    init {
        require(source in setOf("none", "builtin", "custom"))
    }
}

private fun isSas(value: String) = value.length == 6 && value.all { it in '0'..'9' }

data class PeerDirectory(
    val deviceId: String, val peers: List<PeerRecord>, val pendingSas: Map<String, String> = emptyMap(),
) {
    init {
        val ids = mutableSetOf(deviceId)
        require(isDeviceId(deviceId) && peers.all { ids.add(it.deviceId) })
        require(pendingSas.all { (id, sas) -> id != deviceId && id in ids && isSas(sas) })
    }
}

/** Advisory snapshot only. A host still needs a confirmed pairing to connect. */
data class PeerStatus(
    val peerId: String, val state: String, val desktopState: String = "", val controlMode: String = "",
    val appVersion: String = "", val updatedAt: Long = 0,
) {
    private companion object {
        val states = setOf("ready", "busy", "restricted", "online", "offline", "unknown")
        val desktops = setOf("ordinary-desktop", "login-screen", "unknown", "")
        val modes = setOf("desktop", "read-only", "")
        val version = Regex("""v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?""")
    }

    init {
        require(isDeviceId(peerId) && updatedAt >= 0)
        require(state in states && desktopState in desktops && controlMode in modes)
        // rendezvous.AppVersion limits the quoted JSON string to 128 bytes.
        require(appVersion.isEmpty() || appVersion.length <= 126 && appVersion.matches(version))
    }
}

class Pairing(val peerId: String, val sas: String) {
    init {
        require(isDeviceId(peerId) && isSas(sas))
    }
}

data class ControllerResponse(
    val ok: Boolean, val error: String? = null, val budget: DecodeBudget? = null,
    val directory: PeerDirectory? = null, val pairing: Pairing? = null, val signal: SignalSummary? = null,
    val stats: SessionNetworkStats? = null, val mediaPrefs: MediaPrefs? = null,
    val audio: AudioPrefs? = null, val display: DisplayStateSnapshot? = null,
    val statuses: List<PeerStatus>? = null, val retryable: Boolean = false,
)

object WireCodec {
    const val HEADER_SIZE = 8
    const val AU2_HEADER_SIZE = 48
    const val KIND_VIDEO_AU2 = 31
    const val KIND_CONFIG_ACK = 32
    const val KIND_PRESENT2 = 33
    const val KIND_PRESENT3 = 37
    const val KIND_MAPPED_POINTER = 56
    const val KIND_INPUT_EVENT2 = 60
    const val KIND_CLEAR_INPUT = 5
    const val MAX_AU = 4 * 1024 * 1024
    const val MAX_JSON = 65536

    /** Mobile kind 31 carries identity first. The callback owner already copied the borrowed packet. */
    fun decodeAU2(packet: ByteArray, maxAU: Int = MAX_AU): AU2Packet {
        val start = HEADER_SIZE + AU2_HEADER_SIZE
        require(maxAU in 1..MAX_AU && packet.size - start in 4..maxAU)
        val h = ByteBuffer.wrap(packet).order(ByteOrder.LITTLE_ENDIAN)
        require(h.getInt(0) == packet.size - HEADER_SIZE)
        require(h.getShort(4).toInt() == KIND_VIDEO_AU2 && h.getShort(6).toInt() == 0)

        val b = ByteBuffer.wrap(packet, HEADER_SIZE, AU2_HEADER_SIZE).slice().order(ByteOrder.LITTLE_ENDIAN)
        val epoch = b.getLong(0).toULong()
        val configId = b.getInt(8).toUInt().toLong()
        val flags = b.getInt(12)
        val seq = b.getLong(16).toULong()
        val rawRtp90k = b.getInt(24).toUInt().toLong()
        require(b.getInt(28) == 0 && flags in 0..3)
        val receivedNs = b.getLong(32)
        val captureNs = b.getLong(40)
        require(epoch != 0uL && configId != 0L && seq != 0uL)

        var prefixEnd = start
        while (prefixEnd < packet.size && packet[prefixEnd].toInt() == 0) prefixEnd++
        require(prefixEnd >= start + 2 && prefixEnd < packet.lastIndex && packet[prefixEnd].toInt() == 1)
        return AU2Packet(
            epoch, configId, flags and 1 != 0, flags and 2 != 0, seq, rawRtp90k, receivedNs, captureNs,
            packet.copyOfRange(start, packet.size),
        )
    }

    fun decodeVideoConfig(raw: String) = parse(raw).run {
        size(20)
        VideoConfig(
            number("configId"), unsigned("epoch"), text("codec"), text("profile"),
            int("level"), text("tier"), text("framing"), int("codedW"), int("codedH"),
            int("visibleX"), int("visibleY"), int("visibleW"), int("visibleH"),
            text("chroma"), int("bitDepth"), text("primaries"), text("transfer"),
            text("matrix"), text("range"), int("maxAU"),
        )
    }

    fun encodeVideoConfig(config: VideoConfig) = config.run {
        json(
            "configId" to configId, "epoch" to epoch.toString(), "codec" to codec, "profile" to profile,
            "level" to level, "tier" to tier, "framing" to framing, "codedW" to codedW, "codedH" to codedH,
            "visibleX" to visibleX, "visibleY" to visibleY, "visibleW" to visibleW, "visibleH" to visibleH,
            "chroma" to chroma, "bitDepth" to bitDepth, "primaries" to primaries, "transfer" to transfer,
            "matrix" to matrix, "range" to range, "maxAU" to maxAU,
        )
    }

    fun decodeConfigAck(raw: String) = parse(raw).run {
        size(4)
        ConfigAck(number("configId"), unsigned("epoch"), bool("ok"), text("reason"))
    }

    fun encodeConfigAck(ack: ConfigAck) = ack.run {
        json("configId" to configId, "epoch" to epoch.toString(), "ok" to ok, "reason" to reason)
    }

    fun decodePresent(raw: String) = parse(raw).run {
        size(10)
        PresentReceipt(
            bool("shown"), bool("active"), bool("tagged"), int("width"), int("height"),
            unsigned("seq"), signed("captureNs"), signed("receivedNs"), unsigned("epoch"), number("configId"),
        )
    }

    fun encodePresent(receipt: PresentReceipt) = receipt.run {
        json(
            "shown" to shown, "active" to active, "tagged" to tagged, "width" to width, "height" to height,
            "seq" to seq.toString(), "captureNs" to captureNs.toString(), "receivedNs" to receivedNs.toString(),
            "epoch" to epoch.toString(), "configId" to configId,
        )
    }

    fun configAckFrame(ack: ConfigAck) = frame(KIND_CONFIG_ACK, encodeConfigAck(ack))
    fun presentFrame(receipt: PresentReceipt) = frame(KIND_PRESENT2, encodePresent(receipt))

    private fun PresentationId.fields(): Array<Pair<String, Any>> = arrayOf(
        "presentId" to presentId.toString(), "sourceRevision" to sourceRevision.toString(),
        "displayRevision" to displayRevision.toString(), "geometryRevision" to geometryRevision.toString(),
        "windowGeneration" to windowGeneration.toString(), "visibilityEpoch" to visibilityEpoch.toString(),
        "focusGeneration" to focusGeneration.toString(), "auSeq" to auSeq.toString(),
    )

    fun present3Frame(value: Present3): ByteArray {
        val base = encodePresent(value.receipt).dropLast(1)
        return frame(KIND_PRESENT3, base + "," + json(*value.id.fields()).drop(1))
    }

    fun mappedPointerFrame(value: MappedPointer) = value.run {
        frame(KIND_MAPPED_POINTER, json(*id.fields(), "x" to x, "y" to y, "button" to button, "down" to down))
    }

    fun inputEvent2Frame(value: InputEvent2) = frame(KIND_INPUT_EVENT2, encodeInputEvent2(value))

    fun encodeInputEvent2(value: InputEvent2) = value.run {
        json(*id.fields(), "kind" to kind, "code" to code, "down" to down, "x" to wheelX, "y" to wheelY)
    }

    fun clearInputFrame() = frame(KIND_CLEAR_INPUT, "{}")

    private fun frame(kind: Int, json: String): ByteArray {
        val body = json.toByteArray(Charsets.UTF_8)
        return ByteBuffer.allocate(HEADER_SIZE + body.size).order(ByteOrder.LITTLE_ENDIAN)
            .putInt(body.size).putShort(kind.toShort()).putShort(0).put(body).array()
    }

    private fun Fields.budget(report: Boolean = false): DecodeBudget {
        size(if (report) 10 else 9)
        return DecodeBudget(
            int("max_width"), int("max_height"), int("max_fps"), int("max_au"), int("max_profile"),
            int("max_level"), int("max_dpb"), int("max_refs"), number("max_memory_bytes"),
        )
    }

    private fun DecodeBudget.fields(): Array<Pair<String, Any>> = arrayOf(
        "max_width" to maxWidth, "max_height" to maxHeight, "max_fps" to maxFps, "max_au" to maxAU,
        "max_profile" to maxProfile, "max_level" to maxLevel, "max_dpb" to maxDpb, "max_refs" to maxRefs,
        "max_memory_bytes" to maxMemoryBytes,
    )

    fun decodeBudget(raw: String) = parse(raw).budget()
    fun encodeBudget(budget: DecodeBudget) = json(*budget.fields())

    fun decodeLimits(raw: String): DecodeLimits {
        val fields = parse(raw)
        return fields.budget(report = true).run {
            DecodeLimits(
                fields.bool("verified"), maxWidth, maxHeight, maxFps, maxAU, maxProfile,
                maxLevel, maxDpb, maxRefs, maxMemoryBytes,
            )
        }
    }

    fun encodeLimits(limits: DecodeLimits) = json("verified" to limits.verified, *limits.budget().fields())

    fun decodeStatus(raw: String) = parse(raw).run {
        size(6)
        ControllerStatus(
            bool("ok"), text("state"), bool("read_only"), bool("foreground"), text("profile"), bool("verified"),
        )
    }

    fun encodeStatus(status: ControllerStatus) = status.run {
        json(
            "ok" to ok, "state" to state, "read_only" to readOnly, "foreground" to foreground,
            "profile" to profile, "verified" to verified,
        )
    }

    fun decodeState(raw: String): ControllerMessage = parse(raw).run {
        if (!has("event")) return@run decodeStatus(raw)
        if (text("event") == "display_state") return@run displayState(event = true)
        val epoch = id("epoch")
        val reason = if (has("reason")) text("reason") else ""
        val extra = if (has("reason")) 1 else 0
        when (val event = text("event")) {
            "control_state" -> {
                size(4 + extra)
                val phase = text("phase")
                require(phase in setOf("disabled", "waiting_focus", "waiting_visible_frame",
                    "waiting_tagged_frame", "waiting_foreground", "active", "display_switching", "revoked"))
                ControlStateEvent(epoch, phase, bool("textEnabled"), reason)
            }
            "frame_geometry" -> {
                size(18)
                FrameGeometryEvent(epoch, number("configId"), id("auSeq"), id("geometryRevision"),
                    bool("provisional"), id("sourceRevision"), id("displayRevision"),
                    int("captureX"), int("captureY"), int("captureW"), int("captureH"),
                    int("encodedW"), int("encodedH"),
                    PixelRect(int("videoX"), int("videoY"), int("videoW"), int("videoH")))
            }
            "source_state" -> {
                size(5 + extra)
                val phase = text("phase")
                require(phase in setOf("running", "expired", "revoked"))
                val source = unsigned("sourceRevision")
                val display = unsigned("displayRevision")
                require(phase != "running" || source != 0uL && display != 0uL)
                SourceStateEvent(epoch, phase, source, display, reason)
            }
            "foreground_challenge", "foreground_verified" -> {
                size(5)
                val challenge = id("challengeId")
                val present = id("presentId")
                val seq = id("auSeq")
                if (event == "foreground_challenge") ForegroundChallengeEvent(epoch, challenge, present, seq)
                else ForegroundVerifiedEvent(epoch, challenge, present, seq)
            }
            "text_state" -> {
                val action = has("actionID")
                size(4 + extra + if (action) 2 else 0)
                val phase = text("phase")
                require(phase in setOf("binding", "bound", "preparing", "ready", "sent", "ok", "committed",
                    "denied", "expired", "target_changed", "restricted", "unknown", "cancelled"))
                TextStateEvent(epoch, phase, id("editorGeneration"), if (action) id("editRevision") else null,
                    if (action) id("actionID") else null, reason)
            }
            else -> throw IllegalArgumentException("invalid_state")
        }
    }

    fun status() = json("command" to "status")
    fun disconnect() = json("command" to "disconnect")
    fun stats() = json("command" to "stats")

    private fun validateMediaPrefs(bitrate: Int?, fps: Int?) {
        require(bitrate != null || fps != null)
        require(bitrate == null || bitrate in 0..300)
        require(fps == null || fps == 0 || fps in 15..60)
    }

    fun setMediaPrefs(targetBitrateMbps: Int? = null, maxFps: Int? = null): String {
        validateMediaPrefs(targetBitrateMbps, maxFps)
        return json("command" to "set_media_prefs", "target_bitrate_mbps" to targetBitrateMbps, "max_fps" to maxFps)
    }

    fun setAudio(enabled: Boolean? = null, muted: Boolean? = null): String {
        require(enabled != null || muted != null)
        return json("command" to "set_audio", "enabled" to enabled, "muted" to muted)
    }

    fun setDisplayEnabled(enabled: Boolean, peerId: String? = null): String {
        require(peerId == null || isDeviceId(peerId))
        return json("command" to "set_display_enabled", "enabled" to enabled, "peer_id" to peerId)
    }

    fun getDisplayState() = json("command" to "get_display_state")
    fun restoreDisplay() = json("command" to "restore_display")

    fun setSuperScreen(request: SuperScreenRequest) = request.run {
        if (enabled) {
            require(orientation == "follow" || orientation == "portrait" && height >= width ||
                orientation == "landscape" && width >= height)
            require(dpi in setOf(0, 100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500))
            // Go trims once, after checking orientation in native coordinates.
            val area = mobileSafeArea ?: MobileSafeArea()
            val safeWidth = width.toLong() - area.left - area.right
            val safeHeight = height.toLong() - area.top - area.bottom
            require(safeWidth > 0 && safeHeight > 0)
            val w = if (cutoutAvoidance) safeWidth else width.toLong()
            val h = if (cutoutAvoidance) safeHeight else height.toLong()
            require(w >= 640 && h >= 480 && maxOf(w, h) <= 3840 && minOf(w, h) <= 2160)
        }
        val area = mobileSafeArea?.run {
            Nested(json("left" to left, "top" to top, "right" to right, "bottom" to bottom))
        }
        json("command" to "set_super_screen", "enabled" to enabled,
            "width" to width.takeIf { enabled }, "height" to height.takeIf { enabled },
            "dpi" to dpi.takeIf { enabled }, "orientation" to orientation.takeIf { enabled },
            "cutout_avoidance" to cutoutAvoidance.takeIf { enabled },
            "mobile_safe_area" to area.takeIf { enabled }, "remember" to remember)
    }

    fun setBudget(limits: DecodeLimits): String {
        require(limits.verified)
        return json("command" to "set_budget", "budget" to Nested(encodeLimits(limits)))
    }

    fun setProfile(profile: String): String {
        require(utf8Size(profile) <= 128 && profile.none { it == '\r' || it == '\n' || it == '\u0000' })
        return json("command" to "set_profile", "profile" to profile)
    }

    fun setNetwork(network: NetworkConfig?): String {
        val payload = network?.run {
            val array = addresses.joinToString(",", "[", "]", transform = ::quote)
            Nested(json("generation" to generation, "interface" to interfaceName, "addresses" to Nested(array)))
        }
        return json("command" to "set_network", "network" to (payload ?: JsonNull))
    }

    fun connect(peer: String): String {
        require(peer.isNotEmpty() && utf8Size(peer) <= MAX_JSON)
        return json("command" to "connect", "peer" to peer)
    }

    fun connect(peer: String, mode: SessionMode): String {
        if (mode == SessionMode.READ_ONLY) return connect(peer)
        require(isDeviceId(peer))
        return json("command" to "connect", "peer" to peer, "read_only" to false, "control_mode" to "desktop")
    }

    fun setRenderCaps(caps: RenderAttestationCaps) = json(
        "command" to "set_render_caps", "reliableRenderReceipt" to caps.reliableRenderReceipt,
        "supportsReorderID" to caps.supportsReorderID,
    )

    private fun decimal(value: ULong) = value.also { require(it != 0uL) }.toString()

    fun submitForeground(challengeId: ULong, id: PresentationId) = json(
        "command" to "submit_foreground", "challengeId" to decimal(challengeId),
        "presentId" to decimal(id.presentId), "auSeq" to decimal(id.auSeq),
        "visibilityEpoch" to decimal(id.visibilityEpoch), "windowGeneration" to decimal(id.windowGeneration),
        "focusGeneration" to decimal(id.focusGeneration),
    )

    fun bindTextTarget(editorGeneration: ULong, presentId: ULong) = json(
        "command" to "bind_text_target", "editorGeneration" to decimal(editorGeneration), "presentId" to decimal(presentId),
    )

    fun submitBoundTextCommit(
        editorGeneration: ULong, editRevision: ULong, actionID: ULong, presentId: ULong, text: String,
    ): String {
        require(SafeText.accepts(text))
        return json("command" to "submit_text_commit", "editorGeneration" to decimal(editorGeneration),
            "editRevision" to decimal(editRevision), "actionID" to decimal(actionID),
            "presentId" to decimal(presentId), "text" to text)
    }

    fun cancelTextTarget(editorGeneration: ULong) = json(
        "command" to "cancel_text_target", "editorGeneration" to decimal(editorGeneration),
    )

    fun submitPresent(receipt: PresentReceipt) = json(
        "command" to "submit_present", "present" to Nested(encodePresent(receipt)),
    )

    // Codec-only probes for Go's read_only responses. No viewer or editor calls these.
    internal fun submitTouchTap(x: Double, y: Double): String {
        require(x.isFinite() && y.isFinite() && x >= 0 && y >= 0)
        return json("command" to "submit_touch_tap", "x" to x, "y" to y)
    }

    internal fun submitTextCommit(text: String) = json("command" to "submit_text_commit", "text" to text)

    private fun validateToken(token: String) {
        require(utf8Size(token) <= 4096 && token.trim() == token && token.none { it.isISOControl() })
    }

    private fun validTcpAddress(address: String): Boolean {
        val port = address.substringAfterLast(':', "")
        if (port.isEmpty() || port.first() == '0' || !port.all { it in '0'..'9' } ||
            (port.toIntOrNull() ?: 0) !in 1..65535) return false
        val host = address.substringBeforeLast(':')
        if (host.startsWith('[') && host.endsWith(']')) {
            val ip = host.substring(1, host.lastIndex)
            return ':' in ip && ip.all { it in "0123456789abcdefABCDEF:." } &&
                runCatching { java.net.URI.create("tcp://$address").host != null }.getOrDefault(false)
        }
        val name = host.removeSuffix(".")
        if (name.length !in 1..253) return false
        val labels = name.split('.')
        if (labels.all { it.matches(Regex("[0-9]+|0[xX][0-9a-fA-F]*")) }) {
            return name == host && labels.size == 4 && labels.all {
                (it.toIntOrNull() ?: -1) in 0..255 && (it.length == 1 || it.first() != '0')
            }
        }
        return labels.all {
            it.length in 1..63 && it.first() != '-' && it.last() != '-' && it.matches(Regex("[a-zA-Z0-9-]+"))
        }
    }

    fun configureSignal(url: String, certPin: String = "", token: String = ""): String {
        require(utf8Size(url) <= 2048 && url.none { it.isWhitespace() || it.isISOControl() })
        require(utf8Size(certPin) <= 102 && certPin.trim() == certPin && certPin.none { it.isISOControl() })
        validateToken(token)
        when {
            url.isEmpty() -> require(certPin.isEmpty() && token.isEmpty())
            url.startsWith("wss://") -> {
                val authority = url.removePrefix("wss://").substringBefore('/')
                require(authority.isNotBlank() && '@' !in authority && '?' !in url && '#' !in url)
            }
            url.startsWith("tcp://") || url.startsWith("tcp-tls://") -> {
                require(token.isEmpty() && (url.startsWith("tcp-tls://") || certPin.isEmpty()))
                require(validTcpAddress(url.substringAfter("://")))
            }
            else -> throw IllegalArgumentException("invalid_request")
        }
        return json("command" to "configure_signal", "url" to url, "cert_pin" to certPin, "token" to token)
    }

    fun getSignalConfig() = json("command" to "get_signal_config")

    fun importSignalConfig(bundle: String, token: String? = null): String {
        require(bundle.isNotEmpty() && utf8Size(bundle) <= MAX_JSON)
        token?.let(::validateToken)
        return json("command" to "import_signal_config", "bundle" to bundle, "token" to token)
    }

    fun listPeers() = json("command" to "list_peers")

    fun probePeerStatuses() = json("command" to "probe_peer_statuses")

    fun upsertPeer(peer: PeerRecord) = json("command" to "upsert_peer", "peer" to Nested(encodePeer(peer)))

    fun revokePeer(peerId: String): String {
        require(isDeviceId(peerId))
        return json("command" to "revoke_peer", "peer_id" to peerId)
    }

    fun confirmPair(peerId: String): String {
        require(isDeviceId(peerId))
        return json("command" to "confirm_pair", "peer_id" to peerId)
    }

    fun pair(code: String, hostHint: String = ""): String {
        require(code.isNotBlank() && utf8Size(code) <= 64 && code.none { it.isISOControl() })
        require(utf8Size(hostHint) <= 260 && hostHint.none { it.isISOControl() })
        return json("command" to "pair", "code" to code, "host_hint" to hostHint)
    }

    private fun Fields.peer(): PeerRecord {
        val optional = listOf("label", "revoked_epoch", "last_lan_ip")
        size(5 + optional.count { has(it) })
        return PeerRecord(
            deviceId = text("device_id"), pubkey = text("pubkey"), role = text("role"),
            label = if (has("label")) text("label") else "", pairedAt = number("paired_at"),
            revoked = bool("revoked"), revokedEpoch = if (has("revoked_epoch")) uint64("revoked_epoch") else 0uL,
            lastLanIp = if (has("last_lan_ip")) text("last_lan_ip") else "",
        )
    }

    private fun encodePeer(peer: PeerRecord) = peer.run {
        json(
            "device_id" to deviceId, "pubkey" to pubkey, "role" to role,
            "label" to label.takeIf { it.isNotEmpty() }, "paired_at" to pairedAt, "revoked" to revoked,
            "revoked_epoch" to revokedEpoch.takeIf { it != 0uL }, "last_lan_ip" to lastLanIp.takeIf { it.isNotEmpty() },
        )
    }

    private fun Fields.peerStatus(): PeerStatus {
        size(6)
        return PeerStatus(
            text("peer_id"), text("state"), text("desktop_state"), text("control_mode"),
            text("app_version"), number("updated_at"),
        )
    }

    private fun Fields.stats(): SessionNetworkStats {
        size(18)
        return SessionNetworkStats(
            bool("active"), number("duration_ms"), number("rtt_ms"), number("rx_bitrate_bps"),
            decimalNumber("loss_pct"), decimalNumber("rx_fps"), int("effective_fps_cap"),
            int("max_fps_for_res"), int("h264_level"), text("capture_path"), text("codec"),
            text("transport_path"), int("target_bitrate_mbps"), int("requested_fps_cap"),
            bool("audio_enabled"), bool("audio_active"), bool("audio_muted"),
        ).also {
            require(it.rttMs >= -1 && it.lossPct in 0.0..100.0)
            validateMediaPrefs(it.targetBitrateMbps, it.requestedFpsCap)
        }
    }

    private fun Fields.displayState(event: Boolean): DisplayStateSnapshot {
        size((if (event) 20 else 19) + if (has("last_error")) 1 else 0)
        require(bool("ok"))
        return DisplayStateSnapshot(
            bool("available"), bool("super_screen_active"), bool("sudovda_installed"),
            int("current_width"), int("current_height"), int("current_hz"), int("current_dpi"),
            int("recommended_dpi"), records("modes").map {
                it.size(3)
                DisplayMode(it.int("width"), it.int("height"), it.ints("refresh_rates_hz"))
            },
            ints("dpi_options"), text("orientation"), bool("switching"),
            int("encoded_width"), int("encoded_height"), int("user_pinned_dpi"),
            bool("cutout_avoidance"), obj("mobile_safe_area").run {
                size(4)
                MobileSafeArea(int("left"), int("top"), int("right"), int("bottom"))
            },
            bool("remembered"), if (has("last_error")) text("last_error") else null,
        ).also { require(it.orientation in setOf("follow", "landscape", "portrait")) }
    }

    fun decodeResponse(raw: String) = parse(raw, allowDirectory = true).run {
        when {
            !bool("ok") -> {
                size(2)
                ControllerResponse(false, error = text("error"))
            }
            has("active") -> ControllerResponse(true, stats = this.stats())
            has("target_bitrate_mbps") -> {
                size(3)
                val prefs = MediaPrefs(int("target_bitrate_mbps"), int("requested_fps_cap"))
                validateMediaPrefs(prefs.targetBitrateMbps, prefs.requestedFpsCap)
                ControllerResponse(true, mediaPrefs = prefs)
            }
            has("enabled") -> {
                size(3)
                ControllerResponse(true, audio = AudioPrefs(bool("enabled"), bool("muted")))
            }
            has("available") -> ControllerResponse(true, display = displayState(event = false))
            has("budget") -> {
                size(2)
                ControllerResponse(true, budget = obj("budget").budget())
            }
            has("peers") -> {
                size(if (has("pending_sas")) 4 else 3)
                val pending = if (has("pending_sas")) obj("pending_sas").strings() else emptyMap()
                ControllerResponse(true, directory = PeerDirectory(text("device_id"), records("peers").map { it.peer() }, pending))
            }
            has("statuses") -> {
                size(3)
                val statuses = records("statuses").map { it.peerStatus() }
                val ids = mutableSetOf<String>()
                require(statuses.all { ids.add(it.peerId) })
                ControllerResponse(true, statuses = statuses, retryable = bool("retryable"))
            }
            has("signal") -> {
                size(2)
                ControllerResponse(true, signal = obj("signal").run {
                    size(4)
                    SignalSummary(text("source"), text("url"), text("cert_pin"), bool("has_token"))
                })
            }
            has("peer_id") -> {
                size(3)
                ControllerResponse(true, pairing = Pairing(text("peer_id"), text("sas")))
            }
            else -> {
                size(1)
                ControllerResponse(true)
            }
        }
    }
}

// The platform JSONObject parser accepts non-JSON syntax, overwrites duplicate names and may
// coerce a string through Double. These records need exact types, lexical integers and closed keys.
private class Fields(private val entries: Map<String, Any>) {
    fun size(expected: Int) = require(entries.size == expected)
    fun has(name: String) = name in entries
    fun obj(name: String) = requireNotNull(entries[name] as? Fields)
    fun strings() = entries.mapValues { (_, value) -> requireNotNull(value as? String) }
    fun records(name: String) = requireNotNull(entries[name] as? List<*>).map { requireNotNull(it as? Fields) }
    fun ints(name: String) = requireNotNull(entries[name] as? List<*>).map { requireNotNull(it as? Int) }
    fun bool(name: String) = requireNotNull(entries[name] as? Boolean)
    fun text(name: String) = requireNotNull(entries[name] as? String)
    fun number(name: String) = requireNotNull(entries[name] as? Long)
    fun decimalNumber(name: String) = requireNotNull(entries[name] as? Double)
    fun uint64(name: String) = requireNotNull(entries[name] as? ULong)
    fun int(name: String) = number(name).also { require(it in Int.MIN_VALUE.toLong()..Int.MAX_VALUE.toLong()) }.toInt()

    fun id(name: String) = unsigned(name).also { require(it != 0uL) }

    fun unsigned(name: String): ULong {
        val value = text(name)
        return requireNotNull(value.toULongOrNull()).also { require(it.toString() == value) }
    }

    fun signed(name: String): Long {
        val value = text(name)
        return requireNotNull(value.toLongOrNull()).also { require(it.toString() == value) }
    }
}

private fun parse(raw: String, allowDirectory: Boolean = false): Fields {
    // Both directory replies can contain a record for every host in the 1 MiB store.
    val limit = if (allowDirectory) 2 shl 20 else WireCodec.MAX_JSON
    val length = utf8Size(raw, limit)
    require(length <= limit)
    return RecordReader(raw).read().also {
        require(length <= WireCodec.MAX_JSON || it.has("peers") || it.has("statuses"))
    }
}

/** Only the pending SAS map has dynamic keys and may be empty. */
private class RecordReader(private val raw: String) {
    private var index = 0

    fun read(): Fields {
        val fields = record(nested = false)
        whitespace()
        require(index == raw.length)
        return fields
    }

    private fun whitespace() {
        while (index < raw.length && raw[index] in " \r\n\t") index++
    }

    private fun eat(c: Char): Boolean {
        whitespace()
        if (raw.getOrNull(index) != c) return false
        index++
        return true
    }

    private fun record(nested: Boolean, pending: Boolean = false): Fields {
        require(eat('{'))
        val entries = mutableMapOf<String, Any>()
        if (pending && eat('}')) return Fields(entries)
        // A display_state event may include all 21 keys including last_error.
        val limit = if (pending) 8192 else 21
        do {
            val name = string()
            require(name !in entries && entries.size < limit && eat(':'))
            whitespace()
            if (pending) require(isDeviceId(name) && raw.getOrNull(index) == '"')
            entries[name] = when (raw.getOrNull(index)) {
                '"' -> {
                    val decimal = name == "epoch" || name == "seq" || name == "captureNs" || name == "receivedNs" ||
                        name in setOf("challengeId", "presentId", "auSeq", "geometryRevision", "sourceRevision",
                            "displayRevision", "editorGeneration", "editRevision", "actionID")
                    string(allowEscape = !decimal)
                }
                '{' -> {
                    require(!nested && name in setOf("budget", "pending_sas", "signal", "mobile_safe_area"))
                    record(nested = true, pending = name == "pending_sas")
                }
                '[' -> array(name, nested)
                't' -> literal("true", true)
                'f' -> literal("false", false)
                else -> number(name)
            }
        } while (eat(','))
        require(eat('}'))
        return Fields(entries)
    }

    private fun array(name: String, nested: Boolean): List<Any> {
        val records = !nested && (name == "peers" || name == "statuses" || name == "modes")
        require(records || !nested && name == "dpi_options" || nested && name == "refresh_rates_hz")
        require(eat('['))
        return buildList {
            if (!eat(']')) {
                do {
                    whitespace()
                    if (records) add(record(nested = true))
                    else add(requireNotNull(digits().toIntOrNull()))
                } while (eat(','))
                require(eat(']'))
            }
        }
    }

    private fun digits(allowLeadingZero: Boolean = false): String {
        val start = index
        while (index < raw.length && raw[index] in '0'..'9') index++
        require(index > start && (allowLeadingZero || index == start + 1 || raw[start] != '0'))
        return raw.substring(start, index)
    }

    private fun number(name: String): Any {
        val start = index
        val negative = name in setOf("captureX", "captureY", "rtt_ms") && raw.getOrNull(index) == '-'
        if (negative) index++
        val whole = digits()
        // Only these two fields use Go float64. Keep every other number exact.
        if (name == "loss_pct" || name == "rx_fps") {
            if (raw.getOrNull(index) == '.') {
                index++
                digits(allowLeadingZero = true)
            }
            if (raw.getOrNull(index) == 'e' || raw.getOrNull(index) == 'E') {
                index++
                if (raw.getOrNull(index) == '+' || raw.getOrNull(index) == '-') index++
                digits(allowLeadingZero = true)
            }
            return raw.substring(start, index).toDouble().also { require(it.isFinite()) }
        }
        require(!negative || whole != "0")
        if (name == "revoked_epoch") return requireNotNull(whole.toULongOrNull())
        return requireNotNull(raw.substring(start, index).toLongOrNull())
    }

    private fun literal(token: String, result: Boolean): Boolean {
        require(raw.startsWith(token, index))
        index += token.length
        return result
    }

    private fun string(allowEscape: Boolean = true): String {
        require(eat('"'))
        val out = StringBuilder()
        while (index < raw.length) {
            val c = raw[index++]
            require(c >= ' ')
            when (c) {
                '"' -> return out.toString().also { require(Charsets.UTF_8.newEncoder().canEncode(it)) }
                '\\' -> {
                    require(allowEscape && index < raw.length)
                    out.append(escape(raw[index++]))
                }
                else -> out.append(c)
            }
        }
        throw IllegalArgumentException("Unterminated JSON string")
    }

    private fun escape(c: Char): Char = when (c) {
        '"', '\\', '/' -> c
        'b' -> '\b'
        'f' -> '\u000c'
        'n' -> '\n'
        'r' -> '\r'
        't' -> '\t'
        'u' -> {
            require(index + 4 <= raw.length)
            val digits = raw.substring(index, index + 4)
            require(digits.all { it in "0123456789abcdefABCDEF" })
            index += 4
            digits.toInt(16).toChar()
        }
        else -> throw IllegalArgumentException("Invalid JSON escape")
    }
}

private fun utf8Size(value: String, limit: Int = WireCodec.MAX_JSON): Int {
    require(value.length <= limit && Charsets.UTF_8.newEncoder().canEncode(value))
    return value.toByteArray(Charsets.UTF_8).size
}

private class Nested(val json: String)
private object JsonNull

private fun json(vararg fields: Pair<String, Any?>): String {
    val result = fields.filter { it.second != null }.joinToString(",", "{", "}") { (name, value) ->
        val token = when (value) {
            JsonNull -> "null"
            is String -> quote(value)
            is Nested -> value.json
            is Boolean, is Int, is Long, is ULong, is Double -> value.toString()
            else -> throw IllegalArgumentException("Invalid wire value")
        }
        "\"$name\":$token"
    }
    require(utf8Size(result) <= WireCodec.MAX_JSON)
    return result
}

private fun quote(value: String): String = buildString {
    append('"')
    for (c in value) {
        when (c) {
            '"', '\\' -> append('\\').append(c)
            '\b' -> append("\\b")
            '\u000c' -> append("\\f")
            '\n' -> append("\\n")
            '\r' -> append("\\r")
            '\t' -> append("\\t")
            in '\u0000'..'\u001f', '<', '>', '&', '\u2028', '\u2029' ->
                append("\\u").append(c.code.toString(16).padStart(4, '0'))
            else -> append(c)
        }
    }
    append('"')
}
