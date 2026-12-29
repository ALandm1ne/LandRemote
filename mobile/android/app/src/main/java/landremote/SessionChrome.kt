package landremote

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectDragGestures
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.dialog
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import java.util.Locale
import kotlin.math.roundToInt
import kotlinx.coroutines.delay

private val glass = Color(0xDB142039)
private val chip = RoundedCornerShape(12.dp)

@Composable
internal fun SessionChrome(session: DesktopSession, model: ViewerModel, rotate: () -> Unit, exit: () -> Unit) {
    val state = model.control
    var stats by remember(session) { mutableStateOf(session.viewer.snapshot(session.network)) }
    LaunchedEffect(session) {
        while (true) {
            session.client.pollStats()
            delay(1_000)
            // Keep local duration and presentation counters live even if the
            // transport has temporarily stopped returning samples.
            stats = session.viewer.snapshot(session.network)
        }
    }
    if (session.owner != null) ObserveScreen(session.display)
    LaunchedEffect(session, state.inputReady, session.panel) {
        if (state.inputReady && session.panel == Panel.NONE && session.prefs.firstGuide) session.open(Panel.GUIDE)
    }
    Box(Modifier.fillMaxSize()) {
        Column(Modifier.align(Alignment.TopStart).padding(6.dp).pointerInput(Unit) {
            // Visible status and HUD text must not pass a direct tap through to the desktop.
            awaitPointerEventScope {
                while (true) awaitPointerEvent().changes.forEach { it.consume() }
            }
        }, verticalArrangement = Arrangement.spacedBy(4.dp)) {
            val badge = when {
                session.display.switching -> "正在切换显示模式…"
                session.owner == null -> "仅观看"
                session.watch -> "仅观看 · 已暂停输入"
                state.status == UNKNOWN_TEXT -> UNKNOWN_TEXT
                !state.inputReady && session.panel == Panel.NONE -> state.status
                else -> ""
            }
            if (badge.isNotEmpty()) Text(badge, color = palette.secondary, fontSize = 12.sp,
                modifier = Modifier.background(glass, chip).padding(horizontal = 10.dp, vertical = 5.dp))
            if (session.throttled) Text("温控节能 · 30 帧", color = Color(0xFFFFD793), fontSize = 12.sp,
                modifier = Modifier.background(glass, chip).padding(horizontal = 10.dp, vertical = 5.dp))
            if (session.prefs.hud) NetworkHud(stats, model)
        }
        if (model.notice.isNotEmpty()) Text(model.notice, Modifier.align(Alignment.Center), color = Color.White)
        if (session.panel == Panel.NONE) {
            EdgeHandle(session, state)
            if (session.zoom > 1.01f && !session.rail) {
                TextButton(onClick = session.viewer::resetZoom,
                    modifier = Modifier.align(Alignment.BottomStart).padding(4.dp).background(glass, chip)) {
                    Text("重置缩放", color = palette.secondary)
                }
            }
        }
        if (state.confirmingLock && session.owner != null) {
            LockConfirmation(session.owner)
        } else if (session.panel == Panel.ACTIONS || session.panel == Panel.GUIDE) {
            BoxWithConstraints(Modifier.fillMaxSize()) {
                val wide = maxWidth > maxHeight
                val guide = session.panel == Panel.GUIDE
                val dismiss = { session.open(Panel.NONE) }
                Box(Modifier.fillMaxSize().background(Color.Black.copy(alpha = .24f)).clickable(onClick = dismiss))
                val panel = when {
                    guide -> Modifier.align(Alignment.Center).padding(16.dp).widthIn(max = 390.dp)
                    wide -> Modifier.align(Alignment.CenterEnd).width((maxWidth * .42f).coerceIn(318.dp, 412.dp)).fillMaxHeight()
                    else -> Modifier.align(Alignment.CenterEnd).widthIn(max = 384.dp).fillMaxSize()
                }
                Surface(panel, color = Color(0xEF101A2F), contentColor = Color.White, shape = RoundedCornerShape(20.dp)) {
                    key(session.page) {
                        Column(Modifier.verticalScroll(rememberScrollState()).padding(14.dp),
                            verticalArrangement = Arrangement.spacedBy(10.dp)) {
                            when {
                                guide -> GestureGuide(session, dismiss)
                                session.page == SettingsPage.HOME -> Actions(session, state, rotate, exit, dismiss)
                                else -> {
                                    val quality = session.page == SettingsPage.QUALITY
                                    Row(verticalAlignment = Alignment.CenterVertically) {
                                        TextButton(onClick = { session.page = SettingsPage.HOME }) {
                                            Text("‹ 返回", color = palette.secondary)
                                        }
                                        Text(if (quality) "显示与画质" else "网络状态", Modifier.weight(1f),
                                            style = MaterialTheme.typography.titleMedium)
                                        TextButton(onClick = dismiss) { Text("收起", color = palette.secondary) }
                                    }
                                    if (quality) QualitySettings(session, stats, model.fps)
                                    else NetworkSettings(session, stats, model)
                                }
                            }
                        }
                    }
                }
            }
        }
        if (session.display.confirming) SuperScreenConfirmation(session.display)
    }
}

