package landremote

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.horizontalScroll
import androidx.compose.runtime.getValue
import androidx.compose.runtime.setValue
import androidx.compose.runtime.remember
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.key
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView

internal data class ViewerModel(
    val peer: String = "",
    val mode: SessionMode = SessionMode.READ_ONLY,
    val control: ControlUi = ControlUi(),
    val active: Boolean = false,
    val foreground: Boolean = false,
    val surfaceReady: Boolean = false,
    val network: String = "等待 Wi-Fi 连接",
    val wifi: Boolean = false,
    val fps: Int = 30,
    val notice: String = ""
) {
    val canConnect get() = ControllerBinding.factory != null && foreground && surfaceReady &&
        wifi && fps > 0 && !active && peer.isNotBlank()
}

internal val palette = darkColorScheme(
    primary = Color(0xFF0037C4), onPrimary = Color.White,
    secondary = Color(0xFF98B8FF), background = Color(0xFF080E1B),
    surface = Color(0xFF10182D), onBackground = Color(0xFFF4F7FF), onSurface = Color(0xFFF4F7FF),
    onSurfaceVariant = Color(0xFFAEBBD5), outline = Color(0xFF647595),
    error = Color(0xFFFF9299), errorContainer = Color(0xFF3B2025),
)
private val colors = palette

@Composable
internal fun ControllerScreen(
    viewer: ViewerSurface,
    model: ViewerModel,
    onPeer: (String) -> Unit,
    onConnect: () -> Unit,
    onDisconnect: () -> Unit
) {
    BackHandler(enabled = model.active, onBack = onDisconnect)
    MaterialTheme(colorScheme = colors) {
        Column(Modifier.fillMaxSize().background(colors.background).windowInsetsPadding(WindowInsets.safeContent)) {
            ActionBar(model, onDisconnect)
            Box(Modifier.fillMaxWidth().weight(1f), contentAlignment = Alignment.Center) {
                AndroidView(factory = { viewer }, modifier = Modifier.fillMaxSize())
                if (!model.active) {
                    ConnectPanel(model, onPeer, onConnect)
                } else if (model.notice.isNotEmpty()) {
                    Text(model.notice, color = colors.onBackground)
                }
            }
        }
    }
}

@Composable
internal fun ActionBar(model: ViewerModel, disconnect: () -> Unit) {
    Row(Modifier.fillMaxWidth().background(colors.surface).heightIn(min = 52.dp).padding(horizontal = 12.dp),
        horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
        if (model.active && model.mode == SessionMode.CONTROL_DESKTOP) {
            Text(model.control.status, Modifier.weight(1f), color = colors.secondary,
                style = MaterialTheme.typography.bodyMedium, maxLines = 2, overflow = TextOverflow.Ellipsis)
        } else {
            Text("LandRemote", Modifier.weight(1f), color = colors.onSurface,
                fontWeight = FontWeight.SemiBold, style = MaterialTheme.typography.titleMedium)
            if (model.active || ControllerBinding.factory == null) {
                Text("只读观察", color = colors.secondary, style = MaterialTheme.typography.labelLarge,
                    modifier = Modifier.background(Color(0xFF192D58), RoundedCornerShape(50))
                        .padding(horizontal = 12.dp, vertical = 6.dp))
            }
        }
        if (model.active) {
            TextButton(onClick = disconnect, modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp)) {
                Text("断开", color = colors.error)
            }
        }
    }
}

@Composable
internal fun ModeSelector(mode: SessionMode, select: (SessionMode) -> Unit) {
    Row(Modifier.fillMaxWidth().padding(vertical = 8.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        for (choice in SessionMode.entries) {
            val current = choice == mode
            Button(onClick = { select(choice) },
                modifier = Modifier.weight(1f).heightIn(min = 48.dp).semantics { selected = current },
                colors = ButtonDefaults.buttonColors(
                    containerColor = if (current) colors.primary else colors.surface,
                    contentColor = if (current) Color.White else colors.onSurfaceVariant,
                ), shape = RoundedCornerShape(10.dp)) {
                Text(if (choice == SessionMode.READ_ONLY) "只读观察" else "触控控制")
            }
        }
    }
    if (mode == SessionMode.CONTROL_DESKTOP) {
        Text("仅允许控制普通桌面。锁屏、登录界面和安全提示期间将自动停止控制。",
            color = colors.secondary, style = MaterialTheme.typography.bodyMedium)
    }
}

@Composable
private fun Tool(label: String, enabled: Boolean, selected: Boolean = false, action: () -> Unit) {
    Button(onClick = action, enabled = enabled, shape = RoundedCornerShape(9.dp),
        modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp),
        contentPadding = PaddingValues(horizontal = 12.dp),
        colors = ButtonDefaults.buttonColors(containerColor = if (selected) colors.primary else Color(0xFF20355E))) {
        Text(label, maxLines = 1)
    }
}

