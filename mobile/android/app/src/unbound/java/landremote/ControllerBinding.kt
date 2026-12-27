package landremote

import android.content.Context

// The offline build has no native session, synthetic transport or input path.
internal object ControllerBinding {
    val factory: NativeFactory? = null
    fun install(@Suppress("UNUSED_PARAMETER") context: Context) = Unit
}