@Composable
private fun EdgeHandle(session: DesktopSession, state: ControlUi) {
    BoxWithConstraints(Modifier.fillMaxSize().padding(6.dp)) {
        val dx = with(LocalDensity.current) { (maxWidth - 48.dp).toPx().coerceAtLeast(0f) }
        val dy = with(LocalDensity.current) { (maxHeight - 58.dp).toPx().coerceAtLeast(0f) }
        var left by remember(session) { mutableStateOf(false) }
        var fraction by remember(session) { mutableFloatStateOf(0f) }
        var x by remember(dx, dy) { mutableFloatStateOf(if (left) 0f else dx) }
        val owner = session.owner
        if (session.rail) {
            val enabled = state.inputReady && !state.textBusy
            Column(Modifier.align(if (left) Alignment.CenterStart else Alignment.CenterEnd)
                .padding(horizontal = 52.dp).width(98.dp).clip(chip).background(glass)
                .verticalScroll(rememberScrollState()).padding(4.dp), verticalArrangement = Arrangement.spacedBy(3.dp)) {
                CardAction("操作") { session.open(Panel.ACTIONS) }
                if (owner != null && !session.watch) {
                    CardAction("键盘", enabled) { session.open(Panel.KEYBOARD) }
                    CardAction("显示桌面", enabled) { owner.shortcut("Win+D"); session.rail = false }
                    CardAction("所有窗口", enabled) { owner.shortcut("Win+Tab"); session.rail = false }
                }
            }
        }
        Box(Modifier.offset { IntOffset(x.roundToInt(), (dy * fraction).roundToInt()) }
            .size(48.dp, 58.dp).clip(RoundedCornerShape(24.dp)).background(glass.copy(alpha = .74f))
            .semantics { contentDescription = if (session.rail) "收起工具" else "展开工具" }
            .pointerInput(dx, dy) {
                detectDragGestures(
                    onDragStart = { session.rail = false },
                    onDragEnd = { left = x < dx / 2; x = if (left) 0f else dx },
                    onDragCancel = { x = if (left) 0f else dx },
                ) { change, distance ->
                    change.consume()
                    x = (x + distance.x).coerceIn(0f, dx)
                    if (dy > 0f) fraction = (fraction + distance.y / dy).coerceIn(0f, 1f)
                }
            }.clickable { session.rail = !session.rail }, contentAlignment = Alignment.Center) {
            Text(if (session.rail) "×" else "≡", color = Color.White, fontSize = 26.sp)
        }
    }
}

