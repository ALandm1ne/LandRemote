package landremote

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
                session.owner == null -> "仅观看"
                session.watch -> "仅观看 · 已暂停输入"
                state.status == UNKNOWN_TEXT -> UNKNOWN_TEXT
                !state.inputReady && session.panel == Panel.NONE -> state.status
                else -> ""
            }
            if (badge.isNotEmpty()) Text(badge, color = palette.secondary, fontSize = 12.sp,
                modifier = Modifier.background(glass, chip).padding(horizontal = 10.dp, vertical = 5.dp))
            if (session.hud) NetworkHud(session.viewer, model)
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
        if (session.panel == Panel.ACTIONS || session.panel == Panel.GUIDE) {
            BoxWithConstraints(Modifier.fillMaxSize()) {
                val wide = maxWidth > maxHeight
                val guide = session.panel == Panel.GUIDE
                val dismiss = { session.open(Panel.NONE) }
                Box(Modifier.fillMaxSize().background(Color.Black.copy(alpha = .24f)).clickable(onClick = dismiss))
                val panel = when {
                    guide -> Modifier.align(Alignment.Center).padding(16.dp).widthIn(max = 390.dp)
                    wide -> Modifier.align(Alignment.CenterEnd).width((maxWidth / 3).coerceAtLeast(268.dp)).fillMaxHeight()
                    else -> Modifier.align(Alignment.BottomCenter).fillMaxWidth().heightIn(max = maxHeight * .74f)
                }
                Surface(panel, color = Color(0xEF101A2F), contentColor = Color.White, shape = RoundedCornerShape(20.dp)) {
                    Column(Modifier.verticalScroll(rememberScrollState()).padding(14.dp),
                        verticalArrangement = Arrangement.spacedBy(10.dp)) {
                        if (guide) GestureGuide(session, dismiss) else Actions(session, rotate, exit, dismiss)
                    }
                }
            }
        }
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
private fun Actions(session: DesktopSession, rotate: () -> Unit, exit: () -> Unit, dismiss: () -> Unit) {
    Row(verticalAlignment = Alignment.CenterVertically) {
        Text(if (session.watch) "仅观看" else "普通桌面", Modifier.weight(1f),
            style = MaterialTheme.typography.titleMedium, color = palette.secondary)
        TextButton(onClick = dismiss) { Text("收起", color = Color.White) }
    }
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        Box(Modifier.weight(1f)) { CardAction("退出远控", danger = true, onClick = exit) }
        Box(Modifier.weight(1f)) { CardAction("旋转屏幕") { dismiss(); rotate() } }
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
    Setting("网络 HUD", session.hud) { session.hud = it }
    if (session.owner == null) {
        Text("本次连接未请求控制权限。要操作电脑，请退出后选择「进入桌面」。", color = palette.onSurfaceVariant)
        return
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
private fun CardAction(label: String, enabled: Boolean = true, danger: Boolean = false, onClick: () -> Unit) {
    Box(Modifier.fillMaxWidth().clip(chip).background(Color.White.copy(alpha = .08f))
        .clickable(enabled = enabled, onClick = onClick).heightIn(min = 46.dp).padding(horizontal = 4.dp),
        contentAlignment = Alignment.Center) {
        Text(label, fontSize = 14.sp, color = when {
            !enabled -> palette.outline
            danger -> palette.error
            else -> Color.White
        })
    }
}

@Composable
private fun Setting(label: String, checked: Boolean, onChange: (Boolean) -> Unit) {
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
private fun NetworkHud(viewer: ViewerSurface, model: ViewerModel) {
    val stats by produceState(viewer.snapshot(), viewer) {
        while (true) {
            delay(500)
            value = viewer.snapshot()
        }
    }
    val s = stats
    val duration = String.format(Locale.ROOT, "%02d:%02d:%02d", s.seconds / 3600, s.seconds / 60 % 60, s.seconds % 60)
    val route = if (model.vpnBypassed) "VPN 绕行" else "Wi-Fi"
    val text = buildString {
        append("$duration  $route\n")
        append("H.264  ${s.width}×${s.height}  ${s.fps} fps\n")
        append("帧龄 ${s.ageMs ?: "—"} ms  解码 ${s.decodeMs ?: "—"} ms\n")
        append("温控上限 ${model.fps} fps")
        s.transport?.let { sample ->
            sample.rttMs?.let { append("\nRTT $it ms") }
            sample.mbps?.let { append("  $it Mbps") }
            sample.lossPercent?.let { append("  丢包 $it%") }
        }
    }
    Text(text, Modifier.background(Color(0xB5091224), chip).padding(8.dp), color = Color.White,
        fontFamily = FontFamily.Monospace, fontSize = 11.sp, lineHeight = 15.sp)
}
