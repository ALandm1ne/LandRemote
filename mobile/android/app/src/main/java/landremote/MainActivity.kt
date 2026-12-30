package landremote

import android.content.res.Configuration
import android.content.pm.ActivityInfo
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.view.WindowManager
import android.view.KeyEvent
import androidx.activity.ComponentActivity
import androidx.activity.SystemBarStyle
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.derivedStateOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.LocalSaveableStateRegistry
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.layout.positionInWindow
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import java.util.ArrayDeque
import java.util.concurrent.Executor
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

private sealed class Form {
    object Pair : Form()
    object Signal : Form()
    class Rename(val peer: PeerRecord) : Form()
}

private val controlShape = RoundedCornerShape(7.dp)
private const val PAIR_NETWORK_DENIED = "局域网已切换或访问受限，请检查 Wi-Fi 和 VPN 限制后重新配对。"

class MainActivity : ComponentActivity(), ControllerClient.Listener {
    internal lateinit var viewer: ViewerSurface
        private set
    private lateinit var foreground: ForegroundOwner
    private lateinit var networks: NetworkObserver
    private lateinit var thermal: ThermalBudget
    private val gate = InputGate()
    private var control by mutableStateOf<ControlCoordinator?>(null)
    private var desktop by mutableStateOf<DesktopSession?>(null)
    private var viewToken = 0uL
    private var path by mutableStateOf<NetworkObserver.Path?>(null)
    @Volatile private var session: ControllerClient? = null
    private var model by mutableStateOf(ViewerModel())
    private var management by mutableStateOf<ControllerClient?>(null)
    private var directory by mutableStateOf<PeerDirectory?>(null)
    private var verification by mutableStateOf<Pairing?>(null)
    private var form by mutableStateOf<Form?>(null)
    private var locked by mutableStateOf(false)
    private val queue = ArrayDeque<Management>()
    private var currentCommand by mutableStateOf<Management?>(null)
    private var signalSummary by mutableStateOf<SignalSummary?>(null)
    private var selectedPeer by mutableStateOf<String?>(null)
    private var homeId by mutableStateOf<String?>(null)
    private var onlineExpanded by mutableStateOf(true)
    private var offlineExpanded by mutableStateOf(true)
    private var probe by mutableStateOf<ControllerClient?>(null)
    private var observedStatuses by mutableStateOf(emptyMap<String, ObservedPeerStatus>())
    private val statuses by derivedStateOf { observedStatuses.mapValues { it.value.status } }
    private var directoryRevision by mutableStateOf(0L)
    private var probeRetry by mutableStateOf(0L)
    private var probeFailures = 0

    private fun clearStatuses() {
        observedStatuses = emptyMap()
    }

    private fun applyStatuses(incoming: List<PeerStatus>) {
        val nowMs = SystemClock.elapsedRealtime()
        val wallMs = System.currentTimeMillis()
        observedStatuses = mergePeerStatuses(observedStatuses, incoming, nowMs, wallMs / 1_000L, wallMs % 1_000L)
    }

    private fun pruneStatuses() {
        observedStatuses = prunePeerStatuses(observedStatuses, SystemClock.elapsedRealtime())
    }