@Composable
private fun Actions(session: DesktopSession, state: ControlUi, rotate: () -> Unit, exit: () -> Unit, dismiss: () -> Unit) {
    Row(verticalAlignment = Alignment.CenterVertically) {
        Text(if (session.watch) "仅观看" else "普通桌面", Modifier.weight(1f),
            style = MaterialTheme.typography.titleMedium, color = palette.secondary)
        TextButton(onClick = dismiss) { Text("收起", color = Color.White) }
    }
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        Box(Modifier.weight(1f)) {
            val sound = when {
                session.audioUnavailable -> "声音不可用"
                session.prefs.audioEnabled -> "声音 开"
                else -> "声音 关"
            }
            CardAction(sound, enabled = !session.audioUnavailable, onClick = session::toggleAudio)
        }
        Box(Modifier.weight(1f)) { CardAction("退出远控", danger = true, onClick = exit) }
        Box(Modifier.weight(1f)) { CardAction("旋转屏幕") { dismiss(); rotate() } }
    }
    if (session.audioError.isNotEmpty()) Text(session.audioError, color = palette.error)
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        Box(Modifier.weight(1f)) {
            CardAction("显示与画质") {
                session.page = SettingsPage.QUALITY
                session.client.getDisplayState()
            }
        }
        Box(Modifier.weight(1f)) {
            CardAction("网络状态") { session.page = SettingsPage.NETWORK }
        }
    }
    if (session.owner != null) {
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            Box(Modifier.weight(1f)) {
                CardAction(if (session.watch) "恢复控制" else "仅观看", onClick = session::toggleWatch)
            }
            Box(Modifier.weight(1f)) {
                CardAction("重置缩放", session.zoom > 1.01f) { session.viewer.resetZoom(); dismiss() }
            }
        }
    }
    if (session.owner == null) {
        Text("本次连接未请求控制权限。要操作电脑，请退出后选择「进入桌面」。", color = palette.onSurfaceVariant)
        return
    }
    if (!session.watch) {
        HorizontalDivider(color = palette.outline)
        Text("系统快捷操作", color = palette.secondary, style = MaterialTheme.typography.titleMedium)
        for (line in SystemAction.entries.chunked(2)) {
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                for (action in line) {
                    Box(Modifier.weight(1f)) {
                        CardAction(action.label, enabled = state.systemActionsReady, danger = action == SystemAction.LOCK,
                            shortcut = action.combo) { session.owner.systemAction(action) }
                    }
                }
            }
        }
    }
    HorizontalDivider(color = palette.outline)
    val prefs = session.prefs
    Row(Modifier.fillMaxWidth().clip(chip).background(Color(0xFF243351)).padding(3.dp)) {
        for (mode in InputMode.entries) {
            Box(Modifier.weight(1f).clip(chip).background(if (mode == prefs.mode) palette.primary else Color.Transparent)
                .clickable { session.configure(mode = mode) }.height(42.dp), contentAlignment = Alignment.Center) {
                Text(if (mode == InputMode.POINTER) "鼠标指针" else "屏触控", fontSize = 14.sp)
            }
        }
    }
    if (prefs.mode == InputMode.POINTER) {
        Setting("显示悬浮鼠标键", prefs.floating) { session.configure(floating = it) }
        Setting(if (prefs.onLeft) "滚轮在左侧" else "滚轮在右侧", prefs.onLeft) { session.configure(left = it) }
    }
    CardAction("操控指南") { session.open(Panel.GUIDE) }
}

@Composable
private fun LockConfirmation(owner: ControlCoordinator) {
    // A separate Android window would take focus away from the secure viewer and end the session.
    BackHandler(onBack = owner::cancelLock)
    Surface(Modifier.fillMaxSize().semantics { dialog() }, color = Color.Black.copy(alpha = .55f)) {
        Box(Modifier.padding(16.dp), contentAlignment = Alignment.Center) {
            Surface(Modifier.widthIn(max = 360.dp), shape = RoundedCornerShape(20.dp)) {
                Column(Modifier.verticalScroll(rememberScrollState()).padding(20.dp),
                    verticalArrangement = Arrangement.spacedBy(12.dp)) {
                    Text("锁定电脑", style = MaterialTheme.typography.titleLarge)
                    Text("确定锁定被控电脑？锁定后移动端控制将暂停。")
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                        TextButton(onClick = owner::cancelLock) { Text("取消", color = palette.secondary) }
                        TextButton(onClick = owner::confirmLock) { Text("确认锁定", color = palette.error) }
                    }
                }
            }
        }
    }
}

@Composable
internal fun CardAction(
    label: String, enabled: Boolean = true, danger: Boolean = false, shortcut: String? = null, onClick: () -> Unit,
) {
    Box(Modifier.fillMaxWidth().clip(chip).background(Color.White.copy(alpha = .08f))
        .clickable(enabled = enabled, onClick = onClick).heightIn(min = 46.dp).padding(horizontal = 4.dp),
        contentAlignment = Alignment.Center) {
        Column(horizontalAlignment = Alignment.CenterHorizontally) {
            Text(label, fontSize = 14.sp, color = when {
                !enabled -> palette.outline
                danger -> palette.error
                else -> Color.White
            })
            if (shortcut != null) Text(shortcut, style = MaterialTheme.typography.labelSmall,
                color = if (enabled) palette.onSurfaceVariant else palette.outline)
        }
    }
}

