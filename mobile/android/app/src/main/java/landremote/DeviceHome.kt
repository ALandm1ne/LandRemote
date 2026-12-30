package landremote

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp

internal data class DeviceGroup(val online: Boolean, val peers: List<PeerRecord>) {
    val title get() = if (online) "在线设备" else "离线 / 未知设备"
}

internal const val PEER_STATUS_LEASE_MS = 30_000L

internal data class ObservedPeerStatus(val status: PeerStatus, val observedAtMs: Long, val expiresAtMs: Long)

internal fun prunePeerStatuses(
    previous: Map<String, ObservedPeerStatus>, nowMs: Long,
): Map<String, ObservedPeerStatus> = previous.filterValues { entry ->
    nowMs in entry.observedAtMs until entry.expiresAtMs
}

private val signedStates = setOf("ready", "busy", "restricted")

private fun PeerStatus.keepPrevious(previous: PeerStatus): Boolean = updatedAt == 0L && when (state) {
    "unknown" -> previous.state != "unknown"
    "online" -> previous.updatedAt > 0L && previous.state in signedStates
    else -> false
}

// Convert signed wall time once. Future timestamps get at most one local
// lease, and later wall-clock changes cannot move the monotonic deadline.
private fun PeerStatus.remainingLeaseMs(nowEpochSec: Long, millisOfSecond: Long): Long {
    if (updatedAt == 0L || nowEpochSec < updatedAt) return PEER_STATUS_LEASE_MS
    val ageSec = nowEpochSec - updatedAt
    if (ageSec >= PEER_STATUS_LEASE_MS / 1_000L) return 0L
    return (PEER_STATUS_LEASE_MS - ageSec * 1_000L - millisOfSecond).coerceIn(0L, PEER_STATUS_LEASE_MS)
}

internal fun mergePeerStatuses(
    previous: Map<String, ObservedPeerStatus>, incoming: List<PeerStatus>, nowMs: Long,
    nowEpochSec: Long, millisOfSecond: Long = 0L,
): Map<String, ObservedPeerStatus> {
    val fresh = prunePeerStatuses(previous, nowMs)
    val merged = linkedMapOf<String, ObservedPeerStatus>()
    for (item in incoming) {
        val existing = fresh[item.peerId]
        // Missing observations never renew the original lease.
        if (existing != null && item.keepPrevious(existing.status)) {
            merged[item.peerId] = existing
            continue
        }
        val remaining = item.remainingLeaseMs(nowEpochSec, millisOfSecond)
        if (remaining > 0L) merged[item.peerId] = ObservedPeerStatus(item, nowMs, nowMs + remaining)
    }
    return merged
}

internal fun probeBackoffMs(failures: Int): Long = when (failures) {
    0 -> 0L
    1 -> 1_500L
    2 -> 5_000L
    else -> 15_000L
}

internal fun PeerDirectory.confirmedHosts() = peers.filter { !it.revoked && it.deviceId !in pendingSas }

private val PeerStatus?.online get() = when (this?.state) {
    "ready", "busy", "restricted", "online" -> true
    else -> false
}

internal fun PeerDirectory.deviceGroups(statuses: Map<String, PeerStatus>): List<DeviceGroup> {
    val paired = confirmedHosts()
    if (paired.isEmpty()) return emptyList()
    val (online, other) = paired.partition { statuses[it.deviceId].online }
    return listOf(DeviceGroup(true, online), DeviceGroup(false, other))
}

// Signaling can be absent for a reachable LAN host. A status can narrow the
// offered actions, but only the normal connection handshake grants control.
internal fun PeerStatus?.allows(mode: SessionMode): Boolean =
    this?.state != "busy" && (mode == SessionMode.READ_ONLY ||
        this?.state != "restricted" && this?.controlMode != "read-only")

private val PeerRecord.displayName get() = label.ifBlank { "Windows 主机" }
private val cardShape = RoundedCornerShape(18.dp)