    private fun retryProbe() {
        probeFailures = (probeFailures + 1).coerceAtMost(3)
        probeRetry++
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        ControllerBinding.install(applicationContext)
        window.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        val darkBar = SystemBarStyle.dark(android.graphics.Color.TRANSPARENT)
        enableEdgeToEdge(statusBarStyle = darkBar, navigationBarStyle = darkBar)
        viewer = ViewerSurface(this).apply {
            onReady = { model = model.copy(surfaceReady = it) }
            onAck = { ack -> session?.acknowledge(ack) }
            onPresent = ::presented
            onFailure = { disconnect("视频已停止，请重新连接。") }
        }
        foreground = ForegroundOwner(this) { eligible ->
            model = model.copy(foreground = eligible)
            if (eligible) {
                refreshDirectory()
            } else {
                form = null
                selectedPeer = null
                homeId = null
                clearStatuses()
                signalSummary = null
                verification = null
                directory = null
                retireManagement()
                disconnect("为保护隐私，已断开连接。")
            }
        }
        lifecycle.addObserver(foreground)
        thermal = ThermalBudget(applicationContext) { fps ->
            val active = desktop
            if (active != null) {
                when (fps) {
                    0 -> disconnect("温度过高，已停止远控，请稍候冷却后再连接。")
                    30 -> {
                        active.throttled = true
                        session?.setMediaPrefs(maxFps = 30)
                    }
                    60 -> {
                        active.throttled = false
                        active.selectFps(active.selectedFps, fps)
                    }
                }
            }
            model = model.copy(fps = fps)
        }
        networks = NetworkObserver(applicationContext) { updated ->
            if (path?.generation != updated?.generation) {
                val sameWifi = path?.allowed == true && updated?.allowed == true && path?.network == updated.network
                stopProbe()
                if (sameWifi) {
                    pruneStatuses()
                } else {
                    probeFailures = 0
                    clearStatuses()
                }
                if (session != null) disconnect("网络已切换，请连接 Wi-Fi 后重试。")
                if (currentCommand is Management.Pair) {
                    retireManagement()
                    model = model.copy(notice = PAIR_NETWORK_DENIED)
                }
                thermal.networkChanged(updated?.allowed == true && updated.unmetered)
            }
            path = updated
            val route = when (updated?.blockReason) {
                null -> "等待 Wi-Fi 连接"
                "cellular" -> "已阻止蜂窝网络"
                "vpn" -> "已检测到 VPN，请连接可用的局域网 Wi-Fi"
                "vpn_locked" -> "VPN 禁止直连 Wi-Fi，请检查 VPN 限制"
                "metered" -> "VPN 开启时请连接非计费 Wi-Fi"
                "proxy" -> "Wi-Fi 不可用（已配置系统代理）"
                "no_lan_address" -> "Wi-Fi 不可用（未获取到局域网地址）"
                "blocked" -> "Wi-Fi 不可用（系统已限制网络访问）"
                "" -> when {
                    updated.vpnBypassed -> "已检测到 VPN，优先直连 Wi-Fi 局域网"
                    updated.unmetered -> "Wi-Fi"
                    else -> "按流量计费 Wi-Fi"
                }
                else -> "Wi-Fi 不可用"
            }
            model = model.copy(network = route, wifi = updated?.allowed == true, vpnBypassed = updated?.vpnBypassed == true)
        }
        setContent {
            if (ControllerBinding.factory == null) {
                ControllerScreen(viewer, model)
            } else {
                Workbench()
            }
        }
    }

    private fun client(factory: NativeFactory, mode: SessionMode = SessionMode.READ_ONLY): ControllerClient {
        val main = Handler(Looper.getMainLooper())
        return ControllerClient(
            this, Executor { main.post(it) }, SystemClock::elapsedRealtimeNanos, factory,
            if (mode == SessionMode.CONTROL_DESKTOP) VideoDecoder.Companion::probeControl else VideoDecoder.Companion::probe
        )
    }

    private fun refreshDirectory() {
        probeFailures = 0
        manage(Management.ListPeers)
        manage(Management.GetSignalConfig)
    }

    // A probe never occupies the management queue. Close retires its Wi-Fi
    // pin on the shared owner before another client can open.
    private fun probeStatuses() {
        val factory = ControllerBinding.factory ?: return
        val wifi = path?.takeIf { it.allowed } ?: return
        if (!foreground.refresh() || probe != null || session != null || management != null ||
            form != null || directory?.confirmedHosts().isNullOrEmpty()) return
        val operation = client(wifi.pinned(networks, factory))
        probe = operation
        operation.manage(noBackupFilesDir.absolutePath, Management.ProbePeerStatuses)
    }

    private fun stopProbe() {
        probe?.close()
        probe = null
    }

    private fun manage(command: Management) {
        if (ControllerBinding.factory == null || !foreground.refresh() || session != null) return
        stopProbe()
        queue.addLast(command)
        startNext()
    }

    private fun startNext() {
        val factory = ControllerBinding.factory ?: return
        if (management != null || !foreground.refresh() || session != null) return
        val command = queue.pollFirst() ?: return
        val transport = if (command is Management.Pair) {
            val wifi = path?.takeIf { it.allowed }
            if (wifi == null) {
                model = model.copy(notice = "请连接可用的局域网 Wi-Fi 后重试。")
                startNext()
                return
            }
            wifi.pinned(networks, factory)
        } else factory
        form = null
        currentCommand = command
        if (command !== Management.ListPeers && command !== Management.GetSignalConfig) {
            model = model.copy(notice = "")
        }
        val operation = client(transport)
        management = operation
        operation.manage(noBackupFilesDir.absolutePath, command)
    }

    private fun finishManagement() {
        management?.close()
        management = null
        currentCommand = null
    }

    private fun retireManagement() {
        stopProbe()
        queue.clear()
        finishManagement()
    }

