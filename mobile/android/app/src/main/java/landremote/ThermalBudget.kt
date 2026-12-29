package landremote

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.PowerManager
import android.os.SystemClock
import androidx.annotation.RequiresApi
import androidx.core.content.ContextCompat

/** Immediate downshift. Require one minute of continuous headroom before offering 60 fps. */
class ThermalBudget(private val context: Context, private val changed: (Int) -> Unit) : AutoCloseable {
    private val power = checkNotNull(context.getSystemService(PowerManager::class.java))
    private val handler = Handler(Looper.getMainLooper())
    private val retry = Runnable { refresh() }
    private var unmetered = false
    private var stableSince: Long? = null
    private var removeListener: (() -> Unit)? = null
    private var closed = false
    var fps = 30
        private set

    private val saver = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) = refresh()
    }

    init {
        ContextCompat.registerReceiver(
            context, saver, IntentFilter(PowerManager.ACTION_POWER_SAVE_MODE_CHANGED),
            ContextCompat.RECEIVER_NOT_EXPORTED
        )
        if (Build.VERSION.SDK_INT >= 29) watchThermal()
        refresh()
    }

    @RequiresApi(29)
    private fun watchThermal() {
        val listener = PowerManager.OnThermalStatusChangedListener { refresh() }
        power.addThermalStatusListener(context.mainExecutor, listener)
        removeListener = { power.removeThermalStatusListener(listener) }
    }

    fun networkChanged(isUnmetered: Boolean) {
        unmetered = isUnmetered
        stableSince = null
        refresh()
    }

    fun refresh() {
        if (closed) return
        handler.removeCallbacks(retry)
        val now = SystemClock.elapsedRealtime()
        val status = if (Build.VERSION.SDK_INT >= 29) power.currentThermalStatus else null
        val ceiling = ceiling(status, power.isPowerSaveMode, unmetered)
        if (ceiling < 60) stableSince = null
        val next = if (ceiling == 60) {
            val start = stableSince ?: now.also { stableSince = it }
            val remaining = 60_000L - (now - start)
            if (remaining > 0) {
                handler.postDelayed(retry, remaining)
                30
            } else 60
        } else ceiling
        if (next != fps) {
            fps = next
            changed(next)
        }
    }

    override fun close() {
        closed = true
        handler.removeCallbacks(retry)
        removeListener?.invoke()
        context.unregisterReceiver(saver)
    }

    companion object {
        // 0 on the wire means automatic. A zero local budget is terminal and
        // must never be translated into that automatic setting.
        fun mediaCap(selected: Int, budget: Int): Int {
            require(budget == 30 || budget == 60)
            require(selected == 0 || selected == 30 || selected == 60)
            return if (budget < 60) 30 else selected
        }

        fun ceiling(status: Int?, powerSave: Boolean, unmetered: Boolean): Int = when {
            status != null && status >= PowerManager.THERMAL_STATUS_SEVERE -> 0
            !powerSave && unmetered &&
                (status == PowerManager.THERMAL_STATUS_NONE || status == PowerManager.THERMAL_STATUS_LIGHT) -> 60
            else -> 30
        }
    }
}
