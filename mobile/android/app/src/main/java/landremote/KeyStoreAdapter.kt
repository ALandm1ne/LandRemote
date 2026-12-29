package landremote

import android.app.KeyguardManager
import android.content.Context
import android.os.Build
import android.os.UserManager
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.system.Os
import android.system.OsConstants
import java.io.DataInputStream
import java.io.File
import java.io.FileOutputStream
import java.nio.file.Files
import java.nio.file.LinkOption.NOFOLLOW_LINKS
import java.nio.file.Path
import java.nio.file.StandardCopyOption.ATOMIC_MOVE
import java.nio.file.StandardCopyOption.REPLACE_EXISTING
import java.security.KeyStore
import java.security.MessageDigest
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/** Each item is a version byte, 12-byte random IV, ciphertext and 16-byte GCM tag. */
class KeyStoreAdapter internal constructor(
    stateDir: File,
    private val unlocked: () -> Boolean,
    private val masterKey: (provision: Boolean) -> SecretKey,
    private val syncDirectory: (Path) -> Unit
) {
    constructor(context: Context, stateDir: String = context.noBackupFilesDir.absolutePath) :
        this(File(stateDir), unlockProbe(context), ::androidKey, ::syncAndroidDirectory)

    private val root = stateDir.toPath()
    private val vault = root.resolve("keystore_vault")

    companion object {
        private const val ALIAS = "landremote.controller.state.v1"
        private const val STORE = "AndroidKeyStore"
        private const val TRANSFORM = "AES/GCM/NoPadding"
        private const val IV_BYTES = 12
        private const val TAG_BYTES = 16
        private const val HEADER = 1 + IV_BYTES
        // Match mobile/controller/store.go's file ceiling. The seed and tokens are much smaller.
        private const val MAX_SECRET = 1 shl 20
        private val keyLock = Any()

        private fun unlockProbe(context: Context): () -> Boolean {
            val users = checkNotNull(context.getSystemService(UserManager::class.java))
            val keyguard = checkNotNull(context.getSystemService(KeyguardManager::class.java))
            return { users.isUserUnlocked && !keyguard.isDeviceLocked && !keyguard.isKeyguardLocked }
        }

        private fun androidKey(provision: Boolean): SecretKey {
            val store = KeyStore.getInstance(STORE).apply { load(null) }
            if (store.containsAlias(ALIAS)) return checkNotNull(store.getKey(ALIAS, null) as? SecretKey)
            check(provision)
            val spec = KeyGenParameterSpec.Builder(
                ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT
            ).setKeySize(256)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setRandomizedEncryptionRequired(true)
            if (Build.VERSION.SDK_INT >= 28) spec.setUnlockedDeviceRequired(true)
            return KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, STORE).run {
                init(spec.build())
                generateKey()
            }
        }

        private fun syncAndroidDirectory(directory: Path) {
            val fd = Os.open(directory.toString(), OsConstants.O_RDONLY, 0)
            try {
                Os.fsync(fd)
            } finally {
                Os.close(fd)
            }
        }
    }

    class Locked : IllegalStateException("Unlock the device to use local state")

    fun available(): Boolean = try {
        unlocked()
    } catch (_: Exception) {
        false
    }

    fun requireUnlocked() {
        if (!available()) throw Locked()
    }

    // Serialize across clients. Never send provider or filesystem diagnostics over JNI.
    private inline fun <T> access(action: () -> T): T = synchronized(keyLock) {
        try {
            requireUnlocked()
            action()
        } catch (_: Exception) {
            throw Locked()
        }
    }

    private fun item(key: String): Path {
        val hash = MessageDigest.getInstance("SHA-256").digest(key.toByteArray())
        return vault.resolve(Base64.getUrlEncoder().withoutPadding().encodeToString(hash))
    }

    private fun existing(key: String): Path? {
        if (Files.notExists(vault, NOFOLLOW_LINKS)) return null
        check(Files.isDirectory(vault, NOFOLLOW_LINKS))
        val path = item(key)
        if (Files.notExists(path, NOFOLLOW_LINKS)) return null
        check(Files.isRegularFile(path, NOFOLLOW_LINKS))
        return path
    }

    fun get(key: String): ByteArray? = access {
        val path = existing(key) ?: return@access null
        val size = Files.size(path)
        require(size >= HEADER + TAG_BYTES && size <= HEADER + TAG_BYTES + MAX_SECRET)
        val envelope = ByteArray(size.toInt())
        DataInputStream(Files.newInputStream(path)).use { input ->
            input.readFully(envelope)
            require(input.read() == -1 && envelope[0] == 1.toByte())
        }
        val cipher = Cipher.getInstance(TRANSFORM)
        val params = GCMParameterSpec(TAG_BYTES * 8, envelope, 1, IV_BYTES)
        cipher.init(Cipher.DECRYPT_MODE, masterKey(false), params)
        cipher.updateAAD(key.toByteArray())
        cipher.doFinal(envelope, HEADER, envelope.size - HEADER).also { requireUnlocked() }
    }

    fun put(key: String, value: ByteArray) = access {
        require(value.size <= MAX_SECRET)
        // Only a definitely absent vault allows creation of a new wrapping key.
        val fresh = Files.notExists(vault, NOFOLLOW_LINKS)
        check(fresh || Files.isDirectory(vault, NOFOLLOW_LINKS))
        val cipher = Cipher.getInstance(TRANSFORM)
        cipher.init(Cipher.ENCRYPT_MODE, masterKey(fresh))
        cipher.updateAAD(key.toByteArray())
        val iv = cipher.iv
        val ciphertext = cipher.doFinal(value)
        check(iv.size == IV_BYTES && ciphertext.size == value.size + TAG_BYTES)
        if (fresh) {
            Files.createDirectory(vault)
            syncDirectory(root)
        }
        val temp = Files.createTempFile(vault, ".new-", ".tmp")
        try {
            FileOutputStream(temp.toFile()).use { out ->
                out.write(1)
                out.write(iv)
                out.write(ciphertext)
                out.fd.sync()
            }
            requireUnlocked()
            Files.move(temp, item(key), ATOMIC_MOVE, REPLACE_EXISTING)
            syncDirectory(vault)
        } finally {
            Files.deleteIfExists(temp)
        }
    }

    fun delete(key: String) = access {
        val path = existing(key) ?: return@access
        masterKey(false)
        requireUnlocked()
        Files.delete(path)
        syncDirectory(vault)
    }
}
