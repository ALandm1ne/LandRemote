package landremote

// The offline build has no native session, synthetic transport or input path.
internal object ControllerBinding {
    val factory: NativeFactory? = null
}