    override fun managed(source: ControllerClient, response: ControllerResponse) {
        if (source === probe) {
            if (foreground.refresh()) {
                applyStatuses(checkNotNull(response.statuses))
                stopProbe()
                if (response.retryable) retryProbe() else probeFailures = 0
            }
            return
        }
        if (source !== management || !foreground.refresh()) return
        val command = checkNotNull(currentCommand)
        finishManagement()
        when (command) {
            Management.ListPeers -> {
                if (locked) model = model.copy(notice = "")
                locked = false
                val next = checkNotNull(response.directory)
                directory = next
                directoryRevision++
                if (next.confirmedHosts().none { it.deviceId == homeId }) homeId = null
                verification = null
            }
            Management.GetSignalConfig -> signalSummary = checkNotNull(response.signal)
            is Management.ClearDisplayMemory -> {
                preferences(command.peerId).rememberDisplay(null)
                model = model.copy(notice = "已清除超级屏记忆。")
            }
            else -> {
                // Never offer a stale record while reloading after a trust change.
                directory = null
                clearStatuses()
                verification = response.pairing
                if (command is Management.RevokePeer) {
                    homeId = null
                    preferences(command.peerId).rememberDisplay(null)
                }
                verification?.let { preferences(it.peerId).rememberDisplay(null) }
                selectedPeer = verification?.peerId
                val message = when (command) {
                    is Management.ConfigureSignal -> if (command.url.isEmpty()) "已清除自定义信令设置。" else "信令设置已保存。"
                    is Management.ImportSignalConfig -> "已导入桌面端配置。"
                    is Management.UpsertPeer -> "设备已重命名。"
                    is Management.RevokePeer -> "已撤销配对。"
                    is Management.ConfirmPair -> "已确认安全码一致。"
                    else -> ""
                }
                model = model.copy(notice = message)
                if (command is Management.ConfigureSignal || command is Management.ImportSignalConfig) {
                    signalSummary = null
                    refreshDirectory()
                } else manage(Management.ListPeers)
            }
        }
        startNext()
    }

    private fun connect(peer: String, mode: SessionMode) {
        val network = path ?: return
        val factory = ControllerBinding.factory ?: return
        thermal.refresh()
        if (!foreground.refresh() || !model.copy(peer = peer).canConnect || !viewer.ready || !network.allowed) return
        if (management != null || session != null || verification?.peerId == peer ||
            directory?.pendingSas?.containsKey(peer) != false ||
            directory?.peers?.any { it.deviceId == peer && !it.revoked } != true) return
        pruneStatuses()
        if (!statuses[peer].allows(mode)) return
        stopProbe()
        val client = client(network.pinned(networks, factory), mode)
        viewer.mask()
        session = client
        viewer.startSession()
        immersive(true)
        val prefs = preferences(peer)
        model = model.copy(active = true, peer = "", mode = mode, control = ControlUi(),
            notice = if (mode == SessionMode.READ_ONLY) "正在连接…" else "")
        if (mode == SessionMode.CONTROL_DESKTOP) {
            control = ControlCoordinator(client, SystemClock::elapsedRealtimeNanos,
                foreground = { session === client && foreground.refresh() && viewer.visibleForInput() },
                density = resources.displayMetrics.density.toDouble(),
                publish = {
                    if (session === client) {
                        if (!it.inputReady) viewer.mouse.clear()
                        model = model.copy(control = it)
                        viewer.invalidate()
                    }
                },
                stopped = { if (session === client) disconnect(it) },
                initialMode = prefs.mode,
                zoom = viewer::pinch,
            )
            viewer.control = control
        }
        desktop = DesktopSession(viewer, control, prefs, client)
        // Go resolves the default signal profile and any policy bound to this peer.
        client.start(noBackupFilesDir.absolutePath, peer, "", thermal.fps, mode,
            audioEnabled = prefs.audioEnabled, displayEnabled = prefs.displayEnabled)
    }

    private fun disconnect(reason: String) {
        val previous = session
        val uncertain = control?.unresolvedText == true
        session = null
        control?.revoke()
        control = null
        viewer.control = null
        desktop = null
        viewer.onZoom = {}
        if (previous != null) {
            immersive(false)
            requestedOrientation = ActivityInfo.SCREEN_ORIENTATION_UNSPECIFIED
        }
        gate.revoke()
        viewer.mask()
        previous?.close()
        model = model.copy(
            active = false, peer = "", mode = SessionMode.READ_ONLY, control = ControlUi(),
            notice = if (previous == null) model.notice else if (uncertain) UNKNOWN_TEXT else reason
        )
    }

    private fun preferences(peer: String) = DesktopPreferences(
        getSharedPreferences("desktop-controls", MODE_PRIVATE), peer, resources.configuration.smallestScreenWidthDp,
    )