@Composable
internal fun RefreshSpinner() {
    CircularProgressIndicator(Modifier.size(16.dp).semantics { contentDescription = "刷新中" },
        color = palette.secondary, strokeWidth = 2.dp)
}

@Composable
private fun StatusPill(status: PeerStatus?) {
    val (label, color) = when (status?.state) {
        "ready" -> "在线就绪" to Color(0xFF60E4AF)
        "busy" -> "占用中" to Color(0xFFFFCA73)
        "restricted" -> "锁屏受限" to Color(0xFFFFA791)
        "online" -> "在线" to Color(0xFF86C8FF)
        "offline" -> "离线" to palette.onSurfaceVariant
        else -> "状态未知" to palette.onSurfaceVariant
    }
    Row(Modifier.background(color.copy(alpha = .11f), CircleShape).padding(horizontal = 9.dp, vertical = 4.dp),
        horizontalArrangement = Arrangement.spacedBy(6.dp), verticalAlignment = Alignment.CenterVertically) {
        Box(Modifier.size(7.dp).background(color, CircleShape))
        Text(label, color = color, style = MaterialTheme.typography.labelMedium)
    }
}

@Composable
internal fun DeviceSection(group: DeviceGroup, expanded: Boolean, toggle: () -> Unit) {
    Row(Modifier.fillMaxWidth().semantics { stateDescription = if (expanded) "已展开" else "已折叠" }
        .clickable(role = Role.Button, onClick = toggle).heightIn(min = 48.dp),
        verticalAlignment = Alignment.CenterVertically) {
        Text("${group.title} (${group.peers.size})", Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
        Text(if (expanded) "收起  −" else "展开  +", style = MaterialTheme.typography.labelLarge, color = palette.secondary)
    }
}

@Composable
internal fun DeviceCard(
    peer: PeerRecord, status: PeerStatus?, available: Boolean, canConnect: Boolean,
    open: () -> Unit, connect: (SessionMode) -> Unit,
) {
    val quickMode = if (status.allows(SessionMode.CONTROL_DESKTOP)) SessionMode.CONTROL_DESKTOP else SessionMode.READ_ONLY
    Surface(onClick = open, enabled = available, shape = cardShape,
        color = if (status.online) Color(0xFF162543) else palette.surface) {
        Row(Modifier.fillMaxWidth().padding(14.dp), verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(10.dp)) {
            Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(5.dp)) {
                Text(peer.displayName, maxLines = 1, overflow = TextOverflow.Ellipsis,
                    color = if (status.online) palette.onSurface else palette.onSurfaceVariant,
                    style = MaterialTheme.typography.titleMedium)
                Text(peer.deviceId.take(12), fontFamily = FontFamily.Monospace, color = palette.onSurfaceVariant,
                    style = MaterialTheme.typography.bodySmall)
                StatusPill(status)
            }
            if (status.allows(quickMode)) {
                FilledTonalButton(onClick = { connect(quickMode) }, enabled = available && canConnect,
                    colors = ButtonDefaults.filledTonalButtonColors(containerColor = Color(0xFF233C6C),
                        contentColor = Color(0xFFDFEAFF)), contentPadding = PaddingValues(horizontal = 14.dp)) {
                    Text(if (quickMode == SessionMode.READ_ONLY) "仅观看" else "进入桌面")
                }
            }
            Text("›", color = palette.onSurfaceVariant, fontSize = 24.sp)
        }
    }
}

