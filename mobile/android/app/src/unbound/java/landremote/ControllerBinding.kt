package landremote

import android.content.Context

// Keep the complete NativeEvents contract (including audio) in main. The offline
// variant never constructs a native client, registers sinks or negotiates display.
internal object ControllerBinding {
    val factory: NativeFactory? = null
    fun install(@Suppress("UNUSED_PARAMETER") context: Context) = Unit
}