    private fun immersive(active: Boolean) {
        val bars = WindowCompat.getInsetsController(window, window.decorView)
        if (active) {
            bars.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
            bars.hide(WindowInsetsCompat.Type.systemBars())
        } else {
            bars.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_DEFAULT
            bars.show(WindowInsetsCompat.Type.systemBars())
        }
    }

    private fun rotate() {
        viewer.fenceLayout()
        requestedOrientation = if (resources.configuration.orientation == Configuration.ORIENTATION_LANDSCAPE)
            ActivityInfo.SCREEN_ORIENTATION_PORTRAIT else ActivityInfo.SCREEN_ORIENTATION_LANDSCAPE
    }

    override fun onControlEvent(source: ControllerClient, event: ControlEvent, receivedNs: Long) {
        if (session !== source || source.mode != SessionMode.CONTROL_DESKTOP) return
        control?.event(event, receivedNs)
        if (event is ControlStateEvent && event.phase == "display_switching" && control?.waitingForConfig == true) {
            viewer.beginDisplaySwitch()
        }
    }

    override fun onStats(source: ControllerClient, stats: SessionNetworkStats?) {
        if (session === source) desktop?.network = stats
    }

    override fun onDisplay(source: ControllerClient, display: DisplayStateSnapshot) {
        if (session !== source || source.mode != SessionMode.CONTROL_DESKTOP) return
        desktop?.display?.update(display)
    }

    override fun onSettingError(source: ControllerClient, setting: String, error: String) {
        if (session !== source) return
        val active = desktop ?: return
        when (setting) {
            "display" -> active.display.failed(error)
            "media" -> active.mediaError = "画质设置未生效，请重试。"
            "audio" -> {
                if (error == "playback_failed") active.audioUnavailable = true
                active.audioError = if (active.audioUnavailable) "声音暂不可用，画面可继续使用。"
                    else "声音设置未生效，请重试。"
            }
        }
    }

    override fun dispatchKeyEvent(event: KeyEvent): Boolean {
        if (control != null && desktop?.shortcutEditor?.editing != true && viewer.physicalKey(event)) return true
        return super.dispatchKeyEvent(event)
    }

    override fun status(source: ControllerClient, status: ControllerStatus) {
        if (session !== source) return
        when (status.state) {
            "idle", "closed", "closing" -> disconnect("连接已结束")
            "managing", "authorizing", "negotiating", "connecting", "await_idr", "configuring",
            "await_present", "streaming" -> Unit
            else -> disconnect("控制器状态异常，已断开连接。")
        }
    }

    override fun configure(source: ControllerClient, config: VideoConfig, budget: DecodeBudget) {
        if (session !== source || !foreground.refresh()) return
        desktop?.negotiatedFps = budget.maxFps
        if (source.mode == SessionMode.READ_ONLY) {
            viewToken = gate.beginView(config.epoch, config.configId)
            model = model.copy(notice = "正在等待画面…")
        } else {
            val owner = control ?: return disconnect("未能验证控制权限。")
            owner.configure(config.epoch, config.configId)
            if (session !== source) return
        }
        viewer.configure(config, budget)
    }

    override fun offer(source: ControllerClient, packet: AU2Packet, arrivalNs: Long): Int =
        if (session === source) viewer.offer(packet, arrivalNs) else 2

    private fun presented(receipt: PresentReceipt, arrivalNs: Long) {
        val client = session ?: return
        if (client.mode != SessionMode.READ_ONLY) return
        if (!foreground.refresh() || viewer.covered ||
            !gate.presented(viewToken, receipt, arrivalNs, SystemClock.elapsedRealtimeNanos())
        ) {
            disconnect("画面已过期，请重新连接。")
            return
        }
        client.present(receipt, arrivalNs)
        if (model.notice.isNotEmpty()) model = model.copy(notice = "")
    }

