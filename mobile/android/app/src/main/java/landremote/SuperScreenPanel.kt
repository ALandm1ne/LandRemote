package landremote

import android.graphics.Point
import android.os.Build
import android.view.View
import android.view.WindowManager
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalLayoutDirection
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import kotlinx.coroutines.delay

internal data class ScreenPixels(val width: Int, val height: Int, val insets: MobileSafeArea = MobileSafeArea())

internal enum class Resolution(val label: String, val pixels: ScreenPixels? = null) {
    PHONE("跟随当前显示屏"), HOST("跟随被控端"),
    HD("1920×1080", ScreenPixels(1920, 1080)), WUXGA("1920×1200", ScreenPixels(1920, 1200)),
    QHD("2560×1440", ScreenPixels(2560, 1440)), UHD("3840×2160", ScreenPixels(3840, 2160)),
}

internal data class ScreenChoice(
    val resolution: Resolution = Resolution.PHONE, val orientation: String = "follow",
    val dpi: Int = 0, val avoid: Boolean = false,
) {
    fun request(phone: ScreenPixels, host: ScreenPixels?, remember: Boolean?): SuperScreenRequest {
        val base = when (resolution) {
            Resolution.PHONE -> phone
            Resolution.HOST -> requireNotNull(host)
            else -> requireNotNull(resolution.pixels)
        }
        val portrait = when (orientation) {
            "portrait" -> true
            "landscape" -> false
            else -> phone.height > phone.width
        }
        val long = maxOf(base.width, base.height)
        val short = minOf(base.width, base.height)
        val area = phone.insets
        // Rotate the four native margins with a forced orientation. Go performs
        // the only subtraction, even if the visible Android viewport is inset.
        val margins = when {
            !avoid -> null
            portrait == (phone.height > phone.width) -> area
            portrait -> MobileSafeArea(area.bottom, area.left, area.top, area.right)
            else -> MobileSafeArea(area.top, area.right, area.bottom, area.left)
        }
        return SuperScreenRequest(width = if (portrait) short else long, height = if (portrait) long else short,
            dpi = dpi, orientation = orientation, cutoutAvoidance = avoid, mobileSafeArea = margins, remember = remember)
    }
}

@Suppress("DEPRECATION")
private fun screenPixels(view: View): ScreenPixels {
    val manager = checkNotNull(view.context.getSystemService(WindowManager::class.java))
    val size = if (Build.VERSION.SDK_INT >= 30) {
        val bounds = manager.currentWindowMetrics.bounds
        Point(bounds.width(), bounds.height())
    } else Point().also { manager.defaultDisplay.getRealSize(it) }
    val area = if (Build.VERSION.SDK_INT >= 28) {
        view.rootWindowInsets?.displayCutout?.let {
            MobileSafeArea(it.safeInsetLeft, it.safeInsetTop, it.safeInsetRight, it.safeInsetBottom)
        }
    } else null
    return ScreenPixels(size.x, size.y, area ?: MobileSafeArea())
}

/** Lives for the session even with the drawer closed. No IME, drawer or
 * SurfaceView bounds participate in the requested native pixel dimensions. */
@Composable
internal fun ObserveScreen(state: SuperScreenState) {
    val view = LocalView.current
    val config = LocalConfiguration.current
    val cutout = WindowInsets.displayCutout
    val density = LocalDensity.current
    val direction = LocalLayoutDirection.current
    val margins = MobileSafeArea(cutout.getLeft(density, direction), cutout.getTop(density),
        cutout.getRight(density, direction), cutout.getBottom(density))
    LaunchedEffect(state, config.orientation, config.screenWidthDp, config.screenHeightDp, margins) {
        delay(300)
        state.layout(screenPixels(view))
    }
}

/** Main-thread selection. The host reports actual orientation, not whether
 * Follow was chosen. Keep that distinction across updates and remembered entry. */
