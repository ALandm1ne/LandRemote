package landremote

import java.util.Base64
import org.junit.Assert.*
import org.junit.Test

class DeviceHomeTest {
    private val peers = (1..9).map { n ->
        PeerRecord(n.toString().repeat(64), Base64.getEncoder().encodeToString(ByteArray(32)),
            "host", 123L, revoked = n == 9)
    }
    private val directory = PeerDirectory("0".repeat(64), peers, mapOf(peers[7].deviceId to "123456"))

    @Test fun groupsOnlyConfirmedHostsAndKeepsDirectoryOrder() {
        val states = listOf("offline", "ready", "restricted", "busy", "online", "unknown")
        val statuses = peers.mapIndexedNotNull { i, peer ->
            if (i == 6) null else PeerStatus(peer.deviceId, states.getOrElse(i) { "ready" })
        }.reversed().associateBy { it.peerId }
        val (online, other) = directory.deviceGroups(statuses)
        assertEquals("在线设备", online.title)
        assertEquals(peers.subList(1, 5), online.peers)
        assertEquals("离线 / 未知设备", other.title)
        assertEquals(listOf(peers[0], peers[5], peers[6]), other.peers)
        assertEquals(peers.take(7), directory.confirmedHosts())
    }

    @Test fun unavailableSignalPreservesAllPairedCardsAndTrustBoundaries() {
        val (online, other) = directory.deviceGroups(emptyMap())
        assertTrue(online.peers.isEmpty())
        assertEquals(peers.take(7), other.peers)
        assertTrue(directory.copy(peers = peers.takeLast(2)).deviceGroups(emptyMap()).isEmpty())
    }

    @Test fun limitedDesktopOffersOnlyWatchAndMissingStatusDoesNotBlockLan() {
        val peer = peers.first().deviceId
        val restricted = PeerStatus(peer, "restricted", "login-screen")
        val watchOnly = PeerStatus(peer, "ready", "ordinary-desktop", "read-only")
        for (status in listOf(restricted, watchOnly)) {
            assertFalse(status.allows(SessionMode.CONTROL_DESKTOP))
            assertTrue(status.allows(SessionMode.READ_ONLY))
        }
        for (mode in listOf(SessionMode.CONTROL_DESKTOP, SessionMode.READ_ONLY)) {
            assertFalse(PeerStatus(peer, "busy").allows(mode))
            assertTrue(PeerStatus(peer, "offline").allows(mode))
            assertTrue(PeerStatus(peer, "unknown").allows(mode))
            assertTrue(null.allows(mode))
        }
    }

    @Test fun mergePeerStatusesPreservesFreshStateAcrossTransientUnknownUntilLeaseExpires() {
        val peer = peers.first().deviceId
        val ready = PeerStatus(peer, "ready", "ordinary-desktop", "desktop", updatedAt = 100L)
        val first = mergePeerStatuses(emptyMap(), listOf(ready), nowMs = 1_000L)
        assertEquals("ready", first[peer]?.status?.state)

        // A transient timeout ("unknown") within the 30s lease keeps the fresh ready status.
        val unknown = PeerStatus(peer, "unknown")
        val kept = mergePeerStatuses(first, listOf(unknown), nowMs = 16_000L)
        assertEquals("ready", kept[peer]?.status?.state)
        assertEquals(1_000L, kept[peer]?.observedAtMs)

        // An explicit offline observation overrides immediately.
        val offline = PeerStatus(peer, "offline")
        val wentOffline = mergePeerStatuses(kept, listOf(offline), nowMs = 17_000L)
        assertEquals("offline", wentOffline[peer]?.status?.state)

        // Once the 30s lease elapses, unknown replaces the expired status.
        val expired = mergePeerStatuses(kept, listOf(unknown), nowMs = 31_000L)
        assertEquals("unknown", expired[peer]?.status?.state)
        assertTrue(prunePeerStatuses(kept, nowMs = 31_000L).isEmpty())
    }
}