    override fun failed(source: ControllerClient, code: String) {
        if (source === probe) {
            stopProbe()
            if (code != "store_locked" && code != "secret_store_unavailable" && code != "retirement_failed") {
                pruneStatuses()
                retryProbe()
                return
            }
            probeFailures = 0
            clearStatuses()
        } else if (source !== session && source !== management) return
        val message = when (code) {
            "store_locked" -> "请先解锁手机，再刷新设备列表。"
            "secret_store_unavailable" -> "安全存储不可用，请检查设备锁屏设置。"
            "sas_unconfirmed" -> "请先与 Windows 被控端核对并确认 6 位安全码。"
            "peer_revoked" -> "该设备的配对已撤销，请重新配对。"
            "peer_unknown" -> "找不到已配对设备，请刷新设备列表。"
            "signal_unavailable" -> "请配置信令服务器，或使用局域网直连地址配对。"
            "pair_auth_failed" -> "信令鉴权失败，请在信令设置中填写或核对鉴权令牌。"
            "pair_tls_failed" -> "TLS 验证失败，请核对服务器证书、指纹和地址。"
            "pair_timeout" -> "配对超时或服务器无法连接，请检查网络和服务器地址。"
            "pair_code_invalid" -> "配对码无效、已过期或被主机拒绝，请在电脑上生成新码。"
            "pair_network_denied" -> PAIR_NETWORK_DENIED
            "pair_failed" -> "配对失败，请检查被控端并使用新的配对码。"
            "network_unavailable" -> "无法直连局域网，请检查 Wi-Fi 和 VPN 限制后重试。"
            "busy" -> "控制器正忙，请稍后重试。"
            "closed" -> "控制器已关闭，请刷新后重试。"
            "read_only" -> "当前为只读观察，无法发送输入。"
            "control_denied" -> "远端拒绝了控制请求，请检查桌面状态和控制权限。"
            "unsupported_control", "capability_downgrade", "mode_mismatch" -> UNSUPPORTED_CONTROL
            "uncertified_render" -> "触控控制需要支持 H.264 High 5.2 的硬件解码和可靠画面回执。"
            "input_overflow" -> "输入队列已满，已停止控制。"
            "presentation_expired" -> "画面已过期，已停止控制。"
            "platform_unavailable" -> "此版本不支持连接被控端。"
            "invalid_request" -> "输入有误，请检查填写的内容。"
            "native_unavailable" -> "原生控制器不可用，请使用 arm64 设备。"
            "hardware_unavailable" -> "未找到符合要求的 H.264 硬件解码器。"
            "retirement_failed" -> "上次连接未能安全关闭，请完全退出应用后重新打开。"
            "invalid_config" -> "不支持被控端的视频配置。"
            "invalid_video" -> "视频数据异常，请重新连接。"
            else -> "操作失败，请刷新后重试。"
        }
        if (source === session) disconnect(message) else {
            finishManagement()
            model = model.copy(notice = message)
        }
        if (code == "store_locked" || code == "secret_store_unavailable") {
            locked = true
            directory = null
            clearStatuses()
            homeId = null
            verification = null
            signalSummary = null
            retireManagement()
        }
        if (code == "peer_revoked" || code == "peer_unknown" || code == "sas_unconfirmed") {
            directory = null
            clearStatuses()
            homeId = null
            verification = null
            manage(Management.ListPeers)
        }
        startNext()
    }

    override fun onPause() {
        foreground.pause()
        super.onPause()
    }

    override fun onWindowFocusChanged(hasFocus: Boolean) {
        if (::foreground.isInitialized) foreground.focusChanged(hasFocus)
        super.onWindowFocusChanged(hasFocus)
    }

    override fun onPictureInPictureModeChanged(isInPictureInPictureMode: Boolean, newConfig: Configuration) {
        foreground.windowChanged(isInPictureInPictureMode)
        super.onPictureInPictureModeChanged(isInPictureInPictureMode, newConfig)
    }

    override fun onMultiWindowModeChanged(isInMultiWindowMode: Boolean, newConfig: Configuration) {
        foreground.windowChanged(isInMultiWindowMode)
        super.onMultiWindowModeChanged(isInMultiWindowMode, newConfig)
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        if (foreground.refresh()) viewer.fenceLayout()
        super.onConfigurationChanged(newConfig)
    }

    override fun onDestroy() {
        retireManagement()
        disconnect("")
        networks.close()
        thermal.close()
        viewer.close()
        super.onDestroy()
    }

