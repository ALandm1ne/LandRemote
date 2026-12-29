package landremote

import android.content.Context
import controller.AudioEvents
import controller.Client
import controller.Controller
import controller.Events
import controller.SecretStore

internal object ControllerBinding {
    @Volatile var factory: NativeFactory? = null
        private set

    fun install(context: Context) {
        val app = context.applicationContext
        factory = NativeFactory { stateDir, events -> open(stateDir, KeyStoreAdapter(app, stateDir), events) }
    }

    private fun open(stateDir: String, keys: KeyStoreAdapter, events: NativeEvents): NativeControllerBridge {
        val secretStore = object : SecretStore {
            override fun available(): Boolean = keys.available()
            override fun get(key: String): ByteArray? = keys.get(key)
            override fun put(key: String, value: ByteArray) = keys.put(key, value)
            override fun delete(key: String) = keys.delete(key)
        }
        val proxy = object : Events {
            override fun onState(stateJSON: String) = events.onState(stateJSON)
            override fun onVideoConfig(configJSON: String, budgetJSON: String) =
                events.onVideoConfig(configJSON, budgetJSON)
            override fun onVideoAU(packet: ByteArray): Int = events.onVideoAU(packet)
            override fun onError(code: String, message: String) = events.onError(code, message)
        }
        val client: Client = Controller.newClientWithSecrets(stateDir, secretStore, proxy)
        val audio = object : AudioEvents {
            override fun onAudioConfig(configJSON: String) = events.onAudioConfig(configJSON)
            override fun onAudioPacket(packet: ByteArray) = events.onAudioPacket(packet)
        }
        val registered = runCatching { client.setAudioEvents(audio) }.isSuccess
        if (!registered) events.onAudioUnavailable()
        return object : NativeControllerBridge {
            override fun request(requestJSON: String): String = client.request(requestJSON)
            override fun sendViewerFrame(frame: ByteArray) = client.sendViewerFrame(frame)
            override fun setForeground(active: Boolean) = client.setForeground(active)
            override fun close() {
                if (registered) runCatching { client.setAudioEvents(null) }
                client.close()
            }
        }
    }
}