// A local illustration only. The directory never requests or caches video.
@Composable
private fun ComputerPreview() {
    Canvas(Modifier.size(104.dp, 74.dp)) {
        val w = size.width
        val h = size.height
        val rim = Color(0xFFB9D4FA)
        drawRoundRect(rim, size = Size(w, .83f * h), cornerRadius = CornerRadius(w * .06f))
        drawRoundRect(Brush.linearGradient(listOf(Color(0xFF2744AC), Color(0xFF74CBFF))),
            Offset(.035f * w, .05f * h), Size(.93f * w, .73f * h), CornerRadius(.03f * w))
        drawPath(Path().apply {
            moveTo(.05f * w, .76f * h)
            cubicTo(.36f * w, .24f * h, .57f * w, .84f * h, .95f * w, .23f * h)
            lineTo(.95f * w, .76f * h)
            close()
        }, Color.White.copy(alpha = .22f))
        drawLine(rim, Offset(.5f * w, .82f * h), Offset(.5f * w, .96f * h), .065f * w)
        drawLine(rim, Offset(.31f * w, .96f * h), Offset(.69f * w, .96f * h), .045f * w)
    }
}

private enum class HomeMenu { CLOSED, OPEN, REVOKE }

@Composable
internal fun DeviceHome(
    peer: PeerRecord, status: PeerStatus?, prefs: DesktopPreferences, model: ViewerModel,
    available: Boolean, refreshing: Boolean, refresh: () -> Unit, back: () -> Unit,
    rename: () -> Unit, revoke: () -> Unit, forget: () -> Unit, connect: (SessionMode) -> Unit,
) {
    // Keep menus and confirmation in the secure activity. A focusable popup
    // would trigger foreground revocation and discard the device directory.
    var menu by remember(peer.deviceId) { mutableStateOf(HomeMenu.CLOSED) }
    val scroll = rememberScrollState()
    LaunchedEffect(menu) {
        if (menu != HomeMenu.CLOSED) scroll.scrollTo(0)
    }
    BackHandler(menu != HomeMenu.CLOSED) { menu = HomeMenu.CLOSED }
    Column(Modifier.widthIn(max = 600.dp).fillMaxSize()) {
        Row(Modifier.fillMaxWidth().padding(vertical = 6.dp), verticalAlignment = Alignment.CenterVertically) {
            IconButton(onClick = back, modifier = Modifier.semantics { contentDescription = "返回设备列表" }) {
                Text("←", fontSize = 24.sp)
            }
            Text(peer.displayName, Modifier.weight(1f).padding(end = 8.dp), style = MaterialTheme.typography.titleLarge,
                maxLines = 1, overflow = TextOverflow.Ellipsis)
            StatusPill(status)
            IconButton(onClick = { menu = if (menu == HomeMenu.CLOSED) HomeMenu.OPEN else HomeMenu.CLOSED },
                enabled = available, modifier = Modifier.semantics { contentDescription = "设备管理" }) {
                Text("⋯", fontSize = 24.sp)
            }
        }
        Column(Modifier.fillMaxWidth().verticalScroll(scroll).padding(horizontal = 16.dp),
            verticalArrangement = Arrangement.spacedBy(14.dp)) {
            if (menu != HomeMenu.CLOSED) {
                Surface(Modifier.fillMaxWidth(), shape = cardShape, color = palette.surface) {
                    Column(Modifier.padding(14.dp)) {
                        if (menu == HomeMenu.REVOKE) {
                            Text("确定撤销与「${peer.displayName}」的配对？下次连接需要重新配对。")
                            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                                TextButton(onClick = { menu = HomeMenu.CLOSED }) { Text("取消", color = palette.secondary) }
                                TextButton(onClick = { menu = HomeMenu.CLOSED; revoke() }, enabled = available) {
                                    Text("确认撤销", color = palette.error)
                                }
                            }
                        } else {
                            CardAction("重命名设备", available, onClick = rename)
                            Spacer(Modifier.height(8.dp))
                            CardAction("撤销配对", available, danger = true) { menu = HomeMenu.REVOKE }
                        }
                    }
                }
            }
            Surface(Modifier.fillMaxWidth(), shape = cardShape, shadowElevation = 6.dp) {
                Column(Modifier.background(Brush.verticalGradient(listOf(Color(0xFF1C345D), palette.surface)))
                    .padding(16.dp), horizontalAlignment = Alignment.CenterHorizontally,
                    verticalArrangement = Arrangement.spacedBy(12.dp)) {
                    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                        Column(Modifier.weight(1f)) {
                            Text("Windows · ${peer.deviceId.take(12)}", style = MaterialTheme.typography.labelLarge,
                                modifier = Modifier.background(Color.White.copy(alpha = .09f), RoundedCornerShape(8.dp))
                                    .padding(horizontal = 9.dp, vertical = 5.dp))
                            if (status != null && status.appVersion.isNotEmpty()) {
                                Text("LandRemote ${status.appVersion}", color = palette.onSurfaceVariant,
                                    maxLines = 1, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.bodySmall)
                            }
                        }
                        if (refreshing) RefreshSpinner()
                        TextButton(onClick = refresh, enabled = available && !refreshing && model.wifi) {
                            Text("刷新", color = palette.secondary)
                        }
                    }
                    ComputerPreview()
                    val hint = when {
                        status?.state == "busy" -> "电脑当前正在被其他设备连接"
                        status?.state == "restricted" -> "电脑处于锁屏或受限界面，当前仅可等待或仅观看"
                        status?.controlMode == "read-only" -> "电脑当前仅允许观看"
                        else -> "锁屏、登录和安全提示期间会暂停控制"
                    }
                    Text(hint, color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
                    PeerActions(
                        enabled = available && model.copy(peer = peer.deviceId).canConnect && status.allows(SessionMode.READ_ONLY),
                        controlEnabled = status.allows(SessionMode.CONTROL_DESKTOP), connect = connect,
                    )
                }
            }
            if (!model.wifi || model.fps == 0) Text(if (!model.wifi) model.network else "机身温度较高，请稍候冷却后再连接",
                color = palette.secondary)
            if (model.notice.isNotEmpty()) Text(model.notice, color = palette.secondary)
            DevicePreferences(prefs, prefs.displayEnabled, available, forget)
            Spacer(Modifier.height(4.dp))
        }
    }
}