internal class SuperScreenState(
    private var saved: ScreenChoice?, private val persist: (ScreenChoice?) -> Unit,
    private val submit: (SuperScreenRequest) -> Unit, private val restoreDisplay: () -> Unit,
    private val pause: (pending: Boolean, rejected: Boolean) -> Unit,
) {
    var snapshot by mutableStateOf<DisplayStateSnapshot?>(null)
        private set
    var confirming by mutableStateOf(false)
    var phone by mutableStateOf<ScreenPixels?>(null)
        private set
    var host by mutableStateOf<ScreenPixels?>(null)
        private set
    var choice by mutableStateOf(ScreenChoice())
        private set
    var error by mutableStateOf("")
        private set
    private var pending by mutableStateOf<ScreenChoice?>(null)
    private var restoring by mutableStateOf(false)
    private var settledActive = false
    private var confirmed = false
    private var lastLayout: ScreenPixels? = null
    val switching get() = pending != null || restoring || snapshot?.switching == true

    fun layout(screen: ScreenPixels) {
        if (phone != screen) lastLayout = null
        phone = screen
        followIfNeeded()
    }

    fun update(next: DisplayStateSnapshot) {
        snapshot = next
        if (!next.superScreenActive && next.currentWidth > 0 && next.currentHeight > 0) {
            host = ScreenPixels(next.currentWidth, next.currentHeight)
        }
        if (!next.available || !next.sudovdaInstalled || next.switching) confirming = false
        if (next.switching) {
            pause(true, false)
            return
        }
        if (next.lastError == null && (pending != null || restoring)) error = ""
        val wasActive = settledActive
        settledActive = next.superScreenActive
        val requested = pending
        pending = null
        restoring = false
        if (next.lastError != null) failed(next.lastError) else pause(false, false)
        if (!next.superScreenActive) {
            if (wasActive && !next.remembered) save(null)
            confirmed = false
            choice = ScreenChoice()
            lastLayout = null
            return
        }
        if (requested != null && (next.lastError == null || next.lastError == "store_error")) {
            choice = requested
            confirmed = true
        } else if (!wasActive && next.remembered) {
            choice = saved ?: ScreenChoice()
        }
        choice = choice.copy(dpi = next.userPinnedDpi, avoid = next.cutoutAvoidance)
        save(choice.takeIf { next.remembered })
        followIfNeeded()
    }

    private fun save(value: ScreenChoice?) {
        if (saved == value) return
        saved = value
        persist(value)
    }

    private fun followIfNeeded() {
        val size = phone ?: return
        val current = snapshot ?: return
        if (switching || !current.superScreenActive || !current.available || !current.sudovdaInstalled ||
            !confirmed && !current.remembered || choice.orientation != "follow" || size == lastLayout) return
        lastLayout = size
        if (choice.resolution == Resolution.HOST && host == null) return
        val mode = choice.request(size, host, null)
        val a = mode.mobileSafeArea ?: MobileSafeArea()
        if (mode.width - a.left - a.right != current.currentWidth ||
            mode.height - a.top - a.bottom != current.currentHeight || a != current.mobileSafeArea) {
            apply(choice)
        }
    }

    fun enter() {
        confirming = true
    }

    fun apply(next: ScreenChoice, remember: Boolean? = null) {
        val size = phone ?: return
        val state = snapshot ?: return
        if (switching || !state.available || !state.sudovdaInstalled) return
        if (!state.superScreenActive && !confirming) return
        confirming = false
        error = ""
        lastLayout = size
        try {
            val mode = next.request(size, host, remember ?: true.takeIf { state.remembered })
            pending = next
            pause(true, false)
            submit(mode)
        } catch (_: IllegalArgumentException) {
            failed("invalid_request")
        }
    }

    fun restore() {
        if (switching || snapshot?.superScreenActive != true) return
        error = ""
        restoring = true
        pause(true, false)
        restoreDisplay()
    }

    fun failed(code: String) {
        pending = null
        restoring = false
        pause(switching, code != "store_error")
        error = when (code) {
            "busy" -> "被控端正在切换，请稍后重试。"
            "display_unavailable" -> "显示控制暂不可用，仍可使用原桌面。"
            "store_error" -> "未能保存此设备的显示设置。"
            "invalid_request" -> "此尺寸或缩放不受支持，请选择其他分辨率或关闭避开挖孔。"
            else -> "切换未完成，请检查被控端的显示设置。"
        }
    }
}