    @Composable
    private fun Workbench() {
        val editor = form
        val active = desktop
        val leave = { disconnect("已断开连接") }
        val paired = remember(directory) { directory?.confirmedHosts().orEmpty() }
        val home = homeId?.let { id -> paired.firstOrNull { it.deviceId == id } }
        BackHandler(enabled = model.active || editor != null || home != null) {
            when {
                active != null -> if (!active.back()) leave()
                editor != null -> form = null
                else -> homeId = null
            }
        }
        // A signed restriction can expire before the next poll. Re-enable
        // the card even when the button itself is unavailable for a tap.
        LaunchedEffect(observedStatuses) {
            val expiry = observedStatuses.values.minOfOrNull { it.expiresAtMs } ?: return@LaunchedEffect
            delay(expiry - SystemClock.elapsedRealtime())
            pruneStatuses()
        }
        // Renew within the host's 30 s status lease, only on a visible
        // directory or device page. Refresh even when ListPeers is unchanged.
        if (active == null && editor == null && management == null && model.foreground &&
            model.wifi && paired.isNotEmpty()) {
            LaunchedEffect(path?.generation, directoryRevision, probeRetry) {
                delay(probeBackoffMs(probeFailures))
                while (true) {
                    probeStatuses()
                    delay(15_000)
                }
            }
        }
        MaterialTheme(colorScheme = palette) {
            BoxWithConstraints(Modifier.fillMaxSize().background(if (active == null) palette.background else Color.Black)
                .windowInsetsPadding(WindowInsets.safeContent).imePadding()) {
                val keyboardLimit = maxHeight * .63f
                Column(Modifier.fillMaxSize()) {
                    if (active == null && (home == null || editor != null)) ActionBar()
                    Box(Modifier.fillMaxWidth().weight(1f), contentAlignment = Alignment.Center) {
                        // The same secure SurfaceView stays mounted across chrome and orientation changes.
                        AndroidView(factory = { viewer }, modifier = Modifier.fillMaxSize()
                            .onGloballyPositioned { viewer.windowPosition(it.positionInWindow()) },
                            update = { it.mouse.configure(active?.showMouse == true, active?.prefs?.onLeft == true) })
                        if (active != null) {
                            SessionChrome(active, model, ::rotate, leave)
                        } else {
                            Surface(Modifier.fillMaxSize(), color = palette.background) {
                                Box(Modifier.fillMaxSize(), contentAlignment = Alignment.TopCenter) {
                                    when {
                                        editor != null -> SettingsForm(editor, model.wifi, signalSummary, ::manage) { form = null }
                                        home != null -> DeviceHome(
                                            peer = home, status = statuses[home.deviceId],
                                            prefs = remember(home.deviceId) { preferences(home.deviceId) },
                                            model = model, available = management == null && model.foreground,
                                            refreshing = probe != null,
                                            refresh = {
                                                probeFailures = 0
                                                probeRetry++
                                            },
                                            back = { homeId = null }, rename = { form = Form.Rename(home) },
                                            revoke = { manage(Management.RevokePeer(home.deviceId)) },
                                            forget = { manage(Management.ClearDisplayMemory(home.deviceId)) },
                                            connect = { connect(home.deviceId, it) },
                                        )
                                        else -> Devices()
                                    }
                                }
                            }
                        }
                    }
                    if (active?.panel == Panel.KEYBOARD && active.owner != null) {
                        KeyboardDrawer(model.control, active.owner, { active.open(Panel.NONE) },
                            Modifier.heightIn(max = keyboardLimit), active.shortcutEditor)
                    }
                }
                if (active?.panel == Panel.KEYBOARD && active.owner != null) ShortcutOverlay(active.shortcutEditor)
            }
        }
    }