@Composable
internal fun Setting(label: String, checked: Boolean, onChange: (Boolean) -> Unit) {
    Row(Modifier.fillMaxWidth().clickable { onChange(!checked) }, verticalAlignment = Alignment.CenterVertically) {
        Text(label, Modifier.weight(1f), fontSize = 14.sp)
        Switch(checked, onCheckedChange = null)
    }
}

@Composable
private fun GestureGuide(session: DesktopSession, done: () -> Unit) {
    var page by remember { mutableIntStateOf(0) }
    val direct = session.prefs.mode == InputMode.DIRECT
    val steps = listOf(
        if (direct) "屏触控" to "轻点目标即可单击。按住并移动可拖动，抬手松开。"
        else "鼠标指针" to "滑动移动指针，轻点单击，连点两次双击。按住左键再用另一指移动，或双击后按住拖动。",
        "滚动与缩放" to "双指平移滚动，双指轻点右击。张开双指放大，捏合时可平移画面。点「重置缩放」恢复全景。",
        "随手操作" to "长按右击。拖动 ≡ 调整入口位置，点开可用键盘或切换操控模式。指针模式下，拉动侧边滚轮可持续滚动。",
    )
    Text("操控指南   ${page + 1} / 3", color = palette.secondary, fontSize = 13.sp)
    Text(steps[page].first, style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.SemiBold)
    Text(steps[page].second, color = palette.onSurfaceVariant, lineHeight = 23.sp)
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
        TextButton(onClick = done) { Text("跳过", color = palette.secondary) }
        Button(onClick = { if (page == 2) done() else page++ }) { Text(if (page == 2) "知道了" else "下一步") }
    }
}

@Composable
private fun NetworkHud(stats: SessionStats, model: ViewerModel) {
    val network = stats.network
    val text = buildString {
        append("${stats.duration}  ${network?.transportPath.orUnknown()}")
        if (model.vpnBypassed) append(" · VPN 绕行")
        append("\n${stats.resolution}  ${stats.fps} fps  ${stats.rxMbps.decimal()} Mbps")
        append("\nRTT ${stats.rttMs ?: "—"} ms  丢包 ${network?.lossPct.decimal()}%")
        append("\n${network?.capturePath.orUnknown()}  ${stats.codec}")
        if (model.fps == 30) append("  温控上限 30")
    }
    Text(text, Modifier.background(Color(0xB5091224), chip).padding(8.dp), color = Color.White,
        fontFamily = FontFamily.Monospace, fontSize = 11.sp, lineHeight = 15.sp)
}

private fun String?.orUnknown() = this?.takeIf { it.isNotBlank() } ?: "—"
private fun Double?.decimal() = this?.let { String.format(Locale.ROOT, "%.2f", it) } ?: "—"
private fun Int?.cap(unit: String) = when (this) {
    null -> "—"
    0 -> "自动"
    else -> "$this $unit"
}

