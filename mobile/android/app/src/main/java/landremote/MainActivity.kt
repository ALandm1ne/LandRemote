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
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.LocalSaveableStateRegistry
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import java.util.concurrent.Executor

private sealed class Form {
    object Pair : Form()
    object Signal : Form()
    class Rename(val peer: PeerRecord) : Form()
}

private val palette = darkColorScheme(
    primary = Color(0xFF3465E8), onPrimary = Color.White,
    secondary = Color(0xFF8AB0FF), background = Color(0xFF121315),
    surface = Color(0xFF1A1B1E), onBackground = Color(0xFFF5F5F7), onSurface = Color(0xFFF5F5F7),
    onSurfaceVariant = Color(0xFF9A9FA8), outline = Color(0xFF6F7580),
    error = Color(0xFFFF7B84), errorContainer = Color(0xFF3B2025),
)
private val controlShape = RoundedCornerShape(7.dp)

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
    private var management by mutableStateOf<ControllerClient?>(null)
    private var directory by mutableStateOf<PeerDirectory?>(null)
    private var verification by mutableStateOf<Pairing?>(null)
    private var form by mutableStateOf<Form?>(null)
    private var locked by mutableStateOf(false)
    private var pairing = false
    private var successNotice = ""

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        ControllerBinding.install(applicationContext)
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
            model = model.copy(foreground = eligible)
            if (eligible) {
                manage(Management.ListPeers)
            } else {
                form = null
                verification = null
                directory = null
                retireManagement()
                disconnect("Session ended for privacy.")
            }
        }
        lifecycle.addObserver(foreground)
        thermal = ThermalBudget(applicationContext) { fps ->
            if (session != null && fps < requestedFps) disconnect("Power or temperature limit changed.")
            model = model.copy(fps = fps)
        }
        networks = NetworkObserver(applicationContext) { updated ->
            if (session != null) disconnect("Network changed. Reconnect on Wi-Fi.")
            if (pairing) {
                retireManagement()
                model = model.copy(notice = "Wi-Fi changed. Refresh before pairing again.")
            }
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
            if (ControllerBinding.factory == null) {
                ControllerScreen(viewer, model, onPeer = {}, onConnect = {}, onDisconnect = {})
            } else {
                Workbench()
            }
        }
    }

    private fun client(factory: NativeFactory): ControllerClient {
        val main = Handler(Looper.getMainLooper())
        return ControllerClient(
            this, Executor { main.post(it) }, SystemClock::elapsedRealtimeNanos, factory, VideoDecoder.Companion::probe
        )
    }

    private fun manage(command: Management) {
        val factory = ControllerBinding.factory ?: return
        if (!foreground.refresh() || management != null || session != null) return
        val transport = if (command is Management.Pair) {
            val wifi = path?.takeIf { it.allowed } ?: return
            wifi.pinned(checkNotNull(applicationContext.getSystemService(ConnectivityManager::class.java)), factory)
        } else factory
        form = null
        pairing = command is Management.Pair
        successNotice = when (command) {
            is Management.ConfigureSignal -> "Signal server saved."
            is Management.UpsertPeer -> "Device renamed."
            is Management.RevokePeer -> "Device revoked."
            else -> ""
        }
        if (command !== Management.ListPeers) model = model.copy(notice = "")
        val operation = client(transport)
        management = operation
        operation.manage(noBackupFilesDir.absolutePath, command)
    }

    private fun retireManagement() {
        management?.close()
        management = null
        pairing = false
    }

    override fun managed(source: ControllerClient, response: ControllerResponse) {
        if (source !== management || !foreground.refresh()) return
        retireManagement()
        if (locked) model = model.copy(notice = "")
        locked = false
        directory = response.directory
        if (response.directory == null) {
            verification = response.pairing
            model = model.copy(notice = successNotice)
            manage(Management.ListPeers)
        }
    }

    private fun connect(peer: String) {
        val network = path ?: return
        val factory = ControllerBinding.factory ?: return
        thermal.refresh()
        if (!foreground.refresh() || !model.copy(peer = peer).canConnect || !viewer.ready || !network.allowed) return
        if (management != null || session != null || verification != null ||
            directory?.peers?.any { it.deviceId == peer && !it.revoked } != true) return
        val manager = checkNotNull(applicationContext.getSystemService(ConnectivityManager::class.java))
        val client = client(network.pinned(manager, factory))
        viewer.mask()
        session = client
        requestedFps = thermal.fps
        model = model.copy(active = true, peer = "", notice = "Connecting…")
        // Go resolves the default signal profile and any policy bound to this peer.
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
        if (source !== session && source !== management) return
        val message = when (code) {
            "store_locked" -> "Unlock this device, then refresh to use your existing identity."
            "secret_store_unavailable" -> "Secure storage is unavailable. Check the device lock settings."
            "peer_revoked" -> "This device was revoked. Pair again to restore access."
            "peer_unknown" -> "Device no longer paired. Check the device list."
            "signal_unavailable" -> "Configure a signal server or use a direct pairing address."
            "pair_failed" -> "Pairing failed. Check the host and use a fresh code."
            "busy" -> "Controller busy. Try again when the operation finishes."
            "closed" -> "Controller closed. Refresh and try again."
            "read_only" -> "Only read-only viewing is available."
            "platform_unavailable" -> "This build has no paired transport."
            "invalid_request" -> "Check the fields and try again."
            "native_unavailable" -> "The native controller requires an arm64 device."
            "hardware_unavailable" -> "No verified hardware H.264 decoder."
            "retirement_failed" -> "The previous connection could not close safely. Restart the app process."
            "invalid_config", "invalid_video" -> "Unsupported video stream."
            else -> "Could not complete the request. Refresh and try again."
        }
        if (source === session) disconnect(message) else {
            retireManagement()
            model = model.copy(notice = message)
        }
        if (code == "store_locked" || code == "secret_store_unavailable") {
            locked = true
            directory = null
            verification = null
        }
        if (code == "peer_revoked" || code == "peer_unknown") directory = null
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
        BackHandler(enabled = model.active || editor != null) {
            if (model.active) disconnect("Disconnected") else form = null
        }
        MaterialTheme(colorScheme = palette) {
            Column(Modifier.fillMaxSize().background(palette.background).windowInsetsPadding(WindowInsets.safeContent)) {
                Row(
                    Modifier.fillMaxWidth().background(palette.surface).heightIn(min = 56.dp).padding(horizontal = 16.dp),
                    horizontalArrangement = Arrangement.spacedBy(10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    if (!model.active) Text("LandRemote", color = palette.onSurface, fontWeight = FontWeight.SemiBold)
                    Text("Read-Only", color = palette.secondary, style = MaterialTheme.typography.labelMedium)
                    Spacer(Modifier.weight(1f))
                    if (model.active) {
                        TextButton(onClick = { disconnect("Disconnected") }) { Text("Disconnect", color = palette.error) }
                    }
                }
                Box(Modifier.fillMaxWidth().weight(1f), contentAlignment = Alignment.Center) {
                    // Keep the covered surface mounted while managing peers so its size is known before Connect.
                    AndroidView(factory = { viewer }, modifier = Modifier.fillMaxSize())
                    if (model.active) {
                        if (model.notice.isNotEmpty()) Text(model.notice, color = palette.onBackground)
                    } else {
                        Surface(Modifier.fillMaxSize(), color = palette.background) {
                            Box(Modifier.fillMaxSize().imePadding(), contentAlignment = Alignment.TopCenter) {
                                if (editor == null) Devices()
                                else SettingsForm(editor, model.wifi, ::manage) { form = null }
                            }
                        }
                    }
                }
            }
        }
    }

    @Composable
    private fun Devices() {
        val available = management == null && model.foreground
        val peers = directory?.peers.orEmpty()
        val result = verification
        LazyColumn(
            Modifier.widthIn(max = 600.dp).fillMaxWidth(), contentPadding = PaddingValues(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Text("Paired devices", Modifier.weight(1f), style = MaterialTheme.typography.titleLarge)
                    TextButton(onClick = {
                        if (!locked) model = model.copy(notice = "")
                        manage(Management.ListPeers)
                    }, enabled = available) { Text("Refresh", color = palette.secondary) }
                }
                val hint = when {
                    !model.wifi -> model.network
                    model.fps == 0 -> "Let the device cool before connecting."
                    else -> "${model.network} · Up to ${model.fps} fps"
                }
                Text(hint, color = palette.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
                directory?.let {
                    Text("This device · ${it.deviceId.take(12)}", color = palette.onSurfaceVariant,
                        fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
                }
            }
            if (model.notice.isNotEmpty()) item {
                if (locked) {
                    Text(model.notice, Modifier.fillMaxWidth().background(palette.errorContainer, controlShape)
                        .padding(12.dp), color = palette.error)
                } else Text(model.notice, style = MaterialTheme.typography.bodyMedium)
            }
            if (management != null) item {
                Text(if (pairing) "Pairing…" else "Updating…", color = palette.secondary)
            }
            if (result != null) {
                item {
                    Text("Verify pairing with ${result.peerId.take(12)}", style = MaterialTheme.typography.titleMedium)
                    Text(result.sas, color = palette.secondary, fontFamily = FontFamily.Monospace,
                        style = MaterialTheme.typography.displaySmall)
                    Text("Compare this SAS with the desktop. Revoke if the codes differ.")
                    Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                        Button(onClick = { verification = null }, enabled = available, shape = controlShape) {
                            Text("Codes match")
                        }
                        TextButton(onClick = { manage(Management.RevokePeer(result.peerId)) }, enabled = available) {
                            Text("Revoke", color = palette.error)
                        }
                    }
                }
                return@LazyColumn
            }
            item {
                Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                    Button(onClick = { form = Form.Pair }, enabled = available && !locked && model.wifi,
                        shape = controlShape) { Text("Pair Device") }
                    OutlinedButton(onClick = { form = Form.Signal }, enabled = available && !locked,
                        shape = controlShape) { Text("Signal server", color = palette.secondary) }
                }
            }
            if (peers.isEmpty()) item {
                if (directory != null) Text("No paired devices.", color = palette.onSurfaceVariant)
                Button(onClick = {}, enabled = false, shape = controlShape) { Text("Connect") }
            }
            items(peers, key = { it.deviceId }) { peer ->
                Column(Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    HorizontalDivider(color = palette.onSurface.copy(alpha = 0.08f))
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Column(Modifier.weight(1f).padding(top = 8.dp)) {
                            Text(peer.label.ifBlank { "Desktop" }, maxLines = 1, overflow = TextOverflow.Ellipsis,
                                style = MaterialTheme.typography.titleMedium)
                            Text(peer.deviceId.take(12) + if (peer.revoked) " · Revoked" else " · Paired",
                                color = if (peer.revoked) palette.error else palette.onSurfaceVariant,
                                fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
                        }
                        if (!peer.revoked) TextButton(onClick = { form = Form.Rename(peer) }, enabled = available) {
                            Text("Rename", color = palette.secondary)
                        }
                    }
                    if (!peer.revoked) Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                        Button(onClick = { connect(peer.deviceId) }, shape = controlShape,
                            enabled = available && model.copy(peer = peer.deviceId).canConnect) {
                            Text("Read-only connect")
                        }
                        TextButton(onClick = { manage(Management.RevokePeer(peer.deviceId)) }, enabled = available) {
                            Text("Revoke", color = palette.error)
                        }
                    }
                }
            }
        }
    }
}

