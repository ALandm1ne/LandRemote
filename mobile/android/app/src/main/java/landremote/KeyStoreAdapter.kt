package landremote

import android.app.KeyguardManager
import android.content.Context
import android.os.Build
import android.os.UserManager
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/** Local envelope v1 = version | 12-byte random IV | ciphertext | 16-byte GCM tag. */
class KeyStoreAdapter(context: Context) {
    private val users = checkNotNull(context.getSystemService(UserManager::class.java))
    private val keyguard = checkNotNull(context.getSystemService(KeyguardManager::class.java))

    companion object {
        private const val ALIAS = "landremote.controller.state.v1"
        private const val STORE = "AndroidKeyStore"
        private const val TRANSFORM = "AES/GCM/NoPadding"
        private val keyLock = Any()
    }

    class Locked : IllegalStateException("Unlock the device to use local state")

    fun requireUnlocked() {
        if (!users.isUserUnlocked || keyguard.isDeviceLocked || keyguard.isKeyguardLocked) throw Locked()
    }

    // Key provisioning is explicit. Never treat a failed lookup or unwrap as a first run.
    private fun key(provision: Boolean): SecretKey = synchronized(keyLock) {
        requireUnlocked()
        val store = KeyStore.getInstance(STORE).apply { load(null) }
        if (store.containsAlias(ALIAS)) {
            return@synchronized checkNotNull(store.getKey(ALIAS, null) as? SecretKey)
        }
        check(provision) { "Existing wrapping key unavailable" }
        val spec = KeyGenParameterSpec.Builder(
            ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT
        ).setKeySize(256)
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setRandomizedEncryptionRequired(true)
        if (Build.VERSION.SDK_INT >= 28) spec.setUnlockedDeviceRequired(true)
        requireUnlocked()
        KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, STORE).run {
            init(spec.build())
            generateKey()
        }
    }

    fun wrap(secret: ByteArray, firstProvisioning: Boolean = false): ByteArray {
        require(secret.isNotEmpty())
        val cipher = Cipher.getInstance(TRANSFORM)
        cipher.init(Cipher.ENCRYPT_MODE, key(firstProvisioning))
        check(cipher.iv.size == 12)
        cipher.updateAAD(ALIAS.toByteArray())
        return byteArrayOf(1) + cipher.iv + cipher.doFinal(secret)
    }

    fun unwrap(envelope: ByteArray): ByteArray {
        require(envelope.size > 29 && envelope[0] == 1.toByte())
        val cipher = Cipher.getInstance(TRANSFORM)
        cipher.init(Cipher.DECRYPT_MODE, key(false), GCMParameterSpec(128, envelope, 1, 12))
        cipher.updateAAD(ALIAS.toByteArray())
        return cipher.doFinal(envelope, 13, envelope.size - 13)
    }
}