@Composable
internal fun ControlBar(state: ControlUi, owner: ControlCoordinator) {
    var expanded by remember(owner) { mutableStateOf(false) }
    val editor = state.editor
    if (editor != null) {
        key(editor) {
            AndroidView(factory = { EditorBar(it, editor, owner::closeEditor, owner::send) },
                modifier = Modifier.fillMaxWidth(), update = { it.allowSend(state.inputReady) })
        }
        return
    }
    val enabled = state.inputReady && !state.textBusy
    val strip = Modifier.fillMaxWidth().background(colors.surface)
        .horizontalScroll(rememberScrollState()).padding(6.dp)
    if (expanded) {
        Row(Modifier.fillMaxWidth().background(colors.surface).horizontalScroll(rememberScrollState())
            .padding(6.dp), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            for (label in ShortcutBar.modifierNames + ShortcutBar.items.map { it.command }) {
                Tool(label, enabled, label in state.armedKeys) { owner.shortcut(label) }
            }
        }
    }
    Row(strip, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        val pointer = enabled && state.positioned
        if (enabled && !state.positioned) {
            Text("轻触定位", Modifier.align(Alignment.CenterVertically).padding(horizontal = 4.dp),
                color = colors.secondary, style = MaterialTheme.typography.labelMedium)
        }
        Tool("左键", pointer && !state.dragArmed) { owner.click(1) }
        Tool("右键", pointer && !state.dragArmed) { owner.click(2) }
        Tool("拖动", pointer, state.dragArmed) { owner.armDrag() }
        Tool("快捷键", enabled, expanded) {
            if (expanded) owner.cancel()
            expanded = !expanded
        }
        Tool("文字", state.textEnabled && !state.dragArmed) { owner.openEditor() }
        Tool("取消", state.inputReady) { owner.cancel() }
    }
}

@Composable
private fun ConnectPanel(model: ViewerModel, onPeer: (String) -> Unit, connect: () -> Unit) {
    val focus = LocalFocusManager.current
    BoxWithConstraints(
        Modifier.fillMaxSize().background(colors.background).padding(horizontal = 20.dp),
        contentAlignment = Alignment.Center
    ) {
        val wide = maxWidth >= 640.dp
        Column(
            Modifier.widthIn(max = if (wide) 620.dp else 400.dp).fillMaxWidth()
                .verticalScroll(rememberScrollState()).padding(vertical = 16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp)
        ) {
            Text("查看已配对的电脑", style = MaterialTheme.typography.headlineSmall, color = colors.onBackground)
            val hint = when {
                ControllerBinding.factory == null -> "离线版本 · 未加载原生控制器"
                model.fps == 0 -> "机身温度较高，请稍候冷却后再连接"
                !model.wifi -> model.network + " · 请先连接 Wi-Fi"
                else -> model.network + " · H.264 硬件解码 · 最高 " + model.fps + " fps"
            }
            Text(hint, style = MaterialTheme.typography.bodyMedium, color = colors.onSurfaceVariant)
            val field: @Composable (Modifier) -> Unit = { modifier ->
                OutlinedTextField(
                    value = model.peer,
                    onValueChange = { value ->
                        if (value.length <= 256 && value.none { it.isISOControl() }) onPeer(value)
                    },
                    label = { Text("已配对设备 ID") },
                    enabled = ControllerBinding.factory != null,
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done),
                    modifier = modifier.heightIn(min = 56.dp)
                )
            }
            val submit: @Composable (Modifier) -> Unit = { modifier ->
                Button(
                    onClick = { focus.clearFocus(force = true); connect() },
                    enabled = model.canConnect, shape = RoundedCornerShape(10.dp),
                    modifier = modifier.heightIn(min = 52.dp)
                ) {
                    Text("只读连接")
                }
            }
            if (wide) {
                Row(horizontalArrangement = Arrangement.spacedBy(12.dp), verticalAlignment = Alignment.Bottom) {
                    field(Modifier.weight(1f))
                    submit(Modifier.widthIn(min = 144.dp))
                }
            } else {
                field(Modifier.fillMaxWidth())
                submit(Modifier.fillMaxWidth())
            }
            if (model.notice.isNotEmpty()) {
                Text(model.notice, style = MaterialTheme.typography.bodyMedium, color = colors.onSurface,
                    maxLines = 3, overflow = TextOverflow.Ellipsis)
            }
        }
    }
}