@Composable
private fun DevicePreferences(prefs: DesktopPreferences, remembered: Boolean, available: Boolean, forget: () -> Unit) {
    Surface(Modifier.fillMaxWidth(), shape = cardShape, color = palette.surface) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text("本机对此设备的偏好", style = MaterialTheme.typography.titleMedium)
            Text("操控模式", style = MaterialTheme.typography.bodyMedium, color = palette.onSurfaceVariant)
            Choices(listOf(InputMode.POINTER to "鼠标指针", InputMode.DIRECT to "屏触控"), prefs.mode) {
                prefs.save(it, prefs.floating, prefs.onLeft)
            }
            PreferenceToggle("悬浮鼠标键", prefs.floating, "隐藏") { prefs.save(prefs.mode, it, prefs.onLeft) }
            PreferenceToggle("远程声音", prefs.audioEnabled, "关闭", prefs::saveAudio)
            HorizontalDivider(color = palette.outline.copy(alpha = .3f))
            Row(verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text("超级屏偏好")
                    Text(if (remembered) "已记忆自动启用" else "按需手动开启",
                        color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
                }
                if (remembered) TextButton(onClick = forget, enabled = available) {
                    Text("清除记忆", color = palette.secondary)
                }
            }
            Text("进入桌面后可设置超级屏，避开挖孔默认关闭。", color = palette.onSurfaceVariant,
                style = MaterialTheme.typography.bodySmall)
        }
    }
}

@Composable
private fun PreferenceToggle(label: String, checked: Boolean, off: String, change: (Boolean) -> Unit) {
    Row(Modifier.fillMaxWidth().toggleable(checked, role = Role.Switch, onValueChange = change),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(label, Modifier.weight(1f))
        Text(if (checked) "开启" else off, color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodySmall)
        Switch(checked, onCheckedChange = null)
    }
}
