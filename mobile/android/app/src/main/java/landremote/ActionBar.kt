package landremote

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalFocusManager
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
    val vpnBypassed: Boolean = false,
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

/** Offline variant has no native controller. Keep the surface covered and entry disabled. */
@Composable
internal fun ControllerScreen(viewer: ViewerSurface, model: ViewerModel) {
    MaterialTheme(colorScheme = colors) {
        Column(Modifier.fillMaxSize().background(colors.background).windowInsetsPadding(WindowInsets.safeContent)) {
            ActionBar()
            Box(Modifier.fillMaxWidth().weight(1f), contentAlignment = Alignment.Center) {
                AndroidView(factory = { viewer }, modifier = Modifier.fillMaxSize())
                ConnectPanel(model, onPeer = {}, connect = {})
            }
        }
    }
}

@Composable
internal fun ActionBar() {
    Row(Modifier.fillMaxWidth().background(colors.surface).heightIn(min = 52.dp).padding(horizontal = 12.dp),
        horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
        Text("LandRemote", Modifier.weight(1f), color = colors.onSurface,
            fontWeight = FontWeight.SemiBold, style = MaterialTheme.typography.titleMedium)
        if (ControllerBinding.factory == null) {
            Text("只读观察", color = colors.secondary, style = MaterialTheme.typography.labelLarge,
                modifier = Modifier.background(Color(0xFF192D58), RoundedCornerShape(50))
                    .padding(horizontal = 12.dp, vertical = 6.dp))
        }
    }
}

@Composable
internal fun PeerActions(enabled: Boolean, controlEnabled: Boolean = enabled, connect: (SessionMode) -> Unit) {
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(10.dp)) {
        Button(onClick = { connect(SessionMode.CONTROL_DESKTOP) }, enabled = enabled && controlEnabled,
            contentPadding = PaddingValues(horizontal = 8.dp),
            modifier = Modifier.weight(1f).heightIn(min = 48.dp), shape = RoundedCornerShape(10.dp)) {
            Text("进入桌面")
        }
        OutlinedButton(onClick = { connect(SessionMode.READ_ONLY) }, enabled = enabled,
            contentPadding = PaddingValues(horizontal = 8.dp),
            modifier = Modifier.weight(1f).heightIn(min = 48.dp), shape = RoundedCornerShape(10.dp)) {
            Text("仅观看", color = if (enabled) colors.secondary else colors.onSurfaceVariant)
        }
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