@Composable
internal fun SuperScreenConfirmation(state: SuperScreenState) {
    var rememberDevice by remember(state) { mutableStateOf(false) }
    var initial by remember(state) { mutableStateOf(ScreenChoice()) }
    Surface(Modifier.fillMaxSize(), color = Color.Black.copy(alpha = .55f)) {
        Box(Modifier.padding(16.dp), contentAlignment = Alignment.Center) {
            Surface(Modifier.widthIn(max = 390.dp), shape = RoundedCornerShape(20.dp)) {
                Column(Modifier.verticalScroll(rememberScrollState()).padding(20.dp),
                    verticalArrangement = Arrangement.spacedBy(12.dp)) {
                    Text("开启超级屏？", style = MaterialTheme.typography.titleLarge)
                    Text("Windows 将切换到虚拟显示屏，暂时停用物理屏幕。退出超级屏或断开连接时，Windows 会自动恢复物理屏幕。")
                    val size = state.phone
                    val needsPreset = size != null && (!fitsVideoDimensions(size.width, size.height, 3840, 2160) ||
                        size.width < 640 || size.height < 480)
                    if (needsPreset) {
                        Text("本机尺寸超出支持范围，请选择初始分辨率。", color = palette.onSurfaceVariant)
                        Choices(Resolution.entries.drop(2).map { it to it.label }, initial.resolution) {
                            initial = initial.copy(resolution = it)
                        }
                    }
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Checkbox(rememberDevice, { rememberDevice = it })
                        Text("记住此设备设置")
                    }
                    Text("勾选后，下次进入这台电脑的桌面将自动开启。仅观看时不会切换。", color = palette.onSurfaceVariant,
                        style = MaterialTheme.typography.bodySmall)
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                        TextButton(onClick = { state.confirming = false }) { Text("取消", color = palette.secondary) }
                        Button(onClick = { state.apply(initial, rememberDevice) },
                            enabled = size != null && (!needsPreset || initial.resolution != Resolution.PHONE)) {
                            Text("开启超级屏")
                        }
                    }
                }
            }
        }
    }
}

private val orientations = listOf("landscape" to "横向", "portrait" to "竖向", "follow" to "跟随本机方向")

@Composable
internal fun SuperScreenPanel(state: SuperScreenState) {
    Surface(Modifier.fillMaxWidth(), color = Color(0xFF1B2942), shape = RoundedCornerShape(14.dp)) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            val d = state.snapshot
            val busy = state.switching
            Text("超级屏", color = palette.secondary, style = MaterialTheme.typography.titleMedium)
            if (state.error.isNotEmpty()) Text(state.error, color = palette.error, fontSize = 13.sp)
            if (busy) Text("正在切换显示模式…", color = palette.secondary, fontSize = 13.sp)
            when {
                d == null -> Text("正在查询显示状态…")
                !d.available || !d.sudovdaInstalled -> Text(
                    if (!d.sudovdaInstalled) "被控端未安装虚拟屏驱动 SudoVDA，当前使用原桌面。"
                    else "被控端显示控制暂不可用，请检查 Windows 的 SudoVDA 虚拟屏驱动和解锁状态。仍可使用原桌面。",
                    color = palette.onSurfaceVariant, fontSize = 13.sp)
                !d.superScreenActive -> CardAction("开启超级屏", !busy && state.phone != null, onClick = state::enter)
                else -> {
                    val choice = state.choice
                    Text("${d.currentWidth}×${d.currentHeight} · ${d.currentHz} Hz · " +
                        if (d.orientation == "portrait") "竖向" else "横向")
                    if (d.encodedWidth > 0 && d.encodedHeight > 0 &&
                        (d.encodedWidth != d.currentWidth || d.encodedHeight != d.currentHeight)) {
                        Text("编码 ${d.encodedWidth}×${d.encodedHeight}", color = palette.onSurfaceVariant)
                    }
                    if (d.remembered) Text("已记住此设备设置", color = palette.secondary, fontSize = 12.sp)
                    Text("分辨率", fontSize = 13.sp)
                    Choices(Resolution.entries.map { it to it.label }, choice.resolution,
                        enabled = { !busy && (it != Resolution.HOST || state.host != null) }) {
                        val host = state.host
                        val orientation = if (it != Resolution.HOST || host == null) choice.orientation
                            else if (host.height > host.width) "portrait" else "landscape"
                        state.apply(choice.copy(resolution = it, orientation = orientation))
                    }
                    Text("DPI 缩放 · 当前 ${d.currentDpi}% · 已选 " +
                        if (d.userPinnedDpi == 0) "推荐" else "${d.userPinnedDpi}%", fontSize = 13.sp)
                    val scales = listOf(0 to "推荐 (${d.recommendedDpi}%)") +
                        listOf(100, 125, 150, 175, 200).map { it to "$it%" }
                    Choices(scales, choice.dpi, enabled = {
                        !busy && (it == 0 || d.dpiOptions.isEmpty() || it in d.dpiOptions)
                    }) { state.apply(choice.copy(dpi = it)) }
                    Text("方向", fontSize = 13.sp)
                    Choices(orientations, choice.orientation, enabled = { !busy }) {
                        state.apply(choice.copy(orientation = it))
                    }
                    Setting("自适应防遮挡（避开挖孔）", choice.avoid) {
                        if (!busy) state.apply(choice.copy(avoid = it))
                    }
                    CardAction("退出超级屏", !busy, danger = true, onClick = state::restore)
                }
            }
        }
    }
}
