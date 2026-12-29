package landremote

import android.content.SharedPreferences
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue

/** Only ergonomic settings persist. Never save a session, grant, drawer or draft. */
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

internal class DesktopSession(
    val viewer: ViewerSurface,
    val owner: ControlCoordinator?,
    val prefs: DesktopPreferences,
) {
    var panel by mutableStateOf(Panel.NONE)
        private set
    var rail by mutableStateOf(false)
    var watch by mutableStateOf(owner == null)
        private set
    var hud by mutableStateOf(false)
    var zoom by mutableFloatStateOf(1f)
        private set

    init { viewer.onZoom = { zoom = it } }

    val showMouse get() = owner != null && !watch && !rail && panel == Panel.NONE &&
        prefs.mode == InputMode.POINTER && prefs.floating

    private fun fence() {
        owner?.setLocalInput(!watch && panel != Panel.ACTIONS && panel != Panel.GUIDE, prefs.mode)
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
        if (panel == Panel.KEYBOARD) owner?.closeEditor()
        rail = false
        panel = next
        fence()
    }

    fun back(): Boolean {
        if (panel != Panel.NONE) open(Panel.NONE)
        else if (rail) rail = false
        else return false
        return true
    }
}
