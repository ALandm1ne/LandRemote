package landremote

import android.content.SharedPreferences
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue

/** Never save a session, control grant, drawer or draft. Go owns the actual
 * per-pairing auto-entry mode. These hints describe the native UI selection. */
internal class DesktopPreferences(
    private val store: SharedPreferences, private val peer: String, smallestWidth: Int,
) {
    var mode by mutableStateOf(if (store.getBoolean("$peer.direct", smallestWidth >= 600))
        InputMode.DIRECT else InputMode.POINTER)
        private set
    var floating by mutableStateOf(store.getBoolean("$peer.floating", true))
        private set
    var onLeft by mutableStateOf(store.getBoolean("$peer.onLeft", false))
        private set
    val firstGuide get() = !store.getBoolean("guideSeen", false)
    var audioEnabled by mutableStateOf(store.getBoolean("$peer.audioEnabled", true))
        private set
    var hud by mutableStateOf(store.getBoolean("$peer.hud", false))
        private set
    val displayEnabled get() = store.getBoolean("$peer.displayEnabled", false)
    fun rememberedChoice(): ScreenChoice? {
        if (!displayEnabled) return null
        val name = store.getString("$peer.resolution", null)
        val resolution = Resolution.entries.find { it.name == name } ?: return null
        val orientation = store.getString("$peer.orientation", null)
        if (orientation !in listOf("landscape", "portrait", "follow")) return null
        return ScreenChoice(resolution, requireNotNull(orientation))
    }

    fun saveAudio(enabled: Boolean) {
        audioEnabled = enabled
        store.edit().putBoolean("$peer.audioEnabled", enabled).apply()
    }

    fun saveHud(enabled: Boolean) {
        hud = enabled
        store.edit().putBoolean("$peer.hud", enabled).apply()
    }

    fun rememberDisplay(choice: ScreenChoice?) {
        store.edit().putBoolean("$peer.displayEnabled", choice != null)
            .putString("$peer.resolution", choice?.resolution?.name)
            .putString("$peer.orientation", choice?.orientation).apply()
    }

    fun save(input: InputMode, show: Boolean, left: Boolean) {
        mode = input
        floating = show
        onLeft = left
        store.edit().putBoolean("$peer.direct", input == InputMode.DIRECT)
            .putBoolean("$peer.floating", show).putBoolean("$peer.onLeft", left).apply()
    }

    fun finishGuide() = store.edit().putBoolean("guideSeen", true).apply()
}

internal enum class Panel { NONE, ACTIONS, KEYBOARD, GUIDE }
internal enum class SettingsPage { HOME, QUALITY, NETWORK }

internal class DesktopSession(
    val viewer: ViewerSurface,
    val owner: ControlCoordinator?,
    val prefs: DesktopPreferences,
    val client: ControllerClient,
) {
    var panel by mutableStateOf(Panel.NONE)
        private set
    var rail by mutableStateOf(false)
    var watch by mutableStateOf(owner == null)
        private set
    val shortcutEditor = ShortcutEditorState(::fence)
    val display = SuperScreenState(prefs.rememberedChoice(), prefs::rememberDisplay,
        client::setSuperScreen, client::restoreDisplay) { pending, rejected -> owner?.displayPending(pending, rejected) }
    var negotiatedFps by mutableIntStateOf(0)
    var page by mutableStateOf(SettingsPage.HOME)
    var network by mutableStateOf<SessionNetworkStats?>(null)
    var selectedFps by mutableIntStateOf(0)
        private set
    var bitrate by mutableIntStateOf(0)
        private set
    var mediaError by mutableStateOf("")
    var audioError by mutableStateOf("")
    var audioUnavailable by mutableStateOf(false)
    var throttled by mutableStateOf(false)
    var zoom by mutableFloatStateOf(1f)
        private set

    init { viewer.onZoom = { zoom = it } }

    fun selectFps(value: Int, budget: Int) {
        if (budget == 0) return
        selectedFps = value
        mediaError = ""
        client.setMediaPrefs(maxFps = ThermalBudget.mediaCap(value, budget))
    }

    fun selectBitrate(value: Int) {
        bitrate = value
        mediaError = ""
        client.setMediaPrefs(targetBitrateMbps = value)
    }

    fun toggleAudio() {
        if (audioUnavailable) return
        audioError = ""
        val enabled = !prefs.audioEnabled
        prefs.saveAudio(enabled)
        client.setAudio(muted = !enabled)
    }

    val showMouse get() = owner != null && !watch && !rail && panel == Panel.NONE &&
        prefs.mode == InputMode.POINTER && prefs.floating

    private fun fence() {
        owner?.setLocalInput(!watch && !shortcutEditor.editing && panel != Panel.GUIDE, prefs.mode,
            settingsDrawer = panel == Panel.ACTIONS)
        viewer.fenceLayout(overlayOnly = true)
    }

    fun configure(mode: InputMode = prefs.mode, floating: Boolean = prefs.floating, left: Boolean = prefs.onLeft) {
        prefs.save(mode, floating, left)
        fence()
    }

    fun toggleWatch() {
        if (owner == null) return
        watch = !watch
        open(Panel.NONE)
    }

    fun open(next: Panel) {
        if (next == Panel.KEYBOARD && (watch || owner == null)) return
        if (panel == Panel.GUIDE) prefs.finishGuide()
        if (panel == Panel.KEYBOARD) {
            shortcutEditor.reset()
            owner?.closeEditor()
        }
        display.confirming = false
        page = SettingsPage.HOME
        rail = false
        panel = next
        fence()
    }

    fun back(): Boolean {
        if (display.confirming) display.confirming = false
        else if (page != SettingsPage.HOME) page = SettingsPage.HOME
        else if (panel != Panel.NONE) open(Panel.NONE)
        else if (rail) rail = false
        else return false
        return true
    }
}
