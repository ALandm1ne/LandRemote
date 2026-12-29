package landremote

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.io.RandomAccessFile
import javax.crypto.KeyGenerator

/** Exercise the real file and AES-GCM paths with a JVM key and a controllable lock. */
class KeyStoreAdapterTest {
    @get:Rule val state = TemporaryFolder()
    private val master = KeyGenerator.getInstance("AES").apply { init(256) }.generateKey()
    private val vault get() = state.root.resolve("keystore_vault")
    private var unlocked = true
    private val synced = mutableListOf<String>()
    private fun open() = KeyStoreAdapter(state.root, { unlocked }, { master }) {
        synced.add(it.fileName.toString())
    }

    @Test fun missingAndDeleteNeverProvision() {
        val store = KeyStoreAdapter(state.root, { true }, { error("unexpected key lookup") }) {}
        assertTrue(store.available())
        assertNull(store.get("missing"))
        store.delete("missing")
        assertFalse(vault.exists())
    }

    @Test fun encryptedRoundTripSurvivesReopenAndOwnsCopies() {
        val store = open()
        val original = "example credential for round trip".toByteArray()
        val value = original.copyOf()
        store.put("token", value)
        value.fill(0)
        assertEquals(listOf(state.root.name, vault.name), synced)
        val blob = vault.listFiles()!!.single()
        val envelope = blob.readBytes()
        assertEquals(1 + 12 + original.size + 16, envelope.size)
        assertFalse(envelope.toString(Charsets.ISO_8859_1).contains(original.toString(Charsets.UTF_8)))
        val read = checkNotNull(open().get("token"))
        assertArrayEquals(original, read)
        read.fill(0)
        assertArrayEquals(original, store.get("token"))
        store.put("token", original)
        assertFalse(envelope.contentEquals(blob.readBytes()))
        store.delete("token")
        store.delete("token")
        assertNull(open().get("token"))
        assertTrue(vault.listFiles()!!.isEmpty())
    }

    @Test fun lockNeverLooksLikeAnAbsentSeedOrAllowsWrites() {
        val store = open()
        val seed = ByteArray(32) { it.toByte() }
        store.put("seed", seed)
        unlocked = false
        assertFalse(store.available())
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.get("seed") }
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.get("missing") }
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.put("seed", ByteArray(32)) }
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.delete("seed") }
        unlocked = true
        assertArrayEquals(seed, open().get("seed"))
    }

    @Test fun lockBeforePublishPreservesPriorValueAndCleansTemp() {
        open().put("seed", byteArrayOf(1))
        var checks = 0
        val store = KeyStoreAdapter(state.root, { ++checks == 1 }, { master }) {}
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.put("seed", byteArrayOf(2)) }
        assertArrayEquals(byteArrayOf(1), open().get("seed"))
        assertEquals(1, vault.listFiles()!!.size)
    }

    @Test fun missingMasterNeverReprovisionsAnExistingVault() {
        open().put("seed", byteArrayOf(1))
        val store = KeyStoreAdapter(state.root, { true }, { provision ->
            assertFalse(provision)
            error("key unavailable")
        }) {}
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.get("seed") }
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.put("token", byteArrayOf(2)) }
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.delete("seed") }
        assertArrayEquals(byteArrayOf(1), open().get("seed"))
    }

    @Test fun swappedAndDamagedBlobsAreErrors() {
        val store = open()
        store.put("seed", byteArrayOf(1))
        val seed = vault.listFiles()!!.single()
        store.put("token", byteArrayOf(2))
        val token = vault.listFiles()!!.single { it != seed }
        token.writeBytes(seed.readBytes())
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.get("token") }
        seed.writeBytes(seed.readBytes().also { it[it.lastIndex] = it.last().inc() })
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.get("seed") }
        seed.writeBytes(byteArrayOf(1))
        assertThrows(KeyStoreAdapter.Locked::class.java) { store.get("seed") }
        RandomAccessFile(seed, "rw").use { it.setLength(2L shl 20) }
        val oversized = KeyStoreAdapter(state.root, { true }, { throw AssertionError("key lookup") }) {}
        assertThrows(KeyStoreAdapter.Locked::class.java) { oversized.get("seed") }
    }
}