    @Composable
    private fun Devices() {
        val available = management == null && model.foreground
        val groups = remember(directory, statuses) { directory?.deviceGroups(statuses).orEmpty() }
        val pending = directory?.pendingSas.orEmpty()
        val selected = selectedPeer?.takeIf { it in pending } ?: pending.keys.firstOrNull()
        val result = verification ?: selected?.let { Pairing(it, pending.getValue(it)) }
        val list = rememberLazyListState()
        val scope = rememberCoroutineScope()
        LazyColumn(
            Modifier.widthIn(max = 600.dp).fillMaxWidth(), state = list, contentPadding = PaddingValues(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Text("我的设备", Modifier.weight(1f), style = MaterialTheme.typography.titleLarge)
                    if (probe != null || management != null) RefreshSpinner()
                    TextButton(onClick = {
                        if (!locked) model = model.copy(notice = "")
                        refreshDirectory()
                    }, enabled = available) { Text("刷新", color = palette.secondary) }
                }
                val hint = when {
                    !model.wifi -> model.network
                    model.fps == 0 -> "机身温度较高，请稍候冷却后再连接"
                    else -> "${model.network} · 最高 ${model.fps} fps"
                }
                Text(hint, color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
                if (model.notice.isNotEmpty()) {
                    if (locked) {
                        Text(model.notice, Modifier.fillMaxWidth().background(palette.errorContainer, controlShape)
                            .padding(12.dp), color = palette.error)
                    } else Text(model.notice, style = MaterialTheme.typography.bodyMedium)
                }
                if (currentCommand is Management.Pair) Text("正在配对…", color = palette.secondary)
            }
            if (result != null) item(key = "sas") {
                Surface(Modifier.fillMaxWidth(), shape = controlShape, color = palette.surface) {
                    Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                        Text("请核对 6 位安全码（${result.peerId.take(12)}）", style = MaterialTheme.typography.titleMedium)
                        Text(result.sas, color = palette.secondary, fontFamily = FontFamily.Monospace,
                            style = MaterialTheme.typography.displaySmall)
                        Text("请与 Windows 被控端屏幕显示的安全码逐位比对；若被控端为服务托管模式，还需在桌面端点击同意。如不一致请立即撤销。")
                        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                            Button(onClick = { manage(Management.ConfirmPair(result.peerId)) },
                                enabled = available, shape = controlShape) { Text("确认安全码一致") }
                            TextButton(onClick = { manage(Management.RevokePeer(result.peerId)) }, enabled = available) {
                                Text("撤销配对", color = palette.error)
                            }
                        }
                    }
                }
            }
            items(pending.keys.filter { it != result?.peerId }, key = { it }) { id ->
                TextButton(onClick = {
                    selectedPeer = id
                    scope.launch { list.animateScrollToItem(1) }
                }, enabled = available) { Text("核对安全码 · ${id.take(12)}", color = palette.secondary) }
            }
            if (groups.isEmpty() && directory != null && result == null) item {
                Text("暂无已配对设备", color = palette.onSurfaceVariant)
            }
            for (group in groups) {
                val expanded = if (group.online) onlineExpanded else offlineExpanded
                item(key = group.title) {
                    DeviceSection(group, expanded) {
                        if (group.online) onlineExpanded = !expanded else offlineExpanded = !expanded
                    }
                }
                if (expanded) items(group.peers, key = { it.deviceId }) { peer ->
                    DeviceCard(peer, statuses[peer.deviceId], available,
                        canConnect = model.copy(peer = peer.deviceId).canConnect,
                        open = { homeId = peer.deviceId }, connect = { connect(peer.deviceId, it) })
                }
            }
            item {
                Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                    Button(onClick = { form = Form.Pair }, enabled = available && !locked && model.wifi,
                        shape = controlShape) { Text("配对新设备") }
                    OutlinedButton(onClick = { form = Form.Signal }, enabled = available && !locked,
                        shape = controlShape) { Text("信令设置", color = palette.secondary) }
                }
                directory?.let {
                    Text("本机 ID · ${it.deviceId.take(12)}", color = palette.onSurfaceVariant,
                        fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
                }
                signalSummary?.let { summary ->
                    val description = when (summary.source) {
                        "builtin" -> "内置默认服务器"
                        "custom" -> if (summary.hasToken) "自定义 · 已配置令牌" else "自定义"
                        else -> "未配置（可使用局域网直连配对）"
                    }
                    Text("信令：$description", color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodySmall)
                }
            }
        }
    }
}

// Inline sheets stay in the secure activity window. Dropping the sheet on focus
// loss discards the drafts without saving even the text field's internal state.
@Composable
private fun SettingsForm(
    form: Form, wifi: Boolean, summary: SignalSummary?, send: (Management) -> Unit, cancel: () -> Unit,
) {
    CompositionLocalProvider(LocalSaveableStateRegistry provides null) {
        Column(
            Modifier.widthIn(max = 500.dp).fillMaxWidth().verticalScroll(rememberScrollState()).padding(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            if (form is Form.Rename) {
                val peer = form.peer
                var label by remember(peer) { mutableStateOf(peer.label) }
                Text("重命名 · ${peer.deviceId.take(12)}", style = MaterialTheme.typography.titleLarge)
                OutlinedTextField(
                    value = label, label = { Text("设备名称") }, modifier = Modifier.fillMaxWidth(),
                    shape = controlShape, singleLine = true, onValueChange = {
                        if (it.codePointCount(0, it.length) <= 64 && it.none { c -> c.isISOControl() }) label = it
                    },
                )
                Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                    Button(onClick = { send(Management.UpsertPeer(peer.copy(label = label.trim()))) },
                        enabled = label.isNotBlank() && label.trim() != peer.label, shape = controlShape) { Text("保存") }
                    TextButton(onClick = cancel) { Text("取消", color = palette.secondary) }
                }
                return@Column
            }
            if (form == Form.Pair) {
                var code by remember { mutableStateOf("") }
                var hint by remember { mutableStateOf("") }
                Text("配对新设备", style = MaterialTheme.typography.titleLarge)
                Field("配对码", code, 64, sensitive = true) { code = it }
                Field("直连地址 (IP:端口) 或主机设备 ID（可选）", hint, 260) { hint = it }
                Text("局域网直连配对请填 Windows 端显示的 IP:端口（如 192.168.1.10:49152）；通过信令服务器配对可留空或填 64 位设备 ID。",
                    color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodySmall)
                if (!wifi) Text("请连接局域网 Wi-Fi 后再配对。", color = palette.error)
                Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                    Button(onClick = {
                        val submitted = code
                        code = ""
                        send(Management.Pair(submitted, hint.trim()))
                    }, enabled = wifi && code.isNotBlank(), shape = controlShape) { Text("开始配对") }
                    TextButton(onClick = cancel) { Text("取消", color = palette.secondary) }
                }
            } else SignalSettings(summary, send, cancel)
        }
    }
}