// Inline sheets stay in the secure activity window. Dropping the sheet on focus
// loss discards the drafts without saving even the text field's internal state.
@Composable
private fun SettingsForm(form: Form, wifi: Boolean, send: (Management) -> Unit, cancel: () -> Unit) {
    var secret by remember { mutableStateOf("") }
    var endpoint by remember { mutableStateOf("") }
    var pin by remember { mutableStateOf("") }
    val pair = form == Form.Pair
    CompositionLocalProvider(LocalSaveableStateRegistry provides null) {
        Column(
            Modifier.widthIn(max = 500.dp).fillMaxWidth().verticalScroll(rememberScrollState()).padding(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            if (form is Form.Rename) {
                val peer = form.peer
                var label by remember(peer) { mutableStateOf(peer.label) }
                Text("Rename ${peer.deviceId.take(12)}", style = MaterialTheme.typography.titleLarge)
                OutlinedTextField(
                    value = label, label = { Text("Device name") }, modifier = Modifier.fillMaxWidth(),
                    shape = controlShape, singleLine = true, onValueChange = {
                        if (it.codePointCount(0, it.length) <= 64 && it.none { c -> c.isISOControl() }) label = it
                    },
                )
                Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                    Button(onClick = { send(Management.UpsertPeer(peer.copy(label = label.trim()))) },
                        enabled = label.isNotBlank() && label.trim() != peer.label, shape = controlShape) { Text("Save") }
                    TextButton(onClick = cancel) { Text("Cancel", color = palette.secondary) }
                }
                return@Column
            }
            Text(if (pair) "Pair Device" else "Signal server", style = MaterialTheme.typography.titleLarge)
            if (pair) {
                Field("Pairing code", secret, 64, sensitive = true) { secret = it }
                Field("Host ID or host:port (optional)", endpoint, 260) { endpoint = it }
                if (!wifi) Text("Connect to Wi-Fi to pair.", color = palette.error)
            } else {
                Field("WSS URL", endpoint, 2048) { endpoint = it }
                Field("SHA-256 certificate pin (optional)", pin, 102) { pin = it }
                Field("Token (optional)", secret, 4096, sensitive = true) { secret = it }
                Text("Saving an empty token clears the previous one.", color = palette.onSurfaceVariant,
                    style = MaterialTheme.typography.bodySmall)
            }
            Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                Button(onClick = {
                    val request = if (pair) Management.Pair(secret, endpoint.trim())
                    else Management.ConfigureSignal(endpoint.trim(), pin.trim(), secret)
                    secret = ""
                    send(request)
                }, enabled = if (pair) wifi && secret.isNotBlank() else endpoint.trim().startsWith("wss://"),
                    shape = controlShape) { Text(if (pair) "Pair" else "Save") }
                TextButton(onClick = cancel) { Text("Cancel", color = palette.secondary) }
            }
        }
    }
}

@Composable
private fun Field(title: String, value: String, limit: Int, sensitive: Boolean = false, update: (String) -> Unit) {
    OutlinedTextField(
        value = value, onValueChange = { if (it.length <= limit && it.none { c -> c.isISOControl() }) update(it) },
        modifier = Modifier.fillMaxWidth(), label = { Text(title) }, shape = controlShape, singleLine = true,
        keyboardOptions = KeyboardOptions(keyboardType = if (sensitive) KeyboardType.Password else KeyboardType.Uri),
        visualTransformation = if (sensitive) PasswordVisualTransformation() else VisualTransformation.None,
    )
}
