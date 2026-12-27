package landremote

import controller.Client
import controller.Controller
import controller.Events

internal object ControllerBinding {
    val factory: NativeFactory? = NativeFactory { stateDir, events ->
        val proxy = object : Events {
            override fun onState(stateJSON: String) = events.onState(stateJSON)
            override fun onVideoConfig(configJSON: String, budgetJSON: String) =
                events.onVideoConfig(configJSON, budgetJSON)
            override fun onVideoAU(packet: ByteArray): Int = events.onVideoAU(packet)
            override fun onError(code: String, message: String) = events.onError(code, message)
        }
        val client: Client = Controller.newClient(stateDir, proxy)
        object : NativeControllerBridge {
            override fun request(requestJSON: String): String = client.request(requestJSON)
            override fun sendViewerFrame(frame: ByteArray) = client.sendViewerFrame(frame)
            override fun setForeground(active: Boolean) = client.setForeground(active)
            override fun close() = client.close()
        }
    }
}