@Composable
private fun NetworkSettings(session: DesktopSession, s: SessionStats, model: ViewerModel) {
    val n = s.network
    Setting("常驻显示网络状态", session.prefs.hud, session.prefs::saveHud)
    if (n == null) Text("正在等待网络采样…", color = palette.onSurfaceVariant)
    val sound = when {
        session.audioError.isNotEmpty() -> "播放不可用"
        n == null -> "—"
        !n.audioEnabled -> "未启用"
        n.audioMuted -> "静音"
        n.audioActive -> "Opus · 播放中"
        else -> "已启用 · 等待音轨"
    }
    val metrics = listOf(
        "连接时长" to s.duration, "传输路径" to n?.transportPath.orUnknown(),
        "本机网络" to if (model.vpnBypassed) "Wi-Fi · VPN 绕行" else model.network,
        "接收码率" to "${s.rxMbps.decimal()} Mbps", "往返延迟" to "${s.rttMs ?: "—"} ms",
        "丢包率" to "${n?.lossPct.decimal()}%", "接收帧率" to "${n?.rxFps.decimal()} fps",
        "实际呈现" to "${s.fps} fps", "编码分辨率" to s.resolution,
        "画面帧龄" to "${s.ageMs ?: "—"} ms", "接收至解码" to "${s.decodeMs ?: "—"} ms",
        "目标码率" to n?.targetBitrateMbps.cap("Mbps"), "请求帧率" to n?.requestedFpsCap.cap("fps"),
        "生效上限" to "${n?.effectiveFpsCap?.takeIf { it > 0 } ?: "—"} fps",
        "分辨率上限" to "${n?.maxFpsForRes?.takeIf { it > 0 } ?: "—"} fps",
        "温控与电源上限" to "${model.fps} fps", "采集路径" to n?.capturePath.orUnknown(),
        "视频编码" to s.codec, "H.264 级别" to (n?.h264Level?.takeIf { it > 0 }?.let { "${it / 10}.${it % 10}" } ?: "—"),
        "声音" to sound,
    )
    metrics.forEach { (label, value) ->
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
            Text(label, color = palette.onSurfaceVariant, fontSize = 13.sp)
            Text(value, fontSize = 13.sp, fontFamily = FontFamily.Monospace)
        }
    }
}

@Composable
internal fun <T> Choices(
    choices: List<Pair<T, String>>, selected: T, columns: Int = 2,
    enabled: (T) -> Boolean = { true }, onSelect: (T) -> Unit,
) {
    for (line in choices.chunked(columns)) {
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            for ((value, label) in line) {
                val available = enabled(value)
                val chosen = selected == value
                Box(Modifier.weight(1f).clip(chip)
                    .background(if (chosen) palette.primary else Color.White.copy(alpha = .08f))
                    .clickable(enabled = available) { onSelect(value) }
                    .heightIn(min = 42.dp).padding(4.dp), contentAlignment = Alignment.Center) {
                    Text(label, fontSize = 13.sp, color = if (available) Color.White else palette.outline)
                }
            }
            repeat(columns - line.size) { Spacer(Modifier.weight(1f)) }
        }
    }
}

private val presets = listOf(0 to "自动 推荐", 8 to "高清 8M", 14 to "超清 14M", 30 to "原画 30M")

@Composable
private fun QualitySettings(session: DesktopSession, stats: SessionStats, budget: Int) {
    Text("帧率", color = palette.secondary)
    Choices(listOf(0 to "自动", 30 to "30 帧", 60 to "60 帧"), session.selectedFps, 3) {
        session.selectFps(it, budget)
    }
    if (budget == 30) Text("当前温控与电源预算最高 30 帧", style = MaterialTheme.typography.bodySmall,
        color = palette.onSurfaceVariant)
    if (session.negotiatedFps in 1..59) Text("本次连接协商上限 ${session.negotiatedFps} 帧",
        style = MaterialTheme.typography.bodySmall, color = palette.onSurfaceVariant)
    HorizontalDivider(color = palette.outline)
    var custom by remember { mutableStateOf(presets.none { it.first == session.bitrate }) }
    var slider by remember(session.bitrate) { mutableFloatStateOf(session.bitrate.takeIf { it > 0 }?.toFloat() ?: 8f) }
    Choices(listOf(false to "预设画质", true to "自定义码率"), custom) {
        custom = it
        if (it && session.bitrate == 0) session.selectBitrate(slider.roundToInt())
    }
    if (custom) {
        Text("${slider.roundToInt()} Mbps", color = palette.secondary, style = MaterialTheme.typography.titleMedium)
        Slider(value = slider, onValueChange = { slider = it }, valueRange = 2f..100f, steps = 97,
            onValueChangeFinished = { session.selectBitrate(slider.roundToInt()) })
    } else Choices(presets, session.bitrate, onSelect = session::selectBitrate)
    val estimate = trafficPerMinute(if (custom) slider.roundToInt() else session.bitrate, stats.rxMbps)
    Text("预估消耗：${estimate?.roundToInt() ?: "—"} MB/分钟" + if (session.bitrate == 0) "（实测）" else "",
        color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodySmall)
    if (session.mediaError.isNotEmpty()) Text(session.mediaError, color = palette.error)
    if (session.owner != null) SuperScreenPanel(session.display)
}