@Composable
private fun SignalSettings(summary: SignalSummary?, send: (Management) -> Unit, cancel: () -> Unit) {
    val source = when (summary?.source) {
        "builtin" -> "内置默认"
        "custom" -> "自定义"
        "none" -> "未配置"
        else -> "暂时无法读取"
    }
    Text("信令与连接设置", style = MaterialTheme.typography.titleLarge)
    Text("当前生效：$source", color = palette.onSurfaceVariant)
    Text("手动配置", style = MaterialTheme.typography.titleMedium)
    val custom = summary?.takeIf { it.source == "custom" }
    var endpoint by remember { mutableStateOf(custom?.url.orEmpty()) }
    var pin by remember { mutableStateOf(custom?.certPin.orEmpty()) }
    var token by remember { mutableStateOf("") }
    val url = endpoint.trim()
    val wss = url.startsWith("wss://")
    val tls = wss || url.startsWith("tcp-tls://")
    Field("信令地址 (wss://、tcp:// 或 tcp-tls://)", endpoint, 2048) {
        endpoint = it
        if (!it.trim().startsWith("wss://")) token = ""
        if (it.trim().startsWith("tcp://")) pin = ""
    }
    Field("SHA-256 证书指纹（可选，wss:// 或 tcp-tls://）", pin, 102, enabled = tls) { pin = it }
    Field("鉴权令牌（可选，仅 wss://，留空保存将清除旧令牌）", token, 4096,
        sensitive = true, enabled = wss) { token = it }
    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
        Button(onClick = {
            val submitted = token
            token = ""
            send(Management.ConfigureSignal(url, pin.trim(), submitted))
        }, enabled = tls || url.startsWith("tcp://"), shape = controlShape) { Text("保存") }
        TextButton(onClick = { send(Management.ConfigureSignal("", "", "")) }, enabled = custom != null) {
            Text("恢复默认/清除", color = if (custom == null) palette.onSurfaceVariant else palette.secondary)
        }
        TextButton(onClick = cancel) { Text("取消", color = palette.secondary) }
    }
    HorizontalDivider()
    Text("导入桌面端配置", style = MaterialTheme.typography.titleMedium)
    var bundle by remember { mutableStateOf("") }
    var importedToken by remember { mutableStateOf("") }
    var clear by remember { mutableStateOf(false) }
    OutlinedTextField(
        value = bundle, onValueChange = { if (it.length <= WireCodec.MAX_JSON) bundle = it },
        label = { Text("桌面端导出的脱敏配置 JSON") }, modifier = Modifier.fillMaxWidth(),
        minLines = 3, maxLines = 7, shape = controlShape,
    )
    Field("鉴权令牌（可选，留空将自动沿用同地址原令牌）", importedToken, 4096,
        sensitive = true, enabled = !clear) { importedToken = it }
    Row(verticalAlignment = Alignment.CenterVertically) {
        Checkbox(checked = clear, onCheckedChange = {
            clear = it
            if (it) importedToken = ""
        })
        Text("同时清除已保存令牌")
    }
    Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        Button(onClick = {
            val credential = if (clear) "" else importedToken.takeUnless { it.isBlank() }
            importedToken = ""
            send(Management.ImportSignalConfig(bundle, credential))
        }, enabled = bundle.isNotBlank(), shape = controlShape) { Text("导入") }
        TextButton(onClick = cancel) { Text("取消", color = palette.secondary) }
    }
}

@Composable
private fun Field(
    title: String, value: String, limit: Int, sensitive: Boolean = false, enabled: Boolean = true,
    update: (String) -> Unit,
) {
    // Long Chinese captions need to wrap independently of the single-line input.
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Text(title, style = MaterialTheme.typography.bodySmall, color = palette.onSurfaceVariant)
        OutlinedTextField(
            value = value, onValueChange = { if (it.length <= limit && it.none { c -> c.isISOControl() }) update(it) },
            modifier = Modifier.fillMaxWidth().semantics { contentDescription = title },
            enabled = enabled, shape = controlShape, singleLine = true,
            keyboardOptions = KeyboardOptions(keyboardType = if (sensitive) KeyboardType.Password else KeyboardType.Uri),
            visualTransformation = if (sensitive) PasswordVisualTransformation() else VisualTransformation.None,
        )
    }
}
