package landremote

import android.app.Activity
import android.app.KeyguardManager
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.PowerManager
import androidx.core.content.ContextCompat
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner

/** Main-thread observer. Returning to an eligible window never resumes a session. */
class ForegroundOwner(
    private val activity: Activity,
    private val changed: (Boolean) -> Unit
) : DefaultLifecycleObserver {
    private val keyguard = checkNotNull(activity.getSystemService(KeyguardManager::class.java))
    private val power = checkNotNull(activity.getSystemService(PowerManager::class.java))
    private var resumed = false
    private var focused = false
    private var eligible = false

    private val screen = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            if (intent.action == Intent.ACTION_SCREEN_OFF) deny() else refresh()
        }
    }

    override fun onCreate(owner: LifecycleOwner) {
        ContextCompat.registerReceiver(activity, screen, IntentFilter().apply {
            addAction(Intent.ACTION_SCREEN_OFF)
            addAction(Intent.ACTION_SCREEN_ON)
            addAction(Intent.ACTION_USER_PRESENT)
            addAction(Intent.ACTION_USER_UNLOCKED)
        }, ContextCompat.RECEIVER_NOT_EXPORTED)
    }

    override fun onResume(owner: LifecycleOwner) {
        resumed = true
        focused = activity.hasWindowFocus()
        refresh()
    }

    override fun onPause(owner: LifecycleOwner) = pause()
    override fun onStop(owner: LifecycleOwner) = pause()

    override fun onDestroy(owner: LifecycleOwner) {
        pause()
        activity.unregisterReceiver(screen)
    }

    fun pause() {
        resumed = false
        deny()
    }

    fun focusChanged(hasFocus: Boolean) {
        focused = hasFocus
        if (!hasFocus) deny() else refresh()
    }

    // A configuration callback is not evidence of focus loss (or focus gain).
    // Real focus transitions still come exclusively from focusChanged / resume.
    fun windowChanged(inRestrictedWindow: Boolean) {
        if (inRestrictedWindow) deny() else refresh()
    }

    fun refresh(): Boolean {
        val allowed = resumed && focused && activity.hasWindowFocus() &&
            !activity.isInPictureInPictureMode && !activity.isInMultiWindowMode && power.isInteractive &&
            !keyguard.isDeviceLocked && !keyguard.isKeyguardLocked
        if (eligible != allowed) {
            eligible = allowed
            changed(allowed)
        }
        return allowed
    }

    private fun deny() {
        if (!eligible) return
        eligible = false
        changed(false)
    }
}
