package landremote

import android.content.res.Configuration
import android.net.ConnectivityManager
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.view.WindowManager
import androidx.activity.ComponentActivity
import androidx.activity.SystemBarStyle
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import java.util.concurrent.Executor

class MainActivity : ComponentActivity(), ControllerClient.Listener {
    internal lateinit var viewer: ViewerSurface
        private set
    private lateinit var foreground: ForegroundOwner
    private lateinit var networks: NetworkObserver
    private lateinit var thermal: ThermalBudget
    private val gate = InputGate()
    private val keyboard = KeyboardMapper()
    private lateinit var touch: TouchMapper
    private var viewToken = 0uL
    private var path: NetworkObserver.Path? = null
    private var requestedFps = 0
    @Volatile private var session: ControllerClient? = null
    private var model by mutableStateOf(ViewerModel())

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        window.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        val darkBar = SystemBarStyle.dark(android.graphics.Color.TRANSPARENT)
        enableEdgeToEdge(statusBarStyle = darkBar, navigationBarStyle = darkBar)
        touch = TouchMapper(resources.displayMetrics.density.toDouble())
        viewer = ViewerSurface(this).apply {
            onReady = { model = model.copy(surfaceReady = it) }
            onAck = { ack -> session?.acknowledge(ack) }
            onPresent = ::presented
            onFailure = { disconnect("Video stopped. Reconnect to start a new session.") }
        }
        foreground = ForegroundOwner(this) { eligible ->
            if (!eligible) disconnect("Session ended for privacy.")
            model = model.copy(foreground = eligible)
        }
        lifecycle.addObserver(foreground)
        thermal = ThermalBudget(applicationContext) { fps ->
            if (session != null && fps < requestedFps) disconnect("Power or temperature limit changed.")
            model = model.copy(fps = fps)
        }
        networks = NetworkObserver(applicationContext) { updated ->
            if (session != null) disconnect("Network changed. Reconnect on Wi-Fi.")
            path = updated
            thermal.networkChanged(updated?.allowed == true && updated.unmetered)
            val route = when {
                updated == null -> "Waiting for Wi-Fi"
                updated.transport == NetworkObserver.Transport.CELLULAR -> "Cellular blocked"
                !updated.allowed -> "Wi-Fi unavailable"
                updated.unmetered -> "Wi-Fi"
                else -> "Metered Wi-Fi"
            }
            model = model.copy(network = route, wifi = updated?.allowed == true)
        }
        setContent {
            ControllerScreen(
                viewer, model,
                onPeer = { model = model.copy(peer = it, notice = "") },
                onConnect = ::connect,
                onDisconnect = { disconnect("Disconnected") }
            )
        }
    }

    private fun connect() {
        val network = path ?: return
        val factory = ControllerBinding.factory ?: return
        thermal.refresh()
        if (!foreground.refresh() || !model.canConnect || session != null || !viewer.ready || !network.allowed) return
        val manager = checkNotNull(applicationContext.getSystemService(ConnectivityManager::class.java))
        val pinned = network.pinned(manager, factory)
        val keys = KeyStoreAdapter(applicationContext)
        val main = Handler(Looper.getMainLooper())
        val client = ControllerClient(
            this, Executor { main.post(it) }, SystemClock::elapsedRealtimeNanos,
            NativeFactory { directory, events ->
                keys.requireUnlocked()
                pinned.open(directory, events)
            },
            VideoDecoder.Companion::probe
        )
        viewer.mask()
        session = client
        requestedFps = thermal.fps
        val peer = model.peer.trim()
        model = model.copy(active = true, peer = "", notice = "Connecting…")
        // Empty profile selects the existing LAN default. M1 requires a pre-paired peer.
        client.start(noBackupFilesDir.absolutePath, peer, "", requestedFps)
    }

    private fun disconnect(reason: String) {
        val previous = session
        session = null
        gate.revoke()
        viewer.mask()
        previous?.close()
        keyboard.neutralize()
        touch.cancel()
        model = model.copy(
            active = false, peer = "",
            notice = if (previous == null) model.notice else reason
        )
    }

    override fun status(source: ControllerClient, status: ControllerStatus) {
        if (session !== source) return
        when (status.state) {
            "idle", "closed", "closing" -> disconnect("Session ended")
            "authorizing", "negotiating", "connecting", "await_idr", "configuring",
            "await_present", "streaming" -> Unit
            else -> disconnect("Unknown controller state")
        }
    }

    override fun configure(source: ControllerClient, config: VideoConfig, budget: DecodeBudget) {
        if (session !== source || !foreground.refresh()) return
        viewToken = gate.beginView(config.epoch, config.configId)
        model = model.copy(notice = "Waiting for video…")
        viewer.configure(config, budget)
    }

    override fun offer(source: ControllerClient, packet: AU2Packet, arrivalNs: Long): Int =
        if (session === source) viewer.offer(packet, arrivalNs) else 2

    private fun presented(receipt: PresentReceipt, arrivalNs: Long) {
        val client = session ?: return
        if (!foreground.refresh() || viewer.covered ||
            !gate.presented(viewToken, receipt, arrivalNs, SystemClock.elapsedRealtimeNanos())
        ) {
            disconnect("Presentation expired")
            return
        }
        client.present(receipt, arrivalNs)
        if (model.notice.isNotEmpty()) model = model.copy(notice = "")
    }

    override fun failed(source: ControllerClient, code: String) {
        if (session !== source) return
        disconnect(when (code) {
            "platform_unavailable" -> "This controller build has no paired transport."
            "native_unavailable" -> "The native controller requires an arm64 device."
            "hardware_unavailable" -> "No verified hardware H.264 decoder."
            "retirement_failed" -> "The previous connection could not close safely. Restart the app process."
            "invalid_config", "invalid_video" -> "Unsupported video stream."
            "busy" -> "The previous session is still closing."
            else -> "Could not open the session. Check the paired device and Wi-Fi."
        })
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
        foreground.windowChanged()
        super.onPictureInPictureModeChanged(isInPictureInPictureMode, newConfig)
    }

    override fun onMultiWindowModeChanged(isInMultiWindowMode: Boolean, newConfig: Configuration) {
        foreground.windowChanged()
        super.onMultiWindowModeChanged(isInMultiWindowMode, newConfig)
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        foreground.windowChanged()
        super.onConfigurationChanged(newConfig)
    }

    override fun onDestroy() {
        disconnect("")
        networks.close()
        thermal.close()
        viewer.close()
        super.onDestroy()
    }
}
